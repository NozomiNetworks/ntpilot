package mcp

import (
	"context"
	"strings"
	"testing"
	"time"
)

func waitForVMOperation(t *testing.T, orch *Orchestrator, id string) *VMOperation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, err := orch.VMOperationStatus(id)
		if err != nil {
			t.Fatalf("VMOperationStatus: %v", err)
		}
		if op.State != VMOperationQueued && op.State != VMOperationRunning {
			return op
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("VM operation %s did not finish", id)
	return nil
}

func TestVMOperationRunsAfterInitiatingContextEnds(t *testing.T) {
	shortReconcileBudgets(t, 5*time.Second)
	lab := newFakeLab(t)
	orch := lab.orchestrator(t)

	requestCtx, cancel := context.WithCancel(context.Background())
	_ = requestCtx // StartVMOperation deliberately does not accept request context.
	op, err := orch.StartVMOperation(VMOperationResetDebuggee)
	if err != nil {
		t.Fatalf("StartVMOperation: %v", err)
	}
	cancel()
	if op.OperationID == "" || op.State != VMOperationQueued {
		t.Fatalf("unexpected accepted operation: %+v", op)
	}

	finished := waitForVMOperation(t, orch, op.OperationID)
	if finished.State != VMOperationSucceeded || finished.Result == nil || finished.Result.VM == nil {
		t.Fatalf("operation did not preserve its result: %+v", finished)
	}
	if finished.Result.VM.VM != "dbge" {
		t.Fatalf("reset VM = %q, want dbge", finished.Result.VM.VM)
	}
}

func TestVMOperationRejectsOverlap(t *testing.T) {
	client, server := fakePortal(t)
	defer server.Close()
	first := &VMOperation{OperationID: "vmop-active", Kind: VMOperationResetDebuggee, State: VMOperationRunning}
	orch := &Orchestrator{
		Portal: client,
		vmOps:  map[string]*VMOperation{first.OperationID: first},
		vmOpID: first.OperationID,
	}
	_, err := orch.StartVMOperation(VMOperationResetDebugger)
	if err == nil || !strings.Contains(err.Error(), "VM_OPERATION_IN_PROGRESS") {
		t.Fatalf("overlap error = %v", err)
	}
}
