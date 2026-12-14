package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// continueMux builds a fake WinDBGRemote whose target starts stopped and, on
// resume, transitions to running then back to a stop with the given reason
// after a short delay. commandOutput lets tests answer specific /command calls.
func continueMux(t *testing.T, stopAfterResume string, reasonAfterStop string, commandOutput map[string]string) *httptest.Server {
	t.Helper()
	var state atomic.Value
	state.Store("stopped")
	var reason atomic.Value
	reason.Store("")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		result := map[string]any{"session_state": "attached", "target_state": state.Load().(string)}
		if state.Load().(string) == "stopped" {
			if rr := reason.Load().(string); rr != "" {
				result["last_stop_reason"] = rr
				result["last_event"] = "event: " + rr
			}
		}
		writeJSON(w, map[string]any{"ok": true, "result": result})
	})
	mux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		state.Store("running")
		reason.Store("")
		if stopAfterResume != "" {
			go func() {
				time.Sleep(40 * time.Millisecond)
				reason.Store(reasonAfterStop)
				state.Store(stopAfterResume)
			}()
		}
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "running"}})
	})
	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		var req CommandReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := "rax=0\n"
		if commandOutput != nil {
			if v, ok := commandOutput[req.Command]; ok {
				out = v
			}
		}
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"output": out, "target_state_before": "stopped", "target_state_after": "stopped", "timed_out": false,
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDebuggeeContinueStopsAtBreakpoint(t *testing.T) {
	t.Parallel()
	srv := continueMux(t, "stopped", "breakpoint", nil)
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	resp, err := orch.resumeAndWait(context.Background(), 5000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Stopped || resp.TargetState != "stopped" {
		t.Fatalf("expected stopped=true, got %+v", resp)
	}
	if resp.StopReason != "breakpoint" {
		t.Fatalf("expected stop_reason breakpoint, got %q", resp.StopReason)
	}
	if resp.BSODDetected {
		t.Fatalf("did not expect bsod on a breakpoint stop")
	}
	if !orch.stoppedByUs {
		t.Fatalf("a clean break should mark stoppedByUs so a later start does not invalidate state")
	}
}

func TestDebuggeeContinueBugcheckSetsBSOD(t *testing.T) {
	t.Parallel()
	srv := continueMux(t, "stopped", "bugcheck", map[string]string{
		".bugcheck": "Bugcheck code 0000007E\nArguments ...\n",
	})
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	resp, err := orch.resumeAndWait(context.Background(), 5000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Stopped || !resp.BSODDetected {
		t.Fatalf("expected a detected bugcheck, got %+v", resp)
	}
	if resp.BugcheckCode != "0x7e" {
		t.Fatalf("expected bugcheck_code 0x7e, got %q", resp.BugcheckCode)
	}
	if orch.stoppedByUs {
		t.Fatalf("a bugcheck leaves a reboot pending; stoppedByUs must stay false so the next resume reconciles")
	}
}

func TestDebuggeeContinueTimesOutStillRunning(t *testing.T) {
	t.Parallel()
	// No auto-stop after resume: the target stays running the whole window.
	srv := continueMux(t, "", "", nil)
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	resp, err := orch.resumeAndWait(context.Background(), 300)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Stopped || resp.TargetState != "running" {
		t.Fatalf("expected stopped=false running, got %+v", resp)
	}
	if resp.Warning == "" {
		t.Fatalf("expected a warning when the wait window elapses")
	}
}

func TestDebuggeeContinueRejectsUnattachedSession(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	srv := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{sessionState: "starting"})
	defer srv.Close()
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	if _, err := orch.resumeAndWait(context.Background(), 500); err == nil {
		t.Fatalf("expected an error when the session is not attached")
	}
}

// startResumeStepMux models a debugger whose target advances through a fixed
// sequence of post-resume states, one per /target/resume. status[i] is reported
// after i resumes; the last entry is sticky.
func startResumeStepMux(t *testing.T, states []map[string]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var resumes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		i := int(resumes.Load())
		if i >= len(states) {
			i = len(states) - 1
		}
		result := map[string]any{"session_state": "attached"}
		for k, v := range states[i] {
			result[k] = v
		}
		writeJSON(w, map[string]any{"ok": true, "result": result})
	})
	mux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		resumes.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "running"}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &resumes
}

func TestDebuggeeStartRidesThroughBootBreak(t *testing.T) {
	t.Parallel()
	// stopped(bugcheck) --resume--> stopped(boot break) --resume--> running.
	srv, resumes := startResumeStepMux(t, []map[string]string{
		{"target_state": "stopped", "last_stop_reason": "bugcheck", "last_event": "BugCheck 0xd1 (...)"},
		{"target_state": "stopped", "last_stop_reason": "exception", "last_event": "Break instruction exception - code 80000003 (first chance)"},
		{"target_state": "running"},
	})
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})
	orch.stoppedByUs = true // skip the WinExecutor reconcile in this unit test

	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "running" {
		t.Fatalf("expected running after riding through the boot break, got %s", st.TargetState)
	}
	if resumes.Load() < 2 {
		t.Fatalf("expected the initial resume plus a boot-break ride-through resume, got %d resumes", resumes.Load())
	}
}

func TestDebuggeeStartDoesNotRideThroughRealBreakpoint(t *testing.T) {
	t.Parallel()
	// stopped(interrupt) --resume--> stopped(breakpoint): must surface, not resume again.
	srv, resumes := startResumeStepMux(t, []map[string]string{
		{"target_state": "stopped", "last_stop_reason": "interrupt", "last_event": "user break-in"},
		{"target_state": "stopped", "last_stop_reason": "breakpoint", "last_event": "Hit breakpoint 0"},
	})
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})
	orch.stoppedByUs = true

	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "stopped" || st.LastStopReason != "breakpoint" {
		t.Fatalf("expected a surfaced breakpoint stop, got state=%s reason=%s", st.TargetState, st.LastStopReason)
	}
	if resumes.Load() != 1 {
		t.Fatalf("a real breakpoint must not be ridden through; expected exactly 1 resume, got %d", resumes.Load())
	}
}

func TestBreakpointSetCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		location string
		hardware bool
		access   string
		size     int
		want     string
		wantErr  bool
	}{
		{name: "symbol uses deferred bu", location: "mydrv!DriverEntry", want: "bu mydrv!DriverEntry"},
		{name: "hex address uses bp", location: "0xfffff801aabbccdd", want: "bp 0xfffff801aabbccdd"},
		{name: "backtick address uses bp", location: "fffff801`aabbccdd", want: "bp fffff801`aabbccdd"},
		{name: "hardware defaults e/1", location: "mydrv!Foo", hardware: true, want: "ba e 1 mydrv!Foo"},
		{name: "hardware custom", location: "0x1000", hardware: true, access: "w", size: 4, want: "ba w 4 0x1000"},
		{name: "empty location errors", location: "  ", wantErr: true},
		{name: "bad access errors", location: "x", hardware: true, access: "z", wantErr: true},
		{name: "bad size errors", location: "x", hardware: true, size: 3, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := breakpointSetCommand(tc.location, tc.hardware, tc.access, tc.size)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseBreakpointList(t *testing.T) {
	t.Parallel()
	output := "" +
		" 0 e fffff801`3d2b1000     0001 (0001)  0:**** mydrv!DriverEntry\n" +
		" 1 e             mydrv!Foo (deferred)\n" +
		" 2 d fffff801`3d2b2000     0001 (0001)  0:**** mydrv!Bar\n" +
		"unrelated line\n"
	bps := parseBreakpointList(output)
	if len(bps) != 3 {
		t.Fatalf("expected 3 breakpoints, got %d: %+v", len(bps), bps)
	}
	if bps[0].ID != 0 || !bps[0].Enabled || bps[0].Location != "mydrv!DriverEntry" || bps[0].Address == "" {
		t.Fatalf("bp0 parsed wrong: %+v", bps[0])
	}
	if !bps[1].Deferred || bps[1].Location != "mydrv!Foo" {
		t.Fatalf("bp1 should be deferred: %+v", bps[1])
	}
	if bps[2].Enabled {
		t.Fatalf("bp2 should be disabled: %+v", bps[2])
	}
}

func TestWinDBGBreakpointSetListClear(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	blOut := " 0 e fffff801`3d2b1000     0001 (0001)  0:**** mydrv!DriverEntry\n"
	srv := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		commandOutput: map[string]string{"bl": blOut},
	})
	defer srv.Close()
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	resp, err := orch.WinDBGBreakpoint(context.Background(), "set", "mydrv!DriverEntry", false, "", 0, "")
	if err != nil {
		t.Fatalf("set: unexpected error: %v", err)
	}
	if resp.Command != "bu mydrv!DriverEntry" {
		t.Fatalf("expected deferred bu command, got %q", resp.Command)
	}
	if len(resp.Breakpoints) != 1 || resp.Breakpoints[0].Location != "mydrv!DriverEntry" {
		t.Fatalf("expected parsed breakpoint list, got %+v", resp.Breakpoints)
	}
}

func TestWinDBGBreakpointRequiresStopped(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	srv := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{})
	defer srv.Close()
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	if _, err := orch.WinDBGBreakpoint(context.Background(), "list", "", false, "", 0, ""); err == nil {
		t.Fatalf("expected error when target is running")
	}
}

func TestWinDBGBreakpointClearNeedsID(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	srv := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{})
	defer srv.Close()
	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})

	if _, err := orch.WinDBGBreakpoint(context.Background(), "clear", "", false, "", 0, ""); err == nil {
		t.Fatalf("expected error when clearing without an id")
	}
}
