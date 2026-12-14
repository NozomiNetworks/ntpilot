package mcp

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Asynchronous guest execution (vm_exec_async_run / _status / _kill).
//
// A job is identified by the job_id its run returned, so several long-running
// programs can be in flight, on either machine, without the orchestrator
// owning "the" artifact. Upload the binary with vm_upload first.

// execJobFrozenState is reported instead of a job state when the kernel is
// halted: WinExecutor cannot answer, and a stale "running" or a missing job
// would both be lies about a process frozen mid-syscall.
const execJobFrozenState = "frozen_at_breakpoint"

// execJobHistoryLimit bounds the debuggee jobs dbg_status reports. The status
// call queries each one, so the history is a recent-jobs window rather than a
// full log; vm_exec_async_status still answers for any job_id.
const execJobHistoryLimit = 8

var execRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func validateExecRequestID(requestID string) error {
	if requestID != "" && !execRequestIDPattern.MatchString(requestID) {
		return fmt.Errorf("INVALID_REQUEST_ID: request_id must contain 1-128 letters, digits, underscores, or hyphens")
	}
	return nil
}

// ExecJobInfo is one tracked debuggee job in the dbg_status/usb_status view.
// Only debuggee jobs are tracked: that view is about the target under test,
// and debugger-side helpers (the USB simulator included) have their own.
type ExecJobInfo struct {
	JobID    string   `json:"job_id"`
	Command  []string `json:"command,omitempty"`
	State    string   `json:"state,omitempty"`
	ExitCode *int     `json:"exit_code,omitempty"`
	Warning  string   `json:"warning,omitempty"`
}

// ExecAsyncStartResp is the vm_exec_async_run result.
type ExecAsyncStartResp struct {
	Machine      string `json:"machine"`
	JobID        string `json:"job_id"`
	RequestID    string `json:"request_id,omitempty"`
	State        string `json:"state"`
	Warning      string `json:"warning,omitempty"`
	BSODDetected bool   `json:"bsod_detected,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ExecAsyncStatusResp is the vm_exec_async_status / vm_exec_async_kill result.
type ExecAsyncStatusResp struct {
	Machine         string `json:"machine"`
	JobID           string `json:"job_id"`
	RequestID       string `json:"request_id,omitempty"`
	State           string `json:"state,omitempty"`
	TimedOut        bool   `json:"timed_out,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	Warning         string `json:"warning,omitempty"`
}

// execJobRecord is the orchestrator's memory of a debuggee job it started.
type execJobRecord struct {
	JobID   string
	Command []string
}

// ExecAsyncRun starts a command on a machine and returns as soon as the job
// exists, without waiting for it to exit.
func (o *Orchestrator) ExecAsyncRun(ctx context.Context, machine Machine, command []string, env map[string]string, cwd string) (*ExecAsyncStartResp, error) {
	return o.ExecAsyncRunWithRequest(ctx, machine, command, env, cwd, "")
}

func (o *Orchestrator) ExecAsyncRunWithRequest(ctx context.Context, machine Machine, command []string, env map[string]string, cwd, requestID string) (*ExecAsyncStartResp, error) {
	if err := validateExecRequestID(requestID); err != nil {
		return nil, err
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return nil, fmt.Errorf("command is required")
	}
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	js, err := client.ProcessRun(ctx, &ProcessRunReq{
		Command:    command,
		RequestID:  requestID,
		Cwd:        cwd,
		Env:        env,
		StdoutMode: "capture",
		StderrMode: "capture",
	})
	if err != nil {
		return nil, fmt.Errorf("JOB_START_FAILED: %w", err)
	}

	resp := &ExecAsyncStartResp{Machine: string(machine), JobID: js.JobID, RequestID: js.RequestID, State: js.State}
	if requestID != "" && js.RequestID != requestID {
		return resp, fmt.Errorf("REQUEST_ID_UNSUPPORTED: guest accepted job %s but did not acknowledge request_id; use job_id for status and do not retry this launch", js.JobID)
	}
	if machine != MachineDebuggee {
		return resp, nil
	}
	o.trackDebuggeeJob(js.JobID, command)
	// A debuggee program can break into the debugger or bugcheck immediately;
	// say so here rather than leaving the caller to discover it by timeout.
	if warning, bsodDetected := o.checkStoppedWarning(ctx, 1*time.Second, "vm_exec_async_run"); warning != "" {
		resp.Warning = warning
		resp.BSODDetected = bsodDetected
	}
	return resp, nil
}

// ExecAsyncStatus returns the state and captured output of one job.
func (o *Orchestrator) ExecAsyncStatus(ctx context.Context, machine Machine, jobID string) (*ExecAsyncStatusResp, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("job_id is required")
	}
	client, err := o.machineClientForQuery(machine)
	if err != nil {
		return nil, err
	}
	resp := &ExecAsyncStatusResp{Machine: string(machine), JobID: jobID}

	if machine == MachineDebuggee && o.WinDBG != nil {
		if ds, err := o.WinDBG.TargetStatus(ctx); err == nil && ds.TargetState == "stopped" {
			// The kernel is halted: the process may be frozen mid-syscall and
			// its exit status cannot be queried at all.
			resp.State = execJobFrozenState
			resp.Warning = stoppedStatusWarning("vm_exec_async_status", ds)
			if resp.Warning == "" {
				resp.Warning = "debuggee is stopped in the kernel debugger; the process is frozen and its status cannot be reliably determined. Use dbg_resume to resume, then check vm_exec_async_status again."
			} else {
				resp.Warning += "; the process is frozen and its status cannot be reliably determined until the target resumes"
			}
			return resp, nil
		}
	}

	js, err := client.ProcessStatus(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("JOB_NOT_FOUND: job %q on the %s: %w", jobID, machine, err)
	}
	resp.State = js.State
	resp.RequestID = js.RequestID
	resp.TimedOut = js.TimedOut
	resp.ExitCode = js.ExitCode
	resp.Stdout = js.Stdout
	resp.Stderr = js.Stderr
	resp.StdoutTruncated = js.StdoutTruncated
	resp.StderrTruncated = js.StderrTruncated
	return resp, nil
}

// ExecAsyncStatusByRequest resolves a caller-owned request ID after a launch
// response was lost. The mapping lives in WinExecutor, so MCP restarts do not
// lose it while the guest service remains alive.
func (o *Orchestrator) ExecAsyncStatusByRequest(ctx context.Context, machine Machine, requestID string) (*ExecAsyncStatusResp, error) {
	if requestID == "" {
		return nil, fmt.Errorf("request_id is required")
	}
	if err := validateExecRequestID(requestID); err != nil {
		return nil, err
	}
	client, err := o.machineClientForQuery(machine)
	if err != nil {
		return nil, err
	}
	js, err := client.ProcessByRequest(ctx, requestID)
	if err != nil {
		return nil, fmt.Errorf("JOB_LOOKUP_FAILED: request_id %q on the %s: %w", requestID, machine, err)
	}
	return o.ExecAsyncStatus(ctx, machine, js.JobID)
}

// ExecAsyncKill stops a job and returns its resulting status. Stopping a job
// that already exited or was never started is a successful no-op, so cleanup
// stays safe to retry.
func (o *Orchestrator) ExecAsyncKill(ctx context.Context, machine Machine, jobID string) (*ExecAsyncStatusResp, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("job_id is required")
	}
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	if err := o.stopJobIfRunning(ctx, client, jobID); err != nil {
		return nil, fmt.Errorf("JOB_STOP_FAILED: %w", err)
	}
	return o.ExecAsyncStatus(ctx, machine, jobID)
}

func (o *Orchestrator) trackDebuggeeJob(jobID string, command []string) {
	o.execMu.Lock()
	defer o.execMu.Unlock()
	for _, job := range o.debuggeeJobs {
		if job.JobID == jobID {
			return
		}
	}
	o.debuggeeJobs = append(o.debuggeeJobs, execJobRecord{
		JobID:   jobID,
		Command: append([]string(nil), command...),
	})
	if excess := len(o.debuggeeJobs) - execJobHistoryLimit; excess > 0 {
		o.debuggeeJobs = append([]execJobRecord(nil), o.debuggeeJobs[excess:]...)
	}
}

func (o *Orchestrator) trackedDebuggeeJobs() []execJobRecord {
	o.execMu.Lock()
	defer o.execMu.Unlock()
	return append([]execJobRecord(nil), o.debuggeeJobs...)
}

// clearDebuggeeJobs drops the tracked jobs after a reset. They do not survive a
// reboot, and reporting them afterwards would invent processes that are gone.
func (o *Orchestrator) clearDebuggeeJobs() {
	o.execMu.Lock()
	defer o.execMu.Unlock()
	o.debuggeeJobs = nil
}

// trackedDebuggeeJobImagePaths returns the absolute image paths of the tracked
// jobs, for the reset's kill-by-path sweep. Killing the jobs themselves only
// reaches the processes WinExecutor started; sweeping by image path also
// catches a copy one of them re-launched outside job tracking.
func (o *Orchestrator) trackedDebuggeeJobImagePaths() []string {
	var paths []string
	seen := make(map[string]bool)
	for _, job := range o.trackedDebuggeeJobs() {
		if len(job.Command) == 0 {
			continue
		}
		image := strings.TrimSpace(job.Command[0])
		// Only an absolute Windows path is usable as a prefix; a bare
		// executable name would match no process image path at all.
		if !strings.Contains(image, `:\`) && !strings.HasPrefix(image, `\\`) {
			continue
		}
		key := strings.ToLower(image)
		if seen[key] {
			continue
		}
		seen[key] = true
		paths = append(paths, image)
	}
	return paths
}

// debuggeeExecJobStatus renders the tracked debuggee jobs for dbg_status and
// usb_status. debuggerStatus is the target status already read by the caller,
// or nil when it could not be read.
func (o *Orchestrator) debuggeeExecJobStatus(ctx context.Context, debuggerStatus *DebuggerStatus) []ExecJobInfo {
	// An empty list renders as [] rather than null: "no jobs" is a fact the
	// caller can read, not a missing field.
	tracked := o.trackedDebuggeeJobs()
	jobs := make([]ExecJobInfo, 0, len(tracked))
	if len(tracked) == 0 {
		return jobs
	}
	frozen := debuggerStatus != nil && debuggerStatus.TargetState == "stopped"
	for _, record := range tracked {
		info := ExecJobInfo{JobID: record.JobID, Command: record.Command}
		switch {
		case frozen:
			info.State = execJobFrozenState
			info.Warning = "debuggee is stopped in WinDBG; the process is frozen and its status cannot be reliably determined. If the debuggee rebooted, this job no longer exists — start a new one with vm_exec_async_run after resuming."
		case o.Debuggee == nil:
			info.State = "unknown"
			info.Warning = "debuggee WinExecutor is not configured"
		default:
			js, err := o.Debuggee.ProcessStatus(ctx, record.JobID)
			if err != nil {
				info.State = "unknown"
				info.Warning = "could not reach debuggee WinExecutor to check job status"
			} else {
				info.State = js.State
				info.ExitCode = js.ExitCode
			}
		}
		jobs = append(jobs, info)
	}
	return jobs
}
