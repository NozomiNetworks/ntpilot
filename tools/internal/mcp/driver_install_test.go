package mcp

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDriverInstallRejectsAmbiguousModesAndArguments(t *testing.T) {
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	tests := []struct {
		req  DriverInstallRequest
		code string
	}{
		{DriverInstallRequest{Mode: "automatic"}, "DRIVER_MODE_INVALID"},
		{DriverInstallRequest{Mode: DriverInstallPnPExisting}, "DRIVER_ARGUMENT_INVALID"},
		{DriverInstallRequest{Mode: DriverInstallPnPRoot, INFPath: "driver.inf"}, "DRIVER_ARGUMENT_INVALID"},
		{DriverInstallRequest{Mode: DriverInstallPnPRoot, INFPath: "driver.inf", HardwareID: `usb\vid_1234`}, "DRIVER_ARGUMENT_INVALID"},
		{DriverInstallRequest{Mode: DriverInstallLegacy, SysPath: "driver.inf", ServiceName: "driver"}, "DRIVER_ARGUMENT_INVALID"},
		{DriverInstallRequest{Mode: DriverInstallLegacy, SysPath: "driver.sys", ServiceName: `bad name`}, "DRIVER_ARGUMENT_INVALID"},
	}
	for _, tc := range tests {
		_, err := orch.InstallDebuggeeDriver(context.Background(), tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.code) {
			t.Errorf("request %+v: error = %v, want %s", tc.req, err, tc.code)
		}
	}
}

func TestDriverInstallHelpers(t *testing.T) {
	if got := publishedINFName("Published Name : oem42.inf\n"); got != "oem42.inf" {
		t.Fatalf("published INF = %q", got)
	}
	if !isServiceMissing("OpenService FAILED 1060") {
		t.Fatal("SC 1060 should mean missing")
	}
	if !isServicePendingDelete("CreateService FAILED 1072: marked for deletion") {
		t.Fatal("SC 1072 should require a reboot")
	}
	if got := parseServiceState("STATE              : 4  RUNNING"); got != "RUNNING" {
		t.Fatalf("service state = %q", got)
	}
}

func TestDriverInstallRequiresRunningDebuggee(t *testing.T) {
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	_, err := orch.InstallDebuggeeDriver(context.Background(), DriverInstallRequest{Mode: DriverInstallLegacy})
	if err == nil || !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("error = %v, want DEBUGGEE_STOPPED", err)
	}
}
