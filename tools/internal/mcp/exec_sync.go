package mcp

import (
	"context"
	"fmt"
	"time"
)

// The common MCP caller has a 30-second deadline. Leave room for transport,
// guest status, and response serialization instead of waiting the full 30s.
const vmExecWaitLimit = 20 * time.Second
const vmExecToolLimit = 25 * time.Second

// ExecRecoverable launches once and bounds the synchronous wait so ordinary
// long jobs return a handle before a 30-second caller deadline. If launching
// itself outlasts the deadline, a caller-supplied request ID recovers the job.
// timeoutMs is enforced by WinExecutor even after this request returns.
func (o *Orchestrator) ExecRecoverable(ctx context.Context, machine Machine, command []string, timeoutMs int, requestID string) (*ExecResult, error) {
	return o.execRecoverableWithWait(ctx, machine, command, timeoutMs, requestID, vmExecWaitLimit)
}

func (o *Orchestrator) execRecoverableWithWait(ctx context.Context, machine Machine, command []string, timeoutMs int, requestID string, wait time.Duration) (*ExecResult, error) {
	if timeoutMs <= 0 {
		timeoutMs = 30000
	}
	if timeoutMs > 86400000 {
		return nil, fmt.Errorf("INVALID_TIMEOUT: timeout_ms must be at most 86400000")
	}
	if err := validateExecRequestID(requestID); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	client, err := o.machineClient(ctx, machine)
	if err != nil {
		return nil, err
	}
	js, err := client.ProcessRun(ctx, &ProcessRunReq{
		Command: command, RequestID: requestID, TimeoutMs: timeoutMs,
		StdoutMode: "capture", StderrMode: "capture",
	})
	if err != nil {
		return nil, fmt.Errorf("JOB_START_FAILED: %w", err)
	}
	if requestID != "" && js.RequestID != requestID {
		return &ExecResult{JobID: js.JobID, State: js.State}, fmt.Errorf("REQUEST_ID_UNSUPPORTED: guest accepted job %s but did not acknowledge request_id; use job_id for status and do not retry this launch", js.JobID)
	}
	for {
		// The launch response can race process exit and contain only an early
		// output snapshot. Read status once even when it already says exited.
		statusCtx, cancelStatus := context.WithTimeout(ctx, 2*time.Second)
		latest, statusErr := client.ProcessStatus(statusCtx, js.JobID)
		cancelStatus()
		if statusErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if machine == MachineDebuggee {
				o.trackDebuggeeJob(js.JobID, command)
			}
			return &ExecResult{JobID: js.JobID, RequestID: js.RequestID, State: "unknown", Warning: "job started but status is unavailable; poll vm_exec_async_status: " + statusErr.Error()}, nil
		}
		js = latest
		if js.State == "exited" || js.State == "failed" || js.State == "killed" || js.State == "lost" {
			return execResultFromJob(js)
		}
		if time.Now().After(deadline) {
			if machine == MachineDebuggee {
				o.trackDebuggeeJob(js.JobID, command)
			}
			return execResultFromJob(js)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func execResultFromJob(js *JobStatus) (*ExecResult, error) {
	result := &ExecResult{
		JobID: js.JobID, RequestID: js.RequestID, State: js.State,
		ExitCode: js.ExitCode, Stdout: normalizeCommandOutput(js.Stdout),
		Stderr: normalizeCommandOutput(js.Stderr), StdoutTruncated: js.StdoutTruncated,
		StderrTruncated: js.StderrTruncated, TimedOut: js.TimedOut,
	}
	if js.TimedOut {
		return result, fmt.Errorf("TIMEOUT: command exceeded its guest runtime limit")
	}
	if js.ExitCode != nil && *js.ExitCode != 0 {
		return result, fmt.Errorf("command exited with code %d: %s", *js.ExitCode, js.Stderr)
	}
	if js.State == "failed" || js.State == "lost" {
		return result, fmt.Errorf("JOB_FAILED: guest job entered state %s", js.State)
	}
	if js.State == "killed" {
		return result, fmt.Errorf("JOB_KILLED: guest job was stopped before completion")
	}
	return result, nil
}
