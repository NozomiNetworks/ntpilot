package windbgremote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestNewServerUsesProxyBackend(t *testing.T) {
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/target/status":
			writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "running"}})
		default:
			writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "detached", "target_state": "unknown"}})
		}
	}))
	defer helper.Close()

	server, err := NewServer(Config{
		ListenAddr: "127.0.0.1:0",
		BackendURL: helper.URL,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	if _, ok := server.backend.(*proxyBackend); !ok {
		t.Fatalf("backend type = %T, want *proxyBackend", server.backend)
	}
}

func TestNeedsSessionRecovery(t *testing.T) {
	for _, state := range []SessionState{SessionStarting, SessionDisconnected, SessionFailed} {
		if !needsSessionRecovery(state) {
			t.Fatalf("needsSessionRecovery(%q) = false, want true", state)
		}
	}
	for _, state := range []SessionState{SessionAttached, SessionDetached} {
		if needsSessionRecovery(state) {
			t.Fatalf("needsSessionRecovery(%q) = true, want false", state)
		}
	}
}

type watchTestBackend struct {
	mu       sync.Mutex
	status   Status
	resetCh  chan struct{}
	resetHit bool
}

func (b *watchTestBackend) Attach(context.Context) (Status, error) { return b.status, nil }
func (b *watchTestBackend) Detach(context.Context) (Status, error) { return Status{}, nil }
func (b *watchTestBackend) Reset(context.Context) (Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.resetHit {
		b.resetHit = true
		close(b.resetCh)
	}
	return Status{SessionState: SessionAttached, TargetState: TargetRunning}, nil
}
func (b *watchTestBackend) Interrupt(context.Context, time.Duration) (Status, error) {
	return Status{}, nil
}
func (b *watchTestBackend) Resume(context.Context, time.Duration) (Status, error) {
	return Status{}, nil
}
func (b *watchTestBackend) ExecuteCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}
func (b *watchTestBackend) StepCommand(context.Context, string, time.Duration) (CommandResult, error) {
	return CommandResult{}, nil
}
func (b *watchTestBackend) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}
func (b *watchTestBackend) Close() error { return nil }

func TestWatchSessionRecoversDisconnectedAttachedSessionImmediately(t *testing.T) {
	backend := &watchTestBackend{
		status:  Status{SessionState: SessionDisconnected, TargetState: TargetUnknown},
		resetCh: make(chan struct{}),
	}
	server := &Server{backend: backend}
	server.wasAttached.Store(true)

	go server.watchSession(time.Hour, time.Millisecond)
	defer server.shuttingDown.Store(true)

	select {
	case <-backend.resetCh:
	case <-time.After(time.Second):
		t.Fatal("watchSession did not recover disconnected attached session immediately")
	}
}

func TestBugcheckRecordedByAnyStatusObservation(t *testing.T) {
	backend := &watchTestBackend{
		status:  Status{SessionState: SessionAttached, TargetState: TargetStopped, LastStopReason: "bugcheck"},
		resetCh: make(chan struct{}),
	}
	server := &Server{backend: backend}

	if server.bugcheckRebootExpected() {
		t.Fatal("reboot window is open before any bugcheck was seen")
	}

	// A plain status read (the path /target/status takes) and nothing else.
	_ = server.status()

	if !server.bugcheckRebootExpected() {
		t.Fatal("a bugcheck stop seen on a status read did not open the reboot window")
	}
}

// Giving up on reacquisition is what strands a debuggee. Across a bugcheck
// reboot the guest stalls at its boot break until a reacquired session resumes
// it, and the engine reads attached/running from cache while it is stalled, so
// repeated "reattached but the target did not answer" is the normal shape of a
// guest still coming back. Abandoning it leaves nothing to unstick it and only
// a power cycle recovers.
func TestBugcheckRebootKeepsReacquiringPastTheAttemptCap(t *testing.T) {
	backend := &watchTestBackend{
		status:  Status{SessionState: SessionAttached, TargetState: TargetStopped, LastStopReason: "bugcheck"},
		resetCh: make(chan struct{}),
	}
	server := &Server{backend: backend}
	server.wasAttached.Store(true)

	var (
		since    time.Time
		last     SessionState
		recovery recoveryState
	)

	// Record the bugcheck, so a reboot is expected from here on.
	server.watchSessionOnce(time.Hour, &since, &last, &recovery)
	if !server.bugcheckRebootExpected() {
		t.Fatal("the bugcheck stop was not recorded")
	}

	// A reacquired session that still cannot reach the target, already past the
	// attempt cap: the guest is stalled mid-reboot, not gone.
	backend.mu.Lock()
	backend.status = Status{SessionState: SessionAttached, TargetState: TargetRunning}
	backend.mu.Unlock()
	recovery.unverified = true
	recovery.attempts = maxUnverifiedRecoveries
	recovery.retryAt = time.Now().Add(-time.Second)

	server.watchSessionOnce(time.Hour, &since, &last, &recovery)

	select {
	case <-backend.resetCh:
	default:
		t.Fatal("reacquisition was abandoned while a bugcheck reboot was in flight; " +
			"nothing else unsticks the guest, so it would need a power cycle")
	}
}
