package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

const (
	VMOperationQueued    = "queued"
	VMOperationRunning   = "running"
	VMOperationSucceeded = "succeeded"
	VMOperationFailed    = "failed"

	VMOperationRestoreLab      = "restore_lab"
	VMOperationRestoreDebugger = "restore_debugger"
	VMOperationRestoreDebuggee = "restore_debuggee"
	VMOperationResetDebugger   = "reset_debugger"
	VMOperationResetDebuggee   = "reset_debuggee"

	// VMResetResp.Action values: what the operation did to the VM it names.
	VMActionRestore = "restore"
	VMActionReset   = "reset"
)

// RestoreOperationKind maps a machine to the vm_restore_async operation kind.
// MachineBoth restores the whole lab.
func RestoreOperationKind(machine Machine) (string, error) {
	switch machine {
	case MachineDebugger:
		return VMOperationRestoreDebugger, nil
	case MachineDebuggee:
		return VMOperationRestoreDebuggee, nil
	case MachineBoth:
		return VMOperationRestoreLab, nil
	default:
		return "", fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger, debuggee, or both", machine)
	}
}

// ResetOperationKind maps a machine to the vm_reset_async operation kind. A
// reset addresses exactly one VM.
func ResetOperationKind(machine Machine) (string, error) {
	switch machine {
	case MachineDebugger:
		return VMOperationResetDebugger, nil
	case MachineDebuggee:
		return VMOperationResetDebuggee, nil
	default:
		return "", fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger or debuggee", machine)
	}
}

var vmOperationCounter atomic.Uint64

// VMOperation is a pollable lifecycle operation. Recent completed records
// remain in memory so losing the initiating HTTP response does not lose the
// result; the registry bounds retained history when later operations start.
type VMOperation struct {
	OperationID    string             `json:"operation_id"`
	Kind           string             `json:"kind"`
	State          string             `json:"state"`
	Phase          string             `json:"phase,omitempty"`
	VM             string             `json:"vm,omitempty"`
	CreatedAt      time.Time          `json:"created_at"`
	StartedAt      *time.Time         `json:"started_at,omitempty"`
	EndedAt        *time.Time         `json:"ended_at,omitempty"`
	ErrorCode      string             `json:"error_code,omitempty"`
	Error          string             `json:"error,omitempty"`
	OutcomeUnknown bool               `json:"outcome_unknown,omitempty"`
	Result         *VMOperationResult `json:"result,omitempty"`
}

// VMOperationResult carries whichever shape the operation produced: VM is one
// VM's reset or restore, LabRestore is the whole-lab restore.
type VMOperationResult struct {
	VM         *VMResetResp    `json:"vm,omitempty"`
	LabRestore *LabRestoreResp `json:"lab_restore,omitempty"`
}

func nextVMOperationID() string {
	return fmt.Sprintf("vmop-%d-%d", time.Now().UTC().Unix(), vmOperationCounter.Add(1))
}

// StartVMOperation accepts a lifecycle operation and returns before portal or
// reconciliation work begins. Only one lifecycle operation may run at a time,
// because every reset shares the same debugger session and reconciliation
// state even when it addresses only one VM.
func (o *Orchestrator) StartVMOperation(kind string) (*VMOperation, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_OPERATION_UNAVAILABLE: vm-manager is not configured")
	}
	vm, err := o.vmOperationTarget(kind)
	if err != nil {
		return nil, err
	}

	o.vmOpMu.Lock()
	if active := o.vmOps[o.vmOpID]; active != nil && (active.State == VMOperationQueued || active.State == VMOperationRunning) {
		clone := *active
		o.vmOpMu.Unlock()
		return &clone, fmt.Errorf("VM_OPERATION_IN_PROGRESS: operation %s (%s) is already %s", active.OperationID, active.Kind, active.State)
	}
	if o.vmOps == nil {
		o.vmOps = make(map[string]*VMOperation)
	}
	o.pruneVMOperationsLocked(64)
	op := &VMOperation{
		OperationID: nextVMOperationID(),
		Kind:        kind,
		State:       VMOperationQueued,
		Phase:       "queued",
		VM:          vm,
		CreatedAt:   time.Now().UTC(),
	}
	o.vmOps[op.OperationID] = op
	o.vmOpID = op.OperationID
	clone := *op
	o.vmOpMu.Unlock()

	go o.runVMOperation(op.OperationID)
	return &clone, nil
}

func (o *Orchestrator) pruneVMOperationsLocked(limit int) {
	if limit < 1 || len(o.vmOps) < limit {
		return
	}
	for len(o.vmOps) >= limit {
		var oldestID string
		var oldest time.Time
		for id, candidate := range o.vmOps {
			if candidate == nil || candidate.State == VMOperationQueued || candidate.State == VMOperationRunning {
				continue
			}
			if oldestID == "" || candidate.CreatedAt.Before(oldest) {
				oldestID = id
				oldest = candidate.CreatedAt
			}
		}
		if oldestID == "" {
			return
		}
		delete(o.vmOps, oldestID)
	}
}

func (o *Orchestrator) vmOperationTarget(kind string) (string, error) {
	switch kind {
	case VMOperationRestoreLab:
		return "lab", nil
	case VMOperationRestoreDebugger, VMOperationResetDebugger:
		return o.Portal.DebuggerVM(), nil
	case VMOperationRestoreDebuggee, VMOperationResetDebuggee:
		return o.Portal.DebuggeeVM(), nil
	default:
		return "", fmt.Errorf("INVALID_VM_OPERATION: unsupported operation kind %q", kind)
	}
}

func (o *Orchestrator) VMOperationStatus(operationID string) (*VMOperation, error) {
	if strings.TrimSpace(operationID) == "" {
		return nil, fmt.Errorf("operation_id is required")
	}
	o.vmOpMu.Lock()
	defer o.vmOpMu.Unlock()
	op := o.vmOps[operationID]
	if op == nil {
		return nil, fmt.Errorf("VM_OPERATION_NOT_FOUND: no VM operation %q", operationID)
	}
	clone := *op
	return &clone, nil
}

func (o *Orchestrator) setVMOperationPhase(operationID, phase string) {
	o.vmOpMu.Lock()
	defer o.vmOpMu.Unlock()
	if op := o.vmOps[operationID]; op != nil {
		op.Phase = phase
	}
}

func (o *Orchestrator) runVMOperation(operationID string) {
	now := time.Now().UTC()
	o.vmOpMu.Lock()
	op := o.vmOps[operationID]
	if op == nil {
		o.vmOpMu.Unlock()
		return
	}
	op.State = VMOperationRunning
	op.Phase = "starting"
	op.StartedAt = &now
	kind := op.Kind
	o.vmOpMu.Unlock()

	// The operation is intentionally detached from the initiating MCP request.
	// Its own deadline is the authority after the operation ID is returned.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	note := func(phase string) { o.setVMOperationPhase(operationID, phase) }

	result := &VMOperationResult{}
	var err error
	switch kind {
	case VMOperationRestoreLab:
		result.LabRestore, err = o.restoreLab(ctx, note)
	case VMOperationRestoreDebugger:
		result.VM, err = o.vmRestoreOneWithPhase(ctx, "debugger", note)
	case VMOperationRestoreDebuggee:
		result.VM, err = o.vmRestoreOneWithPhase(ctx, "debuggee", note)
	case VMOperationResetDebugger:
		result.VM, err = o.vmResetOneWithPhase(ctx, "debugger", note)
	case VMOperationResetDebuggee:
		result.VM, err = o.vmResetOneWithPhase(ctx, "debuggee", note)
	default:
		err = fmt.Errorf("INVALID_VM_OPERATION: unsupported operation kind %q", kind)
	}

	ended := time.Now().UTC()
	o.vmOpMu.Lock()
	defer o.vmOpMu.Unlock()
	op = o.vmOps[operationID]
	if op == nil {
		return
	}
	op.EndedAt = &ended
	if err == nil {
		op.State = VMOperationSucceeded
		op.Phase = "complete"
		op.Result = result
		return
	}
	op.State = VMOperationFailed
	op.Phase = "failed"
	op.Error = err.Error()
	op.ErrorCode = operationErrorCode(err)
	op.OutcomeUnknown = vmOperationOutcomeUnknown(err)
}

func operationErrorCode(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if idx := strings.IndexByte(message, ':'); idx > 0 {
		code := message[:idx]
		if strings.ToUpper(code) == code && !strings.ContainsAny(code, " ") {
			return code
		}
	}
	return "VM_OPERATION_FAILED"
}

func vmOperationOutcomeUnknown(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "http request") ||
		strings.Contains(message, "deadline exceeded") ||
		strings.Contains(message, "timeout")
}
