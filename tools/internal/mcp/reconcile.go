package mcp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"
)

// VM-reset reconciliation (F04).
//
// A VM reset drives one caller context through portal reset, debugger-side
// service readiness, the reboot ride-through, debugger startup, debuggee
// cleanup, the smoke test, and a final status collection. Each of those phases
// issues its own HTTP calls, so without an operation budget and per-probe
// deadlines a single blocked request could consume the caller's whole budget
// and surface late as a generic resume failure.
//
// The rules implemented here are deliberately narrow:
//
//   - one overall operation budget derived from the caller, with a short child
//     deadline for every health/status/control probe;
//   - caller cancellation always wins over a phase deadline, so
//     errors.Is(err, context.Canceled) and errors.Is(err, context.DeadlineExceeded)
//     stay truthful for the API consumer;
//   - every failure names the component and phase that failed and preserves
//     the underlying (typed) cause for errors.Is/errors.As;
//   - a known debugger-control failure stops the pipeline. Reconciliation
//     never restarts the helper, re-attaches after an unknown outcome, issues a
//     second resume, or replays a debugger command.

// Reconciliation error codes. They name the component and the observed state so
// a caller can decide whether an explicit operator action is appropriate.
const (
	// ErrCodeDebuggerWorkerUnresponsive means a WinDBGRemote helper/control
	// request failed inside the worker containment boundary, or did not answer
	// within its bounded budget. The outcome of the request is unknown, so it
	// must not be retried or replayed here.
	ErrCodeDebuggerWorkerUnresponsive = "DEBUGGER_WORKER_UNRESPONSIVE"
	// ErrCodeDebuggerSessionNotReady means WinDBGRemote responds, but its
	// session is detached, disconnected, or failed, or never reached attached
	// within the phase budget. A stale attached flag is not readiness.
	ErrCodeDebuggerSessionNotReady = "DEBUGGER_SESSION_NOT_READY"
	// ErrCodeDebuggerTargetNotRunning means an attached session remained
	// stopped (or another non-running state) after the permitted boot-break
	// handling.
	ErrCodeDebuggerTargetNotRunning = "DEBUGGER_TARGET_NOT_RUNNING"
	// ErrCodeDebuggerServiceUnreachable means a debugger-side HTTP service did
	// not answer /health within its bounded phase.
	ErrCodeDebuggerServiceUnreachable = "DEBUGGER_SERVICE_UNREACHABLE"
	// ErrCodeDebuggeeUnreachable means the debuggee WinExecutor health probe
	// did not complete within its bounded phase. It is never inferred from
	// debugger-side service health.
	ErrCodeDebuggeeUnreachable = "DEBUGGEE_UNREACHABLE"
	// ErrCodeDebuggerResetFailed means the debugger-side WinExecutor cleanup
	// reset itself failed.
	ErrCodeDebuggerResetFailed = "DEBUGGER_RESET_FAILED"
	// ErrCodeReconcileTimeout means the overall VM-reset reconciliation budget
	// expired before the named phase could run or finish.
	ErrCodeReconcileTimeout = "VM_RESET_RECONCILE_TIMEOUT"
	// ErrCodeReconcileSmokeFailed / ErrCodeReconcileStatusFailed keep the last
	// two phases classified by component like the rest of the pipeline.
	ErrCodeReconcileSmokeFailed  = "VM_RESET_SMOKE_FAILED"
	ErrCodeReconcileStatusFailed = "VM_RESET_STATUS_FAILED"
)

// Typed WinDBGRemote REST error codes this package classifies. They mirror
// internal/windbgremote/rest_contract.go; using the string form keeps the
// orchestrator free of a dependency on the server implementation, the same way
// DebuggerCmd already matches COMMAND_REJECTED.
const (
	apiCodeWorkerUnresponsive = "WORKER_UNRESPONSIVE"
	apiCodeTargetUnresponsive = "TARGET_UNRESPONSIVE"
	apiCodeSessionNotReady    = "SESSION_NOT_READY"
	apiCodeAttachFailed       = "ATTACH_FAILED"
	apiCodeResetFailed        = "RESET_FAILED"
	apiCodeResumeFailed       = "RESUME_FAILED"
	apiCodeInterruptFailed    = "INTERRUPT_FAILED"
)

// Component names used in reconciliation errors and stage evidence.
const (
	componentDebuggerService = "debugger WinExecutor"
	componentDebuggeeService = "debuggee WinExecutor"
	componentWinDBGRemote    = "WinDBGRemote"
	componentLab             = "lab"
)

// Phase names used in reconciliation errors and stage evidence.
const (
	phaseDebuggerServices    = "debugger-services"
	phaseStartup             = "startup-reconciliation"
	phaseRebootRideThrough   = "reboot-ride-through"
	phaseDebuggerProcessCln  = "debugger-process-cleanup"
	phaseDebuggerSession     = "debugger-session"
	phaseDebuggeeCleanup     = "debuggee-cleanup"
	phaseDebuggeeHealth      = "debuggee-health"
	phaseSmokeTest           = "smoke-test"
	phaseFinalStatus         = "final-status"
	phaseTargetResumeStartup = "startup-target-resume"
)

const (
	outcomeOK      = "ok"
	outcomeFailed  = "failed"
	outcomeSkipped = "skipped"
)

var (
	// vmResetReconcileBudget bounds one whole VM-reset reconciliation. It is
	// deliberately shorter than the reset tools' own 10/15-minute request
	// timeouts (see tools.go) so a stuck phase is reported by this operation,
	// with its component named, rather than by an anonymous request deadline.
	vmResetReconcileBudget = 9 * time.Minute

	// Per-phase budgets. Each phase context is also bounded by the overall
	// operation context, so these are upper bounds, not additional time.
	reconcileServicePhaseBudget  = 3 * time.Minute
	reconcileStartupPhaseBudget  = 7 * time.Minute
	reconcileDebuggeePhaseBudget = 3 * time.Minute
	reconcileSmokePhaseBudget    = 3 * time.Minute
	reconcileStatusPhaseBudget   = 1 * time.Minute

	// reconcileProbeTimeout bounds a single readiness/status probe. HTTPClient
	// carries a deliberately generous request timeout for file and process
	// operations; letting a readiness probe use it is what allowed one blocked
	// request to outlive a whole retry loop.
	reconcileProbeTimeout = 5 * time.Second
	// reconcileControlTimeout bounds a single control request (attach/resume)
	// issued by the reboot prelude.
	reconcileControlTimeout = 15 * time.Second
	reconcileRetryInterval  = 2 * time.Second

	// startupDebuggerResetTimeout bounds the debugger-side WinExecutor cleanup
	// reset performed at the start of startup reconciliation. Its cleanup request
	// can include slow process termination, so allow up to two minutes.
	startupDebuggerResetTimeout = 2 * time.Minute

	// bootBreakResumeLimit caps how many boot-time breaks the reboot prelude
	// resumes past. A booting Windows kernel raises one or two; a target that
	// keeps re-breaking is a condition for an operator to see, not something to
	// resume indefinitely.
	bootBreakResumeLimit = 5
)

// ReconcileError is a VM-reset reconciliation failure. It names the component
// and phase that failed, carries the last observed debugger status, and
// preserves the underlying cause so callers can still classify a typed
// WORKER_UNRESPONSIVE with errors.As instead of parsing a wrapper string.
type ReconcileError struct {
	Code        string          `json:"code"`
	Component   string          `json:"component"`
	Phase       string          `json:"phase,omitempty"`
	OperationID string          `json:"operation_id,omitempty"`
	Message     string          `json:"message"`
	Status      *DebuggerStatus `json:"status,omitempty"`
	// StopRecordedByUs reports whether the orchestrator itself recorded the
	// stop that is being reconciled. It is diagnostic only: a VM reset still
	// requires a running target.
	StopRecordedByUs bool `json:"stop_recorded_by_orchestrator,omitempty"`
	// Report is the stage evidence collected up to the failure: which
	// readiness assertions held, which phases ran, and how long each took.
	Report *ReconcileReport `json:"reconciliation,omitempty"`
	Err    error            `json:"-"`
}

func (e *ReconcileError) Error() string {
	var b strings.Builder
	b.WriteString(e.Code)
	b.WriteString(": ")
	b.WriteString(e.Component)
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Phase != "" {
		fmt.Fprintf(&b, " [phase=%s", e.Phase)
		if e.OperationID != "" {
			fmt.Fprintf(&b, " op=%s", e.OperationID)
		}
		b.WriteString("]")
	}
	if e.Status != nil {
		b.WriteString("; ")
		b.WriteString(formatDebuggerStatus(e.Status))
	}
	if e.StopRecordedByUs {
		b.WriteString("; stop_recorded_by_orchestrator=true")
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *ReconcileError) Unwrap() error { return e.Err }

// formatDebuggerStatus renders the fields an incident timeline needs from a
// debugger status.
func formatDebuggerStatus(st *DebuggerStatus) string {
	if st == nil {
		return "status unavailable"
	}
	out := fmt.Sprintf("status session=%s target=%s", st.SessionState, st.TargetState)
	if st.LastStopReason != "" {
		out += fmt.Sprintf(" reason=%s", st.LastStopReason)
	}
	if st.LastEvent != "" {
		out += fmt.Sprintf(" event=%q", strings.TrimSpace(st.LastEvent))
	}
	return out
}

// ReconcilePhaseRecord is the stage evidence for one reconciliation phase.
type ReconcilePhaseRecord struct {
	Name           string  `json:"name"`
	Outcome        string  `json:"outcome"`
	StartOffsetSec float64 `json:"start_offset_seconds"`
	DurationSec    float64 `json:"duration_seconds"`
	Detail         string  `json:"detail,omitempty"`
}

// ReconcileReport records what a VM-reset reconciliation actually established.
// The readiness assertions are independent on purpose: an HTTP 200 from a
// service is transport reachability only, and says nothing about an attached
// session, a running target, or the debuggee's own WinExecutor.
type ReconcileReport struct {
	OperationID          string                 `json:"operation_id"`
	DebuggerServiceReady bool                   `json:"debugger_service_ready"`
	DebuggerSession      bool                   `json:"debugger_session_attached"`
	DebuggerTarget       bool                   `json:"debugger_target_running"`
	DebuggeeServiceReady bool                   `json:"debuggee_service_ready"`
	DebuggeeCleanupDone  bool                   `json:"debuggee_cleanup_done"`
	CleanupSkipReason    string                 `json:"debuggee_cleanup_skip_reason,omitempty"`
	StopRecordedByUs     bool                   `json:"stop_recorded_by_orchestrator,omitempty"`
	BootBreakResumes     int                    `json:"boot_break_resumes,omitempty"`
	Outcome              string                 `json:"outcome"`
	DurationSec          float64                `json:"duration_seconds"`
	Phases               []ReconcilePhaseRecord `json:"phases,omitempty"`
}

var reconcileOpCounter atomic.Uint64

func nextReconcileOperationID() string {
	return fmt.Sprintf("vmreset-%d-%d", time.Now().UTC().Unix(), reconcileOpCounter.Add(1))
}

// reconcileOperation bounds one VM-reset reconciliation and collects its stage
// evidence. A nil *reconcileOperation is valid and means "ordinary startup, not
// a VM-reset operation": every method below tolerates it so the startup path
// can share the same helpers without inventing an operation.
type reconcileOperation struct {
	parent  context.Context
	ctx     context.Context
	cancel  context.CancelFunc
	budget  time.Duration
	started time.Time
	report  ReconcileReport
}

func newReconcileOperation(parent context.Context, budget time.Duration) *reconcileOperation {
	if budget <= 0 {
		budget = time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	op := &reconcileOperation{
		parent:  parent,
		ctx:     ctx,
		cancel:  cancel,
		budget:  budget,
		started: time.Now(),
	}
	op.report.OperationID = nextReconcileOperationID()
	return op
}

func (op *reconcileOperation) close() {
	if op != nil {
		op.cancel()
	}
}

func (op *reconcileOperation) id() string {
	if op == nil {
		return ""
	}
	return op.report.OperationID
}

// logf writes one stage-evidence line. VM-reset reconciliation lines carry the
// operation id; the same helpers used by ordinary startup log without one.
func (op *reconcileOperation) logf(format string, args ...any) {
	if op == nil {
		log.Printf("startup: "+format, args...)
		return
	}
	log.Printf("vm-reset reconciliation %s: "+format, append([]any{op.report.OperationID}, args...)...)
}

// callerErr returns the caller's own context error, if any. Caller
// cancellation takes precedence over every phase deadline so the API consumer
// keeps a truthful errors.Is(err, context.Canceled) /
// errors.Is(err, context.DeadlineExceeded).
func (op *reconcileOperation) callerErr() error {
	if op == nil || op.parent == nil {
		return nil
	}
	return op.parent.Err()
}

// notePhase records stage evidence for a phase that was timed by the caller.
func (op *reconcileOperation) notePhase(name string, start time.Time, outcome, detail string) {
	if op == nil {
		return
	}
	rec := ReconcilePhaseRecord{
		Name:           name,
		Outcome:        outcome,
		StartOffsetSec: start.Sub(op.started).Seconds(),
		DurationSec:    time.Since(start).Seconds(),
		Detail:         detail,
	}
	op.report.Phases = append(op.report.Phases, rec)
	op.logf("phase=%s outcome=%s start=+%.3fs duration=%.3fs%s",
		rec.Name, rec.Outcome, rec.StartOffsetSec, rec.DurationSec, detailSuffix(detail))
}

func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return fmt.Sprintf(" detail=%q", strings.TrimSpace(detail))
}

// noteDebuggerReady records the two debugger-side assertions that a reachable
// HTTP service does not establish: an attached session and a running target.
func (op *reconcileOperation) noteDebuggerReady(st *DebuggerStatus) {
	if op == nil || st == nil {
		return
	}
	op.report.DebuggerSession = st.SessionState == "attached"
	op.report.DebuggerTarget = op.report.DebuggerSession && st.TargetState == "running"
}

// noteStopOwnership records whether the orchestrator itself had recorded the
// stop being reconciled. It is diagnostic: the VM-reset policy still requires a
// running target.
func (op *reconcileOperation) noteStopOwnership(ours bool) {
	if op == nil {
		return
	}
	op.report.StopRecordedByUs = ours
}

// noteBootBreakResumes records how many boot-time breaks the reboot prelude
// resumed past.
func (op *reconcileOperation) noteBootBreakResumes(n int) {
	if op == nil {
		return
	}
	op.report.BootBreakResumes = n
}

func (op *reconcileOperation) noteCleanupDone(start time.Time) {
	if op == nil {
		return
	}
	op.report.DebuggeeCleanupDone = true
	op.report.CleanupSkipReason = ""
	op.notePhase(phaseDebuggeeCleanup, start, outcomeOK, "")
}

// noteCleanupSkipped records that the optional debuggee cleanup did not run.
// The operation must not read as fully reconciled when a phase was skipped.
func (op *reconcileOperation) noteCleanupSkipped(start time.Time, reason string) {
	if op == nil {
		return
	}
	op.report.DebuggeeCleanupDone = false
	op.report.CleanupSkipReason = reason
	op.notePhase(phaseDebuggeeCleanup, start, outcomeSkipped, reason)
}

// phase runs fn under a context bounded by both the phase budget and the
// overall operation budget, and records the phase outcome. It refuses to start
// another phase once the operation budget (or the caller's context) is done.
func (op *reconcileOperation) phase(name, component string, budget time.Duration, fn func(ctx context.Context) error) error {
	if err := op.budgetErr(name, component); err != nil {
		op.notePhase(name, time.Now(), outcomeSkipped, err.Error())
		return err
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(op.ctx, budget)
	defer cancel()

	err := fn(ctx)
	if err != nil {
		op.notePhase(name, start, outcomeFailed, err.Error())
		return err
	}
	op.notePhase(name, start, outcomeOK, "")
	return nil
}

// budgetErr reports whether another phase may begin.
func (op *reconcileOperation) budgetErr(phase, component string) error {
	if err := op.callerErr(); err != nil {
		return err
	}
	if op == nil {
		return nil
	}
	if err := op.ctx.Err(); err != nil {
		return &ReconcileError{
			Code:        ErrCodeReconcileTimeout,
			Component:   component,
			Phase:       phase,
			OperationID: op.report.OperationID,
			Message:     fmt.Sprintf("VM-reset reconciliation budget of %s expired before this phase could run", op.budget),
			Err:         err,
		}
	}
	return nil
}

// wait sleeps for d, returning early when the phase context or the caller's
// context is done. When both are ready, the caller's cause wins.
func (op *reconcileOperation) wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return op.callerErr()
	case <-ctx.Done():
		if err := op.callerErr(); err != nil {
			return err
		}
		return ctx.Err()
	}
}

// fail builds a classified reconciliation failure for this operation.
func (op *reconcileOperation) fail(code, component, phase, message string, cause error, st *DebuggerStatus) error {
	// Caller cancellation is never a component failure: report it verbatim.
	if err := op.callerErr(); err != nil {
		return err
	}
	e := &ReconcileError{
		Code:        code,
		Component:   component,
		Phase:       phase,
		OperationID: op.id(),
		Message:     message,
		Err:         cause,
	}
	if st != nil {
		clone := *st
		e.Status = &clone
	}
	if op != nil {
		e.StopRecordedByUs = op.report.StopRecordedByUs
	}
	return e
}

// finish closes out the report with the overall outcome.
func (op *reconcileOperation) finish(outcome string) *ReconcileReport {
	if op == nil {
		return nil
	}
	op.report.Outcome = outcome
	op.report.DurationSec = time.Since(op.started).Seconds()
	op.logf("finished outcome=%s duration=%.3fs debugger_service=%t session=%t target=%t debuggee_service=%t cleanup_done=%t",
		outcome, op.report.DurationSec, op.report.DebuggerServiceReady, op.report.DebuggerSession,
		op.report.DebuggerTarget, op.report.DebuggeeServiceReady, op.report.DebuggeeCleanupDone)
	report := op.report
	return &report
}

// failReport closes the report for a failed operation and attaches it to the
// classified error, so a caller that only receives the error still sees which
// readiness assertions held and where the pipeline stopped.
func (op *reconcileOperation) failReport(err error) *ReconcileReport {
	report := op.finish(outcomeFailed)
	var rerr *ReconcileError
	if errors.As(err, &rerr) && rerr.Report == nil {
		rerr.Report = report
	}
	return report
}

// classifyControlFailure maps a WinDBGRemote control failure to the
// reconciliation code that names what actually failed. The original error is
// always preserved by the caller, so errors.As still finds the typed *APIError.
//
// An expired bounded control request is classified as an unresponsive worker:
// its outcome is unknown, which is exactly the condition that must not be
// retried or replayed.
func classifyControlFailure(err error, fallback string) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case apiCodeWorkerUnresponsive:
			return ErrCodeDebuggerWorkerUnresponsive
		case apiCodeSessionNotReady, apiCodeAttachFailed, apiCodeResetFailed:
			return ErrCodeDebuggerSessionNotReady
		case apiCodeTargetUnresponsive, apiCodeResumeFailed, apiCodeInterruptFailed:
			return ErrCodeDebuggerTargetNotRunning
		}
		return fallback
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrCodeDebuggerWorkerUnresponsive
	}
	return fallback
}

// isTypedWorkerFailure reports whether an error is the helper's own typed
// worker failure. A bounded read that merely expired is not one: only the
// server's WORKER_UNRESPONSIVE reply proves the containment boundary fired, and
// a status read is idempotent, so an expired one is a transient to keep polling
// through rather than an unknown outcome to stop on.
func isTypedWorkerFailure(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == apiCodeWorkerUnresponsive
}

// --- Phase pipeline ---

// reconcileAfterVMRestore waits for the debugger-side services, re-runs startup
// reconciliation + the smoke test, and returns the final orchestrator status
// together with the readiness the operation actually established.
//
// Every phase is bounded by one operation budget derived from the caller, and
// every failure names its component. A known debugger-control failure ends the
// operation: nothing here retries an unknown outcome.
func (o *Orchestrator) reconcileAfterVMRestore(ctx context.Context) (*FullStatus, *ReconcileReport, error) {
	op := newReconcileOperation(ctx, vmResetReconcileBudget)
	defer op.close()

	op.logf("starting with an overall budget of %s", op.budget)

	for _, phase := range []func(*reconcileOperation) error{
		o.reconcileDebuggerServices,
		o.reconcileStartup,
		o.reconcileDebuggeeHealth,
		o.reconcileSmokeTest,
	} {
		if err := phase(op); err != nil {
			return nil, op.failReport(err), err
		}
	}
	status, err := o.reconcileFinalStatus(op)
	if err != nil {
		return nil, op.failReport(err), err
	}
	return status, op.finish(outcomeOK), nil
}

// reconcileDebuggerServices waits for the two debugger-side HTTP services. A
// 200 here is transport reachability only; the session and target assertions
// are made separately below.
func (o *Orchestrator) reconcileDebuggerServices(op *reconcileOperation) error {
	return op.phase(phaseDebuggerServices, componentDebuggerService, reconcileServicePhaseBudget, func(ctx context.Context) error {
		op.logf("waiting for debugger-side services to come online")
		if err := o.waitForServiceHealth(ctx, op, phaseDebuggerServices, componentDebuggerService,
			ErrCodeDebuggerServiceUnreachable, o.Debugger, 1); err != nil {
			return err
		}
		if err := o.waitForServiceHealth(ctx, op, phaseDebuggerServices, componentWinDBGRemote,
			ErrCodeDebuggerServiceUnreachable, o.WinDBG, 1); err != nil {
			return err
		}
		op.report.DebuggerServiceReady = true
		return nil
	})
}

func (o *Orchestrator) reconcileStartup(op *reconcileOperation) error {
	return op.phase(phaseStartup, componentWinDBGRemote, reconcileStartupPhaseBudget, func(ctx context.Context) error {
		op.logf("debugger-side services are reachable; reconciling the WinDBG session")
		return o.initializeStartup(ctx, true, op)
	})
}

// reconcileDebuggeeHealth requires two bounded, consecutive debuggee health
// polls. The debuggee's readiness is never inferred from debugger-side health.
func (o *Orchestrator) reconcileDebuggeeHealth(op *reconcileOperation) error {
	return op.phase(phaseDebuggeeHealth, componentDebuggeeService, reconcileDebuggeePhaseBudget, func(ctx context.Context) error {
		op.logf("debugger session is ready; waiting for the debuggee WinExecutor to stabilize")
		if err := o.waitForServiceHealth(ctx, op, phaseDebuggeeHealth, componentDebuggeeService,
			ErrCodeDebuggeeUnreachable, o.Debuggee, 2); err != nil {
			return err
		}
		op.report.DebuggeeServiceReady = true
		return nil
	})
}

func (o *Orchestrator) reconcileSmokeTest(op *reconcileOperation) error {
	return op.phase(phaseSmokeTest, componentLab, reconcileSmokePhaseBudget, func(ctx context.Context) error {
		op.logf("debuggee services look stable; running the smoke test")
		if err := o.SmokeTest(ctx); err != nil {
			return op.fail(ErrCodeReconcileSmokeFailed, componentLab, phaseSmokeTest,
				"smoke test after VM restore failed", err, nil)
		}
		return nil
	})
}

func (o *Orchestrator) reconcileFinalStatus(op *reconcileOperation) (*FullStatus, error) {
	var status *FullStatus
	err := op.phase(phaseFinalStatus, componentLab, reconcileStatusPhaseBudget, func(ctx context.Context) error {
		st, err := o.GetDebuggeeStatus(ctx)
		if err != nil {
			return op.fail(ErrCodeReconcileStatusFailed, componentLab, phaseFinalStatus,
				"could not collect the final orchestrator status", err, nil)
		}
		status = st
		return nil
	})
	if err != nil {
		return nil, err
	}
	return status, nil
}

// waitForServiceHealth polls one service's /health endpoint until it answers
// `required` consecutive times or the phase context expires. Each probe carries
// its own short deadline so a blocked request cannot outlive the retry loop.
func (o *Orchestrator) waitForServiceHealth(ctx context.Context, op *reconcileOperation, phase, component, code string, client *HTTPClient, required int) error {
	if client == nil {
		return op.fail(code, component, phase, "is not configured", nil, nil)
	}
	if required < 1 {
		required = 1
	}

	var lastErr error
	streak := 0
	for {
		if err := op.callerErr(); err != nil {
			return err
		}

		probeCtx, cancel := context.WithTimeout(ctx, reconcileProbeTimeout)
		health, err := client.Health(probeCtx)
		cancel()
		if err == nil {
			streak++
			op.logf("phase=%s %s answered /health (uptime=%.1fs, consecutive=%d/%d)",
				phase, component, health.UptimeSeconds, streak, required)
			if streak >= required {
				return nil
			}
		} else {
			lastErr = err
			streak = 0
		}

		if werr := op.wait(ctx, reconcileRetryInterval); werr != nil {
			if callerErr := op.callerErr(); callerErr != nil {
				return callerErr
			}
			cause := lastErr
			if cause == nil {
				cause = werr
			}
			return op.fail(code, component, phase,
				fmt.Sprintf("did not answer %d consecutive health probes within the %s phase budget", required, phase),
				cause, nil)
		}
	}
}
