package mcp

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPnpRestartDeviceValidation(t *testing.T) {
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	if _, err := orch.PnpRestartDevice(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "instance_id") {
		t.Fatalf("empty instance error = %v", err)
	}

	state.Store("stopped")
	if _, err := orch.PnpRestartDevice(context.Background(), `USB\VID_1234\1`); err == nil || !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("stopped-target error = %v", err)
	}
}
