package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Live coverage of the MCP tool surface.
//
// The other live tests drive the orchestrator directly, which leaves the tool
// layer (argument decoding, the per-tool timeout budget, and result rendering)
// exercised against the real lab by exactly one test (vm_restore_async, in
// TestLiveRestoreLabToolCallE2E). This file covers the rest through a real MCP
// client session, so a tool whose schema or budget is wrong fails here rather
// than in an agent's hands.
//
// Phases run in order against one session and one lab: guest-side work first
// (it needs a running debuggee), then debugger control, then the session
// lifecycle last so a failed re-attach cannot cascade into the other phases.

// liveToolSuiteExclusions lists tools this suite deliberately does not call,
// with the reason. The coverage guard below fails when a registered tool is
// neither exercised nor listed here, so a newly added tool cannot quietly go
// live-untested.
var liveToolSuiteExclusions = map[string]string{}

// toolCaller invokes tools through a real client session and records which ones
// were reached, so the coverage guard reports on what actually ran.
type toolCaller struct {
	ctx     context.Context
	session *gomcp.ClientSession
	seen    map[string]bool
}

func (c *toolCaller) call(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	c.seen[name] = true
	result, err := c.session.CallTool(c.ctx, &gomcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: transport error: %v", name, err)
	}
	if result.IsError {
		t.Fatalf("%s: tool reported an error: %s", name, textContent(result))
	}
	text := textContent(result)
	if strings.TrimSpace(text) == "" {
		t.Fatalf("%s: tool returned no text content", name)
	}
	return text
}

func waitForLiveVMToolOperation(t *testing.T, tc *toolCaller, startText string, timeout time.Duration) *VMOperation {
	t.Helper()
	var op VMOperation
	if err := json.Unmarshal([]byte(startText), &op); err != nil {
		t.Fatalf("decode VM operation start: %v\n%s", err, startText)
	}
	deadline := time.Now().Add(timeout)
	for op.State == VMOperationQueued || op.State == VMOperationRunning {
		if time.Now().After(deadline) {
			t.Fatalf("VM operation %s did not finish within %s (phase=%s)", op.OperationID, timeout, op.Phase)
		}
		time.Sleep(2 * time.Second)
		text := tc.call(t, "vm_operation_status", map[string]any{"operation_id": op.OperationID})
		if err := json.Unmarshal([]byte(text), &op); err != nil {
			t.Fatalf("decode VM operation status: %v\n%s", err, text)
		}
	}
	if op.State != VMOperationSucceeded {
		t.Fatalf("VM operation failed: %+v", op)
	}
	return &op
}

func TestLiveToolSuite(t *testing.T) {
	configuredLiveDriverINF(t)
	orch := liveOrchestrator(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	simPath := os.Getenv("NTPILOT_SIMULATOR_PATH")
	if simPath == "" {
		simPath = filepath.Join(moduleRoot(t), "build", "usbip-bulk.exe")
	}
	if _, err := os.Stat(simPath); err != nil {
		t.Skipf("simulator binary not found at %s; build it with `make busbip-sample` or set NTPILOT_SIMULATOR_PATH", simPath)
	}

	server := gomcp.NewServer(&gomcp.Implementation{Name: "live-tool-suite", Version: "0.1.0"}, nil)
	RegisterTools(server, orch, true)
	client := gomcp.NewClient(&gomcp.Implementation{Name: "live-tool-suite-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	tc := &toolCaller{ctx: ctx, session: session, seen: map[string]bool{}}

	// Start from a target that is attached, running and answering, and put the
	// lab back that way whatever the phases below leave behind.
	requireLiveDebuggeeRunning(t, ctx, orch, 60*time.Second)
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		if _, err := orch.SimulatorStop(cleanupCtx); err != nil {
			t.Logf("cleanup: simulator stop: %v", err)
		}
		if st, err := orch.WinDBG.TargetStatus(cleanupCtx); err == nil {
			if st.SessionState != "attached" {
				if _, err := orch.WinDBG.Attach(cleanupCtx); err != nil {
					t.Errorf("cleanup: re-attach failed, the lab is left detached: %v", err)
				}
			}
			if st, err := orch.WinDBG.TargetStatus(cleanupCtx); err == nil && st.TargetState == "stopped" {
				if _, err := orch.WinDBG.TargetResume(cleanupCtx, &TimeoutReq{TimeoutMs: 10000}); err != nil {
					t.Errorf("cleanup: resume failed, the lab is left stopped: %v", err)
				}
			}
		}
	}()

	marker := fmt.Sprintf("mcp-tool-suite-%d", time.Now().UnixNano())

	t.Run("status", func(t *testing.T) {
		// vm_screenshot returns image content rather than text; inspect the PNG
		// payload and its dimensions directly.
		tc.seen["vm_screenshot"] = true
		screenshotResult, err := tc.session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "vm_screenshot", Arguments: map[string]any{"machine": "debuggee"},
		})
		if err != nil {
			t.Fatalf("vm_screenshot: transport error: %v", err)
		}
		if screenshotResult.IsError {
			t.Fatalf("vm_screenshot: tool reported an error: %s", textContent(screenshotResult))
		}
		var screenshotPNG []byte
		for _, content := range screenshotResult.Content {
			if imageContent, ok := content.(*gomcp.ImageContent); ok && imageContent.MIMEType == "image/png" {
				screenshotPNG = imageContent.Data
				break
			}
		}
		if len(screenshotPNG) == 0 {
			t.Fatalf("vm_screenshot returned no PNG image content: %#v", screenshotResult.Content)
		}
		pngConfig, err := png.DecodeConfig(bytes.NewReader(screenshotPNG))
		if err != nil {
			t.Fatalf("vm_screenshot returned invalid PNG data: %v", err)
		}
		if pngConfig.Width <= 0 || pngConfig.Height <= 0 {
			t.Fatalf("vm_screenshot returned invalid image dimensions: %dx%d", pngConfig.Width, pngConfig.Height)
		}

		if out := tc.call(t, "dbg_status", nil); !strings.Contains(out, "running") {
			t.Fatalf("dbg_status did not report a running debuggee: %s", out)
		}
		tc.call(t, "usb_status", nil)
		tc.call(t, "usb_simulator_status", nil)
	})

	t.Run("pnp", func(t *testing.T) {
		// These real tool calls cover package upload, pnputil staging, and
		// install command plumbing; they do not prove device binding or loading.
		enumerated := tc.call(t, "pnp_enumerate", map[string]any{"class_filter": "USB", "include_ids": true})
		var devices PnpEnumerateResp
		if err := json.Unmarshal([]byte(enumerated), &devices); err != nil || len(devices.Devices) == 0 {
			t.Fatalf("pnp_enumerate returned no restartable device: err=%v result=%s", err, enumerated)
		}
		tc.call(t, "pnp_restart_device", map[string]any{"instance_id": devices.Devices[0].InstanceID})
		tc.call(t, "pnp_list_drivers", nil)

		infPath := liveDriverPackageINF(t, orch, ctx)
		pnpDir := liveDriverStagingDir(t, orch, "tool-suite-pnp-install")
		pnpResultText := tc.call(t, "pnp_install_driver", map[string]any{
			"inf_path": infPath, "remote_dir": pnpDir, "install": false,
		})
		var pnpResult DriverPackageInstallResult
		if err := json.Unmarshal([]byte(pnpResultText), &pnpResult); err != nil {
			t.Fatalf("decode pnp_install_driver result: %v\n%s", err, pnpResultText)
		}
		if pnpResult.Installed || pnpResult.RemoteINFPath == "" || len(pnpResult.UploadedFiles) == 0 || !strings.Contains(strings.ToLower(pnpResult.Stdout), "success") {
			t.Fatalf("pnp_install_driver did not upload and stage the package: %+v", pnpResult)
		}

		installDir := liveDriverStagingDir(t, orch, "tool-suite-debuggee-driver-install")
		tc.seen["debuggee_driver_install"] = true
		installToolResult, err := tc.session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "debuggee_driver_install", Arguments: map[string]any{
				"mode": "pnp_existing", "inf_path": infPath, "remote_dir": installDir,
			},
		})
		if err != nil {
			t.Fatalf("debuggee_driver_install: transport error: %v", err)
		}
		if installToolResult.IsError {
			var failure struct {
				Code    string               `json:"code"`
				Message string               `json:"message"`
				Result  *DriverInstallResult `json:"result"`
			}
			failureText := textContent(installToolResult)
			if err := json.Unmarshal([]byte(failureText), &failure); err != nil {
				t.Fatalf("decode debuggee_driver_install error: %v\n%s", err, failureText)
			}
			if failure.Code != "DRIVER_PNP_INSTALL_FAILED" || !strings.Contains(strings.ToLower(failure.Message), "command exited with code 259:") {
				t.Fatalf("debuggee_driver_install returned unexpected error: %+v", failure)
			}
			if failure.Result == nil || failure.Result.Mode != DriverInstallPnPExisting || failure.Result.RemoteINFPath == "" || len(failure.Result.UploadedFiles) == 0 || failure.Result.Package == nil || failure.Result.Package.RemoteINFPath == "" || !failure.Result.Package.Installed || len(failure.Result.Package.UploadedFiles) == 0 {
				t.Fatalf("debuggee_driver_install 259 result omitted package upload/staging details: %+v", failure.Result)
			}
			packageOutput := strings.ToLower(failure.Result.Package.Stdout)
			if !strings.Contains(packageOutput, "driver package added successfully") || !strings.Contains(packageOutput, "up-to-date on device") {
				t.Fatalf("debuggee_driver_install 259 was not an expected already-staged no-op: %+v", failure.Result.Package)
			}
			if len(failure.Result.Steps) == 0 || failure.Result.Steps[0].Outcome != "failed" {
				t.Fatalf("debuggee_driver_install 259 result did not preserve the failed install step: %+v", failure.Result.Steps)
			}
		} else {
			var installResult DriverInstallResult
			installText := textContent(installToolResult)
			if err := json.Unmarshal([]byte(installText), &installResult); err != nil {
				t.Fatalf("decode debuggee_driver_install result: %v\n%s", err, installText)
			}
			if installResult.Mode != DriverInstallPnPExisting || installResult.RemoteINFPath == "" || len(installResult.UploadedFiles) == 0 || installResult.Package == nil || !installResult.Package.Installed || len(installResult.Steps) == 0 || installResult.Steps[0].Outcome != "ok" {
				t.Fatalf("debuggee_driver_install did not upload and install the package: %+v", installResult)
			}
		}
	})

	t.Run("exec", func(t *testing.T) {
		// Both machines: the machine argument is the only thing that routes
		// vm_exec, so exercising one would leave the routing untested.
		for _, machine := range []string{"debugger", "debuggee"} {
			out := tc.call(t, "vm_exec", map[string]any{
				"machine": machine, "command": []string{"cmd", "/c", "echo", marker},
			})
			if !strings.Contains(out, marker) {
				t.Fatalf("vm_exec(%s) did not echo the marker: %s", machine, out)
			}
		}
		// Exercise the PowerShell pipeline shapes prone to empty or
		// command-echo-only results. Repetition catches terminal job
		// snapshots published before stdout has been drained.
		for i := 0; i < 5; i++ {
			want := fmt.Sprintf("%s-powershell-%d", marker, i)
			out := tc.call(t, "vm_exec", map[string]any{"machine": "debugger", "command": []string{
				"powershell", "-NoProfile", "-NonInteractive", "-Command",
				fmt.Sprintf(`Get-Process -Id $PID | Select-Object Id,ProcessName | Format-List | Out-String; Write-Output ''; Write-Output ''; Write-Output '%s'`, want),
			}})
			var execResult ExecResult
			if err := json.Unmarshal([]byte(out), &execResult); err != nil {
				t.Fatalf("decode vm_exec result: %v\n%s", err, out)
			}
			if !strings.Contains(execResult.Stdout, want) {
				t.Fatalf("vm_exec PowerShell output missing %q: %+v", want, execResult)
			}
			if strings.Contains(execResult.Stdout, "\r") || strings.Contains(execResult.Stdout, "\n\n\n") {
				t.Fatalf("vm_exec returned unnormalized whitespace: %q", execResult.Stdout)
			}
			if execResult.StdoutTruncated || execResult.StderrTruncated {
				t.Fatalf("small PowerShell result unexpectedly truncated: %+v", execResult)
			}
		}
	})

	t.Run("files", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "upload.txt")
		if err := os.WriteFile(local, []byte(marker), 0o644); err != nil {
			t.Fatalf("write local fixture: %v", err)
		}
		remote := `C:\lab\` + marker + ".txt"

		for _, machine := range []string{"debugger", "debuggee"} {
			tc.call(t, "vm_upload", map[string]any{
				"machine": machine, "local_path": local, "remote_path": remote, "overwrite": true,
			})
			back := filepath.Join(t.TempDir(), machine+"-download.txt")
			tc.call(t, "vm_download", map[string]any{
				"machine": machine, "remote_path": remote, "local_path": back, "overwrite": true,
			})
			got, err := os.ReadFile(back)
			if err != nil {
				t.Fatalf("vm_download(%s): read downloaded file: %v", machine, err)
			}
			if string(got) != marker {
				t.Fatalf("vm_upload/vm_download(%s) round trip mismatch: got %q want %q", machine, string(got), marker)
			}
			tc.call(t, "vm_exec", map[string]any{
				"machine": machine, "command": []string{"cmd", "/c", "del", remote},
			})
		}
	})

	t.Run("simulator", func(t *testing.T) {
		tc.call(t, "usb_simulator_upload", map[string]any{"file_path": simPath})
		tc.call(t, "usb_simulator_attach", nil)
		if out := tc.call(t, "usb_simulator_status", nil); !strings.Contains(out, "attached") {
			t.Fatalf("usb_simulator_status did not report an attachment: %s", out)
		}
		tc.call(t, "usb_simulator_detach", nil)
		tc.call(t, "usb_simulator_kill", nil)
	})

	t.Run("exec_async", func(t *testing.T) {
		// The simulator binary doubles as an inert test program: the point here
		// is the upload/run/status/kill tool lifecycle, not what it does.
		remote := `C:\lab\` + marker + "-async.exe"
		tc.call(t, "vm_upload", map[string]any{
			"machine": "debuggee", "local_path": simPath, "remote_path": remote, "overwrite": true,
		})
		started := tc.call(t, "vm_exec_async_run", map[string]any{
			"machine": "debuggee", "command": []string{remote},
		})
		var job ExecAsyncStartResp
		if err := json.Unmarshal([]byte(started), &job); err != nil {
			t.Fatalf("decode vm_exec_async_run result: %v\n%s", err, started)
		}
		if job.JobID == "" {
			t.Fatalf("vm_exec_async_run returned no job id: %s", started)
		}
		if out := tc.call(t, "dbg_status", nil); !strings.Contains(out, job.JobID) {
			t.Fatalf("dbg_status does not report the debuggee job %s: %s", job.JobID, out)
		}
		tc.call(t, "vm_exec_async_status", map[string]any{"machine": "debuggee", "job_id": job.JobID})
		tc.call(t, "vm_exec_async_kill", map[string]any{"machine": "debuggee", "job_id": job.JobID})
		if _, err := orch.Debuggee.FileDelete(ctx, &FileDeleteReq{Path: remote, MissingOK: true}); err != nil {
			t.Errorf("cleanup %s: %v", remote, err)
		}
	})

	t.Run("debugger_control", func(t *testing.T) {
		tc.call(t, "dbg_stop", nil)

		if out := tc.call(t, "dbg_cmd", map[string]any{"command": "r rip", "timeout_ms": 20000}); out == "" {
			t.Fatal("dbg_cmd returned no output")
		}
		for _, rejected := range []struct {
			command string
			code    string
			hint    string
		}{
			{"g", "DEBUGGER_RESUME_COMMAND", "dbg_resume"},
			{"lm vm nt; sc query ntpilot", "DEBUGGER_SHELL_COMMAND", "vm_exec"},
		} {
			result, err := tc.session.CallTool(tc.ctx, &gomcp.CallToolParams{
				Name: "dbg_cmd", Arguments: map[string]any{"command": rejected.command},
			})
			if err != nil {
				t.Fatalf("dbg_cmd %q transport error: %v", rejected.command, err)
			}
			text := textContent(result)
			if !result.IsError || !strings.Contains(text, rejected.code) || !strings.Contains(text, rejected.hint) {
				t.Fatalf("dbg_cmd %q rejection = %s", rejected.command, text)
			}
		}

		// A deferred breakpoint on a module that will never load exercises
		// set/list/clear without ever arming, so the target's execution is
		// untouched.
		bp := "ntpilotnosuchmodule!NoSuchSymbol"
		tc.call(t, "dbg_breakpoint", map[string]any{"action": "set", "location": bp})
		if out := tc.call(t, "dbg_breakpoint", map[string]any{"action": "list"}); !strings.Contains(strings.ToLower(out), "nosuchmodule") {
			t.Fatalf("dbg_breakpoint list did not show the breakpoint just set: %s", out)
		}
		tc.call(t, "dbg_breakpoint", map[string]any{"action": "clear", "id": "*"})

		tc.call(t, "dbg_resume", nil)
		requireLiveDebuggeeRunning(t, ctx, orch, 60*time.Second)
	})

	t.Run("session", func(t *testing.T) {
		tc.call(t, "dbg_detach", nil)
		tc.call(t, "dbg_attach", nil)
		requireLiveDebuggeeRunning(t, ctx, orch, 90*time.Second)
	})

	// The VM lifecycle tools reboot real machines and cost minutes each, so they
	// run last: every cheap phase above would otherwise be repeated work after a
	// reboot. Each tool reconciles the lab before returning, so a pass means the
	// pair came back healthy, not merely that the reboot was issued.
	t.Run("vm_lifecycle", func(t *testing.T) {
		debuggerVM := orch.Portal.DebuggerVM()
		debuggeeVM := orch.Portal.DebuggeeVM()

		for _, step := range []struct{ tool, machine, vm, action string }{
			{"vm_reset_async", "debuggee", debuggeeVM, VMActionReset},
			{"vm_reset_async", "debugger", debuggerVM, VMActionReset},
			{"vm_restore_async", "debuggee", debuggeeVM, VMActionRestore},
			{"vm_restore_async", "debugger", debuggerVM, VMActionRestore},
		} {
			t.Run(step.tool+"_"+step.machine, func(t *testing.T) {
				started := time.Now()
				out := tc.call(t, step.tool, map[string]any{"machine": step.machine})
				op := waitForLiveVMToolOperation(t, tc, out, 16*time.Minute)

				// Decoding the rendered result is itself part of what this
				// suite tests: an agent gets this text and nothing else.
				if op.Result == nil || op.Result.VM == nil {
					t.Fatalf("%s(%s) returned no VM result: %+v", step.tool, step.machine, op)
				}
				resp := op.Result.VM
				if resp.VM != step.vm {
					t.Fatalf("%s(%s) addressed VM %q, want %q", step.tool, step.machine, resp.VM, step.vm)
				}
				if resp.Action != step.action {
					t.Fatalf("%s(%s) reported action %q, want %q", step.tool, step.machine, resp.Action, step.action)
				}
				if step.action == VMActionRestore && resp.Snapshot == "" {
					t.Fatalf("%s(%s) reported no snapshot; a restore must name the snapshot it replayed", step.tool, step.machine)
				}
				if resp.Reconciliation == nil {
					t.Fatalf("%s(%s) returned no reconciliation report", step.tool, step.machine)
				}
				if resp.Status.Debuggee.State != "running" {
					t.Fatalf("%s(%s) left the debuggee %q, want running: %#v", step.tool, step.machine, resp.Status.Debuggee.State, resp.Status.Debuggee)
				}

				// The tool's own reconciliation says the lab is healthy; require
				// it to still be healthy afterwards before the next reboot.
				if err := waitForLiveDebuggeeHealthy(ctx, orch, 2, 5*time.Second); err != nil {
					t.Fatalf("%s(%s): debuggee did not stay healthy afterwards: %v", step.tool, step.machine, err)
				}
				t.Logf("%s(%s) completed in %s", step.tool, step.machine, time.Since(started).Round(time.Second))
			})
		}
	})

	t.Run("coverage", func(t *testing.T) {
		// This guard reports on what the phases above actually called, so it is
		// meaningless when they were filtered out (`-run .../coverage`). Say so
		// rather than failing every tool as uncovered.
		if len(tc.seen) == 0 {
			t.Skip("no tool phases ran; the coverage guard only means something after the full suite")
		}
		listed, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		var missing []string
		for _, tool := range listed.Tools {
			if tc.seen[tool.Name] {
				continue
			}
			if _, excluded := liveToolSuiteExclusions[tool.Name]; excluded {
				continue
			}
			missing = append(missing, tool.Name)
		}
		if len(missing) > 0 {
			t.Fatalf("registered tools with no live tool-layer coverage: %v\n"+
				"add them to this suite, or to liveToolSuiteExclusions with a reason", missing)
		}
		for name := range liveToolSuiteExclusions {
			if tc.seen[name] {
				t.Errorf("%s is listed as excluded but was called; remove the exclusion", name)
			}
		}
		t.Logf("live tool-layer coverage: %d exercised, %d deliberately excluded, %d registered",
			len(tc.seen), len(liveToolSuiteExclusions), len(listed.Tools))
	})
}
