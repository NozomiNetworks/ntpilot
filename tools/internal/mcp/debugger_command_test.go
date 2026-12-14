package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDebuggerCommandPreflight(t *testing.T) {
	tests := []struct {
		command string
		code    string
		tool    string
	}{
		{"g", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{"gc", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{"gu", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		// A semicolon runs every segment. Judging only the first word let
		// these resume the target while the orchestrator still believed it
		// was stopped, losing the stop the caller was waiting for.
		{"g;", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{"r; g", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{".echo probe; g", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{"k; gc", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
		{"lm vm Sxuptp; sc query sxuptp", "DEBUGGER_SHELL_COMMAND", "vm_exec"},
		{"powershell -NoProfile -Command Get-Process", "DEBUGGER_SHELL_COMMAND", "vm_exec"},
		{"r rip", "", ""},
		{"!analyze -v; k", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.command, func(t *testing.T) {
			err := preflightDebuggerCommand(tc.command)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.code) {
				t.Fatalf("error = %v, want %s", err, tc.code)
			}
			// The rejection is only useful if it names a tool that exists.
			var failure *DebuggerCommandFailure
			if !errors.As(err, &failure) {
				t.Fatalf("error %v is not a DebuggerCommandFailure", err)
			}
			if failure.RecommendedTool != tc.tool {
				t.Fatalf("recommended tool = %q, want %q", failure.RecommendedTool, tc.tool)
			}
		})
	}
}

func TestDebuggerWorkerFailureReportsRecoveryWithoutReplay(t *testing.T) {
	var commands, health, statuses atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			health.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/target/status":
			statuses.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/command":
			commands.Add(1)
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "WORKER_UNRESPONSIVE", "message": "worker did not respond"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	_, err := orch.DebuggerCmd(context.Background(), "r", 20)
	var failure *DebuggerCommandFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want DebuggerCommandFailure", err)
	}
	if !failure.OutcomeUnknown || failure.RecoveryState != "ready_for_caller_retry" || failure.TargetState != "stopped" {
		t.Fatalf("unexpected recovery metadata: %+v", failure)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "WORKER_UNRESPONSIVE" {
		t.Fatalf("typed worker cause was not preserved: %v", err)
	}
	if commands.Load() != 1 || health.Load() != 1 || statuses.Load() != 2 {
		t.Fatalf("commands=%d health=%d statuses=%d", commands.Load(), health.Load(), statuses.Load())
	}
}

// A timed-out dbg_cmd is a successful result, so the only useful advice
// has to travel inside it: the timeout value that was used and the suggestion
// to raise timeout_ms.
func TestDebuggerCommandTimeoutResultCarriesTimeoutAdvice(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeoutMs int
		wantValue string
	}{
		{name: "explicit", timeoutMs: 2000, wantValue: "2000"},
		{name: "default", timeoutMs: 0, wantValue: "180000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/target/status":
					writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
				case "/command":
					writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"output": "", "target_state_before": "stopped", "target_state_after": "stopped", "timed_out": true}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			orch := NewOrchestrator(&OrchestratorConfig{})
			orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
			resp, err := orch.DebuggerCmd(context.Background(), ".reload /f", tc.timeoutMs)
			if err != nil {
				t.Fatalf("DebuggerCmd: %v", err)
			}
			if !resp.TimedOut {
				t.Fatalf("expected timed_out result, got %+v", resp)
			}
			if !strings.Contains(resp.Hint, tc.wantValue) || !strings.Contains(resp.Hint, "timeout_ms") {
				t.Fatalf("timeout hint = %q, want the used %s ms value and a timeout_ms suggestion", resp.Hint, tc.wantValue)
			}
		})
	}
}

// A stepped command times out on the /step route, which must carry the same
// advice as a plain command.
func TestDebuggerStepTimeoutResultCarriesTimeoutAdvice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/target/status":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/step":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"output": "", "target_state_before": "stopped", "target_state_after": "stopped", "timed_out": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	resp, err := orch.DebuggerCmd(context.Background(), "t", 5000)
	if err != nil {
		t.Fatalf("DebuggerCmd: %v", err)
	}
	if !resp.RanAsStep || !resp.TimedOut {
		t.Fatalf("expected a stepped timeout, got %+v", resp)
	}
	if !strings.Contains(resp.Hint, "5000") || !strings.Contains(resp.Hint, "timeout_ms") {
		t.Fatalf("step timeout hint = %q, want the used 5000 ms value and a timeout_ms suggestion", resp.Hint)
	}
}

// The worker-unresponsive failure is a service non-answer, not the command's
// own timeout: it must not carry timeout advice, which would point the caller
// at the wrong lever.
func TestDebuggerWorkerFailureOmitsTimeoutAdvice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/target/status":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/command":
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "WORKER_UNRESPONSIVE", "message": "worker did not respond"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	_, err := orch.DebuggerCmd(context.Background(), "r", 2000)
	if err == nil {
		t.Fatal("expected a worker failure")
	}
	if strings.Contains(err.Error(), "timeout_ms") {
		t.Fatalf("worker failure got command-timeout advice: %v", err)
	}
}

func TestDebuggerCommandDefaultsToThreeMinutes(t *testing.T) {
	var commandTimeout atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/target/status":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/command":
			var req CommandReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode command: %v", err)
			}
			commandTimeout.Store(int32(req.TimeoutMs))
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"output": "ok", "target_state_before": "stopped", "target_state_after": "stopped"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	if _, err := orch.DebuggerCmd(context.Background(), "r", 0); err != nil {
		t.Fatal(err)
	}
	if commandTimeout.Load() != 180000 {
		t.Fatalf("command timeout = %d, want 180000", commandTimeout.Load())
	}
}

func TestDebuggerWorkerFailureWaitsForAttachedReachableSession(t *testing.T) {
	var commands, statusAfterFailure atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "failed", "target_state": "unknown"}})
		case "/target/status":
			if commands.Load() == 0 {
				writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped", "target_reachable": true}})
				return
			}
			if statusAfterFailure.Add(1) == 1 {
				writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "failed", "target_state": "unknown", "target_reachable": false}})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped", "target_reachable": true}})
		case "/command":
			commands.Add(1)
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "WORKER_UNRESPONSIVE", "message": "worker did not respond"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	_, err := orch.DebuggerCmd(context.Background(), "r", 20)
	var failure *DebuggerCommandFailure
	if !errors.As(err, &failure) || failure.RecoveryState != "ready_for_caller_retry" || statusAfterFailure.Load() < 2 {
		t.Fatalf("failure = %+v, status reads after failure = %d", failure, statusAfterFailure.Load())
	}
	if commands.Load() != 1 {
		t.Fatalf("command was replayed %d times", commands.Load())
	}
}

func TestDebuggerWorkerFailureDoesNotClaimFailedSessionReady(t *testing.T) {
	var commands atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "failed", "target_state": "unknown"}})
		case "/target/status":
			state := "failed"
			target := "unknown"
			if commands.Load() == 0 {
				state, target = "attached", "stopped"
			}
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": state, "target_state": target, "target_reachable": false}})
		case "/command":
			commands.Add(1)
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "WORKER_UNRESPONSIVE", "message": "worker did not respond"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := orch.DebuggerCmd(ctx, "r", 20)
	var failure *DebuggerCommandFailure
	if !errors.As(err, &failure) || failure.RecoveryState != "session_recovering" || failure.SessionState != "failed" {
		t.Fatalf("failed session was reported ready: %+v", failure)
	}
	status, statusErr := orch.GetDbgStatus(context.Background())
	if statusErr != nil || status.Debuggee.SessionState != "failed" || status.Debuggee.Hint == "" {
		t.Fatalf("dbg_status omitted failed session and recovery hint: %+v, %v", status, statusErr)
	}
}

func TestKDNETBreakpointNoiseRequiresBothExceptionAndSignature(t *testing.T) {
	if !isKDNETBreakpointNoise(&DebuggerStatus{
		LastStopReason: "exception",
		LastEvent:      "kdnic!RxReceiveIndicateDpc -> nt!DbgBreakPointWithStatus code 80000003",
	}) {
		t.Fatal("expected KDNET breakpoint to be recognized")
	}
	if isKDNETBreakpointNoise(&DebuggerStatus{LastStopReason: "bugcheck", LastEvent: "kdnic 80000003"}) {
		t.Fatal("bugcheck must never be classified as KDNET breakpoint noise")
	}
}

// A debuggee that halts in WinDBG part-way through a vm_exec stops answering
// WinExecutor, so the call dies on a transport error that says nothing about
// why. The breakpoint that froze it is the very thing the caller was waiting
// for, and the debugger knew about it the whole time.
func TestExecOnStoppedDebuggeeReportsTheStopNotTheTransportError(t *testing.T) {
	var targetState atomic.Value
	targetState.Store("running") // passes the pre-flight, then halts mid-call

	orch, cleanup := newTestOrchestrator(t, &targetState)
	defer cleanup()

	// WinExecutor behaving as it does when the kernel halts under it: the
	// request arrives, the machine freezes, no answer ever comes.
	var once sync.Once
	release := make(chan struct{})
	frozen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { targetState.Store("stopped") })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	// Close() waits for handlers, so the release has to fire first: these
	// defers run in reverse order of registration.
	defer frozen.Close()
	defer close(release)
	orch.Debuggee = NewHTTPClient(frozen.URL, "test", "test", false)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := orch.Exec(ctx, MachineDebuggee, []string{"cmd", "/c", "echo hi"}, 500)
	if err == nil {
		t.Fatal("expected the exec against a frozen debuggee to fail")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("error does not tell the caller the debuggee is stopped: %v", err)
	}
	// The underlying failure still has to survive: it is the only clue if the
	// stop turns out to be a coincidence rather than the cause.
	if !strings.Contains(err.Error(), "the call did not complete") {
		t.Fatalf("error dropped the underlying transport failure: %v", err)
	}
}

// A debuggee that is genuinely running must keep reporting the real failure:
// dressing an unrelated transport error up as a breakpoint stop would send the
// caller to dbg_resume for a problem resuming cannot fix.
func TestExecOnRunningDebuggeeKeepsTheTransportError(t *testing.T) {
	var targetState atomic.Value
	targetState.Store("running")

	orch, cleanup := newTestOrchestrator(t, &targetState)
	defer cleanup()
	orch.Debuggee = NewHTTPClient("http://127.0.0.1:1", "test", "test", false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := orch.Exec(ctx, MachineDebuggee, []string{"cmd", "/c", "echo hi"}, 1000)
	if err == nil {
		t.Fatal("expected the exec against an unreachable debuggee to fail")
	}
	if strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("a running debuggee was reported as stopped: %v", err)
	}
}
