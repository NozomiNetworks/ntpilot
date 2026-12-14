package windbgremote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type proxyBackend struct {
	baseURL          string
	username         string
	password         string
	client           *http.Client
	lifecycleTimeout time.Duration

	mu         sync.RWMutex
	status     Status
	generation uint64
}

type proxyEnvelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *proxyErrorBody `json:"error,omitempty"`
}

type proxyErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Client-side deadlines. The helper enforces its own per-command watchdog, so
// these only need to bound the HTTP call and outlast the debugger operation.
const (
	// Detach may spend 10s trying to break the running target, then up to 60s
	// waiting for the engine worker plus its 30s watchdog margin.
	detachTimeout        = 2 * time.Minute
	statusTimeout        = 5 * time.Second
	commandTimeoutMargin = 30 * time.Second
	defaultCommandBudget = 5 * time.Minute
	controlTimeoutMargin = 30 * time.Second
)

func NewProxyBackend(cfg Config) (Backend, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BackendURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("dbgeng backend requires backend-url")
	}
	// Session-lifecycle operations (start/reset) trigger a kernel
	// attach that can legitimately take minutes, so give them the helper's
	// startup budget plus margin.
	lifecycle := cfg.StartupTimeout
	if lifecycle <= 0 {
		lifecycle = 10 * time.Minute
	}
	lifecycle += 2 * time.Minute
	return &proxyBackend{
		baseURL:  baseURL,
		username: cfg.BackendBasicUser,
		password: cfg.BackendBasicPass,
		// No blanket client timeout: each call carries its own context deadline
		// so a long command or attach is not truncated by a fixed cap.
		client:           &http.Client{},
		lifecycleTimeout: lifecycle,
		status:           Status{SessionState: SessionDetached, TargetState: TargetUnknown},
	}, nil
}

func (b *proxyBackend) Attach(ctx context.Context) (Status, error) {
	// Attach is always non-breaking; the helper ignores the body.
	return b.postStatus(ctx, RouteAttach, struct{}{}, b.lifecycleTimeout)
}

func (b *proxyBackend) Detach(ctx context.Context) (Status, error) {
	return b.postStatus(ctx, RouteDetach, struct{}{}, detachTimeout)
}

func (b *proxyBackend) Reset(ctx context.Context) (Status, error) {
	return b.postStatus(ctx, RouteReset, struct{}{}, b.lifecycleTimeout)
}

func (b *proxyBackend) Interrupt(ctx context.Context, timeout time.Duration) (Status, error) {
	return b.postStatus(ctx, RouteTargetInterrupt, timeoutRequest{TimeoutMS: durationToMS(timeout)}, controlBudget(timeout))
}

func (b *proxyBackend) Resume(ctx context.Context, timeout time.Duration) (Status, error) {
	return b.postStatus(ctx, RouteTargetResume, timeoutRequest{TimeoutMS: durationToMS(timeout)}, controlBudget(timeout))
}

func (b *proxyBackend) ExecuteCommand(ctx context.Context, command string, timeout time.Duration) (CommandResult, error) {
	var result CommandResult
	if err := b.do(ctx, http.MethodPost, RouteCommand, commandRequest{
		Command:   command,
		TimeoutMS: durationToMS(timeout),
	}, &result, commandBudget(timeout)); err != nil {
		return CommandResult{}, err
	}
	b.refreshStatus(ctx)
	return result, nil
}

func (b *proxyBackend) StepCommand(ctx context.Context, command string, timeout time.Duration) (CommandResult, error) {
	var result CommandResult
	if err := b.do(ctx, http.MethodPost, RouteStep, commandRequest{
		Command:   command,
		TimeoutMS: durationToMS(timeout),
	}, &result, commandBudget(timeout)); err != nil {
		return CommandResult{}, err
	}
	b.refreshStatus(ctx)
	return result, nil
}

func (b *proxyBackend) Status() Status {
	b.refreshStatus(context.Background())

	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.status
}

func (b *proxyBackend) Close() error {
	return nil
}

func (b *proxyBackend) postStatus(ctx context.Context, path string, body any, timeout time.Duration) (Status, error) {
	gen := b.statusGeneration()
	var st Status
	if err := b.do(ctx, http.MethodPost, path, body, &st, timeout); err != nil {
		return Status{}, err
	}
	b.storeStatusForGeneration(st, gen)
	return st, nil
}

func (b *proxyBackend) refreshStatus(ctx context.Context) {
	gen := b.statusGeneration()
	var st Status
	if err := b.do(ctx, http.MethodGet, RouteTargetStatus, nil, &st, statusTimeout); err == nil {
		b.storeStatusForGeneration(st, gen)
		return
	}
	// The helper did not answer: it is being replaced, or is wedged. Keep the
	// last session/target bookkeeping (callers still need to know what the
	// session was doing) but withdraw the reachability claim: a "reachable"
	// that cannot be refreshed is precisely the stale evidence this field
	// exists to prevent. A helper being replaced across a bugcheck reboot
	// keeps answering "attached/running" from this cache while the target is
	// unreachable.
	b.withdrawCachedReachability(gen)
}

func (b *proxyBackend) withdrawCachedReachability(generation uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation == b.generation {
		b.status = b.status.withdrawReachability()
	}
}

// commandBudget bounds the HTTP call for /command and /step. The helper's own
// watchdog enforces the debugger-level timeout, so the client deadline just
// needs to outlast it.
func commandBudget(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return defaultCommandBudget
	}
	return timeout + commandTimeoutMargin
}

// controlBudget bounds the HTTP call for /target/interrupt and /target/resume.
func controlBudget(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return defaultCommandBudget
	}
	return timeout + controlTimeoutMargin
}

// invalidateStatus prevents in-flight responses from a replaced helper from
// overwriting the new lifecycle's cached state.
func (b *proxyBackend) invalidateStatus() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.generation++
	b.status = Status{SessionState: SessionDetached, TargetState: TargetUnknown}
}
func (b *proxyBackend) statusGeneration() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.generation
}
func (b *proxyBackend) storeStatusForGeneration(st Status, generation uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation == b.generation {
		b.status = st
	}
}

func (b *proxyBackend) do(ctx context.Context, method, path string, body any, out any, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal proxy request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("create proxy request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.username != "" {
		req.SetBasicAuth(b.username, b.password)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("proxy request %s %s failed: %w", method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read proxy response: %w", err)
	}

	var env proxyEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("decode proxy response from %s: %w", path, err)
	}
	if !env.OK {
		if env.Error == nil {
			return fmt.Errorf("proxy request %s failed with status %d", path, resp.StatusCode)
		}
		return translateProxyError(env.Error)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("decode proxy result from %s: %w", path, err)
		}
	}
	return nil
}

func translateProxyError(e *proxyErrorBody) error {
	if e == nil {
		return errors.New("proxy backend error")
	}
	msg := strings.TrimSpace(e.Message)
	switch e.Code {
	case ErrCodeSessionNotReady:
		if msg == "" {
			msg = errSessionNotReady.Error()
		}
		return fmt.Errorf("%w: %s", errSessionNotReady, msg)
	case ErrCodeTargetNotStopped:
		if msg == "" {
			msg = errTargetNotStopped.Error()
		}
		return fmt.Errorf("%w: %s", errTargetNotStopped, msg)
	case ErrCodeTargetUnresponsive:
		if msg == "" {
			msg = errTargetUnresponsive.Error()
		}
		return fmt.Errorf("%w: %s", errTargetUnresponsive, msg)
	case ErrCodeWorkerUnresponsive:
		if msg == "" {
			msg = errWorkerUnresponsive.Error()
		}
		return fmt.Errorf("%w: %s", errWorkerUnresponsive, msg)
	case ErrCodeCommandRejected:
		if msg == "" {
			msg = "command rejected"
		}
		if !strings.HasPrefix(strings.ToLower(msg), "command rejected") {
			msg = "command rejected: " + msg
		}
		return errors.New(msg)
	default:
		if e.Code == "" {
			if msg == "" {
				return errors.New("proxy backend error")
			}
			return errors.New(msg)
		}
		if msg == "" {
			return errors.New(e.Code)
		}
		return fmt.Errorf("%s: %s", e.Code, msg)
	}
}

func durationToMS(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int(d / time.Millisecond)
}
