package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
)

// Offline acceptance tests for F04 VM-reset reconciliation. They use fake
// portal and HTTP services only: no real VM, crash, induced native hang, or
// target mutation is involved. Every blocking handler returns when its request
// context is canceled, which is what makes the bounded-phase assertions
// meaningful rather than merely fast.

// --- fake lab ---

type apiFailure struct {
	code    string
	message string
}

type fakeLab struct {
	mu         sync.Mutex
	session    string
	target     string
	stopReason string
	lastEvent  string

	// Behavior switches.
	blockDebuggerHealth bool
	debuggeeHealthy     bool
	blockResume         bool
	resumeFailure       *apiFailure
	attachFailure       *apiFailure
	resumeLeavesStopped bool
	// debuggeeUnhealthyWindow makes the debuggee answer its first health probe
	// (the reboot ride-through's "the OS is back" signal) and then go silent
	// for this long, which is how a boot that outruns the startup cleanup
	// window looks from the orchestrator.
	debuggeeUnhealthyWindow time.Duration
	debuggeeUnhealthyUntil  time.Time

	// Request counters.
	debuggerHealthHits atomic.Int32
	debuggeeHealthHits atomic.Int32
	windbgHealthHits   atomic.Int32
	statusHits         atomic.Int32
	attachHits         atomic.Int32
	resumeHits         atomic.Int32
	windbgResetHits    atomic.Int32
	commandHits        atomic.Int32
	stepHits           atomic.Int32
	debuggerResetHits  atomic.Int32
	debuggeeResetHits  atomic.Int32
	debuggeeRunHits    atomic.Int32
	portalResetHits    atomic.Int32
	canceledRequests   atomic.Int32

	// portalPaths records every vm-manager request in order, so a test can
	// assert which VM an operation actually addressed rather than only that it
	// succeeded.
	portalPaths []string

	portal   *httptest.Server
	debugger *httptest.Server
	debuggee *httptest.Server
	windbg   *httptest.Server
}

func (l *fakeLab) set(mutate func(*fakeLab)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mutate(l)
}

func (l *fakeLab) setStatus(session, target, reason, event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session, l.target, l.stopReason, l.lastEvent = session, target, reason, event
}

func (l *fakeLab) statusResult() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]any{"session_state": l.session, "target_state": l.target}
	if l.stopReason != "" {
		out["last_stop_reason"] = l.stopReason
	}
	if l.lastEvent != "" {
		out["last_event"] = l.lastEvent
	}
	return out
}

func (l *fakeLab) flag(get func(*fakeLab) bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return get(l)
}

func (l *fakeLab) failure(get func(*fakeLab) *apiFailure) *apiFailure {
	l.mu.Lock()
	defer l.mu.Unlock()
	return get(l)
}

// blockUntilCanceled models a service that accepted the request and never
// answered: the handler returns only when the client's context is canceled.
func (l *fakeLab) blockUntilCanceled(r *http.Request) {
	// Drain the body first. net/http only watches for a client disconnect once
	// the request body has been consumed, so without this a blocked POST
	// handler would never observe the cancellation.
	_, _ = io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
	l.canceledRequests.Add(1)
}

// waitForCanceledRequest waits for a blocked handler to observe ctx.Done().
// The client returns as soon as its own deadline fires; the server sees the
// cancellation a moment later.
func waitForCanceledRequest(t *testing.T, lab *fakeLab) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if lab.canceledRequests.Load() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the blocked request never observed ctx.Done()")
}

func writeAPIError(w http.ResponseWriter, f *apiFailure) {
	writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": f.code, "message": f.message}})
}

func newFakeLab(t *testing.T) *fakeLab {
	t.Helper()
	lab := &fakeLab{session: "attached", target: "running", debuggeeHealthy: true}

	healthResult := func(extra map[string]any) map[string]any {
		out := map[string]any{
			"uptime_seconds": 120.0,
			"goos":           "windows",
			"goarch":         "amd64",
			"job_storage_ok": true,
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	debuggerMux := http.NewServeMux()
	debuggerMux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		lab.debuggerHealthHits.Add(1)
		if lab.flag(func(l *fakeLab) bool { return l.blockDebuggerHealth }) {
			lab.blockUntilCanceled(r)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "result": healthResult(nil)})
	})
	debuggerMux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		lab.debuggerResetHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"killed_job_ids": []string{}, "killed_path_process_ids": []int{}, "cleanup_command_results": []any{},
		}})
	})
	lab.debugger = httptest.NewServer(debuggerMux)

	debuggeeMux := http.NewServeMux()
	debuggeeMux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		hits := lab.debuggeeHealthHits.Add(1)
		lab.mu.Lock()
		if hits == 1 && lab.debuggeeUnhealthyWindow > 0 {
			lab.debuggeeUnhealthyUntil = time.Now().Add(lab.debuggeeUnhealthyWindow)
		}
		unhealthy := !lab.debuggeeHealthy || (hits > 1 && time.Now().Before(lab.debuggeeUnhealthyUntil))
		lab.mu.Unlock()
		if unhealthy {
			writeAPIError(w, &apiFailure{code: "UNAVAILABLE", message: "debuggee is booting"})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "result": healthResult(nil)})
	})
	debuggeeMux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		lab.debuggeeResetHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"killed_job_ids": []string{}, "killed_path_process_ids": []int{}, "cleanup_command_results": []any{},
		}})
	})
	debuggeeMux.HandleFunc("POST /process/run", func(w http.ResponseWriter, r *http.Request) {
		lab.debuggeeRunHits.Add(1)
		exit := 0
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"job_id": "job-1", "state": "exited", "exit_code": &exit,
		}})
	})
	debuggeeMux.HandleFunc("GET /process/status/{id}", func(w http.ResponseWriter, r *http.Request) {
		exit := 0
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"job_id": r.PathValue("id"), "state": "exited", "exit_code": &exit,
		}})
	})
	lab.debuggee = httptest.NewServer(debuggeeMux)

	windbgMux := http.NewServeMux()
	windbgMux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		lab.windbgHealthHits.Add(1)
		st := lab.statusResult()
		writeJSON(w, map[string]any{"ok": true, "result": healthResult(map[string]any{
			"session_state": st["session_state"], "target_state": st["target_state"],
		})})
	})
	windbgMux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		lab.statusHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": lab.statusResult()})
	})
	windbgMux.HandleFunc("POST /attach", func(w http.ResponseWriter, r *http.Request) {
		lab.attachHits.Add(1)
		if f := lab.failure(func(l *fakeLab) *apiFailure { return l.attachFailure }); f != nil {
			writeAPIError(w, f)
			return
		}
		lab.setStatus("attached", "running", "", "")
		writeJSON(w, map[string]any{"ok": true, "result": lab.statusResult()})
	})
	windbgMux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		lab.resumeHits.Add(1)
		if lab.flag(func(l *fakeLab) bool { return l.blockResume }) {
			lab.blockUntilCanceled(r)
			return
		}
		if f := lab.failure(func(l *fakeLab) *apiFailure { return l.resumeFailure }); f != nil {
			writeAPIError(w, f)
			return
		}
		if !lab.flag(func(l *fakeLab) bool { return l.resumeLeavesStopped }) {
			lab.setStatus("attached", "running", "", "")
		}
		writeJSON(w, map[string]any{"ok": true, "result": lab.statusResult()})
	})
	windbgMux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		lab.windbgResetHits.Add(1)
		lab.setStatus("attached", "running", "", "")
		writeJSON(w, map[string]any{"ok": true, "result": lab.statusResult()})
	})
	windbgMux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		lab.commandHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"output": "", "target_state_before": "stopped", "target_state_after": "stopped", "timed_out": false,
		}})
	})
	windbgMux.HandleFunc("POST /step", func(w http.ResponseWriter, r *http.Request) {
		lab.stepHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"output": "", "target_state_before": "stopped", "target_state_after": "stopped", "timed_out": false,
		}})
	})
	lab.windbg = httptest.NewServer(windbgMux)

	lab.portal = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reset") {
			lab.portalResetHits.Add(1)
		}
		lab.mu.Lock()
		lab.portalPaths = append(lab.portalPaths, r.Method+" "+r.URL.Path)
		lab.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"success": true})
	}))

	t.Cleanup(func() {
		lab.portal.Close()
		lab.windbg.Close()
		lab.debuggee.Close()
		lab.debugger.Close()
	})
	return lab
}

// portalRequests returns the vm-manager calls made so far, in order.
func (l *fakeLab) portalRequests() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.portalPaths...)
}

func (l *fakeLab) orchestrator(t *testing.T) *Orchestrator {
	t.Helper()
	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL: l.debugger.URL,
		DebuggeeURL: l.debuggee.URL,
		WinDBGURL:   l.windbg.URL,
		PortalConfig: &portal.Config{
			URL:              l.portal.URL,
			Username:         "u",
			Password:         "p",
			DebuggerVM:       "dbgr",
			DebuggeeVM:       "dbge",
			DebuggerSnapshot: "clean-dbgr",
			DebuggeeSnapshot: "clean-dbge",
		},
	})
	if orch.Portal == nil {
		t.Fatal("portal client was not configured")
	}
	return orch
}

// shortReconcileBudgets shrinks every reconciliation window so the offline
// tests exercise the same code paths in milliseconds. The overall budget is the
// value under test in the bounded-duration assertions.
func shortReconcileBudgets(t *testing.T, overall time.Duration) {
	t.Helper()
	saved := map[*time.Duration]time.Duration{}
	set := func(p *time.Duration, v time.Duration) {
		saved[p] = *p
		*p = v
	}
	set(&vmResetReconcileBudget, overall)
	set(&reconcileServicePhaseBudget, overall)
	set(&reconcileStartupPhaseBudget, overall)
	set(&reconcileDebuggeePhaseBudget, overall)
	set(&reconcileSmokePhaseBudget, overall)
	set(&reconcileStatusPhaseBudget, overall)
	set(&reconcileProbeTimeout, 100*time.Millisecond)
	set(&reconcileControlTimeout, 100*time.Millisecond)
	set(&reconcileRetryInterval, 20*time.Millisecond)
	set(&startupDebuggerResetTimeout, 200*time.Millisecond)
	set(&startupDebuggeeResetWait, 300*time.Millisecond)
	set(&startupDebuggeeResetTimeout, 100*time.Millisecond)
	set(&startupDebuggeePollInterval, 20*time.Millisecond)
	set(&startupWinDBGStartTimeout, 200*time.Millisecond)
	set(&startupWinDBGResetTimeout, 200*time.Millisecond)
	set(&startupWinDBGSettleWait, 300*time.Millisecond)
	set(&startupWinDBGPollInterval, 20*time.Millisecond)
	// verifyDebuggeeStateAfterResume polls every 250 ms, so the resume budget
	// must leave room for one poll after a zero-length verify window.
	set(&startupWinDBGResumeTimeout, 700*time.Millisecond)
	set(&debuggeeStartVerifyWindow, 10*time.Millisecond)
	set(&preSmokeResetWait, 200*time.Millisecond)
	set(&preSmokeResetTimeout, 200*time.Millisecond)
	set(&preSmokeSettleWait, 10*time.Millisecond)
	t.Cleanup(func() {
		for p, v := range saved {
			*p = v
		}
	})
}

func reconcileErrorFrom(t *testing.T, err error) *ReconcileError {
	t.Helper()
	if err == nil {
		t.Fatal("expected a reconciliation failure, got nil")
	}
	var rerr *ReconcileError
	if !errors.As(err, &rerr) {
		t.Fatalf("error is not a *ReconcileError: %v", err)
	}
	return rerr
}

func phaseNames(report *ReconcileReport) []string {
	if report == nil {
		return nil
	}
	names := make([]string, 0, len(report.Phases))
	for _, p := range report.Phases {
		names = append(names, p.Name)
	}
	return names
}

func assertNoPhase(t *testing.T, report *ReconcileReport, name string) {
	t.Helper()
	for _, p := range phaseNames(report) {
		if p == name {
			t.Fatalf("phase %q should not have run; phases=%v", name, phaseNames(report))
		}
	}
}

// 1. A hung debugger health endpoint must be bounded by the operation budget,
// must name the component that hung, and must not reach startup or the smoke
// test.
func TestReconcileBoundsHungDebuggerHealth(t *testing.T) {
	shortReconcileBudgets(t, 400*time.Millisecond)
	lab := newFakeLab(t)
	lab.set(func(l *fakeLab) { l.blockDebuggerHealth = true })
	orch := lab.orchestrator(t)

	start := time.Now()
	_, err := orch.VMResetDebuggee(context.Background())
	elapsed := time.Since(start)

	rerr := reconcileErrorFrom(t, err)
	if rerr.Component != componentDebuggerService {
		t.Fatalf("component = %q, want %q (err: %v)", rerr.Component, componentDebuggerService, err)
	}
	if rerr.Code != ErrCodeDebuggerServiceUnreachable {
		t.Fatalf("code = %q, want %q", rerr.Code, ErrCodeDebuggerServiceUnreachable)
	}
	if elapsed > vmResetReconcileBudget+2*time.Second {
		t.Fatalf("reconciliation took %s, want close to the %s budget", elapsed, vmResetReconcileBudget)
	}
	waitForCanceledRequest(t, lab)
	if lab.statusHits.Load() != 0 || lab.debuggerResetHits.Load() != 0 {
		t.Fatalf("startup was entered despite an unreachable debugger service: status=%d debugger_resets=%d",
			lab.statusHits.Load(), lab.debuggerResetHits.Load())
	}
	if lab.debuggeeRunHits.Load() != 0 {
		t.Fatal("the smoke test ran after a failed service phase")
	}
	assertNoPhase(t, rerr.Report, phaseSmokeTest)
	assertNoPhase(t, rerr.Report, phaseFinalStatus)
}

// 2. A blocked /target/resume must fail promptly with the control request
// classified as an unknown outcome, and nothing may be retried or replayed.
func TestReconcileBoundsHungTargetResume(t *testing.T) {
	shortReconcileBudgets(t, 3*time.Second)
	lab := newFakeLab(t)
	lab.setStatus("attached", "stopped", "interrupt", "user break-in")
	lab.set(func(l *fakeLab) { l.blockResume = true })
	orch := lab.orchestrator(t)

	start := time.Now()
	_, err := orch.VMResetDebuggee(context.Background())
	elapsed := time.Since(start)

	rerr := reconcileErrorFrom(t, err)
	if rerr.Code != ErrCodeDebuggerWorkerUnresponsive {
		t.Fatalf("code = %q, want %q (err: %v)", rerr.Code, ErrCodeDebuggerWorkerUnresponsive, err)
	}
	if rerr.Component != componentWinDBGRemote {
		t.Fatalf("component = %q, want %q", rerr.Component, componentWinDBGRemote)
	}
	if elapsed > vmResetReconcileBudget {
		t.Fatalf("reconciliation took %s, want less than the %s budget", elapsed, vmResetReconcileBudget)
	}
	if got := lab.resumeHits.Load(); got != 1 {
		t.Fatalf("resume requests = %d, want exactly 1 (no retry of an unknown outcome)", got)
	}
	if lab.windbgResetHits.Load() != 0 {
		t.Fatal("reconciliation reset the debugger helper after an unknown outcome")
	}
	if lab.commandHits.Load() != 0 || lab.stepHits.Load() != 0 {
		t.Fatal("reconciliation replayed a debugger command")
	}
	if lab.debuggeeRunHits.Load() != 0 {
		t.Fatal("the smoke test ran after a failed control request")
	}
	waitForCanceledRequest(t, lab)
	assertNoPhase(t, rerr.Report, phaseSmokeTest)
	assertNoPhase(t, rerr.Report, phaseFinalStatus)
	if rerr.Report == nil || rerr.Report.DebuggerTarget {
		t.Fatalf("report must not assert a running target: %+v", rerr.Report)
	}
}

// 3. A control failure during the reboot prelude ends reconciliation with the
// typed cause preserved; normal startup must not continue after it.
func TestReconcileStopsOnBootBreakControlFailure(t *testing.T) {
	t.Run("worker unresponsive resume", func(t *testing.T) {
		shortReconcileBudgets(t, 3*time.Second)
		lab := newFakeLab(t)
		lab.set(func(l *fakeLab) {
			l.debuggeeHealthy = false
			l.resumeFailure = &apiFailure{code: apiCodeWorkerUnresponsive, message: "helper did not answer"}
		})
		lab.setStatus("attached", "stopped", "exception", "Break instruction exception - code 80000003")
		orch := lab.orchestrator(t)

		_, err := orch.VMResetDebuggee(context.Background())
		rerr := reconcileErrorFrom(t, err)
		if rerr.Code != ErrCodeDebuggerWorkerUnresponsive {
			t.Fatalf("code = %q, want %q (err: %v)", rerr.Code, ErrCodeDebuggerWorkerUnresponsive, err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != apiCodeWorkerUnresponsive {
			t.Fatalf("typed cause was not preserved: %v", err)
		}
		if got := lab.resumeHits.Load(); got != 1 {
			t.Fatalf("resume requests = %d, want exactly 1", got)
		}
		if lab.debuggerResetHits.Load() != 0 {
			t.Fatal("normal startup continued after a known debugger-control failure")
		}
		assertNoPhase(t, rerr.Report, phaseDebuggerSession)
	})

	t.Run("failed attach", func(t *testing.T) {
		shortReconcileBudgets(t, 3*time.Second)
		lab := newFakeLab(t)
		lab.set(func(l *fakeLab) {
			l.debuggeeHealthy = false
			l.attachFailure = &apiFailure{code: apiCodeAttachFailed, message: "kernel transport is down"}
		})
		lab.setStatus("disconnected", "unknown", "", "")
		orch := lab.orchestrator(t)

		_, err := orch.VMResetDebuggee(context.Background())
		rerr := reconcileErrorFrom(t, err)
		if rerr.Code != ErrCodeDebuggerSessionNotReady {
			t.Fatalf("code = %q, want %q (err: %v)", rerr.Code, ErrCodeDebuggerSessionNotReady, err)
		}
		if got := lab.attachHits.Load(); got != 1 {
			t.Fatalf("attach requests = %d, want exactly 1 (no automatic re-attach)", got)
		}
		if lab.debuggerResetHits.Load() != 0 {
			t.Fatal("normal startup continued after a failed attach")
		}
	})
}

// 4. A stale attached/stopped session is not made healthy by a successful
// debuggee health poll: the reset still requires a verified running target.
func TestReconcileRejectsStaleAttachedStoppedTarget(t *testing.T) {
	shortReconcileBudgets(t, 3*time.Second)
	lab := newFakeLab(t)
	lab.setStatus("attached", "stopped", "interrupt", "user break-in")
	lab.set(func(l *fakeLab) { l.resumeLeavesStopped = true })
	orch := lab.orchestrator(t)

	_, err := orch.VMResetDebuggee(context.Background())
	rerr := reconcileErrorFrom(t, err)
	if rerr.Code != ErrCodeDebuggerTargetNotRunning {
		t.Fatalf("code = %q, want %q (err: %v)", rerr.Code, ErrCodeDebuggerTargetNotRunning, err)
	}
	if lab.debuggeeHealthHits.Load() == 0 {
		t.Fatal("the test never exercised a successful debuggee health poll")
	}
	if got := lab.resumeHits.Load(); got != 1 {
		t.Fatalf("resume requests = %d, want exactly 1", got)
	}
	if rerr.Status == nil || rerr.Status.TargetState != "stopped" || rerr.Status.LastStopReason != "interrupt" {
		t.Fatalf("the error must carry the latest status and stop reason, got %+v", rerr.Status)
	}
	if !strings.Contains(err.Error(), "user break-in") {
		t.Fatalf("diagnostics lost the last event: %v", err)
	}
	assertNoPhase(t, rerr.Report, phaseSmokeTest)
}

// 5. An orchestrator-recorded stop is a policy/state input, not a worker
// failure. The VM-reset policy still requires a running target.
func TestReconcileIntentionalStopPolicy(t *testing.T) {
	t.Run("resume is still required and performed", func(t *testing.T) {
		shortReconcileBudgets(t, 5*time.Second)
		lab := newFakeLab(t)
		lab.setStatus("attached", "stopped", "interrupt", "user break-in")
		orch := lab.orchestrator(t)
		orch.stoppedByUs = true

		resp, err := orch.VMResetDebuggee(context.Background())
		if err != nil {
			t.Fatalf("VMResetDebuggee: %v", err)
		}
		if got := lab.resumeHits.Load(); got != 1 {
			t.Fatalf("resume requests = %d, want exactly 1: an owned stop does not exempt the reset", got)
		}
		report := resp.Reconciliation
		if report == nil {
			t.Fatal("response carried no reconciliation report")
		}
		if !report.StopRecordedByUs {
			t.Fatal("report did not record that the stop was orchestrator-owned")
		}
		if !report.DebuggerSession || !report.DebuggerTarget || !report.DebuggeeServiceReady || !report.DebuggerServiceReady {
			t.Fatalf("report should record all four readiness assertions: %+v", report)
		}
		if orch.stoppedByUs {
			t.Fatal("the recorded stop survived the reset")
		}
	})

	t.Run("failed resume on an owned stop is not a worker failure", func(t *testing.T) {
		shortReconcileBudgets(t, 3*time.Second)
		lab := newFakeLab(t)
		lab.setStatus("attached", "stopped", "interrupt", "user break-in")
		lab.set(func(l *fakeLab) {
			l.resumeFailure = &apiFailure{code: apiCodeResumeFailed, message: "target did not resume"}
		})
		orch := lab.orchestrator(t)
		orch.stoppedByUs = true

		_, err := orch.VMResetDebuggee(context.Background())
		rerr := reconcileErrorFrom(t, err)
		if rerr.Code == ErrCodeDebuggerWorkerUnresponsive {
			t.Fatalf("an owned stop with a typed resume failure must not be reported as a worker failure: %v", err)
		}
		if rerr.Code != ErrCodeDebuggerTargetNotRunning {
			t.Fatalf("code = %q, want %q", rerr.Code, ErrCodeDebuggerTargetNotRunning)
		}
		if !rerr.StopRecordedByUs {
			t.Fatalf("the error lost the stop ownership diagnostic: %v", err)
		}
	})
}

// 6. Caller cancellation and a caller deadline must win over every phase
// deadline, so errors.Is stays truthful for the API consumer.
func TestReconcilePreservesCallerCancellation(t *testing.T) {
	t.Run("canceled during a probe", func(t *testing.T) {
		shortReconcileBudgets(t, 5*time.Second)
		lab := newFakeLab(t)
		lab.blockDebuggerHealth = true
		orch := lab.orchestrator(t)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()
		defer cancel()

		_, err := orch.VMResetDebuggee(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("caller deadline beats the phase deadline", func(t *testing.T) {
		// The caller's deadline is shorter than the operation budget, so both
		// contexts become ready at once; the caller's cause must win the race.
		shortReconcileBudgets(t, 5*time.Second)
		lab := newFakeLab(t)
		lab.blockDebuggerHealth = true
		orch := lab.orchestrator(t)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		_, err := orch.VMResetDebuggee(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want a deadline, not a cancellation", err)
		}
	})
}

// The reconciliation report must stay honest about an optional phase that was
// skipped: a best-effort cleanup does not make the operation fully reconciled.
func TestReconcileReportsSkippedDebuggeeCleanup(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	// The debuggee answers the reboot ride-through, then goes silent for
	// longer than the startup cleanup window.
	lab.set(func(l *fakeLab) { l.debuggeeUnhealthyWindow = startupDebuggeeResetWait + 100*time.Millisecond })
	orch := lab.orchestrator(t)

	resp, err := orch.VMResetDebuggee(context.Background())
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	report := resp.Reconciliation
	if report == nil {
		t.Fatal("response carried no reconciliation report")
	}
	if report.DebuggeeCleanupDone {
		t.Fatalf("cleanup could not have completed: %+v", report)
	}
	if report.CleanupSkipReason == "" {
		t.Fatal("a skipped cleanup must be reported with a reason")
	}
	if !report.DebuggeeServiceReady {
		t.Fatal("the debuggee health phase should still have completed")
	}
}

// A clean reset records every readiness assertion and every phase it ran.
func TestReconcileHappyPathRecordsStageEvidence(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	orch := lab.orchestrator(t)

	resp, err := orch.VMResetDebuggee(context.Background())
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	if lab.portalResetHits.Load() != 1 {
		t.Fatalf("portal reset requests = %d, want 1", lab.portalResetHits.Load())
	}
	report := resp.Reconciliation
	if report == nil || report.Outcome != outcomeOK {
		t.Fatalf("report = %+v, want a successful outcome", report)
	}
	if report.OperationID == "" {
		t.Fatal("report carries no operation id")
	}
	for _, want := range []string{phaseDebuggerServices, phaseStartup, phaseDebuggeeHealth, phaseSmokeTest, phaseFinalStatus} {
		found := false
		for _, got := range phaseNames(report) {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("phase %q missing from stage evidence %v", want, phaseNames(report))
		}
	}
	for _, p := range report.Phases {
		if p.Outcome == "" {
			t.Fatalf("phase %q has no recorded outcome", p.Name)
		}
		if p.DurationSec < 0 || p.StartOffsetSec < 0 {
			t.Fatalf("phase %q has impossible timings: %+v", p.Name, p)
		}
	}
	if !report.DebuggerServiceReady || !report.DebuggerSession || !report.DebuggerTarget || !report.DebuggeeServiceReady {
		t.Fatalf("report should record all four readiness assertions: %+v", report)
	}
}

// A debuggee that never comes back is a reported failure, not a "wait and
// continue": normal startup must not reconcile against a guest that never
// booted.
func TestReconcileFailsWhenDebuggeeNeverReturns(t *testing.T) {
	shortReconcileBudgets(t, 3*time.Second)
	lab := newFakeLab(t)
	lab.set(func(l *fakeLab) { l.debuggeeHealthy = false })
	orch := lab.orchestrator(t)

	_, err := orch.VMResetDebuggee(context.Background())
	rerr := reconcileErrorFrom(t, err)
	if rerr.Code != ErrCodeDebuggeeUnreachable {
		t.Fatalf("code = %q, want %q (err: %v)", rerr.Code, ErrCodeDebuggeeUnreachable, err)
	}
	if rerr.Component != componentDebuggeeService {
		t.Fatalf("component = %q, want %q", rerr.Component, componentDebuggeeService)
	}
	if lab.debuggerResetHits.Load() != 0 || lab.debuggeeRunHits.Load() != 0 {
		t.Fatalf("reconciliation continued past an unreachable debuggee: debugger_resets=%d smoke_runs=%d",
			lab.debuggerResetHits.Load(), lab.debuggeeRunHits.Load())
	}
	if lab.resumeHits.Load() != 0 {
		t.Fatalf("a running target was resumed anyway: resumes=%d", lab.resumeHits.Load())
	}
}

// The prelude rides through a boot-time break once and then continues, which is
// the behavior the reset depends on; a break is not a control failure.
func TestReconcileRidesThroughBootBreakThenContinues(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	// The guest is stopped at a boot break and its WinExecutor is silent until
	// the break is resumed.
	lab.set(func(l *fakeLab) { l.debuggeeHealthy = false })
	lab.setStatus("attached", "stopped", "exception", "Break instruction exception - code 80000003")

	// A successful resume means the guest finished booting.
	origResume := lab.resumeHits.Load()
	go func() {
		for lab.resumeHits.Load() == origResume {
			time.Sleep(2 * time.Millisecond)
		}
		lab.set(func(l *fakeLab) { l.debuggeeHealthy = true })
	}()

	orch := lab.orchestrator(t)
	resp, err := orch.VMResetDebuggee(context.Background())
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	if got := lab.resumeHits.Load(); got != 1 {
		t.Fatalf("resume requests = %d, want exactly 1 boot-break resume", got)
	}
	if resp.Reconciliation == nil || resp.Reconciliation.BootBreakResumes != 1 {
		t.Fatalf("stage evidence lost the boot-break resume: %+v", resp.Reconciliation)
	}
	if !resp.Reconciliation.DebuggerTarget {
		t.Fatalf("report should assert a running target: %+v", resp.Reconciliation)
	}
}

// The reboot ride-through must release the break-in that recovering the
// debugger session leaves behind, not just the kernel's boot break. Both are
// artifacts of the reboot and nothing else resumes them; treating only the boot
// break as resumable freezes a booting guest at a "user break-in" until the
// window expires.
func TestReconcileReleasesRecoveryBreakInAfterReboot(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	lab.set(func(l *fakeLab) { l.debuggeeHealthy = false })
	lab.setStatus("attached", "stopped", "interrupt", "user break-in")

	origResume := lab.resumeHits.Load()
	go func() {
		for lab.resumeHits.Load() == origResume {
			time.Sleep(2 * time.Millisecond)
		}
		lab.set(func(l *fakeLab) { l.debuggeeHealthy = true })
	}()

	orch := lab.orchestrator(t)
	resp, err := orch.VMResetDebuggee(context.Background())
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	if got := lab.resumeHits.Load(); got != 1 {
		t.Fatalf("resume requests = %d, want exactly 1 release of the recovery break-in", got)
	}
	if resp.Reconciliation == nil || resp.Reconciliation.BootBreakResumes != 1 {
		t.Fatalf("stage evidence lost the resume: %+v", resp.Reconciliation)
	}
}

// A bugcheck during the reboot is the one stop that must not be ridden through:
// resuming it would destroy the crash and reboot the guest again.
func TestReconcileDoesNotRideThroughBugcheckAfterReboot(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	lab.set(func(l *fakeLab) { l.debuggeeHealthy = false })
	lab.setStatus("attached", "stopped", "bugcheck", "BugCheck 0xd1 (0x0, 0x0, 0x0, 0x0)")

	orch := lab.orchestrator(t)
	_, err := orch.VMResetDebuggee(context.Background())
	if err == nil {
		t.Fatal("a bugcheck during the reboot ride-through must fail the reconcile")
	}
	if !strings.Contains(err.Error(), "bugchecked while rebooting") {
		t.Fatalf("error should name the bugcheck, got %v", err)
	}
	if got := lab.resumeHits.Load(); got != 0 {
		t.Fatalf("resume requests = %d, want none: a bugcheck must never be resumed here", got)
	}
}

// 7. The four single-VM lifecycle entry points differ only by the role literal
// they pass down, and vmForRole turns that literal into a VM name and, for a
// restore, a snapshot. Nothing else distinguishes them, so asserting that they
// merely succeed proves nothing: a transposed role would restore or power-cycle
// the wrong machine and still report success. Each one therefore asserts the
// exact vm-manager calls it made, which also pins the restore-then-start order.
func TestVMResetEntryPointsAddressTheirOwnVM(t *testing.T) {
	cases := []struct {
		tool string
		call func(*Orchestrator, context.Context) (*VMResetResp, error)
		vm   string
		want []string
	}{
		{
			tool: "vm_reset_async (debugger)",
			call: (*Orchestrator).VMResetDebugger,
			vm:   "dbgr",
			want: []string{"POST /api/vms/dbgr/reset"},
		},
		{
			tool: "vm_reset_async (debuggee)",
			call: (*Orchestrator).VMResetDebuggee,
			vm:   "dbge",
			want: []string{"POST /api/vms/dbge/reset"},
		},
		{
			tool: "vm_restore_async (debugger)",
			call: (*Orchestrator).VMRestoreDebugger,
			vm:   "dbgr",
			want: []string{
				"POST /api/vms/dbgr/snapshots/clean-dbgr/restore",
				"POST /api/vms/dbgr/start",
			},
		},
		{
			tool: "vm_restore_async (debuggee)",
			call: (*Orchestrator).VMRestoreDebuggee,
			vm:   "dbge",
			want: []string{
				"POST /api/vms/dbge/snapshots/clean-dbge/restore",
				"POST /api/vms/dbge/start",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			shortReconcileBudgets(t, 5*time.Second)
			lab := newFakeLab(t)
			orch := lab.orchestrator(t)

			resp, err := tc.call(orch, context.Background())
			if err != nil {
				t.Fatalf("%s: %v", tc.tool, err)
			}
			if resp.VM != tc.vm {
				t.Fatalf("reported VM = %q, want %q", resp.VM, tc.vm)
			}

			got := lab.portalRequests()
			if len(got) != len(tc.want) {
				t.Fatalf("vm-manager calls = %v, want exactly %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("vm-manager call %d = %q, want %q (all: %v)", i, got[i], tc.want[i], got)
				}
			}

			// The other machine must not be touched at all: that is the failure
			// this test exists to catch.
			other := "dbge"
			if tc.vm == "dbge" {
				other = "dbgr"
			}
			for _, call := range got {
				if strings.Contains(call, "/api/vms/"+other+"/") {
					t.Fatalf("%s addressed the other VM %q: %v", tc.tool, other, got)
				}
			}
		})
	}
}
