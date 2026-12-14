package windbgremote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const defaultHelperListen = "127.0.0.1:5007"

// helper supervises the local dbgeng-rest process that windbgremote proxies to.
type helper struct {
	cmd     *exec.Cmd
	baseURL string
	log     io.Closer
	// lifeline is the write end of the helper's stdin pipe. It is never
	// written to: the helper treats EOF as "parent is gone" and detaches the
	// kernel target cleanly before exiting. Because the OS closes it when
	// this process dies for any reason (including TerminateProcess), the
	// helper gets a detach opportunity even on abrupt windbgremote kills.
	lifeline  *os.File
	releaseFn func()
	done      chan struct{}
	waitErr   error
}

func helperBinaryName() string {
	if runtime.GOOS == "windows" {
		return "dbgeng-rest.exe"
	}
	return "dbgeng-rest"
}

// resolveHelperExe returns the configured helper path, defaulting to a binary
// sitting next to the running windbgremote executable.
func resolveHelperExe(configured string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), helperBinaryName())
	}
	return helperBinaryName()
}

// helperArgs builds the dbgeng-rest command line from the windbgremote config.
func helperArgs(cfg Config) []string {
	listen := cfg.HelperListen
	if listen == "" {
		listen = defaultHelperListen
	}
	args := []string{"--listen", listen}
	if cfg.KernelConnection != "" {
		args = append(args, "--kernel-connection", cfg.KernelConnection)
	}
	if cfg.SymbolPath != "" {
		args = append(args, "--symbol-path", cfg.SymbolPath)
	}
	if cfg.ExtensionPath != "" {
		args = append(args, "--extension-path", cfg.ExtensionPath)
	}
	if cfg.StartupTimeout > 0 {
		args = append(args, "--startup-timeout-ms", strconv.FormatInt(cfg.StartupTimeout.Milliseconds(), 10))
	}
	if cfg.CommandTimeout > 0 {
		args = append(args, "--command-timeout-ms", strconv.FormatInt(cfg.CommandTimeout.Milliseconds(), 10))
	}
	// Supervised helpers watch their stdin pipe and self-detach on EOF; the
	// flag must only be passed when a lifeline pipe is actually wired up.
	args = append(args, "--exit-with-parent")
	return args
}

// startHelper launches the dbgeng-rest helper and blocks until it answers
// /health or the health deadline elapses.
func startHelper(ctx context.Context, cfg Config) (*helper, error) {
	exe := resolveHelperExe(cfg.HelperExe)
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("dbgeng-rest helper not found at %q: %w", exe, err)
	}
	listen := cfg.HelperListen
	if listen == "" {
		listen = defaultHelperListen
	}

	cmd := exec.Command(exe, helperArgs(cfg)...)
	cmd.Dir = filepath.Dir(exe)

	h := &helper{
		cmd:     cmd,
		baseURL: "http://" + listen,
		done:    make(chan struct{}),
	}

	if cfg.HelperLogPath != "" {
		f, err := os.OpenFile(cfg.HelperLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, fmt.Errorf("open helper log %q: %w", cfg.HelperLogPath, err)
		}
		cmd.Stdout = f
		cmd.Stderr = f
		h.log = f
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		h.closeLog()
		return nil, fmt.Errorf("create helper lifeline pipe: %w", err)
	}
	cmd.Stdin = stdinR
	h.lifeline = stdinW

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		h.closeLifeline()
		h.closeLog()
		return nil, fmt.Errorf("start dbgeng-rest helper: %w", err)
	}
	// The child holds its own copy of the read end now.
	_ = stdinR.Close()
	if release, err := superviseChild(cmd); err != nil {
		_ = cmd.Process.Kill()
		h.closeLifeline()
		h.closeLog()
		return nil, fmt.Errorf("supervise dbgeng-rest helper: %w", err)
	} else {
		h.releaseFn = release
	}
	go func() {
		h.waitErr = cmd.Wait()
		close(h.done)
	}()

	if err := h.waitHealthy(ctx, cfg.healthWaitTimeout()); err != nil {
		_ = h.stop(2 * time.Second)
		return nil, err
	}
	return h, nil
}

// healthWaitTimeout bounds how long we wait for the freshly launched helper to
// bind its port and answer /health. Kernel attach is explicit via /attach, so
// this only needs to cover process/socket startup.
func (cfg Config) healthWaitTimeout() time.Duration {
	return 30 * time.Second
}

func (h *helper) baseURLString() string { return h.baseURL }

func (h *helper) waitHealthy(ctx context.Context, timeout time.Duration) error {
	client := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		select {
		case <-h.done:
			return fmt.Errorf("dbgeng-rest helper exited during startup: %w", h.waitErr)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+RouteHealth, nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("health returned HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}

		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("timed out")
			}
			return fmt.Errorf("dbgeng-rest helper did not become healthy at %s: %w", h.baseURL, lastErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// stop shuts the helper down, preferring the voluntary path: closing the
// lifeline makes the helper EndSession(ACTIVE_DETACH), releasing the kernel
// target running, and exit on its own. Only if it does not exit within
// timeout is it killed outright.
func (h *helper) stop(timeout time.Duration) error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	h.closeLifeline()
	select {
	case <-h.done:
	case <-time.After(timeout):
		_ = h.cmd.Process.Kill()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	}
	if h.releaseFn != nil {
		h.releaseFn()
		h.releaseFn = nil
	}
	h.closeLog()
	return nil
}

func (h *helper) closeLifeline() {
	if h.lifeline != nil {
		_ = h.lifeline.Close()
		h.lifeline = nil
	}
}

func (h *helper) closeLog() {
	if h.log != nil {
		_ = h.log.Close()
		h.log = nil
	}
}
