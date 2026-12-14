package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
)

// Orchestrator manages the cross-machine state for USB device testing.
type Orchestrator struct {
	Debugger *HTTPClient    // WinExecutor on debugger machine
	Debuggee *HTTPClient    // WinExecutor on debuggee machine
	WinDBG   *HTTPClient    // WinDBGRemote
	Portal   *portal.Client // vm-manager client for inventory, lifecycle, and snapshots

	// Locks per spec: separate locks for debugger-session, simulator, and the
	// tracked asynchronous debuggee jobs.
	dbgMu  sync.Mutex
	simMu  sync.Mutex
	execMu sync.Mutex
	vmOpMu sync.Mutex
	vmOps  map[string]*VMOperation
	vmOpID string

	// Persisted metadata (in-memory).
	simArtifactPath   string
	simArtifactSHA256 string
	simJobID          string
	simAttached       bool // true when usbip device is connected
	simAttachPort     int  // usbip hub port number

	// Asynchronous jobs started on the debuggee with vm_exec_async_run, most
	// recent last. Debugger-side jobs are not tracked: dbg_status reports the
	// target under test, and the simulator keeps its own state above.
	debuggeeJobs []execJobRecord

	// Tracks whether the last debuggee stop was initiated by us (DebuggeeStop).
	// When true, ensureDebuggeeRunning will not invalidate state on resume,
	// because a user-initiated stop/resume preserves running processes.
	stoppedByUs bool

	// Configuration.
	SimulatorDir    string
	SimListenAddr   string
	SimBusID        string
	USBipExe        string
	USBipServerIP   string
	USBipServerPort int
}

var (
	startupDebuggeeResetWait    = 5 * time.Minute
	startupDebuggeeResetTimeout = 1 * time.Minute
	startupDebuggeePollInterval = 10 * time.Second
	startupWinDBGStartTimeout   = 2 * time.Minute
	startupWinDBGResetTimeout   = 2 * time.Minute
	startupWinDBGSettleWait     = 90 * time.Second
	startupWinDBGPollInterval   = 500 * time.Millisecond
	startupWinDBGResumeTimeout  = 15 * time.Second
	preSmokeResetWait           = 45 * time.Second
	preSmokeResetTimeout        = 1 * time.Minute
	// Settle time after a successful pre-smoke cleanup, before the smoke
	// checks read guest state.
	preSmokeSettleWait          = 5 * time.Second
	debuggeeStartVerifyWindow   = 3 * time.Second
	postResumeReconcileWait     = 30 * time.Second
	postResumeReconcileInterval = 2 * time.Second
	// Keep an individual post-resume probe shorter than the reconciliation
	// window. Service clients inherit their caller context, so this child
	// deadline keeps a readiness probe inside postResumeReconcileWait.
	postResumeReconcileProbeTimeout = 5 * time.Second
	bootBreakRideThroughWindow      = 2 * time.Minute
)

// OrchestratorConfig holds configuration for the orchestrator.
type OrchestratorConfig struct {
	// The three service URLs are vm-manager proxy routes, so they share the
	// one identity and TLS policy the manager is reached with.
	DebuggerURL string
	DebuggeeURL string
	WinDBGURL   string
	Username    string
	Password    string
	VerifySSL   bool

	SimulatorDir  string
	SimListenAddr string
	SimBusID      string
	USBipExe      string
	// USBipServerIP pins the debugger address instead of discovering it from
	// vm-manager. Config never sets it; it is the seam tests use to run
	// without a portal.
	USBipServerIP   string
	USBipServerPort int
	PortalConfig    *portal.Config
}

// NewOrchestrator creates a new orchestrator from config.
func NewOrchestrator(cfg *OrchestratorConfig) *Orchestrator {
	o := &Orchestrator{
		SimulatorDir:    cfg.SimulatorDir,
		SimListenAddr:   cfg.SimListenAddr,
		SimBusID:        cfg.SimBusID,
		USBipExe:        cfg.USBipExe,
		USBipServerIP:   cfg.USBipServerIP,
		USBipServerPort: cfg.USBipServerPort,
	}
	if o.SimBusID == "" {
		o.SimBusID = "1-1"
	}
	if o.SimListenAddr == "" {
		o.SimListenAddr = "0.0.0.0:3240"
	}
	if o.USBipExe == "" {
		o.USBipExe = `C:\Program Files\USBip\usbip.exe`
	}
	if o.USBipServerPort == 0 {
		o.USBipServerPort = 3240
	}
	if cfg.DebuggerURL != "" {
		o.Debugger = NewHTTPClient(cfg.DebuggerURL, cfg.Username, cfg.Password, cfg.VerifySSL)
	}
	if cfg.DebuggeeURL != "" {
		o.Debuggee = NewHTTPClient(cfg.DebuggeeURL, cfg.Username, cfg.Password, cfg.VerifySSL)
	}
	if cfg.WinDBGURL != "" {
		o.WinDBG = NewHTTPClient(cfg.WinDBGURL, cfg.Username, cfg.Password, cfg.VerifySSL)
	}
	if cfg.PortalConfig != nil && cfg.PortalConfig.Enabled() {
		client, err := portal.NewClient(*cfg.PortalConfig)
		if err == nil {
			o.Portal = client
		} else {
			log.Printf("warning: portal client disabled: %v", err)
		}
	}
	return o
}

// --- Status types ---

type DebuggeeState struct {
	State           string `json:"state"`
	SessionState    string `json:"session_state,omitempty"`
	TargetReachable *bool  `json:"target_reachable,omitempty"`
	LastEvent       string `json:"last_event,omitempty"`
	StopReason      string `json:"stop_reason,omitempty"`
	Hint            string `json:"hint,omitempty"`
}

type SimulatorInfo struct {
	Artifact        string `json:"artifact"`
	JobState        string `json:"job_state"`
	AttachmentState string `json:"attachment_state"`
	Warning         string `json:"warning,omitempty"`
}

type FullStatus struct {
	Debuggee  DebuggeeState `json:"debuggee"`
	Simulator SimulatorInfo `json:"simulator"`
	ExecJobs  []ExecJobInfo `json:"exec_jobs"`
}

type SimulatorStatusResp struct {
	Artifact        string `json:"artifact"`
	ArtifactPath    string `json:"artifact_path,omitempty"`
	ArtifactSHA256  string `json:"artifact_sha256,omitempty"`
	JobID           string `json:"job_id,omitempty"`
	JobState        string `json:"job_state,omitempty"`
	AttachmentState string `json:"attachment_state"`
	AttachPort      int    `json:"attach_port,omitempty"`
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	Warning         string `json:"warning,omitempty"`
	BSODDetected    bool   `json:"bsod_detected,omitempty"`
}

type ExecResult struct {
	JobID           string `json:"job_id,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	State           string `json:"state,omitempty"`
	Warning         string `json:"warning,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	TimedOut        bool   `json:"timed_out"`
	Error           string `json:"error,omitempty"`
}

type FileDownloadResult struct {
	RemotePath string `json:"remote_path"`
	LocalPath  string `json:"local_path"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

type DebuggeeDeviceInfo struct {
	InstanceID        string   `json:"instance_id,omitempty"`
	DeviceDescription string   `json:"device_description,omitempty"`
	ClassName         string   `json:"class_name,omitempty"`
	ClassGUID         string   `json:"class_guid,omitempty"`
	ManufacturerName  string   `json:"manufacturer_name,omitempty"`
	Status            string   `json:"status,omitempty"`
	DriverName        string   `json:"driver_name,omitempty"`
	HardwareIDs       []string `json:"hardware_ids,omitempty"`
	CompatibleIDs     []string `json:"compatible_ids,omitempty"`
}

type DebuggeeInterfaceInfo struct {
	InterfacePath        string `json:"interface_path,omitempty"`
	InterfaceDescription string `json:"interface_description,omitempty"`
	InterfaceClassGUID   string `json:"interface_class_guid,omitempty"`
	ReferenceString      string `json:"reference_string,omitempty"`
	DeviceInstanceID     string `json:"device_instance_id,omitempty"`
	InterfaceStatus      string `json:"interface_status,omitempty"`
}

type DriverPackageInstallResult struct {
	RemoteDir     string           `json:"remote_dir"`
	RemoteINFPath string           `json:"remote_inf_path"`
	UploadedFiles []FileUploadResp `json:"uploaded_files"`
	Stdout        string           `json:"stdout,omitempty"`
	Stderr        string           `json:"stderr,omitempty"`
	Installed     bool             `json:"installed"`
}

// VMResetResp reports a portal-driven VM lifecycle action. Reconciliation
// records which readiness assertions the reset actually established; a
// reachable service alone is not a reconciled lab.
type VMResetResp struct {
	VM             string           `json:"vm"`
	Action         string           `json:"action"`
	Snapshot       string           `json:"snapshot,omitempty"`
	Status         FullStatus       `json:"status"`
	Reconciliation *ReconcileReport `json:"reconciliation,omitempty"`
}

// LabRestoreResp reports a full lab restore (both VMs restored + rebooted).
type LabRestoreResp struct {
	Debugger       string           `json:"debugger_vm"`
	Debuggee       string           `json:"debuggee_vm"`
	Status         FullStatus       `json:"status"`
	Reconciliation *ReconcileReport `json:"reconciliation,omitempty"`
}

// --- Smoke test ---

// SmokeTest verifies all services are reachable and properly configured.
// Returns nil on success, or a descriptive error on failure.
func (o *Orchestrator) SmokeTest(ctx context.Context) error {
	var errs []string
	check := func(name string, err error) {
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}

	if err := o.preSmokeReset(ctx); err != nil {
		check("pre-smoke reset", err)
	}

	// 1. Debugger WinExecutor
	if o.Debugger == nil {
		errs = append(errs, "debugger WinExecutor: not configured")
	} else {
		_, err := o.Debugger.Health(ctx)
		check("debugger WinExecutor", err)
	}

	// 2. Debuggee WinExecutor
	if o.Debuggee == nil {
		errs = append(errs, "debuggee WinExecutor: not configured")
	} else {
		_, err := o.Debuggee.Health(ctx)
		check("debuggee WinExecutor", err)
	}

	// 3. WinDBGRemote
	if o.WinDBG == nil {
		errs = append(errs, "WinDBGRemote: not configured")
	} else {
		_, err := o.WinDBG.Health(ctx)
		check("WinDBGRemote", err)
	}

	// 4. Check usbip.exe exists on debuggee (run --help to verify it's executable)
	if o.Debuggee != nil {
		_, err := o.runSyncOnClient(ctx, o.Debuggee, []string{o.USBipExe, "--help"}, 10000)
		check("usbip.exe on debuggee", err)
	}

	// 5. Check WinDBG session can start (attach + detach)
	if o.WinDBG != nil {
		st, err := o.WinDBG.TargetStatus(ctx)
		if err != nil {
			check("WinDBG session", err)
		} else {
			log.Printf("smoke: windbg session_state=%s target_state=%s", st.SessionState, st.TargetState)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("smoke test failed:\n  %s", strings.Join(errs, "\n  "))
	}
	log.Printf("smoke test passed")
	return nil
}

func (o *Orchestrator) preSmokeReset(ctx context.Context) error {
	if o.Debuggee == nil {
		return nil
	}

	deadline := time.Now().Add(preSmokeResetWait)
	var lastErr error
	for {
		lastErr = o.runDebuggeeResetPhases(ctx, "pre-smoke", preSmokeResetTimeout)
		if lastErr == nil {
			break
		}
		if errors.Is(lastErr, context.DeadlineExceeded) || errors.Is(lastErr, context.Canceled) {
			log.Printf("warning: debuggee WinExecutor reset timed out after %s before smoke test — continuing with best-effort smoke checks: %v", preSmokeResetTimeout, lastErr)
			return nil
		}
		if time.Now().After(deadline) {
			log.Printf("warning: debuggee WinExecutor reset did not succeed within %s before smoke test — continuing with best-effort smoke checks: %v", preSmokeResetWait, lastErr)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(preSmokeSettleWait):
	}
	return nil
}

func (o *Orchestrator) runDebuggeeResetPhases(ctx context.Context, label string, timeout time.Duration) error {
	if o.Debuggee == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = time.Minute
	}

	phase1Req := &ProcessResetReq{
		KillAllJobs:      true,
		KillPathPrefixes: o.trackedDebuggeeJobImagePaths(),
	}
	phase1Start := time.Now()
	phase1Ctx, cancel := context.WithTimeout(ctx, timeout)
	_, err := o.Debuggee.ProcessReset(phase1Ctx, phase1Req)
	cancel()
	phase1Elapsed := time.Since(phase1Start).Round(time.Millisecond)
	if err != nil {
		return fmt.Errorf("phase 1/2 job cleanup failed after %s: %w", phase1Elapsed, err)
	}
	log.Printf("%s: debuggee reset phase 1/2 (kill jobs/processes) completed in %s", label, phase1Elapsed)

	cleanupCommands := o.debuggeeResetCleanupCommands()
	if len(cleanupCommands) == 0 {
		log.Printf("%s: debuggee reset phase 2/2 (cleanup commands) skipped because no commands are configured", label)
		return nil
	}

	phase2Start := time.Now()
	phase2Ctx, cancel := context.WithTimeout(ctx, timeout)
	_, err = o.Debuggee.ProcessReset(phase2Ctx, &ProcessResetReq{CleanupCommands: cleanupCommands})
	cancel()
	phase2Elapsed := time.Since(phase2Start).Round(time.Millisecond)
	if err != nil {
		return fmt.Errorf("phase 2/2 cleanup commands failed after %s: %w", phase2Elapsed, err)
	}
	log.Printf("%s: debuggee reset phase 2/2 (cleanup commands) completed in %s", label, phase2Elapsed)
	return nil
}

func (o *Orchestrator) InitializeOptionalTools(context.Context) {}

// Reset re-runs startup reconciliation so the daemon can be brought back to a
// known-good state between driver analyses without paying the full smoke-test
// cost on every driver. Startup-time smoke testing still happens when the
// daemon first starts.
func (o *Orchestrator) Reset(ctx context.Context) (*FullStatus, error) {
	if err := o.InitializeStartup(ctx, false); err != nil {
		return nil, err
	}
	return o.GetDebuggeeStatus(ctx)
}

// RestoreLab restores both lab VMs to their configured snapshots, powers
// them back on, waits for the debugger-side services to come back, then runs the
// normal startup reconciliation + smoke test sequence.
func (o *Orchestrator) RestoreLab(ctx context.Context) (*LabRestoreResp, error) {
	return o.restoreLab(ctx, nil)
}

func (o *Orchestrator) restoreLab(ctx context.Context, phase func(string)) (*LabRestoreResp, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_RESTORE_UNAVAILABLE: vm-manager is not configured")
	}
	debuggerVM := o.Portal.DebuggerVM()
	debuggeeVM := o.Portal.DebuggeeVM()

	log.Printf("restore: restoring configured VM snapshots")
	// Restore the debuggee first: it may currently be stopped at a boot
	// breakpoint holding the debugger session, and restoring the debugger
	// snapshot before the debuggee would leave a half-reset lab if it fails.
	noteVMOperationPhase(phase, "restore-debuggee")
	if err := o.restoreAndBootVM(ctx, debuggeeVM, o.Portal.DebuggeeSnapshot()); err != nil {
		return nil, fmt.Errorf("VM_RESTORE_FAILED: debuggee: %w", err)
	}
	noteVMOperationPhase(phase, "restore-debugger")
	if err := o.restoreAndBootVM(ctx, debuggerVM, o.Portal.DebuggerSnapshot()); err != nil {
		return nil, fmt.Errorf("VM_RESTORE_FAILED: debugger: %w", err)
	}

	noteVMOperationPhase(phase, "reconcile")
	status, report, err := o.reconcileAfterVMRestore(ctx)
	if err != nil {
		return nil, err
	}
	return &LabRestoreResp{Debugger: debuggerVM, Debuggee: debuggeeVM, Status: *status, Reconciliation: report}, nil
}

// VMRestoreDebugger restores + reboots only the debugger VM and reconciles.
func (o *Orchestrator) VMRestoreDebugger(ctx context.Context) (*VMResetResp, error) {
	return o.vmRestoreOne(ctx, "debugger")
}

// VMRestoreDebuggee restores + reboots only the debuggee VM and reconciles.
func (o *Orchestrator) VMRestoreDebuggee(ctx context.Context) (*VMResetResp, error) {
	return o.vmRestoreOne(ctx, "debuggee")
}

func (o *Orchestrator) vmRestoreOne(ctx context.Context, role string) (*VMResetResp, error) {
	return o.vmRestoreOneWithPhase(ctx, role, nil)
}

func (o *Orchestrator) vmRestoreOneWithPhase(ctx context.Context, role string, phase func(string)) (*VMResetResp, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_RESTORE_UNAVAILABLE: vm-manager is not configured")
	}
	name, snap := o.vmForRole(role)
	return o.vmRestoreSnapshotWithPhase(ctx, role, name, snap, phase)
}

// VMRestoreSnapshot restores an explicitly selected snapshot on one configured
// lab machine, boots it if necessary, and performs the same reconciliation as
// the configured-snapshot restore operations.
func (o *Orchestrator) VMRestoreSnapshot(ctx context.Context, machine Machine, snapshot string) (*VMResetResp, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_RESTORE_UNAVAILABLE: vm-manager is not configured")
	}
	var role string
	switch machine {
	case MachineDebugger:
		role = "debugger"
	case MachineDebuggee:
		role = "debuggee"
	default:
		return nil, fmt.Errorf("INVALID_MACHINE: snapshot restore requires debugger or debuggee")
	}
	name, _ := o.vmForRole(role)
	return o.vmRestoreSnapshotWithPhase(ctx, role, name, snapshot, nil)
}

func (o *Orchestrator) vmRestoreSnapshotWithPhase(ctx context.Context, role, name, snapshot string, phase func(string)) (*VMResetResp, error) {
	log.Printf("restore %s: restoring snapshot %q on %q", role, snapshot, name)
	noteVMOperationPhase(phase, "restore-"+role)
	err := o.restoreAndBootVM(ctx, name, snapshot)
	if err != nil {
		return nil, fmt.Errorf("VM_RESTORE_FAILED: %s: %w", role, err)
	}
	noteVMOperationPhase(phase, "reconcile")
	status, report, err := o.reconcileAfterVMRestore(ctx)
	if err != nil {
		return nil, err
	}
	return &VMResetResp{VM: name, Action: VMActionRestore, Snapshot: snapshot, Status: *status, Reconciliation: report}, nil
}

// VMResetDebugger reboots the debugger VM (no snapshot restore) and reconciles.
func (o *Orchestrator) VMResetDebugger(ctx context.Context) (*VMResetResp, error) {
	return o.vmResetOne(ctx, "debugger")
}

// VMResetDebuggee reboots the debuggee VM (no snapshot restore) and reconciles.
func (o *Orchestrator) VMResetDebuggee(ctx context.Context) (*VMResetResp, error) {
	return o.vmResetOne(ctx, "debuggee")
}

func (o *Orchestrator) vmResetOne(ctx context.Context, role string) (*VMResetResp, error) {
	return o.vmResetOneWithPhase(ctx, role, nil)
}

func (o *Orchestrator) vmResetOneWithPhase(ctx context.Context, role string, phase func(string)) (*VMResetResp, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_RESET_UNAVAILABLE: vm-manager is not configured")
	}
	name, _ := o.vmForRole(role)
	log.Printf("reset %s: rebooting %q via vm-manager", role, name)
	noteVMOperationPhase(phase, "reset-"+role)
	if err := o.Portal.ResetVM(ctx, name); err != nil {
		return nil, fmt.Errorf("VM_RESET_FAILED: %s: %w", role, err)
	}
	noteVMOperationPhase(phase, "reconcile")
	status, report, err := o.reconcileAfterVMRestore(ctx)
	if err != nil {
		return nil, err
	}
	return &VMResetResp{VM: name, Action: VMActionReset, Status: *status, Reconciliation: report}, nil
}

func noteVMOperationPhase(note func(string), phase string) {
	if note != nil {
		note(phase)
	}
}

// vmForRole maps an orchestrator role to its configured VM and snapshot.
func (o *Orchestrator) vmForRole(role string) (string, string) {
	if role == "debugger" {
		return o.Portal.DebuggerVM(), o.Portal.DebuggerSnapshot()
	}
	return o.Portal.DebuggeeVM(), o.Portal.DebuggeeSnapshot()
}

// restoreAndBootVM restores a snapshot then ensures the VM is powered on. A
// StartVM failure is non-fatal (the VM may already be running after restore);
// the subsequent service health wait is the real readiness gate.
func (o *Orchestrator) restoreAndBootVM(ctx context.Context, name, snapshot string) error {
	if err := o.Portal.RestoreSnapshot(ctx, name, snapshot); err != nil {
		return err
	}
	if err := o.Portal.StartVM(ctx, name); err != nil {
		log.Printf("restore: StartVM(%s) reported %v (continuing; health wait is authoritative)", name, err)
	}
	return nil
}

// --- Core operations ---

// GetDebuggeeStatus returns the full orchestrator status.
func (o *Orchestrator) GetDebuggeeStatus(ctx context.Context) (*FullStatus, error) {
	status := &FullStatus{}

	var debuggerStatus *DebuggerStatus
	if o.WinDBG != nil {
		ds, err := o.WinDBG.TargetStatus(ctx)
		if err != nil {
			log.Printf("windbg status error: %v", err)
			status.Debuggee.State = "unknown"
			status.Debuggee.Hint = "cannot reach WinDBGRemote; check that it is running"
		} else {
			debuggerStatus = ds
			status.Debuggee.State = ds.TargetState
			status.Debuggee.SessionState = ds.SessionState
			status.Debuggee.TargetReachable = ds.TargetReachable
			status.Debuggee.LastEvent = ds.LastEvent
			status.Debuggee.StopReason = ds.LastStopReason
			if ds.SessionState != "attached" {
				status.Debuggee.Hint = "debugger session is recovering; check dbg_status again before resuming or issuing commands"
			} else if ds.TargetState == "stopped" {
				status.Debuggee.Hint = "debuggee is paused in the kernel debugger; WinExecutor on the debuggee is unreachable while stopped. Use dbg_resume to resume."
				if isKDNETBreakpointNoise(ds) {
					status.Debuggee.Hint += " The event resembles a kdnic/KDNET 0x80000003 transport breakpoint, not a bugcheck; inspect it before deciding whether to resume."
				}
			}
		}
	} else {
		status.Debuggee.State = "unknown"
		status.Debuggee.Hint = "WinDBGRemote is not configured"
	}

	// Simulator.
	if o.simArtifactPath != "" {
		status.Simulator.Artifact = "uploaded"
	} else {
		status.Simulator.Artifact = "missing"
	}
	if o.simAttached {
		status.Simulator.AttachmentState = "attached"
	} else {
		status.Simulator.AttachmentState = "detached"
	}
	if o.simJobID != "" && o.Debugger != nil {
		js, err := o.Debugger.ProcessStatus(ctx, o.simJobID)
		if err != nil {
			status.Simulator.JobState = "unknown"
		} else {
			status.Simulator.JobState = js.State
		}
	}
	// Warn about stale attachment state after a debuggee reboot or prolonged stop.
	if o.simAttached && debuggerStatus != nil && debuggerStatus.TargetState == "stopped" {
		status.Simulator.Warning = "USB/IP attachment may be stale; the debuggee is stopped and the USB/IP connection may have timed out due to inactivity. A re-attach may be needed after resuming."
	}

	// Asynchronous debuggee jobs started with vm_exec_async_run.
	status.ExecJobs = o.debuggeeExecJobStatus(ctx, debuggerStatus)

	return status, nil
}

// DbgStatusResp is the always-on dbg_status view: debugger/target state plus
// the asynchronous debuggee jobs.
type DbgStatusResp struct {
	Debuggee DebuggeeState `json:"debuggee"`
	ExecJobs []ExecJobInfo `json:"exec_jobs"`
}

// GetDbgStatus returns the target state and debuggee job state, without the
// simulator.
func (o *Orchestrator) GetDbgStatus(ctx context.Context) (*DbgStatusResp, error) {
	full, err := o.GetDebuggeeStatus(ctx)
	if err != nil {
		return nil, err
	}
	return &DbgStatusResp{Debuggee: full.Debuggee, ExecJobs: full.ExecJobs}, nil
}

// UsbStatusResp is the --usb usb_status view: target + debuggee jobs + full
// simulator status (including the simulator's captured stdout/stderr).
type UsbStatusResp struct {
	Debuggee  DebuggeeState        `json:"debuggee"`
	ExecJobs  []ExecJobInfo        `json:"exec_jobs"`
	Simulator *SimulatorStatusResp `json:"simulator"`
}

// GetUsbStatus returns the target/job state plus the full simulator status.
func (o *Orchestrator) GetUsbStatus(ctx context.Context) (*UsbStatusResp, error) {
	full, err := o.GetDebuggeeStatus(ctx)
	if err != nil {
		return nil, err
	}
	sim, err := o.SimulatorStatus(ctx)
	if err != nil {
		return nil, err
	}
	return &UsbStatusResp{Debuggee: full.Debuggee, ExecJobs: full.ExecJobs, Simulator: sim}, nil
}

// DebuggeeResume resumes the debuggee. With waitMs <= 0 it resumes and returns
// immediately (idempotent). With waitMs > 0 it resumes, then blocks until the
// target next stops (breakpoint/exception/bugcheck) or the wait window elapses,
// classifying the stop. It folds the former debuggee_start + debuggee_continue.
func (o *Orchestrator) DebuggeeResume(ctx context.Context, waitMs int) (*ResumeResp, error) {
	if waitMs > 0 {
		return o.resumeAndWait(ctx, waitMs)
	}
	st, err := o.resumeImmediate(ctx)
	if err != nil {
		return nil, err
	}
	return o.resumeRespFromStatus(ctx, st), nil
}

// resumeRespFromStatus builds a ResumeResp from a post-resume target status for
// the non-blocking (waitMs <= 0) path.
func (o *Orchestrator) resumeRespFromStatus(ctx context.Context, st *DebuggerStatus) *ResumeResp {
	resp := &ResumeResp{
		TargetState: st.TargetState,
		StopReason:  st.LastStopReason,
		LastEvent:   strings.TrimSpace(st.LastEvent),
		Warning:     st.Warning,
	}
	if st.TargetState == "stopped" {
		resp.Stopped = true
		if st.LastStopReason == "bugcheck" {
			resp.BSODDetected = true
			resp.BugcheckCode = o.fetchBugcheckCode(ctx)
		}
	}
	return resp
}

// preflightDebuggeeVMRunning fails fast when vm-manager does not report the
// configured debuggee VM as RUNNING. The post-resume reconciliation reaches
// the guest through a vm-manager proxy route, so for a stopped or unknown VM
// it can never succeed: waiting out its window only turns a misconfiguration
// (typically debuggee_vm pointing at a different machine than the one the
// WinDBG session is attached to) into a long silent delay followed by a
// warning on a zero exit. A vm-manager outage is deliberately not an error
// here: the kernel resume itself does not depend on it, and the reconcile
// already reports what it could not reach.
func (o *Orchestrator) preflightDebuggeeVMRunning(ctx context.Context) error {
	if o.Portal == nil {
		return nil
	}
	name := o.Portal.DebuggeeVM()
	if name == "" {
		return nil
	}
	vms, err := o.Portal.ListVMs(ctx)
	if err != nil {
		log.Printf("warning: skipping debuggee VM preflight: vm-manager unreachable: %v", err)
		return nil
	}
	for _, vm := range vms {
		if vm.Name != name {
			continue
		}
		if vm.Status == "RUNNING" {
			return nil
		}
		return fmt.Errorf("DEBUGGEE_VM_NOT_RUNNING: vm-manager reports debuggee VM %q as %s with no IP; the WinDBG session may be attached to a different machine — fix debuggee_vm in the config or start the VM", name, strings.ToLower(vm.Status))
	}
	return fmt.Errorf("DEBUGGEE_VM_NOT_RUNNING: vm-manager does not know a debuggee VM %q; the WinDBG session may be attached to a different machine — fix debuggee_vm in the config", name)
}

// resumeImmediate resumes the debuggee (idempotent) and returns once the target
// is confirmed running or stopped at a boot break.
func (o *Orchestrator) resumeImmediate(ctx context.Context) (*DebuggerStatus, error) {
	o.dbgMu.Lock()

	if o.WinDBG == nil {
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}

	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	wasStoppedByUs := o.stoppedByUs
	previousStopReason := st.LastStopReason
	if st.SessionState != "attached" {
		o.dbgMu.Unlock()
		return nil, debuggerSessionNotReadyError(st, "resume")
	}
	if st.TargetState == "running" {
		o.stoppedByUs = false
		o.dbgMu.Unlock()
		return st, nil
	}

	o.stoppedByUs = false
	if err := o.preflightDebuggeeVMRunning(ctx); err != nil {
		o.dbgMu.Unlock()
		return nil, err
	}
	if _, err = o.WinDBG.TargetResume(ctx, &TimeoutReq{TimeoutMs: 10000}); err != nil {
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_RESUME_FAILED: %w", err)
	}

	st, err = o.verifyDebuggeeStateAfterResume(ctx, debuggeeStartVerifyWindow)
	if err != nil {
		o.dbgMu.Unlock()
		return nil, err
	}
	o.dbgMu.Unlock()

	// A resume can trigger a (re)boot, after a bugcheck or when the guest was
	// stopped across a reboot, during which the kernel raises its own boot-time
	// break instructions. dbgeng-rest never auto-resumes those, so ride
	// through them here; real breakpoints, bugchecks, and user interrupts still
	// surface because isBootBreak excludes them.
	if isBootBreak(st) {
		st, err = o.rideThroughBootBreaks(ctx, st)
		if err != nil {
			return nil, err
		}
	}

	if previousStopReason == "bugcheck" {
		if st.TargetState == "running" {
			st.Warning = "the debuggee previously bugchecked and may stop again during reboot before the OS is fully up"
		} else {
			st.Warning = "the debuggee previously bugchecked and stopped again during reboot; it may need another resume after boot-time debugger breaks"
		}
	}

	if st.TargetState == "running" && !wasStoppedByUs {
		if err := o.reconcileDebuggeeAfterExternalResume(ctx); err != nil {
			msg := fmt.Sprintf("debuggee resumed, but WinExecutor is not reachable yet; guest-side cleanup is deferred until the OS is running: %v", err)
			log.Printf("warning: %s", msg)
			if st.Warning == "" {
				st.Warning = msg
			}
		}
	}
	return st, nil
}

// InitializeStartup ensures the WinDBG session is attached, clears any stale
// breakpoints, and leaves the debuggee running before MCP starts serving tools.
//
// afterReboot must be set when the debuggee was just power-cycled (a portal
// reset or snapshot restore). In that case the WinDBG session's target status
// is momentarily unreliable: the KDNET transport drops and reconnects, the
// pre-reset "running" lingers stale, and the guest stops at boot-time debugger
// breaks, so we first drive the target through the reboot before the normal
// session/WinExecutor reconciliation reads its state.
func (o *Orchestrator) InitializeStartup(ctx context.Context, afterReboot bool) error {
	return o.initializeStartup(ctx, afterReboot, nil)
}

// initializeStartup is InitializeStartup with the optional VM-reset operation
// that owns it. op is nil for ordinary daemon startup; when it is set, the
// phases below record their stage evidence and readiness assertions on it.
func (o *Orchestrator) initializeStartup(ctx context.Context, afterReboot bool, op *reconcileOperation) error {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()

	if o.WinDBG == nil {
		return fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}

	// 0. After a known reboot, drive the target through the reboot transients
	// (unresponsive/disconnected) and boot-time debugger breaks until the guest
	// is back, so the session reconciliation below does not act on a stale or
	// mid-reboot target status. A failed control operation ends the operation
	// here: continuing would reconcile against state we know we do not have.
	if afterReboot {
		if err := o.driveDebuggeeThroughReboot(ctx, op); err != nil {
			return err
		}
	}

	// 1. Clean debugger-side simulator processes. Do not kill every
	// WinExecutor job here: in live development, windbgremote itself may have
	// been launched via WinExecutor, and killing that job takes down the
	// debugger service before we can reset it.
	if o.Debugger != nil {
		start := time.Now()
		resetCtx, cancel := context.WithTimeout(ctx, startupDebuggerResetTimeout)
		_, err := o.Debugger.ProcessReset(resetCtx, &ProcessResetReq{
			KillPathPrefixes: nonEmptyStrings(o.SimulatorDir),
		})
		cancel()
		if err != nil {
			// This is WinExecutor, not the debugger helper: an expired bounded
			// request here means the service did not answer, not that a
			// debugger worker is stuck.
			code := ErrCodeDebuggerResetFailed
			if errors.Is(err, context.DeadlineExceeded) {
				code = ErrCodeDebuggerServiceUnreachable
			}
			op.notePhase(phaseDebuggerProcessCln, start, outcomeFailed, err.Error())
			return op.fail(code, componentDebuggerService, phaseDebuggerProcessCln,
				fmt.Sprintf("could not reset debugger WinExecutor state within %s", startupDebuggerResetTimeout), err, nil)
		}
		op.notePhase(phaseDebuggerProcessCln, start, outcomeOK, "")
	}

	// 2. Reset WinDBGRemote: restarts the managed debugger session and resumes the target.
	//    This must happen BEFORE the debuggee reset because the debuggee may be
	//    stopped at a boot breakpoint, making its WinExecutor unreachable.
	sessionStart := time.Now()
	st, err := o.initializeWinDBGStartup(ctx, op)
	if err != nil {
		op.notePhase(phaseDebuggerSession, sessionStart, outcomeFailed, err.Error())
		return err
	}
	op.notePhase(phaseDebuggerSession, sessionStart, outcomeOK, formatDebuggerStatus(st))
	op.noteDebuggerReady(st)

	// 3. Reset debuggee WinExecutor. After the WinDBG reset the target is running,
	//    but the debuggee OS may still be booting. Poll until WinExecutor comes
	//    back online, then perform one cleanup reset. If that reset itself is
	//    slow, skip it and let the first real operation clean up stale state.
	//    A skipped cleanup is recorded: the operation must not look fully
	//    reconciled when a phase was only best-effort.
	if o.Debuggee != nil {
		log.Printf("startup: debugger session is ready; waiting for debuggee WinExecutor to come back after boot")
		cleanupStart := time.Now()
		deadline := time.Now().Add(startupDebuggeeResetWait)
		var lastErr error
		for {
			if time.Now().After(deadline) {
				reason := fmt.Sprintf("debuggee WinExecutor did not become reachable within %s after resume: %v", startupDebuggeeResetWait, lastErr)
				log.Printf("warning: %s — skipping reset (stale jobs will be cleaned up on first operation)", reason)
				op.noteCleanupSkipped(cleanupStart, reason)
				break
			}

			healthCtx, cancel := context.WithTimeout(ctx, startupDebuggeeResetTimeout)
			_, lastErr = o.Debuggee.Health(healthCtx)
			cancel()
			if lastErr == nil {
				log.Printf("startup: debuggee WinExecutor is reachable; running cleanup reset phases")
				lastErr = o.runDebuggeeResetPhases(ctx, "startup", startupDebuggeeResetTimeout)
				if lastErr == nil {
					log.Printf("startup: debuggee WinExecutor cleanup reset completed")
					op.noteCleanupDone(cleanupStart)
					break
				}
				var reason string
				if errors.Is(lastErr, context.DeadlineExceeded) || errors.Is(lastErr, context.Canceled) {
					reason = fmt.Sprintf("debuggee WinExecutor reset timed out after %s: %v", startupDebuggeeResetTimeout, lastErr)
				} else {
					reason = fmt.Sprintf("debuggee WinExecutor reset failed after it became reachable: %v", lastErr)
				}
				log.Printf("warning: %s — skipping reset (stale jobs will be cleaned up on first operation)", reason)
				op.noteCleanupSkipped(cleanupStart, reason)
				break
			}

			if werr := op.wait(ctx, startupDebuggeePollInterval); werr != nil {
				if callerErr := op.callerErr(); callerErr != nil {
					return callerErr
				}
				if op == nil {
					return werr
				}
				// The cleanup is optional, but a phase that did not run is
				// recorded as skipped rather than left looking reconciled. A
				// spent operation budget is reported by the next phase.
				op.noteCleanupSkipped(cleanupStart, fmt.Sprintf("the startup phase budget expired before the debuggee WinExecutor answered: %v", werr))
				break
			}
		}
	}

	// The reset invalidates every recorded guest-side fact, including our own
	// record of who stopped the target. See the VM-reset stop policy in
	// ensureStartupDebuggerRunning: ownership is diagnostic, never a licence to
	// leave the target stopped.
	o.stoppedByUs = false
	o.simJobID = ""
	o.simAttached = false
	o.simAttachPort = 0
	o.clearDebuggeeJobs()
	return nil
}

// driveDebuggeeThroughReboot keeps the kernel target moving after a power-cycle
// until the debuggee's own WinExecutor answers (the definitive "the OS booted"
// signal) or the window elapses. It rides through boot-time debugger breaks and
// tolerates the transient unresponsive/disconnected states the reset produces,
// re-attaching once if the transport dropped.
//
// This exists because a portal reset keeps the debugger's WinDBG session
// "attached", so the reconciliation would otherwise trust a target status read
// microseconds after the reset: either the stale pre-reset "running" (skipping
// the boot-break ride-through and wedging the guest) or a transient
// "unresponsive" (failing outright). Whether it caught one or the other was a
// race; driving the reboot deterministically removes it.
//
// It is bounded and reporting, not best-effort: a failed attach, a failed
// boot-break resume, a typed worker failure, or an expired window ends
// reconciliation with the component and cause named. Discarding those errors is
// what let a stale, stopped session reach normal startup with most of the
// caller's budget already spent. Nothing here restarts the helper or retries a
// control request whose outcome is unknown.
func (o *Orchestrator) driveDebuggeeThroughReboot(ctx context.Context, op *reconcileOperation) error {
	window := startupDebuggeeResetWait
	pollInterval := startupDebuggeePollInterval
	start := time.Now()
	deadline := start.Add(window)

	rideCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	if o.Debuggee == nil {
		// Without the debuggee's own WinExecutor there is no signal that the
		// guest came back, so there is nothing to ride through and nothing to
		// assert. Say so instead of waiting out the window.
		return op.fail(ErrCodeDebuggeeUnreachable, componentDebuggeeService, phaseRebootRideThrough,
			"is not configured, so the reboot cannot be observed", nil, nil)
	}

	var (
		lastHealthErr error
		lastStatus    *DebuggerStatus
		attachTried   bool
		resumes       int
	)

	fail := func(code, component, message string, cause error, st *DebuggerStatus) error {
		op.noteBootBreakResumes(resumes)
		err := op.fail(code, component, phaseRebootRideThrough, message, cause, st)
		op.notePhase(phaseRebootRideThrough, start, outcomeFailed, err.Error())
		return err
	}

	for {
		// Definitive signal that the guest OS is back up.
		healthCtx, c := context.WithTimeout(rideCtx, reconcileProbeTimeout)
		_, healthErr := o.Debuggee.Health(healthCtx)
		c()
		if healthErr == nil {
			op.noteBootBreakResumes(resumes)
			op.notePhase(phaseRebootRideThrough, start, outcomeOK,
				fmt.Sprintf("debuggee WinExecutor answered; boot_break_resumes=%d attach_attempted=%t", resumes, attachTried))
			return nil
		}
		lastHealthErr = healthErr

		if o.WinDBG != nil {
			statusCtx, c := context.WithTimeout(rideCtx, reconcileProbeTimeout)
			st, err := o.WinDBG.TargetStatus(statusCtx)
			c()
			switch {
			case err != nil:
				if callerErr := op.callerErr(); callerErr != nil {
					return callerErr
				}
				// A typed worker failure is a known debugger-control failure,
				// not a reboot transient: stop here with the cause preserved.
				if isTypedWorkerFailure(err) {
					return fail(ErrCodeDebuggerWorkerUnresponsive, componentWinDBGRemote,
						"target status failed inside the worker containment boundary during the reboot ride-through", err, lastStatus)
				}
				// Transport errors and expired bounded reads are expected while
				// the guest is rebooting; keep polling until the window ends.
			case st != nil:
				lastStatus = st
				switch {
				case st.SessionState == "disconnected" || st.SessionState == "detached" || st.SessionState == "failed":
					// The reboot dropped the KDNET transport; re-establish it
					// once. A repeated automatic attach would be exactly the
					// implicit recovery this path must not perform.
					if attachTried {
						break
					}
					attachTried = true
					attachCtx, ac := context.WithTimeout(rideCtx, startupWinDBGStartTimeout)
					attached, aerr := o.WinDBG.Attach(attachCtx)
					ac()
					if aerr != nil {
						return fail(classifyControlFailure(aerr, ErrCodeDebuggerSessionNotReady), componentWinDBGRemote,
							"re-attaching the debugger session after the reboot failed", aerr, st)
					}
					if attached != nil {
						lastStatus = attached
					}
				case st.TargetState == "stopped" && st.LastStopReason == "bugcheck":
					// A crash during the reboot ride-through is a finding, not
					// something to ride through: resuming it would destroy the
					// evidence and reboot the guest again.
					return fail(ErrCodeDebuggerTargetNotRunning, componentWinDBGRemote,
						"the debuggee bugchecked while rebooting", nil, st)
				case st.TargetState == "stopped":
					// Release the stop. A rebooting guest is stopped only by
					// artifacts of the reboot itself: the kernel's boot-time
					// break, the break-in the engine issues to reacquire the
					// dropped session, the one windbgremote spends verifying a
					// recovered session. Nothing else is going to resume
					// them. Riding through only the boot break leaves the guest
					// frozen at a "user break-in" for the whole window while
					// this loop waits for a WinExecutor that could never
					// answer. A real bugcheck is
					// excluded above. Each observed stop is resumed once; a
					// failed resume is never re-issued.
					if resumes >= bootBreakResumeLimit {
						return fail(ErrCodeDebuggerTargetNotRunning, componentWinDBGRemote,
							fmt.Sprintf("target kept stopping after %d resumes (last reason %q)", resumes, st.LastStopReason), nil, st)
					}
					resumes++
					resumeCtx, rc := context.WithTimeout(rideCtx, reconcileControlTimeout)
					resumed, rerr := o.WinDBG.TargetResume(resumeCtx, &TimeoutReq{TimeoutMs: int(reconcileControlTimeout / time.Millisecond)})
					rc()
					if rerr != nil {
						return fail(classifyControlFailure(rerr, ErrCodeDebuggerTargetNotRunning), componentWinDBGRemote,
							fmt.Sprintf("resuming the %q stop after the reboot failed", st.LastStopReason), rerr, st)
					}
					if resumed != nil {
						lastStatus = resumed
					}
					// "unresponsive"/"unknown"/stale "running": nothing to do but wait.
				}
			}
		}

		if time.Now().After(deadline) {
			return fail(ErrCodeDebuggeeUnreachable, componentDebuggeeService,
				fmt.Sprintf("debuggee did not report a live WinExecutor within %s after the reboot", window),
				lastHealthErr, lastStatus)
		}
		if werr := op.wait(rideCtx, pollInterval); werr != nil {
			if callerErr := op.callerErr(); callerErr != nil {
				return callerErr
			}
			return fail(ErrCodeDebuggeeUnreachable, componentDebuggeeService,
				fmt.Sprintf("debuggee did not report a live WinExecutor within %s after the reboot", window),
				lastHealthErr, lastStatus)
		}
	}
}

func (o *Orchestrator) initializeWinDBGStartup(ctx context.Context, op *reconcileOperation) (*DebuggerStatus, error) {
	if st, needsStart := o.startupDebuggerNeedsAttach(ctx); needsStart {
		log.Printf("startup: WinDBGRemote is session=%s target=%s; attaching before reset", st.SessionState, st.TargetState)
		startBegin := time.Now()
		startCtx, cancel := context.WithTimeout(ctx, startupWinDBGStartTimeout)
		started, err := o.WinDBG.Attach(startCtx)
		cancel()
		log.Printf("startup: WinDBGRemote attach attempt finished in %s", time.Since(startBegin).Round(time.Millisecond))

		if err != nil {
			log.Printf("warning: WinDBGRemote attach failed during startup, waiting for the session to settle before reset: %v", err)
			if recovered, waitErr := o.waitForStartupDebuggerReady(ctx, op, nil, startupWinDBGSettleWait); waitErr == nil {
				log.Printf("warning: startup recovered while waiting for WinDBGRemote after session-start failure")
				started = recovered
			} else {
				return nil, op.fail(classifyControlFailure(err, ErrCodeDebuggerSessionNotReady), componentWinDBGRemote, phaseDebuggerSession,
					"the debugger session start failed during startup reconciliation"+o.startupDebuggerDiagnostics(ctx), err, nil)
			}
		}
		ready, err := o.waitForStartupDebuggerReady(ctx, op, started, startupWinDBGSettleWait)
		if err != nil {
			return nil, err
		}
		return ready, nil
	} else if st != nil && st.SessionState == "attached" {
		log.Printf("startup: WinDBGRemote is already ready target=%s; preserving existing debugger session", st.TargetState)
		return o.ensureStartupDebuggerRunning(ctx, op, st)
	}

	resetBegin := time.Now()
	attemptCtx, cancel := context.WithTimeout(ctx, startupWinDBGResetTimeout)
	st, err := o.WinDBG.DebuggerReset(attemptCtx)
	cancel()
	if err == nil {
		log.Printf("startup: WinDBGRemote reset completed in %s", time.Since(resetBegin).Round(time.Millisecond))
		if recovered, waitErr := o.waitForStartupDebuggerReady(ctx, op, st, startupWinDBGSettleWait); waitErr == nil {
			return recovered, nil
		} else {
			err = waitErr
			log.Printf("warning: WinDBGRemote reset completed but session did not settle: %v", waitErr)
		}
	} else {
		log.Printf("warning: WinDBGRemote reset failed during startup after %s, waiting for the session to settle: %v", time.Since(resetBegin).Round(time.Millisecond), err)
		if recovered, waitErr := o.waitForStartupDebuggerReady(ctx, op, nil, startupWinDBGSettleWait); waitErr == nil {
			log.Printf("warning: startup recovered while waiting for WinDBGRemote after reset failure")
			return recovered, nil
		}
	}

	var classified *ReconcileError
	if errors.As(err, &classified) {
		// The settle wait already named the component and observed state.
		return nil, err
	}
	return nil, op.fail(classifyControlFailure(err, ErrCodeDebuggerResetFailed), componentWinDBGRemote, phaseDebuggerSession,
		"the debugger reset did not leave a ready/running session"+o.startupDebuggerDiagnostics(ctx), err, nil)
}

func (o *Orchestrator) startupDebuggerNeedsAttach(ctx context.Context) (*DebuggerStatus, bool) {
	if o.WinDBG == nil {
		return nil, false
	}
	statusCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	st, err := o.WinDBG.TargetStatus(statusCtx)
	if err != nil || st == nil {
		return nil, false
	}
	switch st.SessionState {
	case "detached", "disconnected":
		return st, true
	default:
		return st, false
	}
}

// ensureStartupDebuggerRunning asserts the invariant a reconciled lab needs: an
// attached session with a running target. It issues at most one resume, then
// verifies the result. A reachable debugger service is not this assertion, and
// neither is a successful debuggee health poll.
//
// VM-reset stop policy: a reset must leave the target running. An
// orchestrator-recorded stop (stoppedByUs) is carried into the diagnostics so an
// operator can see who stopped the target, but it neither exempts the reset from
// the running-target requirement nor makes the failure a worker failure. If a
// policy that preserves an intentional stop is ever wanted, it belongs in an
// explicit API result, not in a silent "healthy" reset.
func (o *Orchestrator) ensureStartupDebuggerRunning(ctx context.Context, op *reconcileOperation, st *DebuggerStatus) (*DebuggerStatus, error) {
	if st == nil {
		return nil, op.fail(ErrCodeDebuggerSessionNotReady, componentWinDBGRemote, phaseDebuggerSession,
			"WinDBGRemote returned no status"+o.startupDebuggerDiagnostics(ctx), nil, nil)
	}
	if st.SessionState != "attached" {
		return nil, op.fail(ErrCodeDebuggerSessionNotReady, componentWinDBGRemote, phaseDebuggerSession,
			fmt.Sprintf("the session is %s after startup reconciliation", st.SessionState), nil, st)
	}
	if st.TargetState == "running" {
		return st, nil
	}
	if st.TargetState != "stopped" {
		return nil, op.fail(ErrCodeDebuggerTargetNotRunning, componentWinDBGRemote, phaseDebuggerSession,
			fmt.Sprintf("expected a running target after startup reconciliation, got %s", st.TargetState), nil, st)
	}

	op.noteStopOwnership(o.stoppedByUs)
	log.Printf("warning: the target is stopped during startup reconciliation (reason=%q recorded_by_orchestrator=%t); attempting the single permitted resume",
		st.LastStopReason, o.stoppedByUs)

	resumeStart := time.Now()
	resumeCtx, cancel := context.WithTimeout(ctx, startupWinDBGResumeTimeout)
	defer cancel()

	if _, err := o.WinDBG.TargetResume(resumeCtx, &TimeoutReq{TimeoutMs: int(startupWinDBGResumeTimeout / time.Millisecond)}); err != nil {
		op.notePhase(phaseTargetResumeStartup, resumeStart, outcomeFailed, err.Error())
		return nil, op.fail(classifyControlFailure(err, ErrCodeDebuggerTargetNotRunning), componentWinDBGRemote, phaseTargetResumeStartup,
			fmt.Sprintf("the target was stopped after startup reconciliation and the resume did not succeed within %s; its outcome is unknown and is not retried here", startupWinDBGResumeTimeout),
			err, st)
	}

	verified, err := o.verifyDebuggeeStateAfterResume(resumeCtx, debuggeeStartVerifyWindow)
	if err != nil {
		op.notePhase(phaseTargetResumeStartup, resumeStart, outcomeFailed, err.Error())
		return nil, op.fail(classifyControlFailure(err, ErrCodeDebuggerTargetNotRunning), componentWinDBGRemote, phaseTargetResumeStartup,
			"the target resume could not be verified after startup reconciliation", err, st)
	}
	if verified.TargetState != "running" {
		op.notePhase(phaseTargetResumeStartup, resumeStart, outcomeFailed, formatDebuggerStatus(verified))
		return nil, op.fail(ErrCodeDebuggerTargetNotRunning, componentWinDBGRemote, phaseTargetResumeStartup,
			fmt.Sprintf("the target remained %s after the startup resume", verified.TargetState), nil, verified)
	}
	op.notePhase(phaseTargetResumeStartup, resumeStart, outcomeOK, formatDebuggerStatus(verified))
	return verified, nil
}

func (o *Orchestrator) waitForStartupDebuggerReady(ctx context.Context, op *reconcileOperation, initial *DebuggerStatus, wait time.Duration) (*DebuggerStatus, error) {
	st := initial
	deadline := time.Now().Add(wait)

	for {
		if st != nil {
			switch st.SessionState {
			case "attached":
				if st.TargetState == "running" || st.TargetState == "stopped" {
					return o.ensureStartupDebuggerRunning(ctx, op, st)
				}
			case "failed", "disconnected":
				return nil, op.fail(ErrCodeDebuggerSessionNotReady, componentWinDBGRemote, phaseDebuggerSession,
					fmt.Sprintf("the session entered %s during startup reconciliation", st.SessionState), nil, st)
			}
		}

		if time.Now().After(deadline) {
			if st == nil {
				return nil, op.fail(ErrCodeDebuggerSessionNotReady, componentWinDBGRemote, phaseDebuggerSession,
					"WinDBGRemote returned no status during startup reconciliation"+o.startupDebuggerDiagnostics(ctx), nil, nil)
			}
			return nil, op.fail(ErrCodeDebuggerSessionNotReady, componentWinDBGRemote, phaseDebuggerSession,
				fmt.Sprintf("the session did not reach an attached state within %s of startup reconciliation", wait), nil, st)
		}

		statusCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		next, err := o.WinDBG.TargetStatus(statusCtx)
		cancel()
		if err == nil && next != nil {
			st = next
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(startupWinDBGPollInterval):
		}
	}
}

func (o *Orchestrator) startupDebuggerDiagnostics(ctx context.Context) string {
	if o.WinDBG == nil {
		return ""
	}

	diagCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	parts := make([]string, 0, 2)
	if st, err := o.WinDBG.TargetStatus(diagCtx); err == nil && st != nil {
		part := fmt.Sprintf("status session=%s target=%s", st.SessionState, st.TargetState)
		if st.LastStopReason != "" {
			part += fmt.Sprintf(" reason=%s", st.LastStopReason)
		}
		if st.LastEvent != "" {
			part += fmt.Sprintf(" event=%q", strings.TrimSpace(st.LastEvent))
		}
		parts = append(parts, part)
	}
	if health, err := o.WinDBG.Health(diagCtx); err == nil && health != nil {
		parts = append(parts, fmt.Sprintf("health uptime=%.1fs session=%s target=%s", health.UptimeSeconds, health.SessionState, health.TargetState))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

func debuggerSessionNotReadyError(st *DebuggerStatus, action string) error {
	if st == nil {
		return fmt.Errorf("DEBUGGER_SESSION_NOT_READY: WinDBGRemote returned no status; cannot %s", action)
	}
	msg := fmt.Sprintf("DEBUGGER_SESSION_NOT_READY: WinDBGRemote session is %s target=%s; cannot %s until DbgEng completes kernel target acquisition",
		st.SessionState, st.TargetState, action)
	if st.LastEvent != "" {
		msg += fmt.Sprintf("; last event: %s", strings.TrimSpace(st.LastEvent))
	}
	return errors.New(msg)
}

// DebuggeeStop interrupts the debuggee (idempotent).
func (o *Orchestrator) DebuggeeStop(ctx context.Context) (*DebuggerStatus, error) {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()

	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}

	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	if st.SessionState != "attached" {
		return nil, debuggerSessionNotReadyError(st, "interrupt")
	}
	if st.TargetState == "stopped" {
		o.stoppedByUs = true
		return st, nil
	}

	st, err = o.WinDBG.TargetInterrupt(ctx, &TimeoutReq{TimeoutMs: 15000})
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_INTERRUPT_FAILED: %w", err)
	}
	o.stoppedByUs = true
	return st, nil
}

// DbgAttach starts/attaches the debugger session (idempotent). On a managed
// windbgremote this also spawns the dbgeng-rest helper if needed.
func (o *Orchestrator) DbgAttach(ctx context.Context) (*DebuggerStatus, error) {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()
	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}
	st, err := o.WinDBG.Attach(ctx)
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_ATTACH_FAILED: %w", err)
	}
	return st, nil
}

// DbgDetach ends the debugger session and releases the kernel transport until
// the next attach.
func (o *Orchestrator) DbgDetach(ctx context.Context) (*DebuggerStatus, error) {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()
	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}
	st, err := o.WinDBG.Detach(ctx)
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_DETACH_FAILED: %w", err)
	}
	return st, nil
}

// DbgCmdResp wraps a windbgremote command result and records whether the
// command was transparently re-issued as a step/trace on /step.
type DbgCmdResp struct {
	*CommandResp
	RanAsStep bool `json:"ran_as_step,omitempty"`
	// Hint carries the advice when TimedOut is set: the timeout
	// value used and the suggestion to raise timeout_ms.
	Hint string `json:"hint,omitempty"`
}

// DebuggerCmd runs a debugger command while the target is stopped. Step/trace
// commands (t, p, pt, tt, pa, wt) are routed directly to /step. Commands whose
// outcome is unknown are never replayed.
func (o *Orchestrator) DebuggerCmd(ctx context.Context, command string, timeoutMs int) (*DbgCmdResp, error) {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()

	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}
	if err := preflightDebuggerCommand(command); err != nil {
		return nil, err
	}

	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	if st.SessionState != "attached" {
		return nil, debuggerSessionNotReadyError(st, "run WinDBG commands")
	}
	if st.TargetState != "stopped" {
		return nil, fmt.Errorf("DEBUGGER_TARGET_RUNNING: target is %s, must be stopped to run WinDBG commands; use dbg_stop first", st.TargetState)
	}

	if timeoutMs <= 0 {
		timeoutMs = 180000
	}
	if isDebuggerStepCommand(command) {
		stepResp, stepErr := o.WinDBG.StepCommand(ctx, &CommandReq{Command: command, TimeoutMs: timeoutMs})
		if stepErr != nil {
			var apiErr *APIError
			if errors.As(stepErr, &apiErr) && apiErr.Code == "WORKER_UNRESPONSIVE" {
				return nil, o.debuggerWorkerFailure(ctx, stepErr)
			}
			return nil, fmt.Errorf("DEBUGGER_STEP_FAILED: %w", stepErr)
		}
		result := &DbgCmdResp{CommandResp: stepResp, RanAsStep: true}
		if stepResp.TimedOut {
			result.Hint = debuggerTimeoutHint(timeoutMs)
		}
		return result, nil
	}

	resp, err := o.WinDBG.Command(ctx, &CommandReq{Command: command, TimeoutMs: timeoutMs})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == "WORKER_UNRESPONSIVE" {
			return nil, o.debuggerWorkerFailure(ctx, err)
		}
		if errors.As(err, &apiErr) && apiErr.Code == "COMMAND_REJECTED" {
			return nil, &DebuggerCommandFailure{
				Code:    "DEBUGGER_COMMAND_REJECTED",
				Message: apiErr.Message,
				cause:   err,
			}
		}
		return nil, fmt.Errorf("DEBUGGER_COMMAND_FAILED: %w", err)
	}
	result := &DbgCmdResp{CommandResp: resp}
	if resp.TimedOut {
		result.Hint = debuggerTimeoutHint(timeoutMs)
	}
	return result, nil
}

// stopJobIfRunning stops a job on a WinExecutor client if it's still running.
func (o *Orchestrator) stopJobIfRunning(ctx context.Context, client *HTTPClient, jobID string) error {
	if jobID == "" || client == nil {
		return nil
	}
	js, err := client.ProcessStatus(ctx, jobID)
	if err != nil {
		return nil // job not found or unreachable; nothing to stop
	}
	if js.State == "running" || js.State == "starting" {
		_, err = client.ProcessStop(ctx, jobID, &ProcessStopReq{TimeoutMs: 5000})
		if err != nil {
			// Try force-terminate
			_, err = client.ProcessKill(ctx, jobID)
			if err != nil {
				return fmt.Errorf("failed to stop job %s: %w", jobID, err)
			}
		}
	}
	return nil
}

func (o *Orchestrator) checkStoppedWarning(ctx context.Context, delay time.Duration, operation string) (string, bool) {
	if o.WinDBG == nil {
		return "", false
	}
	select {
	case <-ctx.Done():
		return "", false
	case <-time.After(delay):
	}
	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil || st.TargetState != "stopped" {
		return "", false
	}
	return o.stoppedWarning(ctx, operation, st)
}

var bugcheckCodePattern = regexp.MustCompile(`(?i)bugcheck code\s+([0-9a-fx` + "`" + `]+)`)

func parseBugcheckCode(output string) (string, bool) {
	match := bugcheckCodePattern.FindStringSubmatch(output)
	if len(match) < 2 {
		return "", false
	}
	token := strings.TrimSpace(match[1])
	token = strings.TrimPrefix(strings.ToLower(token), "0x")
	token = strings.ReplaceAll(token, "`", "")
	token = strings.TrimLeft(token, "0")
	if token == "" {
		return "", false
	}
	return "0x" + token, true
}

func stoppedMessage(operation string, st *DebuggerStatus, bugcheckCode string) (string, bool) {
	if st == nil || st.TargetState != "stopped" {
		return "", false
	}

	reason := st.LastStopReason
	event := st.LastEvent
	if reason == "" {
		reason = "unknown"
	}

	if bugcheckCode != "" {
		msg := fmt.Sprintf("BSOD_DETECTED: the debuggee bugchecked during %s (bugcheck_code: %s", operation, bugcheckCode)
		if reason != "" {
			msg += fmt.Sprintf(", reason: %s", reason)
		}
		msg += ")"
		if event != "" {
			msg += fmt.Sprintf("; last event: %s", event)
		}
		msg += "; use dbg_cmd (for example !analyze -v) to investigate, then dbg_resume to resume"
		return msg, true
	}

	msg := fmt.Sprintf("DEBUGGEE_STOPPED: the debuggee stopped during %s (reason: %s)", operation, reason)
	if event != "" {
		msg += fmt.Sprintf("; last event: %s", event)
	}
	msg += "; use dbg_cmd to investigate, then dbg_resume to resume"
	return msg, false
}

func (o *Orchestrator) stoppedWarning(ctx context.Context, operation string, st *DebuggerStatus) (string, bool) {
	if st == nil || st.TargetState != "stopped" {
		return "", false
	}

	var bugcheckCode string
	if o.WinDBG != nil {
		o.dbgMu.Lock()
		resp, err := o.WinDBG.Command(ctx, &CommandReq{Command: ".bugcheck", TimeoutMs: 5000})
		o.dbgMu.Unlock()
		if err == nil && resp != nil {
			if code, ok := parseBugcheckCode(resp.Output); ok {
				bugcheckCode = code
			}
		}
	}

	return stoppedMessage(operation, st, bugcheckCode)
}

func stoppedStatusWarning(operation string, st *DebuggerStatus) string {
	msg, _ := stoppedMessage(operation, st, "")
	return msg
}

func (o *Orchestrator) debuggeeResetCleanupCommands() [][]string {
	if o.USBipExe == "" {
		return nil
	}
	script := fmt.Sprintf(`$usbip = %q
$ports = & $usbip port 2>$null | Select-String -Pattern 'Port\s+(\d+):' | ForEach-Object { $_.Matches[0].Groups[1].Value }
foreach ($port in $ports) {
  & $usbip detach -p $port | Out-Null
}
`, o.USBipExe)
	return [][]string{
		{"powershell", "-NoProfile", "-Command", script},
	}
}

func nonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func (o *Orchestrator) verifyDebuggeeStateAfterResume(ctx context.Context, window time.Duration) (*DebuggerStatus, error) {
	deadline := time.Now().Add(window)
	for {
		st, err := o.WinDBG.TargetStatus(ctx)
		if err != nil {
			return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot verify debuggee state after resume: %w", err)
		}
		if st.TargetState != "running" {
			if !isSpuriousStatusChange(st) {
				return st, nil
			}
			// A momentary non-running blip with no stop reason and an
			// "execution-status change" event is a transient engine/KDNET
			// artifact, not a real stop. Confirm the stop is stable before
			// reporting it, so callers (dbg_resume, the continue/wait flow)
			// don't classify a transient as a breakpoint/bugcheck.
			settled, stopped, cerr := o.confirmStableStop(ctx, st)
			if cerr != nil {
				return nil, cerr
			}
			if stopped {
				return settled, nil
			}
			st = settled // transient: target resumed itself; keep waiting.
		}
		if time.Now().After(deadline) {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// isSpuriousStatusChange reports whether a "stopped" status is a transient
// engine/KDNET execution-status-change artifact rather than a real stop: it has
// no stop reason and its last event is an execution-status change (not a
// breakpoint hit, bugcheck, exception, or user break-in, all of which carry a
// reason). These briefly read non-running during KDNET activity and then resume
// on their own.
func isSpuriousStatusChange(st *DebuggerStatus) bool {
	if st == nil || st.TargetState != "stopped" || st.LastStopReason != "" {
		return false
	}
	return strings.Contains(strings.ToLower(st.LastEvent), "status change")
}

// confirmStableStop re-checks a spurious-looking stop a few times to decide
// whether it is real. It returns stopped=false (with the latest status) if the
// target resumed on its own (the "stop" was a transient) and stopped=true if
// the target stayed non-running through the settling window or gained a real
// stop reason.
func (o *Orchestrator) confirmStableStop(ctx context.Context, st *DebuggerStatus) (*DebuggerStatus, bool, error) {
	last := st
	for i := 0; i < 4; i++ {
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		next, err := o.WinDBG.TargetStatus(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot confirm stop after resume: %w", err)
		}
		last = next
		if next.TargetState == "running" {
			return next, false, nil // transient: the target resumed itself.
		}
		if !isSpuriousStatusChange(next) {
			return next, true, nil // settled into a real, classified stop.
		}
	}
	return last, true, nil // stayed non-running through settling: treat as a real stop.
}

// isBootBreak reports whether a stop is a first-chance boot-time break
// instruction: the kernel's own DbgBreakPoint raised during boot/reconnect,
// which dbgeng-rest no longer auto-resumes. It is distinct from a real
// breakpoint ("Hit breakpoint N"), a bugcheck, or a user interrupt, so those
// always surface to the caller instead of being ridden through.
func isBootBreak(st *DebuggerStatus) bool {
	return st != nil && st.TargetState == "stopped" && st.LastStopReason == "exception" &&
		strings.Contains(strings.ToLower(st.LastEvent), "break instruction")
}

// rideThroughBootBreaks resumes past transient boot-time breaks after a resume,
// until the target is running, a non-boot-break stop appears (a real
// breakpoint/bugcheck/interrupt to surface), or the window elapses. The helper
// leaves these breaks stopped instead of auto-resuming; this handles them on
// MCP's side.
func (o *Orchestrator) rideThroughBootBreaks(ctx context.Context, st *DebuggerStatus) (*DebuggerStatus, error) {
	deadline := time.Now().Add(bootBreakRideThroughWindow)
	for isBootBreak(st) {
		if time.Now().After(deadline) {
			return st, nil
		}
		if _, err := o.WinDBG.TargetResume(ctx, &TimeoutReq{TimeoutMs: 10000}); err != nil {
			return nil, fmt.Errorf("DEBUGGER_RESUME_FAILED: %w", err)
		}
		next, err := o.verifyDebuggeeStateAfterResume(ctx, debuggeeStartVerifyWindow)
		if err != nil {
			return nil, err
		}
		st = next
	}
	return st, nil
}

func (o *Orchestrator) reconcileDebuggeeAfterExternalResume(ctx context.Context) error {
	return o.reconcileDebuggeeAfterResume(ctx, true)
}

func (o *Orchestrator) reconcileDebuggeeAfterResume(ctx context.Context, invalidateStaleState bool) error {
	// Keep an overall child context for this readiness phase. Each individual
	// request gets a shorter child below, while the parent context remains the
	// source of caller cancellation errors.
	overallCtx, overallCancel := context.WithTimeout(ctx, postResumeReconcileWait)
	defer overallCancel()
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := overallCtx.Err(); err != nil {
			return postResumeUnreachableError(lastErr)
		}

		// TargetStatus and Health share the same remote service behavior. Bound
		// both probes so a blocked request cannot outlive this reconciliation
		// window and hide a newly stopped target.
		statusCtx, statusCancel := postResumeProbeContext(overallCtx)
		dbgStatus, statusErr := o.WinDBG.TargetStatus(statusCtx)
		statusCancel()
		if statusErr == nil && dbgStatus.TargetState == "stopped" {
			return o.debuggeeStoppedError(dbgStatus)
		}
		if statusErr != nil {
			lastErr = statusErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := overallCtx.Err(); err != nil {
			return postResumeUnreachableError(lastErr)
		}

		healthCtx, healthCancel := postResumeProbeContext(overallCtx)
		health, err := o.Debuggee.Health(healthCtx)
		healthCancel()
		if err == nil {
			if invalidateStaleState && health.UptimeSeconds < 120 {
				log.Printf("debuggee WinExecutor uptime is %.1fs (< 120s); likely rebooted — invalidating stale state", health.UptimeSeconds)
				if o.simAttached {
					log.Printf("invalidating stale USB/IP attachment (debuggee rebooted)")
					o.simAttached = false
					o.simAttachPort = 0
				}
				if jobs := o.trackedDebuggeeJobs(); len(jobs) > 0 {
					log.Printf("invalidating %d stale debuggee job(s) (debuggee rebooted)", len(jobs))
					o.clearDebuggeeJobs()
				}
			}
			return nil
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err := overallCtx.Err(); err != nil {
			return postResumeUnreachableError(lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-overallCtx.Done():
			// Both contexts can become ready on caller cancellation. Prefer the
			// caller's error so errors.Is remains truthful to the API consumer.
			if err := ctx.Err(); err != nil {
				return err
			}
			return postResumeUnreachableError(lastErr)
		case <-time.After(postResumeReconcileInterval):
		}
	}
}

// postResumeProbeContext bounds one readiness request by both the probe
// timeout and the overall reconciliation context. The caller must cancel the
// returned context after the request completes.
func postResumeProbeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := postResumeReconcileProbeTimeout
	if timeout <= 0 {
		timeout = time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

func postResumeUnreachableError(lastErr error) error {
	if lastErr == nil {
		lastErr = errors.New("no readiness probe completed")
	}
	return fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee WinExecutor did not become reachable within %s after resume. The debuggee may still be booting, or WinExecutor may not be installed as a startup service: %w", postResumeReconcileWait, lastErr)
}

func (o *Orchestrator) debuggeeStoppedError(st *DebuggerStatus) error {
	reason := "unknown"
	if st != nil && st.LastStopReason != "" {
		reason = st.LastStopReason
	}
	msg := fmt.Sprintf("DEBUGGEE_STOPPED: debuggee is stopped in the kernel debugger (reason: %s); WinExecutor on the debuggee is unreachable while stopped. Use dbg_cmd to investigate, then dbg_resume to resume", reason)
	if st != nil && st.LastEvent != "" {
		msg += fmt.Sprintf("; last event: %s", st.LastEvent)
	}
	return errors.New(msg)
}

// explainDebuggeeStop replaces a bare transport failure with the reason the
// caller needs. A debuggee that halts in WinDBG part-way through a call stops
// answering WinExecutor, so the call dies on a deadline or a reset connection
// and reports only that, even though the breakpoint it tripped is precisely
// what the caller was waiting for. The debugger knows; a caller told "stopped
// at a breakpoint" can inspect and resume, where one told "context deadline
// exceeded" has nothing to act on.
func (o *Orchestrator) explainDebuggeeStop(ctx context.Context, cause error) error {
	if cause == nil || o.WinDBG == nil {
		return cause
	}
	// The call already failed, very possibly by exhausting ctx, so this read
	// cannot inherit that deadline, and must carry its own so a sick debugger
	// cannot turn a failed exec into a hang.
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	st, err := o.WinDBG.TargetStatus(statusCtx)
	if err != nil || st == nil || st.TargetState != "stopped" {
		return cause
	}
	// Lead with DEBUGGEE_STOPPED so it reads the same as the pre-flight
	// rejection, and keep the original failure for anything else going on.
	return fmt.Errorf("%w (the call did not complete: %v)", o.debuggeeStoppedError(st), cause)
}

func (o *Orchestrator) requireDebuggeeRunning(ctx context.Context) error {
	if o.WinDBG == nil {
		return fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}
	if o.Debuggee == nil {
		return fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee WinExecutor is not configured")
	}
	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		return fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	if st.TargetState == "stopped" {
		return o.debuggeeStoppedError(st)
	}
	if st.TargetState != "running" {
		return fmt.Errorf("DEBUGGER_TARGET_STATE_UNKNOWN: expected running debuggee, got %s", st.TargetState)
	}
	return nil
}

// --- Simulator operations ---

// SimulatorUpload uploads a simulator binary. Stops running simulator first.
func (o *Orchestrator) SimulatorUpload(ctx context.Context, filename string, data []byte) (*FileUploadResp, error) {
	o.simMu.Lock()
	defer o.simMu.Unlock()

	if o.Debugger == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: debugger WinExecutor is not configured")
	}

	// Detach and stop existing simulator before replacing.
	o.simDetachLocked(ctx)
	o.simStopLocked(ctx)

	if filename == "" {
		filename = "simulator.exe"
	}
	path := o.SimulatorDir + "\\" + filename

	resp, err := o.Debugger.FileUpload(ctx, &FileUploadReq{
		Path:          path,
		ContentBase64: base64.StdEncoding.EncodeToString(data),
		Overwrite:     true,
		CreateDirs:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UPLOAD_FAILED: %w", err)
	}

	o.simArtifactPath = resp.Path
	o.simArtifactSHA256 = resp.SHA256
	return resp, nil
}

// SimulatorAttach starts the simulator on the debugger and connects the debuggee via usbip.
func (o *Orchestrator) SimulatorAttach(ctx context.Context, env map[string]string) (*SimulatorStatusResp, error) {
	o.simMu.Lock()
	defer o.simMu.Unlock()

	if o.simArtifactPath == "" {
		return nil, fmt.Errorf("ARTIFACT_MISSING: no simulator uploaded; use usb_simulator_upload first")
	}
	if o.Debugger == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: debugger WinExecutor is not configured")
	}
	if o.Debuggee == nil {
		return nil, fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee WinExecutor is not configured")
	}
	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured; needed to resume debuggee after USB connect")
	}

	// The caller must have already resumed the target.
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee must already be running to connect USB device; %w", err)
	}

	// If already attached, succeed idempotently.
	if o.simAttached {
		return o.simStatusLocked(ctx)
	}
	usbipServerIP, err := o.resolveUSBipServerIP(ctx)
	if err != nil {
		return nil, err
	}

	// 1. Stop old simulator if running.
	o.simStopLocked(ctx)

	// 2. Start simulator on debugger.
	js, err := o.Debugger.ProcessRun(ctx, &ProcessRunReq{
		Command:    []string{o.simArtifactPath, o.SimListenAddr},
		Env:        env,
		StdoutMode: "capture",
		StderrMode: "capture",
	})
	if err != nil {
		return nil, fmt.Errorf("JOB_START_FAILED: could not start simulator: %w", err)
	}
	o.simJobID = js.JobID

	// 3. Wait for simulator to be ready (give it a moment).
	time.Sleep(2 * time.Second)

	// Verify it's still running.
	js, err = o.Debugger.ProcessStatus(ctx, o.simJobID)
	if err != nil || (js.State != "running" && js.State != "starting") {
		stderr := ""
		if js != nil {
			stderr = js.Stderr
		}
		return nil, fmt.Errorf("JOB_START_FAILED: simulator exited immediately; stderr: %s", stderr)
	}

	// 4. Connect from debuggee via usbip.
	// The usbip attach command may trigger a kernel break-in (nt!DbgBreakPointWithStatus)
	// when the USB device appears on the debuggee. This freezes the debuggee, including
	// the WinExecutor that hosts the usbip job, so we cannot use runSyncOnClient (it
	// would time out polling for job status). Instead we start the job asynchronously,
	// then handle the break-in before polling for the result.
	attachJob, err := o.Debuggee.ProcessRun(ctx, &ProcessRunReq{
		Command: []string{
			o.USBipExe, "attach", "-r", usbipServerIP,
			"-b", o.SimBusID,
			"-t",
		},
		StdoutMode: "capture",
		StderrMode: "capture",
	})
	if err != nil {
		return nil, fmt.Errorf("ATTACH_FAILED: could not start usbip connect: %w", err)
	}

	// 5. USB device connection may trigger a kernel break-in or a bugcheck.
	// Return control to the caller instead of auto-resuming so they can inspect the stop.
	time.Sleep(3 * time.Second)
	st, err := o.WinDBG.TargetStatus(ctx)
	if err == nil && st.TargetState == "stopped" {
		resp, respErr := o.simStatusLocked(ctx)
		if respErr != nil {
			return nil, respErr
		}
		resp.Warning, resp.BSODDetected = o.stoppedWarning(ctx, "usb_simulator_attach", st)
		return resp, nil
	}

	// 6. Wait for the debuggee WinExecutor to become reachable and the usbip job to finish.
	attachDeadline := time.Now().Add(45 * time.Second)
	var attachResult *JobStatus
	for {
		if dbgSt, dbgErr := o.WinDBG.TargetStatus(ctx); dbgErr == nil && dbgSt.TargetState == "stopped" {
			resp, respErr := o.simStatusLocked(ctx)
			if respErr != nil {
				return nil, respErr
			}
			resp.Warning, resp.BSODDetected = o.stoppedWarning(ctx, "usb_simulator_attach", dbgSt)
			return resp, nil
		}

		js, pollErr := o.Debuggee.ProcessStatus(ctx, attachJob.JobID)
		if pollErr == nil {
			if js.State == "exited" || js.State == "failed" || js.State == "killed" {
				attachResult = js
				break
			}
		}
		if time.Now().After(attachDeadline) {
			return nil, fmt.Errorf("ATTACH_FAILED: usbip connect timed out; debuggee may still be stopped in WinDBG")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	if attachResult.ExitCode != nil && *attachResult.ExitCode != 0 {
		return nil, fmt.Errorf("ATTACH_FAILED: usbip connect exited with code %d: %s",
			*attachResult.ExitCode, attachResult.Stderr)
	}

	// Parse port number from terse output (e.g., "1\n" or "Port 1\n").
	portStr := strings.TrimSpace(attachResult.Stdout)
	port := 0
	re := regexp.MustCompile(`(\d+)`)
	if m := re.FindString(portStr); m != "" {
		fmt.Sscanf(m, "%d", &port)
	}

	o.simAttached = true
	o.simAttachPort = port
	log.Printf("simulator attached on usbip port %d", port)

	resp, err := o.simStatusLocked(ctx)
	if err != nil {
		return nil, err
	}

	// 7. Check if the target stopped shortly after attach completed.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1 * time.Second):
	}
	if st, err := o.WinDBG.TargetStatus(ctx); err == nil && st.TargetState == "stopped" {
		resp.Warning, resp.BSODDetected = o.stoppedWarning(ctx, "usb_simulator_attach", st)
	}

	return resp, nil
}

// resolveUSBipServerIP asks vm-manager for the debugger VM's current address so
// DHCP changes and restored snapshots do not leave stale MCP configuration
// behind. An explicitly pinned value wins, which is how tests run without one.
func (o *Orchestrator) resolveUSBipServerIP(ctx context.Context) (string, error) {
	if ip := strings.TrimSpace(o.USBipServerIP); ip != "" {
		return ip, nil
	}
	if o.Portal == nil {
		return "", fmt.Errorf("USBIP_SERVER_UNKNOWN: vm-manager is not configured")
	}
	vms, err := o.Portal.ListVMs(ctx)
	if err != nil {
		return "", fmt.Errorf("USBIP_SERVER_UNKNOWN: list VMs: %w", err)
	}
	debuggerVM := o.Portal.DebuggerVM()
	for _, vm := range vms {
		if vm.Name == debuggerVM {
			if strings.TrimSpace(vm.IP) == "" {
				return "", fmt.Errorf("USBIP_SERVER_UNKNOWN: debugger VM %q has no known IP", debuggerVM)
			}
			return vm.IP, nil
		}
	}
	return "", fmt.Errorf("USBIP_SERVER_UNKNOWN: debugger VM %q was not found", debuggerVM)
}

// SimulatorDetach disconnects the USB device from the debuggee.
func (o *Orchestrator) SimulatorDetach(ctx context.Context) (*SimulatorStatusResp, error) {
	o.simMu.Lock()
	defer o.simMu.Unlock()

	if !o.simAttached {
		return o.simStatusLocked(ctx) // idempotent
	}

	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee must already be running to disconnect USB device; %w", err)
	}

	o.simDetachLocked(ctx)
	return o.simStatusLocked(ctx)
}

// simDetachLocked performs the usbip detach. Must hold simMu.
func (o *Orchestrator) simDetachLocked(ctx context.Context) {
	if !o.simAttached || o.Debuggee == nil {
		return
	}
	port := fmt.Sprintf("%d", o.simAttachPort)
	if o.simAttachPort == 0 {
		port = "1"
	}
	_, err := o.runSyncOnClient(ctx, o.Debuggee, []string{
		o.USBipExe, "detach", "-p", port,
	}, 15000)
	if err != nil {
		log.Printf("warning: usbip detach failed: %v", err)
	}
	o.simAttached = false
	o.simAttachPort = 0
}

// SimulatorStop stops the simulator process (detaches first if needed).
func (o *Orchestrator) SimulatorStop(ctx context.Context) (*SimulatorStatusResp, error) {
	o.simMu.Lock()
	defer o.simMu.Unlock()

	// Detach first if connected.
	if o.simAttached && o.Debuggee != nil {
		if err := o.requireDebuggeeRunning(ctx); err != nil {
			return nil, fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee must already be running to disconnect USB device before stopping the simulator; %w", err)
		}
		o.simDetachLocked(ctx)
	}

	o.simStopLocked(ctx)
	return o.simStatusLocked(ctx)
}

// simStopLocked stops the simulator job. Must hold simMu.
func (o *Orchestrator) simStopLocked(ctx context.Context) {
	if o.simJobID == "" || o.Debugger == nil {
		return
	}
	if err := o.stopJobIfRunning(ctx, o.Debugger, o.simJobID); err != nil {
		log.Printf("warning: could not stop simulator: %v", err)
	}
	o.simJobID = ""
}

// SimulatorStatus returns simulator metadata and job state.
func (o *Orchestrator) SimulatorStatus(ctx context.Context) (*SimulatorStatusResp, error) {
	o.simMu.Lock()
	defer o.simMu.Unlock()
	return o.simStatusLocked(ctx)
}

func (o *Orchestrator) simStatusLocked(ctx context.Context) (*SimulatorStatusResp, error) {
	resp := &SimulatorStatusResp{}

	// Verify actual USB/IP attachment state when we think it's attached.
	if o.simAttached && o.Debuggee != nil {
		if verified, warning := o.verifyAttachment(ctx); !verified {
			log.Printf("USB/IP attachment verification failed: %s", warning)
			o.simAttached = false
			o.simAttachPort = 0
			resp.Warning = warning
		}
	}

	if o.simAttached {
		resp.AttachmentState = "attached"
		resp.AttachPort = o.simAttachPort
	} else {
		resp.AttachmentState = "detached"
	}

	if o.simArtifactPath != "" {
		resp.Artifact = "uploaded"
		resp.ArtifactPath = o.simArtifactPath
		resp.ArtifactSHA256 = o.simArtifactSHA256
	} else {
		resp.Artifact = "missing"
	}

	if o.simJobID != "" && o.Debugger != nil {
		resp.JobID = o.simJobID
		js, err := o.Debugger.ProcessStatus(ctx, o.simJobID)
		if err != nil {
			resp.JobState = "unknown"
		} else {
			resp.JobState = js.State
			resp.Stdout = js.Stdout
			resp.Stderr = js.Stderr
		}
	}
	return resp, nil
}

// verifyAttachment checks whether the USB/IP device is truly attached on the
// debuggee by running `usbip.exe port`. Returns (true, "") if confirmed
// attached, or (false, warning) if detached or unreachable.
func (o *Orchestrator) verifyAttachment(ctx context.Context) (bool, string) {
	if o.Debuggee == nil {
		return false, ""
	}
	// Check if the debuggee is reachable first (don't run commands on a stopped target).
	if o.WinDBG != nil {
		st, err := o.WinDBG.TargetStatus(ctx)
		if err != nil || st.TargetState == "stopped" {
			// Can't verify because the debuggee is stopped. Don't change state but warn.
			return true, "" // keep as-is, status will show its own stopped hint
		}
	}

	result, err := o.runSyncOnClient(ctx, o.Debuggee, []string{
		o.USBipExe, "port",
	}, 10000)
	if err != nil {
		// Can't reach debuggee or command failed; assume stale.
		return false, "USB/IP attachment could not be verified (debuggee unreachable or usbip command failed); the device may have been detached due to inactivity or a reboot"
	}

	// Parse output: if there's a connected device, usbip port shows something like:
	//   Port 1: ... (in use)
	// If nothing is attached, it shows nothing or "no imported devices".
	output := strings.ToLower(result.Stdout)
	if strings.Contains(output, "port") && !strings.Contains(output, "no imported") {
		return true, ""
	}
	return false, "USB/IP device is no longer attached on the debuggee (detached due to inactivity, reboot, or manual disconnect); use usb_simulator_attach to reconnect"
}

// --- Exec operations ---

// Exec runs a synchronous command on the named machine. It returns an explicit
// error when the debuggee is addressed while stopped in WinDBG.
func (o *Orchestrator) Exec(ctx context.Context, machine Machine, command []string, timeoutMs int) (*ExecResult, error) {
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	if timeoutMs <= 0 {
		timeoutMs = 30000
	}
	result, err := o.runSyncOnClient(ctx, client, command, timeoutMs)
	if err != nil && machine == MachineDebuggee {
		err = o.explainDebuggeeStop(ctx, err)
	}
	return result, err
}

// DebuggerExec runs a synchronous command on the debugger machine.
func (o *Orchestrator) DebuggerExec(ctx context.Context, command []string, timeoutMs int) (*ExecResult, error) {
	return o.Exec(ctx, MachineDebugger, command, timeoutMs)
}

// DebuggeeExec runs a synchronous command on the debuggee machine.
func (o *Orchestrator) DebuggeeExec(ctx context.Context, command []string, timeoutMs int) (*ExecResult, error) {
	return o.Exec(ctx, MachineDebuggee, command, timeoutMs)
}

// downloadFromClient downloads a remote file from a WinExecutor client and
// writes it to a local path on the MCP host. Callers gate reachability.
func (o *Orchestrator) downloadFromClient(ctx context.Context, client *HTTPClient, remotePath, localPath string, overwrite bool) (*FileDownloadResult, error) {
	if remotePath == "" {
		return nil, fmt.Errorf("remote_path is required")
	}
	if localPath == "" {
		return nil, fmt.Errorf("local_path is required")
	}
	resp, err := client.FileDownload(ctx, &FileDownloadReq{Path: remotePath})
	if err != nil {
		return nil, fmt.Errorf("FILE_DOWNLOAD_FAILED: %w", err)
	}
	content, err := base64.StdEncoding.DecodeString(resp.ContentBase64)
	if err != nil {
		return nil, fmt.Errorf("FILE_DOWNLOAD_FAILED: decode base64 content: %w", err)
	}

	dstPath, err := filepath.Abs(localPath)
	if err != nil {
		return nil, fmt.Errorf("LOCAL_WRITE_FAILED: resolve local path %q: %w", localPath, err)
	}
	if !overwrite {
		if _, err := os.Stat(dstPath); err == nil {
			return nil, fmt.Errorf("LOCAL_FILE_EXISTS: destination file already exists: %s", dstPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("LOCAL_WRITE_FAILED: stat destination file %q: %w", dstPath, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return nil, fmt.Errorf("LOCAL_WRITE_FAILED: create destination directory: %w", err)
	}
	if err := os.WriteFile(dstPath, content, 0o644); err != nil {
		return nil, fmt.Errorf("LOCAL_WRITE_FAILED: write destination file: %w", err)
	}
	return &FileDownloadResult{
		RemotePath: resp.Path,
		LocalPath:  dstPath,
		Size:       resp.Size,
		SHA256:     resp.SHA256,
	}, nil
}

// uploadDataToClient uploads bytes to an arbitrary path on a WinExecutor client.
func (o *Orchestrator) uploadDataToClient(ctx context.Context, client *HTTPClient, remotePath string, data []byte, overwrite bool) (*FileUploadResp, error) {
	if remotePath == "" {
		return nil, fmt.Errorf("remote_path is required")
	}
	resp, err := client.FileUpload(ctx, &FileUploadReq{
		Path:          remotePath,
		ContentBase64: base64.StdEncoding.EncodeToString(data),
		Overwrite:     overwrite,
		CreateDirs:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("FILE_UPLOAD_FAILED: %w", err)
	}
	return resp, nil
}

// readLocalFile resolves and reads a local file for upload.
func readLocalFile(localPath string) ([]byte, error) {
	if localPath == "" {
		return nil, fmt.Errorf("local_path is required")
	}
	srcPath, err := filepath.Abs(localPath)
	if err != nil {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: resolve local path %q: %w", localPath, err)
	}
	content, err := os.ReadFile(srcPath)
	if err != nil {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: read local file %q: %w", srcPath, err)
	}
	return content, nil
}

// Download fetches a file from the named machine and writes it to a local path
// on the MCP host.
func (o *Orchestrator) Download(ctx context.Context, machine Machine, remotePath, localPath string, overwrite bool) (*FileDownloadResult, error) {
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	return o.downloadFromClient(ctx, client, remotePath, localPath, overwrite)
}

// Upload copies a local file from the MCP host to an arbitrary path on the
// named machine.
func (o *Orchestrator) Upload(ctx context.Context, machine Machine, localPath, remotePath string, overwrite bool) (*FileUploadResp, error) {
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	content, err := readLocalFile(localPath)
	if err != nil {
		return nil, err
	}
	return o.uploadDataToClient(ctx, client, remotePath, content, overwrite)
}

// DebuggeeDownload downloads a file from the debuggee to a local path on the MCP host.
func (o *Orchestrator) DebuggeeDownload(ctx context.Context, remotePath, localPath string, overwrite bool) (*FileDownloadResult, error) {
	return o.Download(ctx, MachineDebuggee, remotePath, localPath, overwrite)
}

// DebuggerDownload downloads a file from the debugger to a local path on the MCP host.
func (o *Orchestrator) DebuggerDownload(ctx context.Context, remotePath, localPath string, overwrite bool) (*FileDownloadResult, error) {
	return o.Download(ctx, MachineDebugger, remotePath, localPath, overwrite)
}

// DebuggeeUploadData uploads bytes from the MCP host to an arbitrary path on the debuggee.
func (o *Orchestrator) DebuggeeUploadData(ctx context.Context, remotePath string, data []byte, overwrite bool) (*FileUploadResp, error) {
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	return o.uploadDataToClient(ctx, o.Debuggee, remotePath, data, overwrite)
}

// DebuggeeUpload uploads a local file from the MCP host to an arbitrary path on the debuggee.
func (o *Orchestrator) DebuggeeUpload(ctx context.Context, localPath, remotePath string, overwrite bool) (*FileUploadResp, error) {
	return o.Upload(ctx, MachineDebuggee, localPath, remotePath, overwrite)
}

// DebuggerUpload uploads a local file from the MCP host to an arbitrary path on the debugger.
func (o *Orchestrator) DebuggerUpload(ctx context.Context, localPath, remotePath string, overwrite bool) (*FileUploadResp, error) {
	return o.Upload(ctx, MachineDebugger, localPath, remotePath, overwrite)
}

// PnpEnumerateResp is the combined result of pnp_enumerate: PnP devices and
// device-interface paths on the debuggee.
type PnpEnumerateResp struct {
	Devices    []DebuggeeDeviceInfo    `json:"devices"`
	Interfaces []DebuggeeInterfaceInfo `json:"interfaces"`
}

type PnpRestartResult struct {
	*ExecResult
	RebootRequired bool `json:"reboot_required,omitempty"`
}

// PnpEnumerate enumerates both PnP devices and device-interface paths on the
// debuggee in a single call (merging the former list_devices + list_interfaces).
func (o *Orchestrator) PnpEnumerate(ctx context.Context, connected bool, classFilter, instanceID string, includeIDs, includeDrivers bool, interfaceClassGUID string, enabledOnly bool) (*PnpEnumerateResp, error) {
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	devices, err := o.pnpEnumDevices(ctx, connected, classFilter, instanceID, includeIDs, includeDrivers)
	if err != nil {
		return nil, err
	}
	interfaces, err := o.pnpEnumInterfaces(ctx, interfaceClassGUID, enabledOnly)
	if err != nil {
		return nil, err
	}
	return &PnpEnumerateResp{Devices: devices, Interfaces: interfaces}, nil
}

func (o *Orchestrator) PnpRestartDevice(ctx context.Context, instanceID string) (*PnpRestartResult, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, fmt.Errorf("instance_id is required")
	}
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	result, err := o.runSyncOnClient(ctx, o.Debuggee, []string{"pnputil", "/restart-device", instanceID}, 60000)
	resp := &PnpRestartResult{ExecResult: result}
	if result != nil && result.ExitCode != nil && *result.ExitCode == 3010 {
		resp.RebootRequired = true
		return resp, nil
	}
	return resp, err
}

func (o *Orchestrator) pnpEnumDevices(ctx context.Context, connected bool, classFilter, instanceID string, includeIDs, includeDrivers bool) ([]DebuggeeDeviceInfo, error) {
	cmd := []string{"pnputil", "/enum-devices"}
	if connected {
		cmd = append(cmd, "/connected")
	}
	if strings.TrimSpace(instanceID) != "" {
		cmd = append(cmd, "/instanceid", instanceID)
	}
	if strings.TrimSpace(classFilter) != "" {
		cmd = append(cmd, "/class", classFilter)
	}
	if includeIDs {
		cmd = append(cmd, "/ids")
	}
	if includeDrivers {
		cmd = append(cmd, "/drivers")
	}
	result, err := o.runSyncOnClient(ctx, o.Debuggee, cmd, 45000)
	if err != nil {
		return nil, err
	}
	return parsePnPDevices(result.Stdout), nil
}

func (o *Orchestrator) pnpEnumInterfaces(ctx context.Context, classGUID string, enabledOnly bool) ([]DebuggeeInterfaceInfo, error) {
	cmd := []string{"pnputil", "/enum-interfaces"}
	if enabledOnly {
		cmd = append(cmd, "/enabled")
	}
	if strings.TrimSpace(classGUID) != "" {
		cmd = append(cmd, "/class", classGUID)
	}
	result, err := o.runSyncOnClient(ctx, o.Debuggee, cmd, 45000)
	if err != nil {
		return nil, err
	}
	return parsePnPInterfaces(result.Stdout), nil
}

// DebuggeeDriverInfo is one parsed entry from pnputil /enum-drivers.
type DebuggeeDriverInfo struct {
	PublishedName string `json:"published_name,omitempty"`
	OriginalName  string `json:"original_name,omitempty"`
	ProviderName  string `json:"provider_name,omitempty"`
	ClassName     string `json:"class_name,omitempty"`
	ClassGUID     string `json:"class_guid,omitempty"`
	DriverVersion string `json:"driver_version,omitempty"`
	SignerName    string `json:"signer_name,omitempty"`
}

// PnpListDrivers lists third-party driver packages in the debuggee driver store
// via pnputil /enum-drivers.
func (o *Orchestrator) PnpListDrivers(ctx context.Context) ([]DebuggeeDriverInfo, error) {
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	result, err := o.runSyncOnClient(ctx, o.Debuggee, []string{"pnputil", "/enum-drivers"}, 45000)
	if err != nil {
		return nil, err
	}
	return parsePnPDrivers(result.Stdout), nil
}

func parsePnPDrivers(stdout string) []DebuggeeDriverInfo {
	blocks := parsePnPBlocks(stdout)
	out := make([]DebuggeeDriverInfo, 0, len(blocks))
	for _, block := range blocks {
		driver := DebuggeeDriverInfo{
			PublishedName: block["Published Name"],
			OriginalName:  block["Original Name"],
			ProviderName:  block["Provider Name"],
			ClassName:     block["Class Name"],
			ClassGUID:     block["Class GUID"],
			DriverVersion: block["Driver Version"],
			SignerName:    block["Signer Name"],
		}
		if driver.PublishedName != "" || driver.OriginalName != "" {
			out = append(out, driver)
		}
	}
	return out
}

// PnpInstallDriver uploads a local Windows driver package to the debuggee and
// runs pnputil /add-driver on the selected INF.
func (o *Orchestrator) PnpInstallDriver(ctx context.Context, infPath, remoteDir string, install bool) (*DriverPackageInstallResult, error) {
	if strings.TrimSpace(infPath) == "" {
		return nil, fmt.Errorf("inf_path is required")
	}
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	absINF, err := filepath.Abs(infPath)
	if err != nil {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: resolve inf_path %q: %w", infPath, err)
	}
	info, err := os.Stat(absINF)
	if err != nil {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: stat inf_path %q: %w", absINF, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: inf_path must point to an INF file, not a directory")
	}
	if !strings.EqualFold(filepath.Ext(absINF), ".inf") {
		return nil, fmt.Errorf("LOCAL_READ_FAILED: inf_path must point to a .inf file")
	}
	localRoot := filepath.Dir(absINF)
	if remoteDir == "" {
		remoteDir = `C:\lab\drivers\` + sanitizeRemoteName(filepath.Base(localRoot))
	}
	var uploaded []FileUploadResp
	walkErr := filepath.Walk(localRoot, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(localRoot, p)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		remotePath := remoteDir + `\` + filepath.ToSlash(rel)
		remotePath = strings.ReplaceAll(remotePath, "/", `\`)
		resp, err := o.DebuggeeUploadData(ctx, remotePath, content, true)
		if err != nil {
			return err
		}
		uploaded = append(uploaded, *resp)
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("FILE_UPLOAD_FAILED: %w", walkErr)
	}
	remoteINF := remoteDir + `\` + filepath.Base(absINF)
	cmd := []string{"pnputil", "/add-driver", remoteINF}
	if install {
		cmd = append(cmd, "/install")
		cmd = append(cmd, "/subdirs")
	}
	result, err := o.runSyncOnClient(ctx, o.Debuggee, cmd, 120000)
	resp := &DriverPackageInstallResult{RemoteDir: remoteDir, RemoteINFPath: remoteINF, UploadedFiles: uploaded, Installed: install}
	if result != nil {
		resp.Stdout = result.Stdout
		resp.Stderr = result.Stderr
	}
	if err != nil {
		return resp, err
	}
	return resp, nil
}

func sanitizeRemoteName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "driverpkg"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "driverpkg"
	}
	return b.String()
}

func parsePnPDevices(stdout string) []DebuggeeDeviceInfo {
	blocks := parsePnPBlocks(stdout)
	out := make([]DebuggeeDeviceInfo, 0, len(blocks))
	for _, block := range blocks {
		device := DebuggeeDeviceInfo{
			InstanceID:        block["Instance ID"],
			DeviceDescription: block["Device Description"],
			ClassName:         block["Class Name"],
			ClassGUID:         block["Class GUID"],
			ManufacturerName:  block["Manufacturer Name"],
			Status:            block["Status"],
			DriverName:        block["Driver Name"],
			HardwareIDs:       splitMultiValue(block["Hardware IDs"]),
			CompatibleIDs:     splitMultiValue(block["Compatible IDs"]),
		}
		if device.InstanceID != "" || device.DeviceDescription != "" {
			out = append(out, device)
		}
	}
	return out
}

func parsePnPInterfaces(stdout string) []DebuggeeInterfaceInfo {
	blocks := parsePnPBlocks(stdout)
	out := make([]DebuggeeInterfaceInfo, 0, len(blocks))
	for _, block := range blocks {
		iface := DebuggeeInterfaceInfo{
			InterfacePath:        block["Interface Path"],
			InterfaceDescription: block["Interface Description"],
			InterfaceClassGUID:   block["Interface Class GUID"],
			ReferenceString:      block["Reference String"],
			DeviceInstanceID:     block["Device Instance ID"],
			InterfaceStatus:      block["Interface Status"],
		}
		if iface.InterfacePath != "" {
			out = append(out, iface)
		}
	}
	return out
}

func parsePnPBlocks(stdout string) []map[string]string {
	lines := strings.Split(stdout, "\n")
	var blocks []map[string]string
	current := map[string]string{}
	lastKey := ""
	flush := func() {
		if len(current) == 0 {
			return
		}
		blocks = append(blocks, current)
		current = map[string]string{}
		lastKey = ""
	}
	for _, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		if strings.HasPrefix(trimmed, "Microsoft PnP Utility") || strings.HasPrefix(trimmed, "No interfaces") || strings.HasPrefix(trimmed, "No devices") {
			continue
		}
		if idx := strings.Index(line, ":"); idx > 0 {
			key := strings.TrimSpace(line[:idx])
			value := strings.TrimSpace(line[idx+1:])
			current[key] = value
			lastKey = key
			continue
		}
		if lastKey != "" {
			current[lastKey] = strings.TrimSpace(current[lastKey] + "\n" + strings.TrimSpace(line))
		}
	}
	flush()
	return blocks
}

func splitMultiValue(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, "\n")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// runSyncOnClient starts a process and polls until it exits or times out.
func (o *Orchestrator) runSyncOnClient(ctx context.Context, client *HTTPClient, command []string, timeoutMs int) (*ExecResult, error) {
	js, err := client.ProcessRun(ctx, &ProcessRunReq{
		Command:    command,
		StdoutMode: "capture",
		StderrMode: "capture",
	})
	if err != nil {
		return nil, fmt.Errorf("JOB_START_FAILED: %w", err)
	}

	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		js, err = client.ProcessStatus(ctx, js.JobID)
		if err != nil {
			return nil, fmt.Errorf("JOB_STATUS_FAILED: %w", err)
		}
		if js.State == "exited" || js.State == "failed" || js.State == "killed" {
			result := &ExecResult{
				ExitCode:        js.ExitCode,
				Stdout:          normalizeCommandOutput(js.Stdout),
				Stderr:          normalizeCommandOutput(js.Stderr),
				StdoutTruncated: js.StdoutTruncated,
				StderrTruncated: js.StderrTruncated,
			}
			if js.ExitCode != nil && *js.ExitCode != 0 {
				return result, fmt.Errorf("command exited with code %d: %s", *js.ExitCode, js.Stderr)
			}
			return result, nil
		}
		if time.Now().After(deadline) {
			// Timed out; stop the job.
			_, _ = client.ProcessStop(ctx, js.JobID, &ProcessStopReq{TimeoutMs: 3000})
			return &ExecResult{
				Stdout:          normalizeCommandOutput(js.Stdout),
				Stderr:          normalizeCommandOutput(js.Stderr),
				StdoutTruncated: js.StdoutTruncated,
				StderrTruncated: js.StderrTruncated,
				TimedOut:        true,
			}, fmt.Errorf("TIMEOUT: command did not finish within %dms", timeoutMs)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// normalizeCommandOutput removes terminal formatting noise without changing
// indentation or spacing inside meaningful lines. Windows tools frequently
// emit CRLF plus large runs of blank-only lines that add no information.
func normalizeCommandOutput(output string) string {
	output = strings.ReplaceAll(output, "\r\n", "\n")
	output = strings.ReplaceAll(output, "\r", "\n")
	lines := strings.Split(output, "\n")
	normalized := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			if len(normalized) == 0 || blank {
				continue
			}
			blank = true
			normalized = append(normalized, "")
			continue
		}
		blank = false
		normalized = append(normalized, line)
	}
	if len(normalized) > 0 && normalized[len(normalized)-1] == "" {
		normalized = normalized[:len(normalized)-1]
	}
	return strings.Join(normalized, "\n")
}
