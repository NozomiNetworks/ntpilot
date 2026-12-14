package mcp

import (
	"bytes"
	"context"
	"debug/pe"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func liveOrchestrator(t *testing.T) *Orchestrator {
	t.Helper()
	configPath := os.Getenv("NTPILOT_LIVE_CONFIG")
	if configPath == "" {
		t.Skip("set NTPILOT_LIVE_CONFIG to run live tests")
	}

	if !filepath.IsAbs(configPath) {
		configPath = filepath.Join(moduleRoot(t), configPath)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return NewOrchestrator(cfg.ToOrchestratorConfig())
}

func TestLiveSmokeTest(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := orch.SmokeTest(ctx); err != nil {
		t.Fatalf("smoke test: %v", err)
	}
}

func TestLiveSoftReset(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	st, err := orch.Reset(ctx)
	if err != nil {
		t.Fatalf("soft reset: %v", err)
	}
	if st.Debuggee.State != "running" {
		t.Fatalf("expected running debuggee after soft reset, got %#v", st.Debuggee)
	}
}

func TestLiveRestoreLab(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()

	st, err := orch.RestoreLab(ctx)
	if err != nil {
		t.Fatalf("restore lab: %v", err)
	}
	if err := waitForLiveDebuggeeHealthy(ctx, orch, 6, 5*time.Second); err != nil {
		t.Fatalf("debuggee health did not stay up after the lab restore: %v", err)
	}
	if st.Debugger == "" || st.Debuggee == "" {
		t.Fatalf("expected debugger/debuggee VM names in the restore result, got %#v", st)
	}
	if st.Status.Debuggee.State != "running" {
		t.Fatalf("expected running debuggee after the lab restore, got %#v", st.Status.Debuggee)
	}
}

// TestLiveRestoreLabToolCallE2E is the only live test that goes through
// RegisterTools and the MCP tool-call layer; every other one calls the
// orchestrator directly. It costs a full snapshot revert, which is why it was
// once opt-in, but that left the tool wrapper (its budget and its rendered
// result) with no live coverage in a green run.
func TestLiveRestoreLabToolCallE2E(t *testing.T) {
	orch := liveOrchestrator(t)
	server := gomcp.NewServer(&gomcp.Implementation{Name: "live-test", Version: "0.2.0"}, nil)
	RegisterTools(server, orch, true)

	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()

	client := gomcp.NewClient(&gomcp.Implementation{Name: "live-test-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	server.Connect(ctx, t1, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name: "vm_restore_async", Arguments: map[string]any{"machine": "both"},
	})
	if err != nil {
		t.Fatalf("vm_restore_async tool call: %v", err)
	}
	if result.IsError {
		t.Fatalf("vm_restore_async tool call returned error: %s", textContent(result))
	}
	initial := textContent(result)
	var op VMOperation
	if err := json.Unmarshal([]byte(initial), &op); err != nil {
		t.Fatalf("decode vm_restore_async operation: %v: %s", err, initial)
	}
	for op.State == VMOperationQueued || op.State == VMOperationRunning {
		time.Sleep(2 * time.Second)
		result, err = session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "vm_operation_status", Arguments: map[string]any{"operation_id": op.OperationID},
		})
		if err != nil || result.IsError {
			t.Fatalf("vm_operation_status: err=%v result=%s", err, textContent(result))
		}
		if err := json.Unmarshal([]byte(textContent(result)), &op); err != nil {
			t.Fatalf("decode vm_operation_status: %v", err)
		}
	}
	if op.State != VMOperationSucceeded || op.Result == nil || op.Result.LabRestore == nil {
		t.Fatalf("vm_restore_async operation failed: %+v", op)
	}

	if err := waitForLiveDebuggeeHealthy(ctx, orch, 6, 5*time.Second); err != nil {
		t.Fatalf("debuggee health did not stay up after the vm_restore_async tool call: %v", err)
	}

	text := textContent(result)
	if !strings.Contains(text, "NTPILOT-DEBUGGER-CLEAN") && !strings.Contains(text, "NTPILOT-CLEAN") {
		t.Logf("vm_restore_async tool result: %s", text)
	}
	if !strings.Contains(text, "running") {
		t.Fatalf("expected running state in the vm_restore_async tool result, got %s", text)
	}
}

func TestLiveListDevicesInterfacesAndRestart(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	devices, err := orch.pnpEnumDevices(ctx, true, "USB", "", false, false)
	if err != nil {
		t.Fatalf("DebuggeeListDevices: %v", err)
	}
	if len(devices) == 0 {
		t.Fatal("expected at least one connected USB-class device")
	}

	interfaces, err := orch.pnpEnumInterfaces(ctx, "{4d1e55b2-f16f-11cf-88cb-001111000030}", true)
	if err != nil {
		t.Fatalf("DebuggeeListInterfaces: %v", err)
	}
	if len(interfaces) == 0 {
		t.Fatal("expected at least one HID interface")
	}
	if interfaces[0].DeviceInstanceID == "" {
		t.Fatalf("expected interface to include a device instance ID: %#v", interfaces[0])
	}

	if _, err := orch.DebuggeeExec(ctx, []string{"pnputil", "/restart-device", interfaces[0].DeviceInstanceID}, 60000); err != nil {
		t.Fatalf("pnputil /restart-device: %v", err)
	}
}

func TestLiveInstallDriverPackage(t *testing.T) {
	configuredLiveDriverINF(t)
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	infPath := liveDriverPackageINF(t, orch, ctx)
	remoteDir := liveDriverStagingDir(t, orch, "live-driver-install")

	// This restages an existing package to cover host upload and pnputil
	// command plumbing; it does not prove first-time installation or loading.
	result, err := orch.PnpInstallDriver(ctx, infPath, remoteDir, false)
	if err != nil {
		t.Fatalf("DebuggeeInstallDriverPackage: %v", err)
	}
	if result.RemoteINFPath == "" || len(result.UploadedFiles) == 0 || result.Installed || !strings.Contains(strings.ToLower(result.Stdout), "success") {
		t.Fatalf("unexpected install result: %#v", result)
	}
}

func TestLiveLegacyDriverInstall(t *testing.T) {
	configured := strings.TrimSpace(os.Getenv("NTPILOT_LIVE_DRIVER_SYS"))
	if configured == "" {
		t.Skip("set NTPILOT_LIVE_DRIVER_SYS to a host-local .sys fixture that supports the legacy loading lifecycle")
	}
	sysPath := configured
	if !filepath.IsAbs(sysPath) {
		sysPath = filepath.Join(moduleRoot(t), sysPath)
	}
	sysPath, err := filepath.Abs(sysPath)
	if err != nil {
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS: resolve host-local path %q: %v", configured, err)
	}
	info, err := os.Stat(sysPath)
	if err != nil {
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS must name a readable host-local .sys file (%q): %v", sysPath, err)
	}
	if info.IsDir() || !strings.EqualFold(filepath.Ext(sysPath), ".sys") {
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS must name a host-local .sys file, got %q", sysPath)
	}
	f, err := os.Open(sysPath)
	if err != nil {
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS file is not readable (%q): %v", sysPath, err)
	}
	image, peErr := pe.NewFile(f)
	_ = f.Close()
	if peErr != nil {
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS is not a valid PE image (%q): %v", sysPath, peErr)
	}
	if image.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		_ = image.Close()
		t.Fatalf("NTPILOT_LIVE_DRIVER_SYS must be an amd64 PE image for this lab, got machine %#x", image.Machine)
	}
	_ = image.Close()

	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	requireLiveDebuggeeRunning(t, ctx, orch, 60*time.Second)

	const service = "NTPilotManualLoad"
	var result *DriverInstallResult
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cleanupCancel()
		_, _ = orch.DebuggeeExec(cleanupCtx, []string{"sc.exe", "stop", service}, 30000)
		_, _ = orch.DebuggeeExec(cleanupCtx, []string{"sc.exe", "delete", service}, 30000)
		if result != nil && result.RemotePath != "" {
			_, _ = orch.Debuggee.FileDelete(cleanupCtx, &FileDeleteReq{Path: result.RemotePath, MissingOK: true})
		}
		query, queryErr := orch.DebuggeeExec(cleanupCtx, []string{"sc.exe", "query", service}, 30000)
		if queryErr == nil || !isServiceMissing(execText(query, queryErr)) {
			t.Logf("legacy service did not disappear after stop/delete; rebooting debuggee to finish deferred deletion")
			if _, resetErr := orch.VMResetDebuggee(cleanupCtx); resetErr != nil {
				t.Errorf("cleanup reset: %v", resetErr)
			} else {
				query, queryErr = orch.DebuggeeExec(cleanupCtx, []string{"sc.exe", "query", service}, 30000)
				if queryErr == nil || !isServiceMissing(execText(query, queryErr)) {
					t.Errorf("legacy service still exists after cleanup reboot: %s", execText(query, queryErr))
				}
			}
		}
	}()
	result, err = orch.InstallDebuggeeDriver(ctx, DriverInstallRequest{
		Mode: DriverInstallLegacy, SysPath: sysPath, ServiceName: service, Start: true,
	})
	if err != nil {
		t.Fatalf("legacy driver install: %v (result=%+v)", err, result)
	}
	if result.ServiceState != "RUNNING" || !result.LoadedModule {
		t.Fatalf("legacy driver was not loaded: %+v", result)
	}
	if !strings.Contains(result.Warning, "does not create a PnP devnode") {
		t.Fatalf("legacy result omitted the AddDevice warning: %+v", result)
	}
}

func TestLiveDebuggeeStatusCycle(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	requireLiveDebuggeeRunning(t, ctx, orch, 30*time.Second)

	stopResult, err := orch.DebuggeeStop(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStop: %v", err)
	}
	if stopResult.TargetState != "stopped" {
		t.Fatalf("expected stopped, got %s", stopResult.TargetState)
	}

	startResult, err := orch.resumeImmediate(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStart: %v", err)
	}
	if startResult.TargetState != "running" {
		t.Fatalf("expected running, got %s", startResult.TargetState)
	}
}

func TestLiveWinDBGAttachFromDetached(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()

	if orch.Debuggee == nil {
		t.Fatal("debuggee client is not configured")
	}
	if _, err := orch.Debuggee.Health(ctx); err != nil {
		t.Fatalf("debuggee WinExecutor must be reachable before detach/attach cycle: %v", err)
	}

	detached, err := orch.WinDBG.Detach(ctx)
	if err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if detached.SessionState != "detached" {
		t.Fatalf("expected detached session after Detach, got %#v", detached)
	}

	st, err := orch.WinDBG.Attach(ctx)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if st.SessionState != "attached" {
		ready, waitErr := orch.waitForStartupDebuggerReady(ctx, nil, st, startupWinDBGSettleWait)
		if waitErr != nil {
			t.Fatalf("waitForStartupDebuggerReady after attach returned session=%s target=%s: %v", st.SessionState, st.TargetState, waitErr)
		}
		st = ready
	}
	if st.TargetState != "running" {
		running, ensureErr := orch.ensureStartupDebuggerRunning(ctx, nil, st)
		if ensureErr != nil {
			t.Fatalf("ensureStartupDebuggerRunning after attach: %v", ensureErr)
		}
		st = running
	}
	t.Logf("attach status: session=%s target=%s event=%q", st.SessionState, st.TargetState, st.LastEvent)
	if st.SessionState != "attached" || st.TargetState != "running" {
		t.Fatalf("expected ready/running after attach from detached, got %#v", st)
	}
}

func TestLiveSimulatorAttachDetach(t *testing.T) {
	simPath := os.Getenv("NTPILOT_SIMULATOR_PATH")
	if simPath == "" {
		simPath = filepath.Join(moduleRoot(t), "build", "usbip-bulk.exe")
	}

	orch := liveOrchestrator(t)

	data, err := os.ReadFile(simPath)
	if os.IsNotExist(err) {
		t.Skipf("simulator binary not found at %s; build it with `make busbip-sample` or set NTPILOT_SIMULATOR_PATH", simPath)
	}
	if err != nil {
		t.Fatalf("read simulator binary %s: %v", simPath, err)
	}

	simName := filepath.Base(simPath)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	if _, err := orch.SimulatorStop(ctx); err != nil {
		t.Logf("initial simulator cleanup warning: %v", err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanupCancel()
		if _, err := orch.SimulatorStop(cleanupCtx); err != nil {
			t.Logf("final simulator cleanup warning: %v", err)
		}
	}()

	up, err := orch.SimulatorUpload(ctx, simName, data)
	if err != nil {
		t.Fatalf("simulator upload: %v", err)
	}
	if up.Path == "" {
		t.Fatalf("simulator upload returned empty path")
	}

	attached, err := orch.SimulatorAttach(ctx, nil)
	if err != nil {
		t.Fatalf("simulator attach: %v", err)
	}
	if attached.Warning != "" {
		t.Logf("attach warning: %s", attached.Warning)
		requireLiveDebuggeeRunning(t, ctx, orch, 30*time.Second)
		time.Sleep(2 * time.Second)
		attached, err = orch.SimulatorAttach(ctx, nil)
		if err != nil {
			t.Fatalf("retry simulator attach: %v", err)
		}
	}
	if attached.AttachmentState != "attached" {
		t.Fatalf("expected attached, got %#v", attached)
	}

	detached, err := orch.SimulatorDetach(ctx)
	if err != nil {
		t.Fatalf("simulator detach: %v", err)
	}
	if detached.AttachmentState != "detached" {
		t.Fatalf("expected detached, got %#v", detached)
	}
}

func TestLiveWinDBGStepCommand(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	requireLiveDebuggeeRunning(t, ctx, orch, 45*time.Second)
	if err := waitForLiveDebuggeeReadyForStepping(ctx, orch, 45*time.Second, 3*time.Second, 1*time.Second); err != nil {
		t.Fatalf("debuggee did not become stable enough for stepping: %v", err)
	}
	if err := prepareLiveDebuggeeForStepping(ctx, orch, 20*time.Second, time.Second); err != nil {
		t.Fatalf("debuggee did not reach a clean stepping stop: %v", err)
	}

	// Consecutive steps exercise the SetExecutionStatus(STEP)+WaitForEvent
	// commit path repeatedly; before the INFINITE-wait fix the second step
	// silently did nothing and the third failed with hr=0x80040205.
	for i := 1; i <= 3; i++ {
		stepResp, err := orch.DebuggerCmd(ctx, "p", 10000)
		if err != nil {
			t.Fatalf("WinDBGStep(p) #%d: %v", i, err)
		}
		if stepResp.TargetStateAfter != "stopped" {
			t.Fatalf("step-over #%d target state after = %q, want stopped", i, stepResp.TargetStateAfter)
		}
	}

	cmdResp, err := orch.DebuggerCmd(ctx, "r rip", 10000)
	if err != nil {
		t.Fatalf("WinDBGCommand after step: %v", err)
	}
	if cmdResp.Output == "" {
		t.Fatal("command output after step is empty")
	}

	if _, err := orch.resumeImmediate(ctx); err != nil {
		t.Fatalf("DebuggeeStart: %v", err)
	}
}

// TestLiveDebuggeeContinueAndBreakpoint exercises the two orchestrator-only
// features (debuggee_continue and windbg_breakpoint) end to end against the live
// KDNET target: set a deferred breakpoint on a hot kernel symbol, continue until
// it fires, then clear it. It never issues hard_reset and always leaves the lab
// with no breakpoints and the target running.
func TestLiveDebuggeeContinueAndBreakpoint(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	requireLiveDebuggeeRunning(t, ctx, orch, 90*time.Second)

	// Always leave the lab clean: no breakpoints, target running. hard_reset is
	// deliberately avoided (it would restore a snapshot with an old breakpoint).
	defer func() {
		cctx, c := context.WithTimeout(context.Background(), 90*time.Second)
		defer c()
		if st, _ := orch.WinDBG.TargetStatus(cctx); st != nil && st.TargetState == "running" {
			if _, err := orch.DebuggeeStop(cctx); err != nil {
				t.Logf("cleanup stop: %v", err)
			}
		}
		if _, err := orch.WinDBGBreakpoint(cctx, "clear", "", false, "", 0, "*"); err != nil {
			t.Logf("cleanup clear breakpoints: %v", err)
		}
		if _, err := orch.resumeImmediate(cctx); err != nil {
			t.Logf("cleanup resume: %v", err)
		}
	}()

	// Stop and clear any stale breakpoints so the assertions are deterministic.
	if _, err := orch.DebuggeeStop(ctx); err != nil {
		t.Fatalf("DebuggeeStop: %v", err)
	}
	if _, err := orch.WinDBGBreakpoint(ctx, "clear", "", false, "", 0, "*"); err != nil {
		t.Fatalf("clear breakpoints: %v", err)
	}

	// Set a deferred breakpoint. nt is always loaded so bu resolves immediately;
	// NtClose is called constantly, so the continue below hits it quickly.
	setResp, err := orch.WinDBGBreakpoint(ctx, "set", "nt!NtClose", false, "", 0, "")
	if err != nil {
		t.Fatalf("WinDBGBreakpoint set: %v", err)
	}
	if setResp.Command != "bu nt!NtClose" {
		t.Fatalf("expected deferred command %q, got %q", "bu nt!NtClose", setResp.Command)
	}
	found := false
	for _, bp := range setResp.Breakpoints {
		if strings.Contains(bp.Location, "NtClose") || strings.Contains(bp.Raw, "NtClose") {
			found = true
			t.Logf("breakpoint set: id=%d enabled=%v deferred=%v addr=%q loc=%q", bp.ID, bp.Enabled, bp.Deferred, bp.Address, bp.Location)
		}
	}
	if !found {
		t.Fatalf("set did not return the nt!NtClose breakpoint; output=%q", setResp.Output)
	}

	// Continue and expect to hit the breakpoint within the wait window.
	hit, err := orch.resumeAndWait(ctx, 30000)
	if err != nil {
		t.Fatalf("DebuggeeContinue: %v", err)
	}
	if !hit.Stopped {
		t.Fatalf("expected to hit nt!NtClose within the window, still running after %dms (%s)", hit.WaitedMs, hit.Warning)
	}
	if hit.StopReason != "breakpoint" {
		t.Fatalf("expected stop_reason=breakpoint, got %q (event=%q)", hit.StopReason, hit.LastEvent)
	}
	if hit.BSODDetected {
		t.Fatalf("unexpected bsod on breakpoint hit: %#v", hit)
	}
	if !orch.stoppedByUs {
		t.Fatalf("a clean breakpoint stop should latch stoppedByUs so a later start does not invalidate state")
	}
	t.Logf("hit breakpoint after %dms: reason=%s event=%q", hit.WaitedMs, hit.StopReason, hit.LastEvent)

	// Clear the breakpoint and verify the list is empty.
	clr, err := orch.WinDBGBreakpoint(ctx, "clear", "", false, "", 0, "*")
	if err != nil {
		t.Fatalf("WinDBGBreakpoint clear: %v", err)
	}
	if len(clr.Breakpoints) != 0 {
		t.Fatalf("expected no breakpoints after clear, got %#v", clr.Breakpoints)
	}

	// With no breakpoint, continue returns still-running after the window.
	idle, err := orch.resumeAndWait(ctx, 3000)
	if err != nil {
		t.Fatalf("DebuggeeContinue (idle): %v", err)
	}
	if idle.Stopped {
		t.Logf("target stopped during idle continue (reason=%s); unusual but not fatal", idle.StopReason)
	} else if idle.TargetState != "running" {
		t.Fatalf("expected running after idle continue, got %s", idle.TargetState)
	} else if idle.Warning == "" {
		t.Fatalf("expected a still-running warning after the idle continue window elapsed")
	}
}

// TestLiveDebuggeeContinueThroughBSOD drives the real DebuggeeContinue path
// through a live bugcheck: with the target running, it launches the crash helper
// mid-wait so DebuggeeContinue observes the stop itself and must classify it as a
// BSOD (bsod_detected + bugcheck_code), then recovers resume-only (no hard_reset).
// TestLiveDebuggeeContinueThroughBSOD is the single bugcheck round in the live
// suite. One crash pays for three layers, which is why the former
// TestLiveBSODRecovery was folded in here rather than crashing the debuggee a
// second time for the middle one:
//
//   - what an agent sees: resumeAndWait reports bsod_detected with a code, and
//     leaves stoppedByUs false so the next resume reconciles;
//   - what the debugger decided: native last_stop_reason=bugcheck from
//     ReadBugCheckData, the summary in last_event, and stoppedWarning's
//     text-parsing fallback agreeing;
//   - whether the lab comes back: recovery driven through dbg_resume alone, with
//     a harness power cycle treated as a failure rather than cleanup.
func TestLiveDebuggeeContinueThroughBSOD(t *testing.T) {
	crashExe := os.Getenv("NTPILOT_LIVE_CRASH_EXE")
	if crashExe == "" {
		crashExe = `C:\lab\bin\notmyfaultc64.exe`
	}
	crashArgs := os.Getenv("NTPILOT_LIVE_CRASH_ARGS")
	if crashArgs == "" {
		crashArgs = "/accepteula /crash 0x01"
	}

	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	// A crash round is only meaningful once the debugger has proven it can
	// reach the target; see requireLiveDebuggerWireReady.
	requireLiveDebuggerWireReady(t, ctx, orch, 90*time.Second)

	if _, err := orch.DebuggeeExec(ctx, []string{"powershell", "-NoProfile", "-Command", fmt.Sprintf(`if (!(Test-Path %q)) { exit 1 }`, crashExe)}, 30000); err != nil {
		t.Fatalf("crash helper missing on debuggee at %s: %v", crashExe, err)
	}

	crashCmd := []string{crashExe}
	if crashArgs != "" {
		crashCmd = append(crashCmd, strings.Fields(crashArgs)...)
	}

	// From here on the debuggee may bugcheck at any moment, so recovery is
	// installed before the crash is scheduled rather than after the assertions.
	// A failed assertion must not strand the VM at a BSOD: the deferred cleanup
	// reports through t.Errorf so the original failure stays the headline.
	//
	// It is also the audit of this test: if the safety net had to power-cycle,
	// the agent-visible path did not recover the lab and this test would
	// otherwise have passed while hiding that. A target parked at the
	// unresumable post-dump break is the one honest exception.
	defer func() {
		res := recoverLiveDebuggeeAfterBugcheck(t, orch)
		if res == nil || res.VMResets == 0 {
			return
		}
		if strings.Contains(res.FallbackReason, "parked") {
			t.Logf("power cycle was unavoidable: %s", res.FallbackReason)
			return
		}
		t.Errorf("the debuggee only came back after the harness power-cycled it, so dbg_resume "+
			"did not recover the lab: %s", res.FallbackReason)
	}()

	// Launch the crash a couple of seconds in, after DebuggeeContinue has read
	// the running status and entered its poll loop, so it never resumes a
	// pre-crashed target and instead witnesses the transition to bugcheck.
	launchErr := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			launchErr <- ctx.Err()
			return
		case <-time.After(2 * time.Second):
		}
		_, err := orch.Debuggee.ProcessRun(ctx, &ProcessRunReq{
			Command:    crashCmd,
			StdoutMode: "capture",
			StderrMode: "capture",
		})
		launchErr <- err
	}()

	// Wait for the crash to land. resumeAndWait can return on a transient
	// non-bugcheck stop (e.g. a spurious "engine execution-status change") before
	// the crash helper's bugcheck arrives; in that case resume and keep waiting
	// rather than failing the whole test on a timing blip.
	var resp *ResumeResp
	bugcheckDeadline := time.Now().Add(4 * time.Minute)
	for {
		r, err := orch.resumeAndWait(ctx, 120000)
		if err != nil {
			t.Fatalf("DebuggeeContinue: %v", err)
		}
		if r.Stopped && r.StopReason == "bugcheck" {
			resp = r
			break
		}
		if time.Now().After(bugcheckDeadline) {
			select {
			case lerr := <-launchErr:
				if lerr != nil {
					t.Fatalf("crash helper never launched (%v); DebuggeeContinue saw no bugcheck", lerr)
				}
			default:
			}
			t.Fatalf("did not observe a bugcheck within the window; last stop=%v reason=%q event=%q", r.Stopped, r.StopReason, strings.TrimSpace(r.LastEvent))
		}
		t.Logf("waiting for bugcheck: interim stop=%v reason=%q event=%q", r.Stopped, r.StopReason, strings.TrimSpace(r.LastEvent))
	}
	if !resp.BSODDetected {
		t.Fatalf("expected bsod_detected=true from DebuggeeContinue, got %#v", resp)
	}
	if !strings.HasPrefix(resp.BugcheckCode, "0x") {
		t.Fatalf("expected a bugcheck_code like 0x..., got %q", resp.BugcheckCode)
	}
	if orch.stoppedByUs {
		t.Fatalf("a bugcheck leaves a reboot pending; stoppedByUs must stay false so the next resume reconciles")
	}
	t.Logf("DebuggeeContinue observed BSOD after %dms: code=%s event=%q", resp.WaitedMs, resp.BugcheckCode, resp.LastEvent)

	// The same stop, asserted one layer down. resumeAndWait reports what an
	// agent sees; these check what the debugger itself decided, and the target
	// is still stopped at the bugcheck here because nothing has resumed it yet.
	//
	// The dbgeng backend must classify the stop natively: nonzero
	// ReadBugCheckData is the authoritative BSOD signal, independent of the
	// text-parsing fallback exercised by stoppedWarning below.
	stopped, err := orch.WinDBG.TargetStatus(ctx)
	if err != nil {
		t.Fatalf("target status at the bugcheck stop: %v", err)
	}
	if stopped.SessionState != "attached" {
		t.Fatalf("expected session ready at bugcheck stop, got %q", stopped.SessionState)
	}
	if stopped.TargetState != "stopped" {
		t.Fatalf("expected the target still stopped at the bugcheck, got %q", stopped.TargetState)
	}
	if stopped.LastStopReason != "bugcheck" {
		t.Fatalf("expected native last_stop_reason=bugcheck, got %q (last_event=%q)", stopped.LastStopReason, stopped.LastEvent)
	}
	if !strings.Contains(strings.ToLower(stopped.LastEvent), "bugcheck") {
		t.Fatalf("expected bugcheck summary in last_event, got %q", stopped.LastEvent)
	}
	if _, bsodDetected := orch.stoppedWarning(ctx, "live_bsod", stopped); !bsodDetected {
		t.Fatalf("expected bsod_detected=true from stoppedWarning, got %#v", stopped)
	}

	// The part that matters. An agent holding a bugchecked lab has dbg_resume
	// and dbg_status and nothing else: no VM reset, nothing below the
	// orchestrator. Detecting the crash and then letting the harness power-cycle
	// proves the detection works and says nothing about whether the product can
	// get the lab back, which is the question an operator actually has.
	recoverLiveDebuggeeThroughResume(t, ctx, orch, 6*time.Minute)
}

// driveDebuggeeResumeUntilHealthy pushes the debuggee back to health using only
// the tools an agent has: dbg_resume to release the crash and ride the boot
// breaks out, dbg_status to watch, and the debuggee's own WinExecutor answering
// as the proof the guest is back. The engine reporting "running" is
// not proof; after a kernel attach it answers from a cached GO.
func driveDebuggeeResumeUntilHealthy(ctx context.Context, orch *Orchestrator, budget time.Duration) (int, error) {
	deadline := time.Now().Add(budget)
	resumes := 0
	lastState := ""
	var lastErr error
	// Far enough apart that a dump write is never interrupted twice in the
	// window it needs, close enough that a stuck target still gets
	// prodded well inside the caller's budget.
	const slowResumeInterval = 30 * time.Second
	lastResume := time.Now().Add(-slowResumeInterval)

	for {
		status, err := orch.GetDbgStatus(ctx)
		if err != nil {
			lastErr = err
		} else {
			lastState = status.Debuggee.State
			if status.Debuggee.State == "running" {
				healthCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, healthErr := orch.Debuggee.Health(healthCtx)
				cancel()
				if healthErr == nil {
					return resumes, nil
				}
				lastErr = healthErr
			}
		}

		if time.Now().After(deadline) {
			return resumes, fmt.Errorf("debuggee not healthy within %s (resumes=%d last target state=%q): %v",
				budget, resumes, lastState, lastErr)
		}

		// A resume against a target that is not stopped issues a break-in, and
		// break-ins are not free: a kernel writing its crash dump that gets
		// interrupted can stop writing and never finish. Resuming every few
		// seconds regardless of state can leave the guest frozen mid-dump and
		// unrecoverable for the whole budget, where letting the dump finish
		// comes back in a fraction of the time.
		//
		// So: release a stop the instant there is one, since that is a break the
		// guest is waiting on. Otherwise back off: "unresponsive" is
		// what a kernel busy writing its dump looks like from here, and the
		// right thing to do with it is wait. A slow probe still covers a target
		// that really is stuck, without pressing one that is making progress.
		stopped := status != nil && status.Debuggee.State == "stopped"
		if stopped || time.Since(lastResume) >= slowResumeInterval {
			resumes++
			lastResume = time.Now()
			if _, err := orch.DebuggeeResume(ctx, 0); err != nil {
				lastErr = err
			}
		}

		select {
		case <-ctx.Done():
			return resumes, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// recoverLiveDebuggeeThroughResume asserts the agent-visible contract: after a
// bugcheck, dbg_resume alone must bring the lab back.
func recoverLiveDebuggeeThroughResume(t *testing.T, ctx context.Context, orch *Orchestrator, budget time.Duration) {
	t.Helper()
	started := time.Now()
	resumes, err := driveDebuggeeResumeUntilHealthy(ctx, orch, budget)
	if err != nil {
		t.Fatalf("the debuggee did not come back through dbg_resume: %v. A bugcheck an agent "+
			"cannot recover from with dbg_resume is a product bug; the power cycle that follows "+
			"is cleanup, not a pass.", err)
	}
	t.Logf("debuggee came back through dbg_resume alone in %s (%d resumes)",
		time.Since(started).Round(time.Second), resumes)
}

// bugcheckCleanup reports what the safety net had to do.
type bugcheckCleanup struct {
	VMResets       int
	FallbackReason string
}

// recoverLiveDebuggeeAfterBugcheck is the safety net, not the recovery. The
// tests drive recovery themselves; this exists so a failed assertion cannot
// strand a crashed VM for the rest of the suite.
//
// It is deliberately blunt. It replaced a phased recovery machine (injected
// dependencies, per-phase budgets, wire-evidence checks, a forced break-in)
// that still power-cycled a debuggee dbg_resume would have recovered. Recovery
// belongs in the product; this only gets the lab usable again.
//
// The power cycle cannot be dropped: a target parked at the post-dump bugcheck
// break (DBG_STATUS_BUGCHECK_SECOND) can never be resumed; real WinDbg cannot
// continue past it either, so only a reset recovers that one.
func recoverLiveDebuggeeAfterBugcheck(t *testing.T, orch *Orchestrator) *bugcheckCleanup {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	if _, err := driveDebuggeeResumeUntilHealthy(ctx, orch, 3*time.Minute); err == nil {
		return &bugcheckCleanup{}
	} else {
		t.Logf("cleanup: resume did not recover the debuggee (%v); power-cycling", err)
		out := &bugcheckCleanup{VMResets: 1, FallbackReason: err.Error()}
		if orch.Portal == nil {
			t.Errorf("cleanup: no vm-manager configured, the lab is left crashed")
			return out
		}
		if err := orch.Portal.ResetVM(ctx, orch.Portal.DebuggeeVM()); err != nil {
			t.Errorf("cleanup: power cycle failed, the lab is left crashed: %v", err)
			return out
		}
		if _, err := driveDebuggeeResumeUntilHealthy(ctx, orch, 10*time.Minute); err != nil {
			t.Errorf("cleanup: the debuggee did not come back after the power cycle: %v", err)
		}
		return out
	}
}

func TestLiveWinDBGTimeoutRecovery(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		st, err := orch.WinDBG.TargetStatus(cleanupCtx)
		if err == nil && st.TargetState == "stopped" {
			_, err = orch.WinDBG.TargetResume(cleanupCtx, &TimeoutReq{TimeoutMs: 10000})
		}
		if err != nil {
			t.Errorf("timeout-test cleanup: %v", err)
		}
	})

	requireLiveDebuggeeRunning(t, ctx, orch, 45*time.Second)
	if _, err := orch.DebuggeeStop(ctx); err != nil {
		t.Fatalf("DebuggeeStop: %v", err)
	}

	resp, err := orch.DebuggerCmd(ctx, ".reload /f", 2000)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "WORKER_UNRESPONSIVE" {
			t.Fatalf("WinDBGCommand .reload: %v", err)
		}
		t.Log("command outcome unknown; waiting for managed helper replacement without replay")
		// Observe automatic recovery only: the generic readiness helper may
		// issue /reset itself and would hide a broken managed-recovery path.
		deadline := time.Now().Add(90 * time.Second)
		var recovered *DebuggerStatus
		for time.Now().Before(deadline) {
			st, statusErr := orch.WinDBG.TargetStatus(ctx)
			if statusErr == nil && st.SessionState == "attached" && (st.TargetState == "running" || st.TargetState == "stopped") {
				recovered = st
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("automatic recovery: %v", ctx.Err())
			case <-time.After(time.Second):
			}
		}
		if recovered == nil {
			t.Fatal("managed helper did not automatically recover within 90s")
		}
		t.Log("managed helper automatically recovered; original command was not replayed")
		if recovered.TargetState == "running" {
			if _, err := orch.DebuggeeStop(ctx); err != nil {
				t.Fatalf("stop recovered target: %v", err)
			}
		}
	} else if resp.TimedOut {
		time.Sleep(20 * time.Second)
	}

	follow, err := orch.DebuggerCmd(ctx, "r rip", 10000)
	if err != nil {
		t.Fatalf("follow-up command after timeout: %v", err)
	}
	if follow.Output == "" {
		t.Fatal("follow-up output is empty")
	}

	if _, err := orch.resumeImmediate(ctx); err != nil {
		t.Fatalf("DebuggeeStart: %v", err)
	}
}

func TestLiveDebuggeeDownload(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	remotePath := `C:\Windows\Temp\ntpilot-live-download.txt`
	localPath := filepath.Join(t.TempDir(), "ntpilot-live-download.txt")
	content := "ntpilot-live-download"

	if _, err := orch.DebuggeeExec(ctx, []string{
		"cmd.exe", "/c", "echo " + content + " > " + remotePath,
	}, 10000); err != nil {
		t.Fatalf("prepare remote file: %v", err)
	}

	if _, err := orch.DebuggeeDownload(ctx, remotePath, localPath, true); err != nil {
		t.Fatalf("DebuggeeDownload: %v", err)
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatalf("read local download: %v", err)
	}
	if strings.TrimSpace(string(data)) != content {
		t.Fatalf("downloaded content = %q, want %q after TrimSpace", string(data), content)
	}
}

// TestLiveDebuggerFileRoundTrip exercises the new debugger_upload/debugger_download
// tools with a byte-for-byte round trip through the debugger machine.
func TestLiveDebuggerFileRoundTrip(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	payload := []byte("ntpilot-debugger-roundtrip\x00\x01\x02\xfe\xff")
	localSrc := filepath.Join(t.TempDir(), "src.bin")
	localDst := filepath.Join(t.TempDir(), "dst.bin")
	if err := os.WriteFile(localSrc, payload, 0o644); err != nil {
		t.Fatalf("write local source: %v", err)
	}
	remotePath := `C:\Windows\Temp\ntpilot-live-dbgr.bin`

	if _, err := orch.DebuggerUpload(ctx, localSrc, remotePath, true); err != nil {
		t.Fatalf("DebuggerUpload: %v", err)
	}
	if _, err := orch.DebuggerDownload(ctx, remotePath, localDst, true); err != nil {
		t.Fatalf("DebuggerDownload: %v", err)
	}
	got, err := os.ReadFile(localDst)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("round-trip mismatch: got %v, want %v", got, payload)
	}
}

// TestLivePnpEnumerateAndListDrivers covers the merged pnp_enumerate response and
// the new pnp_list_drivers tool.
func TestLivePnpEnumerateAndListDrivers(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	requireLiveDebuggeeRunning(t, ctx, orch, 30*time.Second)

	enum, err := orch.PnpEnumerate(ctx, true, "USB", "", false, false, "{4d1e55b2-f16f-11cf-88cb-001111000030}", true)
	if err != nil {
		t.Fatalf("PnpEnumerate: %v", err)
	}
	if len(enum.Devices) == 0 {
		t.Fatalf("expected at least one connected USB-class device, got %#v", enum)
	}
	t.Logf("pnp_enumerate: %d devices, %d interfaces", len(enum.Devices), len(enum.Interfaces))

	drivers, err := orch.PnpListDrivers(ctx)
	if err != nil {
		t.Fatalf("PnpListDrivers: %v", err)
	}
	if len(drivers) == 0 {
		t.Fatal("expected at least one third-party driver in the store")
	}
	if drivers[0].PublishedName == "" {
		t.Fatalf("driver entry missing published name: %#v", drivers[0])
	}
	t.Logf("pnp_list_drivers: %d packages (first: %s / %s)", len(drivers), drivers[0].PublishedName, drivers[0].OriginalName)
}

// TestLiveDbgStatusVsUsbStatus verifies the status split against the live lab.
func TestLiveDbgStatusVsUsbStatus(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	dbg, err := orch.GetDbgStatus(ctx)
	if err != nil {
		t.Fatalf("GetDbgStatus: %v", err)
	}
	if dbg.Debuggee.State == "" {
		t.Fatalf("dbg_status has no debuggee state: %#v", dbg)
	}

	usb, err := orch.GetUsbStatus(ctx)
	if err != nil {
		t.Fatalf("GetUsbStatus: %v", err)
	}
	if usb.Simulator == nil {
		t.Fatal("usb_status must include a simulator section")
	}
	if usb.Debuggee.State != dbg.Debuggee.State {
		t.Logf("note: debuggee state differed between calls (%q vs %q); acceptable if target transitioned", dbg.Debuggee.State, usb.Debuggee.State)
	}
}

// TestLiveVMResetDebuggee drives the portal in-place reboot + reconcile path.
func TestLiveVMResetDebuggee(t *testing.T) {
	orch := liveOrchestrator(t)
	if orch.Portal == nil {
		t.Skip("portal not configured")
	}
	// vm_reset drives the same reconcile + debuggee-boot wait as hard_reset, so it
	// gets a comparably generous budget: a cold Windows reboot can take many
	// minutes, especially as the Nth reboot in a suite.
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()

	resp, err := orch.VMResetDebuggee(ctx)
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	if resp.Status.Debuggee.State != "running" {
		t.Fatalf("expected running debuggee after reset, got %#v", resp.Status.Debuggee)
	}
	if err := waitForLiveDebuggeeHealthy(ctx, orch, 4, 5*time.Second); err != nil {
		t.Fatalf("debuggee health did not stay up after reset: %v", err)
	}
}
func TestLiveDebuggerWirePreflight(t *testing.T) {
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	st := requireLiveDebuggerWireReady(t, ctx, orch, 90*time.Second)
	t.Logf("wire preflight passed: session=%s target=%s reachable=%s", st.SessionState, st.TargetState,
		describeReachability(st))
}

// requireLiveDebuggerWireReady is the precondition for event-sensitive live
// tests. requireLiveDebuggeeRunning only establishes that WinDBGRemote reports
// a local session and that the guest answers HTTP; neither proves the kernel
// transport is delivering events. AttachKernel succeeds over KDNET without ever
// exchanging a packet, and its advisory liveness probe is allowed to time out,
// so "attached/running" can be pure local bookkeeping rather than wire
// evidence.
//
// This helper demands a delivered round trip instead: an interrupt that comes
// back as a real stopped/interrupt stop, a single resume back to a stable
// running target, and two consecutive healthy WinExecutor responses. Callers run
// it before scheduling a crash so a dead wire fails the test up front rather
// than as a missed bugcheck twenty minutes later.
func requireLiveDebuggerWireReady(t *testing.T, ctx context.Context, orch *Orchestrator, wait time.Duration) *DebuggerStatus {
	t.Helper()
	requireLiveDebuggeeRunning(t, ctx, orch, wait)

	stopped, err := orch.DebuggeeStop(ctx)
	if err != nil {
		t.Fatalf("wire preflight: break-in did not land, so no debugger operation has reached the target: %v", err)
	}
	if stopped == nil || stopped.TargetState != "stopped" {
		t.Fatalf("wire preflight: expected a stopped target after the break-in, got %#v", stopped)
	}
	if stopped.LastStopReason != "interrupt" {
		t.Fatalf("wire preflight: expected last_stop_reason=interrupt, got %q (event=%q)",
			stopped.LastStopReason, strings.TrimSpace(stopped.LastEvent))
	}
	if reachable, reported := stopped.WireReachable(); reported && !reachable {
		t.Fatalf("wire preflight: the helper delivered an interrupt stop but still reports the target unreachable: %#v", stopped)
	}
	t.Logf("wire preflight: break-in delivered (event=%q, reachable=%s)", strings.TrimSpace(stopped.LastEvent),
		describeReachability(stopped))

	running, err := orch.resumeImmediate(ctx)
	if err != nil {
		t.Fatalf("wire preflight: resume after the break-in failed: %v", err)
	}
	if running == nil || running.TargetState != "running" {
		t.Fatalf("wire preflight: expected a running target after the resume, got %#v", running)
	}
	running = requireLiveDebuggerStableRunning(t, ctx, orch)

	// Only now does guest-side readiness mean anything: the target is provably
	// executing under a debugger that can still reach it.
	requireLiveDebuggeeWinExecutorReady(t, ctx, orch)
	return running
}

// requireLiveDebuggerStableRunning confirms the target stays running across two
// consecutive status reads, so a resume that immediately re-broke (or a status
// that flipped straight back) fails the preflight instead of the crash round.
func requireLiveDebuggerStableRunning(t *testing.T, ctx context.Context, orch *Orchestrator) *DebuggerStatus {
	t.Helper()
	var last *DebuggerStatus
	for i := 0; i < 2; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				t.Fatalf("wire preflight: context ended while confirming a stable running target: %v", ctx.Err())
			case <-time.After(3 * time.Second):
			}
		}
		st, err := orch.WinDBG.TargetStatus(ctx)
		if err != nil {
			t.Fatalf("wire preflight: status read %d failed: %v", i+1, err)
		}
		if st.SessionState != "attached" || st.TargetState != "running" {
			t.Fatalf("wire preflight: target did not stay running (read %d: session=%s target=%s event=%q)",
				i+1, st.SessionState, st.TargetState, strings.TrimSpace(st.LastEvent))
		}
		// Attachment is local bookkeeping; reachability is the wire evidence.
		// A helper that reports the field must still be claiming the target
		// answered, or the "running" above is the cached GO of an unreachable
		// debuggee.
		if reachable, reported := st.WireReachable(); reported && !reachable {
			t.Fatalf("wire preflight: read %d reports attached/running but the target is unreachable (event=%q)",
				i+1, strings.TrimSpace(st.LastEvent))
		}
		last = st
	}
	return last
}

func requireLiveDebuggeeRunning(t *testing.T, ctx context.Context, orch *Orchestrator, wait time.Duration) *DebuggerStatus {
	t.Helper()
	st, err := waitForLiveDebuggerReady(ctx, orch, wait, time.Second)
	if err != nil {
		t.Fatalf("debugger session did not become ready: %v", err)
	}
	if st.TargetState == "stopped" {
		st, err = orch.resumeImmediate(ctx)
		if err != nil {
			t.Fatalf("resume to running: %v", err)
		}
	} else if st.TargetState != "running" {
		t.Fatalf("debugger session is ready but target is %s; expected running or stopped", st.TargetState)
	}
	if st.TargetState != "running" {
		t.Fatalf("expected running target, got %s", st.TargetState)
	}
	// The kernel target being "running" is necessary but not sufficient: after a
	// (possibly I/O-starved) reboot the guest OS can take minutes before its
	// WinExecutor answers. Wait for that too, so callers never drive a
	// still-booting guest and fail with DEBUGGEE_UNREACHABLE.
	requireLiveDebuggeeWinExecutorReady(t, ctx, orch)
	return st
}

// requireLiveDebuggeeWinExecutorReady blocks until the debuggee's WinExecutor is
// healthy and briefly stable, tolerating a slow/starved boot within the caller's
// context deadline.
func requireLiveDebuggeeWinExecutorReady(t *testing.T, ctx context.Context, orch *Orchestrator) {
	t.Helper()
	budget := 12 * time.Minute
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl) - 15*time.Second; rem < budget {
			budget = rem
		}
	}
	if budget <= 0 {
		return
	}
	hctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if err := waitForLiveDebuggeeHealthy(hctx, orch, 2, 3*time.Second); err != nil {
		t.Fatalf("debuggee WinExecutor did not become healthy within %s (guest still booting after a reboot?): %v", budget, err)
	}
}

// describeReachability renders the reachability contract for logs,
// distinguishing a helper that does not report it from one reporting false.
func describeReachability(st *DebuggerStatus) string {
	reachable, reported := st.WireReachable()
	switch {
	case !reported:
		return "not reported"
	case !reachable:
		return "false"
	case st.LastWireEventAt != "":
		return "true (last wire event " + st.LastWireEventAt + ")"
	default:
		return "true"
	}
}

func waitForLiveDebuggerReady(ctx context.Context, orch *Orchestrator, wait, interval time.Duration) (*DebuggerStatus, error) {
	if orch.WinDBG == nil {
		return nil, fmt.Errorf("windbg client is not configured")
	}
	if wait <= 0 {
		wait = 30 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}

	deadline := time.Now().Add(wait)
	sessionStartAttempted := false
	resetAttempted := false
	var lastStatus *DebuggerStatus
	var lastErr error
	for {
		st, err := orch.WinDBG.TargetStatus(ctx)
		if err != nil {
			lastErr = err
		} else if st != nil {
			lastStatus = st
			switch st.SessionState {
			case "attached":
				if st.TargetState == "running" || st.TargetState == "stopped" {
					return st, nil
				}
				lastErr = fmt.Errorf("session ready with non-actionable target state %s", st.TargetState)
			case "detached", "disconnected":
				if !sessionStartAttempted {
					sessionStartAttempted = true
					if started, startErr := orch.WinDBG.Attach(ctx); startErr == nil && started != nil {
						lastStatus = started
					} else if startErr != nil {
						lastErr = fmt.Errorf("session start failed: %w", startErr)
					}
				}
			case "failed":
				if !resetAttempted {
					resetAttempted = true
					if reset, resetErr := orch.WinDBG.DebuggerReset(ctx); resetErr == nil && reset != nil {
						lastStatus = reset
					} else if resetErr != nil {
						lastErr = fmt.Errorf("debugger reset failed: %w", resetErr)
					}
				}
			default:
				lastErr = fmt.Errorf("session=%s target=%s", st.SessionState, st.TargetState)
			}
		}

		if time.Now().After(deadline) {
			if lastStatus != nil {
				details := fmt.Sprintf("last status session=%s target=%s", lastStatus.SessionState, lastStatus.TargetState)
				if lastStatus.LastEvent != "" {
					details += fmt.Sprintf(" event=%q", strings.TrimSpace(lastStatus.LastEvent))
				}
				if lastErr != nil {
					return nil, fmt.Errorf("%s; last error: %w", details, lastErr)
				}
				return nil, fmt.Errorf("%s", details)
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("no debugger status returned before timeout")
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func waitForLiveDebuggeeHealthy(ctx context.Context, orch *Orchestrator, consecutive int, interval time.Duration) error {
	if orch.Debuggee == nil {
		return fmt.Errorf("debuggee client is not configured")
	}
	if consecutive <= 0 {
		consecutive = 1
	}
	if interval <= 0 {
		interval = 2 * time.Second
	}

	good := 0
	var lastErr error
	for {
		if _, err := orch.Debuggee.Health(ctx); err == nil {
			good++
			if good >= consecutive {
				return nil
			}
		} else {
			lastErr = err
			good = 0
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out after last error: %w", lastErr)
			}
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func waitForLiveDebuggeeReadyForStepping(ctx context.Context, orch *Orchestrator, minUptime, stableFor, interval time.Duration) error {
	if orch.Debuggee == nil {
		return fmt.Errorf("debuggee client is not configured")
	}
	if orch.WinDBG == nil {
		return fmt.Errorf("windbg client is not configured")
	}
	if minUptime < 0 {
		minUptime = 0
	}
	if stableFor <= 0 {
		stableFor = 3 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}

	stableSince := time.Time{}
	var lastReason string
	for {
		health, healthErr := orch.Debuggee.Health(ctx)
		status, statusErr := orch.WinDBG.TargetStatus(ctx)
		if healthErr == nil && statusErr == nil && status != nil && status.TargetState == "running" {
			uptime := time.Duration(health.UptimeSeconds * float64(time.Second))
			if uptime >= minUptime {
				if stableSince.IsZero() {
					stableSince = time.Now()
				}
				if time.Since(stableSince) >= stableFor {
					return nil
				}
			} else {
				stableSince = time.Time{}
				lastReason = fmt.Sprintf("debuggee uptime %.1fs is below required %.1fs", health.UptimeSeconds, minUptime.Seconds())
			}
		} else {
			stableSince = time.Time{}
			switch {
			case healthErr != nil:
				lastReason = fmt.Sprintf("debuggee health check failed: %v", healthErr)
			case statusErr != nil:
				lastReason = fmt.Sprintf("windbg status check failed: %v", statusErr)
			case status == nil:
				lastReason = "windbg status returned nil"
			default:
				lastReason = fmt.Sprintf("target is %s (waiting for running)", status.TargetState)
			}
		}
		select {
		case <-ctx.Done():
			if lastReason != "" {
				return fmt.Errorf("timed out waiting for debuggee stepping readiness: %s", lastReason)
			}
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func prepareLiveDebuggeeForStepping(ctx context.Context, orch *Orchestrator, wait, interval time.Duration) error {
	if orch.WinDBG == nil {
		return fmt.Errorf("windbg client is not configured")
	}
	if wait <= 0 {
		wait = 20 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}

	deadline := time.Now().Add(wait)
	var lastReason string
	for {
		st, err := orch.WinDBG.TargetStatus(ctx)
		if err != nil {
			lastReason = fmt.Sprintf("target status failed: %v", err)
		} else if st.TargetState == "stopped" && st.LastStopReason == "interrupt" {
			cmdResp, cmdErr := orch.DebuggerCmd(ctx, "r rip", 5000)
			if cmdErr == nil && cmdResp != nil && strings.TrimSpace(cmdResp.Output) != "" && !cmdResp.TimedOut {
				return nil
			}
			if cmdErr != nil {
				lastReason = fmt.Sprintf("stopped command readiness probe failed: %v", cmdErr)
			} else {
				lastReason = "stopped command readiness probe returned no output"
			}
		} else {
			if st != nil && st.TargetState == "stopped" {
				if _, err := orch.resumeImmediate(ctx); err != nil {
					lastReason = fmt.Sprintf("resume from transient stop failed: %v", err)
				} else if err := waitForLiveDebuggeeReadyForStepping(ctx, orch, 15*time.Second, 2*time.Second, interval); err != nil {
					lastReason = fmt.Sprintf("debuggee did not stabilize after resume: %v", err)
					if time.Now().After(deadline) {
						return lastReasonError(lastReason)
					}
					continue
				}
			}
			stopStatus, stopErr := orch.DebuggeeStop(ctx)
			if stopErr != nil {
				lastReason = fmt.Sprintf("debuggee stop failed: %v", stopErr)
			} else if stopStatus != nil && stopStatus.LastStopReason != "interrupt" {
				lastReason = fmt.Sprintf("debuggee stopped for reason %q instead of interrupt", stopStatus.LastStopReason)
			} else {
				lastReason = "waiting for clean interrupt stop"
			}
		}

		if time.Now().After(deadline) {
			return lastReasonError(lastReason)
		}
		select {
		case <-ctx.Done():
			if lastReason != "" {
				return fmt.Errorf("timed out preparing debuggee for stepping: %s", lastReason)
			}
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func lastReasonError(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("timed out without a specific reason")
	}
	return fmt.Errorf("%s", reason)
}

// moduleRoot walks up from the test's directory to find the go.mod file
// and returns the directory containing it.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find go.mod in any parent directory")
		}
		dir = parent
	}
}
