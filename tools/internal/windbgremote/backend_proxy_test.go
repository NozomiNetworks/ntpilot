package windbgremote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewBackendRequiresBackendURL(t *testing.T) {
	t.Parallel()

	if _, err := NewBackend(Config{}); err == nil {
		t.Fatal("NewBackend without backend-url should fail")
	}
}

func TestProxyBackendAttachPostsAndReturnsStatus(t *testing.T) {
	t.Parallel()

	var attachHits int
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/attach" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		attachHits++
		writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached",
			"target_state":  "running",
		}})
	}))
	defer helper.Close()

	backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
	if err != nil {
		t.Fatalf("NewProxyBackend: %v", err)
	}

	st, err := backend.Attach(context.Background())
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if attachHits != 1 {
		t.Fatalf("attach hits = %d, want 1", attachHits)
	}
	if st.SessionState != SessionAttached || st.TargetState != TargetRunning {
		t.Fatalf("unexpected status: %#v", st)
	}
}

func TestProxyBackendStatusAndErrorTranslation(t *testing.T) {
	t.Parallel()

	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/target/status":
			writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"session_state":    "attached",
				"target_state":     "stopped",
				"last_stop_reason": "breakpoint",
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/target/resume":
			writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"session_state": "attached",
				"target_state":  "running",
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/command":
			writeTestJSON(w, map[string]any{"ok": false, "error": map[string]any{
				"code":    "TARGET_NOT_STOPPED",
				"message": "target is running",
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/step":
			writeTestJSON(w, map[string]any{"ok": false, "error": map[string]any{
				"code":    "COMMAND_REJECTED",
				"message": "step command is not allowed here",
			}})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer helper.Close()

	backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
	if err != nil {
		t.Fatalf("NewProxyBackend: %v", err)
	}

	st := backend.Status()
	if st.SessionState != SessionAttached || st.TargetState != TargetStopped || st.LastStopReason != "breakpoint" {
		t.Fatalf("Status() = %#v", st)
	}

	resumed, err := backend.Resume(context.Background(), 3*time.Second)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.TargetState != TargetRunning {
		t.Fatalf("Resume target_state = %q, want %q", resumed.TargetState, TargetRunning)
	}

	_, err = backend.ExecuteCommand(context.Background(), "r", 2*time.Second)
	if !errors.Is(err, errTargetNotStopped) {
		t.Fatalf("ExecuteCommand error = %v, want errTargetNotStopped", err)
	}

	_, err = backend.StepCommand(context.Background(), "g", 2*time.Second)
	if err == nil || !strings.HasPrefix(strings.ToLower(err.Error()), "command rejected") {
		t.Fatalf("StepCommand error = %v, want command rejected", err)
	}
}

// A helper that reports reachability must have it preserved end to end, and a
// helper that does not report it must stay distinguishable from one reporting
// false; consumers key their readiness decisions on that difference.
func TestProxyBackendPreservesTargetReachable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		result       map[string]any
		wantReported bool
		wantReach    bool
	}{
		{
			name: "reported true",
			result: map[string]any{
				"session_state": "attached", "target_state": "stopped",
				"last_stop_reason": "interrupt",
				"target_reachable": true, "last_wire_event_at": "2026-09-14T10:31:44Z",
			},
			wantReported: true, wantReach: true,
		},
		{
			name: "reported false",
			result: map[string]any{
				"session_state": "attached", "target_state": "running",
				"target_reachable": false,
			},
			wantReported: true, wantReach: false,
		},
		{
			name:         "not reported by an older helper",
			result:       map[string]any{"session_state": "attached", "target_state": "running"},
			wantReported: false, wantReach: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeTestJSON(w, map[string]any{"ok": true, "result": tc.result})
			}))
			defer helper.Close()

			backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
			if err != nil {
				t.Fatalf("NewProxyBackend: %v", err)
			}
			st := backend.Status()
			reachable, reported := st.Reachable()
			if reported != tc.wantReported || reachable != tc.wantReach {
				t.Fatalf("Reachable() = (%v, %v), want (%v, %v)", reachable, reported, tc.wantReach, tc.wantReported)
			}
			if tc.wantReach && (st.LastWireEventAt == nil || st.LastWireEventAt.IsZero()) {
				t.Fatal("a reachable status must carry the wire-event timestamp")
			}
		})
	}
}

// When the helper stops answering (it is being replaced, or wedged) the
// cached session bookkeeping survives but the reachability claim must not: a
// stale "reachable" is the exact lie this field exists to prevent.
func TestProxyBackendWithdrawsReachabilityWhenHelperStopsAnswering(t *testing.T) {
	t.Parallel()

	var answer atomic.Bool
	answer.Store(true)
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answer.Load() {
			http.Error(w, "helper is being replaced", http.StatusServiceUnavailable)
			return
		}
		writeTestJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached", "target_state": "running",
			"target_reachable": true, "last_wire_event_at": "2026-09-14T10:31:44Z",
		}})
	}))
	defer helper.Close()

	backend, err := NewProxyBackend(Config{BackendURL: helper.URL})
	if err != nil {
		t.Fatalf("NewProxyBackend: %v", err)
	}
	if reachable, reported := backend.Status().Reachable(); !reachable || !reported {
		t.Fatal("a live helper reporting true must be reported reachable")
	}

	answer.Store(false)
	st := backend.Status()
	if st.SessionState != SessionAttached || st.TargetState != TargetRunning {
		t.Fatalf("session bookkeeping should survive an unreachable helper, got %#v", st)
	}
	reachable, reported := st.Reachable()
	if !reported {
		t.Fatal("the field must stay reported; only the claim is withdrawn")
	}
	if reachable {
		t.Fatal("reachability must be withdrawn when the helper cannot be refreshed")
	}
}
