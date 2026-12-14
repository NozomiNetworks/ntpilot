package windbgremote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// startFakeHelper wires a process into a helper struct the way startHelper
// does: stdin is a lifeline pipe whose write end the helper struct holds.
func startFakeHelper(t *testing.T, name string, args ...string) *helper {
	t.Helper()
	cmd := exec.Command(name, args...)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	cmd.Stdin = stdinR
	h := &helper{cmd: cmd, lifeline: stdinW, done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	_ = stdinR.Close()
	go func() {
		h.waitErr = cmd.Wait()
		close(h.done)
	}()
	return h
}

func TestStopExitsViaLifeline(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX cat as the cooperating child")
	}
	// cat exits 0 on stdin EOF: the cooperative-helper behavior.
	h := startFakeHelper(t, "cat")
	if err := h.stop(5 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case <-h.done:
	default:
		t.Fatal("helper still running after stop")
	}
	if h.waitErr != nil {
		t.Fatalf("helper was killed instead of exiting on lifeline EOF: %v", h.waitErr)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sleep as the uncooperative child")
	}
	// sleep ignores its stdin, so stop must escalate to Kill after the grace window.
	h := startFakeHelper(t, "sleep", "60")
	if err := h.stop(500 * time.Millisecond); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case <-h.done:
	default:
		t.Fatal("helper still running after stop escalation")
	}
	if h.waitErr == nil {
		t.Fatal("expected kill error for uncooperative helper")
	}
}

func TestHelperArgs(t *testing.T) {
	t.Parallel()

	got := helperArgs(Config{
		HelperListen:     "127.0.0.1:5007",
		KernelConnection: "net:port=50000,key=1.2.3.4",
		SymbolPath:       `srv*`,
		ExtensionPath:    `C:\Debuggers\x64\winext;C:\Debuggers\x64`,
		StartupTimeout:   90 * time.Second,
		CommandTimeout:   20 * time.Second,
	})
	want := []string{
		"--listen", "127.0.0.1:5007",
		"--kernel-connection", "net:port=50000,key=1.2.3.4",
		"--symbol-path", "srv*",
		"--extension-path", `C:\Debuggers\x64\winext;C:\Debuggers\x64`,
		"--startup-timeout-ms", "90000",
		"--command-timeout-ms", "20000",
		"--exit-with-parent",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("helperArgs = %v, want %v", got, want)
	}
}

func TestHelperArgsDefaultsListen(t *testing.T) {
	t.Parallel()
	got := helperArgs(Config{})
	want := []string{"--listen", defaultHelperListen, "--exit-with-parent"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("helperArgs = %v, want %v", got, want)
	}
}

func TestWaitHealthyReturnsWhenHealthOK(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == RouteHealth {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	h := &helper{baseURL: srv.URL, done: make(chan struct{})}
	if err := h.waitHealthy(context.Background(), 3*time.Second); err != nil {
		t.Fatalf("waitHealthy: %v", err)
	}
}

func TestWaitHealthyFailsWhenProcessExits(t *testing.T) {
	t.Parallel()
	h := &helper{baseURL: "http://127.0.0.1:1", done: make(chan struct{})}
	close(h.done) // simulate the helper process exiting during startup
	if err := h.waitHealthy(context.Background(), time.Second); err == nil {
		t.Fatal("expected error when helper exits during startup")
	}
}

func TestStartHelperMissingExe(t *testing.T) {
	t.Parallel()
	_, err := startHelper(context.Background(), Config{HelperExe: "/nonexistent/dbgeng-rest-xyz"})
	if err == nil {
		t.Fatal("expected error for missing helper executable")
	}
}
