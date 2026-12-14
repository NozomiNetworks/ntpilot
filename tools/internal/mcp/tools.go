package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// RegisterTools adds the orchestrator tools to the MCP server. The USB-specific
// group (usb_simulator_*, usb_status, pnp_*) is only registered when usb is true
// (the MCP was started with --usb).
func RegisterTools(server *gomcp.Server, orch *Orchestrator, usb bool) {
	registerCoreTools(server, orch)
	if usb {
		registerUSBTools(server, orch)
	}
}

func registerCoreTools(server *gomcp.Server, orch *Orchestrator) {
	// VM lifecycle (portal).
	registerVMRestoreAsync(server, orch)
	registerVMResetAsync(server, orch)
	registerVMOperationStatus(server, orch)

	// VM display (portal VNC).
	registerVMScreenshot(server, orch)

	// Debugger console.
	registerDbgAttach(server, orch)
	registerDbgDetach(server, orch)
	registerDbgStatus(server, orch)
	registerDbgStop(server, orch)
	registerDbgResume(server, orch)
	registerDbgCmd(server, orch)
	registerDbgBreakpoint(server, orch)

	// Machine exec / file transfer (WinExecutor, direct).
	registerVMExec(server, orch)
	registerVMExecAsyncRun(server, orch)
	registerVMExecAsyncStatus(server, orch)
	registerVMExecAsyncKill(server, orch)
	registerVMUpload(server, orch)
	registerVMDownload(server, orch)
	registerDebuggeeDriverInstall(server, orch)
}

func registerUSBTools(server *gomcp.Server, orch *Orchestrator) {
	registerUsbSimulatorUpload(server, orch)
	registerUsbSimulatorAttach(server, orch)
	registerUsbSimulatorDetach(server, orch)
	registerUsbSimulatorKill(server, orch)
	registerUsbSimulatorStatus(server, orch)
	registerUsbStatus(server, orch)
	registerPnpEnumerate(server, orch)
	registerPnpRestartDevice(server, orch)
	registerPnpListDrivers(server, orch)
	registerPnpInstallDriver(server, orch)
}

// --- vm_restore_async / vm_reset_async ---

type vmLifecycleArgs struct {
	Machine string `json:"machine" jsonschema:"required,Which machine to act on: debugger, debuggee, or both (both restores the whole lab and is accepted by vm_restore_async only)"`
}

func registerVMRestoreAsync(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_restore_async",
		Description: "Start an asynchronous destructive restore of a lab VM to its configured snapshot. machine=debugger or debuggee restores that VM; machine=both restores the whole lab (debuggee first). Every on-disk change since the snapshot is lost, including installed drivers; use vm_reset_async when you only need a reboot. Returns an operation_id immediately; poll vm_operation_status for reconciliation and the final result.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args vmLifecycleArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseLabMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		kind, err := RestoreOperationKind(machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		st, err := orch.StartVMOperation(kind)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

func registerVMResetAsync(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_reset_async",
		Description: "Start an asynchronous in-place reboot of one lab VM (machine=debugger or debuggee), preserving disk state such as installed drivers. Returns an operation_id immediately; poll vm_operation_status for reconciliation and the final result.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args vmLifecycleArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		kind, err := ResetOperationKind(machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		st, err := orch.StartVMOperation(kind)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

type vmOperationStatusArgs struct {
	OperationID string `json:"operation_id" jsonschema:"required,Operation ID returned by vm_reset_async or vm_restore_async"`
}

func registerVMOperationStatus(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_operation_status",
		Description: "Poll an asynchronous VM lifecycle operation started by vm_reset_async or vm_restore_async. Returns its current phase and a terminal result or typed failure; recent operations are retained in memory until evicted or the MCP process restarts.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args vmOperationStatusArgs) (*gomcp.CallToolResult, any, error) {
		st, err := orch.VMOperationStatus(args.OperationID)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

// --- dbg_attach / dbg_detach ---

func registerDbgAttach(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_attach",
		Description: "Attach the kernel debugger to the target (idempotent). Startup already attaches automatically; use this to re-establish a session after dbg_detach or a transport drop. Returns the debugger session/target state.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		st, err := runToolWithTimeout(ctx, 60*time.Second, orch.DbgAttach)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

func registerDbgDetach(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_detach",
		Description: "Detach the kernel debugger from the target, releasing the kernel transport until the next dbg_attach. The debuggee keeps running.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		// Keep the tool deadline beyond WinDBGRemote's 2m detach budget and its
		// managed helper's bounded shutdown time.
		st, err := runToolWithTimeout(ctx, 150*time.Second, orch.DbgDetach)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

// --- dbg_status ---

func registerDbgStatus(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_status",
		Description: "Returns debugger session state, target state and reachability, stop reason and hints, and recent asynchronous debuggee jobs (job id, state, exit code). For simulator/USB state use usb_status (only available with --usb).",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		st, err := runToolWithTimeout(ctx, 15*time.Second, orch.GetDbgStatus)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

// --- dbg_stop ---

func registerDbgStop(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_stop",
		Description: "Break into the debuggee so WinDBG commands can be issued (idempotent). If already stopped, succeeds without side effects. WARNING: stopping halts the kernel; USB/IP devices may disconnect due to timeout. After resuming, check usb_status to verify the USB device is still attached; if detached, use usb_simulator_attach to reconnect.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		st, err := runToolWithTimeout(ctx, 15*time.Second, orch.DebuggeeStop)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(st)
	})
}

// --- dbg_resume ---

type dbgResumeArgs struct {
	WaitMs int `json:"wait_ms,omitempty" jsonschema:"How long to wait in milliseconds for the target to hit a breakpoint/exception/bugcheck before returning with it still running. 0 (default) resumes and returns immediately; >0 blocks until the next stop or the wait window elapses (max 600000)."`
}

func registerDbgResume(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_resume",
		Description: "Resume the debuggee. With wait_ms=0 (default) it resumes and returns immediately. With wait_ms>0 it resumes and blocks until the target next stops (breakpoint, exception, or bugcheck) or the wait window elapses, so you don't have to resume and then poll dbg_status. On a stop, returns the structured stop_reason and last_event; on a bugcheck, sets bsod_detected and bugcheck_code. If the wait elapses with the target still running, returns stopped=false. Set a breakpoint with dbg_breakpoint before resuming to stop at a specific location.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args dbgResumeArgs) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, continueToolBudget(args.WaitMs), func(ctx context.Context) (*ResumeResp, error) {
			return orch.DebuggeeResume(ctx, args.WaitMs)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// continueToolBudget bounds the whole tool call: the wait window plus margin for
// the resume and the post-stop bugcheck query.
func continueToolBudget(waitMs int) time.Duration {
	wait := time.Duration(waitMs) * time.Millisecond
	if wait <= 0 {
		// Non-blocking resume still does a short verify + boot-break ride-through.
		return 3 * time.Minute
	}
	if wait > debuggeeContinueMaxWait {
		wait = debuggeeContinueMaxWait
	}
	return wait + 60*time.Second
}

func serviceOperationBudget(timeoutMs int, fallback time.Duration) time.Duration {
	if timeoutMs <= 0 {
		return fallback + 60*time.Second
	}
	const maximumDuration = time.Duration(1<<63 - 1)
	if int64(timeoutMs) > int64((maximumDuration-60*time.Second)/time.Millisecond) {
		return maximumDuration
	}
	operation := time.Duration(timeoutMs) * time.Millisecond
	return operation + 60*time.Second
}

// --- dbg_cmd ---

type dbgCmdArgs struct {
	Command   string `json:"command" jsonschema:"required,The WinDBG command to execute (e.g. '!analyze -v'). Step/trace commands (t, p, pt, tt, pa, wt) are accepted too and are automatically run as a single step."`
	TimeoutMs int    `json:"timeout_ms,omitempty" jsonschema:"Timeout in milliseconds (default 180000)"`
}

func registerDbgCmd(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_cmd",
		Description: "Execute a WinDBG command while the debuggee is stopped. Returns raw debugger output. The default timeout is 180000 ms. Use dbg_stop first if the target is running. Step/trace commands (t, p, pt, tt, pa, wt) are detected and transparently re-issued as a single step (ran_as_step=true in the result); other execution-resuming commands (g, gc, gu) should use dbg_resume instead. Note: software breakpoints (bp) may not fire reliably on dynamically-loaded drivers; prefer hardware breakpoints via dbg_breakpoint. Extension commands (!drvobj, !devobj, !object) can take over a minute for symbol loading.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args dbgCmdArgs) (*gomcp.CallToolResult, any, error) {
		if args.Command == "" {
			return errResult(fmt.Errorf("command is required")), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, serviceOperationBudget(args.TimeoutMs, 3*time.Minute), func(ctx context.Context) (*DbgCmdResp, error) {
			return orch.DebuggerCmd(ctx, args.Command, args.TimeoutMs)
		})
		if err != nil {
			var failure *DebuggerCommandFailure
			if errors.As(err, &failure) {
				return jsonErrorResult(failure)
			}
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- dbg_breakpoint ---

type dbgBreakpointArgs struct {
	Action   string `json:"action" jsonschema:"required,One of: set, list, clear"`
	Location string `json:"location,omitempty" jsonschema:"For action=set: a module!symbol (e.g. mydriver!DriverEntry) or an address (e.g. 0xfffff801aabbccdd). Symbolic targets become a deferred breakpoint (bu) that arms when the module loads, the reliable choice for dynamically-loaded drivers."`
	Hardware bool   `json:"hardware,omitempty" jsonschema:"For action=set: use a hardware breakpoint (ba) instead of software. Fires reliably on dynamically-loaded driver code, but the address must resolve now (cannot be deferred)."`
	Access   string `json:"access,omitempty" jsonschema:"For hardware breakpoints: e (execute), r (read), w (read/write), or i (io). Default e."`
	Size     int    `json:"size,omitempty" jsonschema:"For hardware breakpoints: watch length in bytes (1, 2, 4, or 8). Default 1."`
	ID       string `json:"id,omitempty" jsonschema:"For action=clear: the breakpoint id from the list, or * to clear all."`
}

func registerDbgBreakpoint(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "dbg_breakpoint",
		Description: "Manage kernel breakpoints on the stopped debuggee with a structured interface instead of raw bp/ba/bl/bc. action=set adds a breakpoint: a module!symbol target becomes a deferred 'bu' breakpoint that arms on module load (reliable for dynamically-loaded drivers), a raw address uses 'bp', and hardware=true uses a 'ba' hardware breakpoint. action=list returns the current breakpoints parsed from 'bl'. action=clear removes a breakpoint by id (or * for all). The target must be stopped (use dbg_stop first). After setting a breakpoint, use dbg_resume to run until it fires.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args dbgBreakpointArgs) (*gomcp.CallToolResult, any, error) {
		if args.Action == "" {
			return errResult(fmt.Errorf("action is required (set, list, or clear)")), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*BreakpointResp, error) {
			return orch.WinDBGBreakpoint(ctx, args.Action, args.Location, args.Hardware, args.Access, args.Size, args.ID)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_simulator_upload ---

type simUploadArgs struct {
	FilePath string `json:"file_path" jsonschema:"required,Path to a local simulator binary file readable by the MCP process"`
	Filename string `json:"filename,omitempty" jsonschema:"Override filename for the uploaded simulator (default: basename(file_path) or simulator.exe)"`
}

func registerUsbSimulatorUpload(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_simulator_upload",
		Description: "Upload a USB simulator binary to the debugger machine from a local file path. Stops any running simulator (and detaches) first.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args simUploadArgs) (*gomcp.CallToolResult, any, error) {
		filename := args.Filename
		data, err := loadUploadContent(args.FilePath)
		if err != nil {
			return errResult(err), nil, nil
		}
		if filename == "" && args.FilePath != "" {
			filename = filepath.Base(args.FilePath)
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*FileUploadResp, error) {
			return orch.SimulatorUpload(ctx, filename, data)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_simulator_attach ---

type simAttachArgs struct {
	Env map[string]string `json:"env,omitempty" jsonschema:"Environment variables to set for the simulator process (e.g. {\"FTDI_MAX_PACKET_SIZE\": \"2\"})"`
}

func registerUsbSimulatorAttach(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_simulator_attach",
		Description: "Start the USB simulator on the debugger (if not already running) and connect the debuggee to it via USB/IP. Debuggee must be running. If the debuggee stops during attach, the tool returns immediately with a 'warning' field instead of resuming execution. If WinDBG confirms a bugcheck, the response also sets 'bsod_detected' to true.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args simAttachArgs) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*SimulatorStatusResp, error) {
			return orch.SimulatorAttach(ctx, args.Env)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_simulator_detach ---

func registerUsbSimulatorDetach(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_simulator_detach",
		Description: "Disconnect the USB device from the debuggee (usbip detach). Does not stop the simulator process. If a device is attached, the debuggee must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 30*time.Second, orch.SimulatorDetach)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_simulator_kill ---

func registerUsbSimulatorKill(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_simulator_kill",
		Description: "Stop the simulator process on the debugger. Detaches the USB device first if connected. If a device is attached, the debuggee must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 30*time.Second, orch.SimulatorStop)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_simulator_status ---

func registerUsbSimulatorStatus(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_simulator_status",
		Description: "Returns the USB simulator's artifact state, job state, USB connection state, port, and captured stdout/stderr.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 15*time.Second, orch.SimulatorStatus)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- usb_status ---

func registerUsbStatus(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "usb_status",
		Description: "Combined USB-lab status: debuggee/target state, the recent asynchronous debuggee jobs, and the full simulator status (job state, USB attachment, and the simulator's captured stdout/stderr) in a single call.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 15*time.Second, orch.GetUsbStatus)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- vm_exec ---

type execArgs struct {
	Machine   string   `json:"machine" jsonschema:"required,Which machine to run on: debugger or debuggee"`
	Command   []string `json:"command" jsonschema:"required,Command and arguments to execute"`
	TimeoutMs int      `json:"timeout_ms,omitempty" jsonschema:"Guest runtime limit in milliseconds (default 30000); the tool waits up to 20 seconds for completion then returns a job_id if still running"`
	RequestID string   `json:"request_id,omitempty" jsonschema:"Caller-chosen retry key (letters, digits, underscore, hyphen; 1-128 chars). Reuse to find a job after a lost response without launching it twice"`
}

func registerVMExec(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_exec",
		Description: "Run a command on a lab machine and return its output if it finishes promptly. The completion wait is capped at 20 seconds and the whole tool call at 25 seconds; a job still running returns its job_id for vm_exec_async_status. timeout_ms limits guest runtime even after return. Supply request_id for retry-safe lookup if this call's response is lost. On the debuggee the target must be running. Invoke PowerShell as one command array (the executable, its flags, and a single -Command argument).",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args execArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		if len(args.Command) == 0 || args.Command[0] == "" {
			return errResult(fmt.Errorf("command is required")), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, vmExecToolLimit, func(ctx context.Context) (*ExecResult, error) {
			return orch.ExecRecoverable(ctx, machine, args.Command, args.TimeoutMs, args.RequestID)
		})
		if err != nil {
			if resp != nil {
				resp.Error = err.Error()
				return jsonErrorResult(resp)
			}
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- vm_exec_async_run / vm_exec_async_status / vm_exec_async_kill ---

type execAsyncRunArgs struct {
	Machine   string            `json:"machine" jsonschema:"required,Which machine to run on: debugger or debuggee"`
	Command   []string          `json:"command" jsonschema:"required,Command and arguments to start, for example [\"C:\\lab\\poc.exe\", \"--flag\"]"`
	Cwd       string            `json:"cwd,omitempty" jsonschema:"Working directory for the process on the remote machine"`
	Env       map[string]string `json:"env,omitempty" jsonschema:"Environment variables to set for the process (e.g. {\"FTDI_MAX_PACKET_SIZE\": \"2\"})"`
	RequestID string            `json:"request_id,omitempty" jsonschema:"Caller-chosen retry key for finding a job after a lost launch response"`
}

type execAsyncJobArgs struct {
	Machine   string `json:"machine" jsonschema:"required,The machine the job was started on: debugger or debuggee"`
	JobID     string `json:"job_id,omitempty" jsonschema:"Job ID returned by vm_exec or vm_exec_async_run; provide this or request_id"`
	RequestID string `json:"request_id,omitempty" jsonschema:"Caller-chosen request ID used for launch; provide this or job_id"`
}

func registerVMExecAsyncRun(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_exec_async_run",
		Description: "Start a program on a lab machine without waiting for it to exit, for a test binary, PoC, or any long-running process. Upload the binary first with vm_upload. Returns a job_id immediately; read its output with vm_exec_async_status and stop it with vm_exec_async_kill. On the debuggee the target must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED. If the debuggee stops shortly after the process starts, the response includes a 'warning' field, and 'bsod_detected' is true when WinDBG confirms a bugcheck.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args execAsyncRunArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*ExecAsyncStartResp, error) {
			return orch.ExecAsyncRunWithRequest(ctx, machine, args.Command, args.Env, args.Cwd, args.RequestID)
		})
		if err != nil {
			if resp != nil {
				resp.Error = err.Error()
				return jsonErrorResult(resp)
			}
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

func registerVMExecAsyncStatus(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_exec_async_status",
		Description: "Return job state and captured output for vm_exec or vm_exec_async_run. Supply job_id, or request_id to recover a lost launch response. For a stopped debuggee, job status may be frozen until resume.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args execAsyncJobArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 25*time.Second, func(ctx context.Context) (*ExecAsyncStatusResp, error) {
			if args.JobID != "" {
				return orch.ExecAsyncStatus(ctx, machine, args.JobID)
			}
			return orch.ExecAsyncStatusByRequest(ctx, machine, args.RequestID)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

func registerVMExecAsyncKill(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_exec_async_kill",
		Description: "Stop a job started by vm_exec_async_run and return its resulting status. Stopping a job that already exited is a successful no-op, so cleanup is safe to retry. On the debuggee the target must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args execAsyncJobArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 30*time.Second, func(ctx context.Context) (*ExecAsyncStatusResp, error) {
			return orch.ExecAsyncKill(ctx, machine, args.JobID)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- vm_upload / vm_download ---

type uploadArgs struct {
	Machine    string `json:"machine" jsonschema:"required,Which machine to upload to: debugger or debuggee"`
	LocalPath  string `json:"local_path" jsonschema:"required,Path to the local file on the MCP host to upload"`
	RemotePath string `json:"remote_path" jsonschema:"required,Destination path on the remote machine"`
	Overwrite  bool   `json:"overwrite,omitempty" jsonschema:"Overwrite the remote destination if it already exists (default false)"`
}

type downloadArgs struct {
	Machine    string `json:"machine" jsonschema:"required,Which machine to download from: debugger or debuggee"`
	RemotePath string `json:"remote_path" jsonschema:"required,Path to the file on the remote machine to download via WinExecutor"`
	LocalPath  string `json:"local_path" jsonschema:"required,Destination path on the MCP host where the downloaded file will be written"`
	Overwrite  bool   `json:"overwrite,omitempty" jsonschema:"Overwrite the local destination if it already exists (default false)"`
}

func registerVMUpload(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_upload",
		Description: "Upload an arbitrary local file from the MCP host to a lab machine (machine=debugger or debuggee) via WinExecutor. On the debuggee the target must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args uploadArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		if args.LocalPath == "" || args.RemotePath == "" {
			return errResult(fmt.Errorf("local_path and remote_path are required")), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*FileUploadResp, error) {
			return orch.Upload(ctx, machine, args.LocalPath, args.RemotePath, args.Overwrite)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

func registerVMDownload(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_download",
		Description: "Download an arbitrary file from a lab machine (machine=debugger or debuggee) via WinExecutor and write it to a local path on the MCP host. On the debuggee the target must already be running; if it is stopped in WinDBG, this returns DEBUGGEE_STOPPED.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args downloadArgs) (*gomcp.CallToolResult, any, error) {
		machine, err := ParseMachine(args.Machine)
		if err != nil {
			return errResult(err), nil, nil
		}
		if args.RemotePath == "" || args.LocalPath == "" {
			return errResult(fmt.Errorf("remote_path and local_path are required")), nil, nil
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*FileDownloadResult, error) {
			return orch.Download(ctx, machine, args.RemotePath, args.LocalPath, args.Overwrite)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- debuggee_driver_install ---

type debuggeeDriverInstallArgs struct {
	Mode        string `json:"mode" jsonschema:"required,Installation mode: pnp_existing, pnp_root, or legacy_service"`
	INFPath     string `json:"inf_path,omitempty" jsonschema:"Local INF path for pnp_existing or pnp_root; the whole package directory is uploaded"`
	SysPath     string `json:"sys_path,omitempty" jsonschema:"Local SYS path for legacy_service"`
	RemoteDir   string `json:"remote_dir,omitempty" jsonschema:"Optional destination directory on the debuggee"`
	HardwareID  string `json:"hardware_id,omitempty" jsonschema:"Root hardware ID required by pnp_root, for example root\\sxuptp"`
	ServiceName string `json:"service_name,omitempty" jsonschema:"Kernel service name required by legacy_service"`
	DisplayName string `json:"display_name,omitempty" jsonschema:"Optional display name for a legacy kernel service"`
	Start       *bool  `json:"start,omitempty" jsonschema:"Start a legacy kernel service after configuring it (default true)"`
}

func registerDebuggeeDriverInstall(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "debuggee_driver_install",
		Description: "Deploy and install a driver on the debuggee using an explicit mode. pnp_existing binds an INF to matching existing devices; pnp_root creates a root devnode with SetupAPI before binding; legacy_service creates a kernel service and does not invoke a PnP AddDevice callback. Returns structured steps and reboot/deferred-delete state.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args debuggeeDriverInstallArgs) (*gomcp.CallToolResult, any, error) {
		start := true
		if args.Start != nil {
			start = *args.Start
		}
		result, err := runToolWithTimeout(ctx, 5*time.Minute, func(ctx context.Context) (*DriverInstallResult, error) {
			return orch.InstallDebuggeeDriver(ctx, DriverInstallRequest{
				Mode: args.Mode, INFPath: args.INFPath, SysPath: args.SysPath,
				RemoteDir: args.RemoteDir, HardwareID: args.HardwareID,
				ServiceName: args.ServiceName, DisplayName: args.DisplayName, Start: start,
			})
		})
		if err != nil {
			var failure *DriverInstallFailure
			if errors.As(err, &failure) {
				return jsonErrorResult(failure)
			}
			return errResult(err), nil, nil
		}
		return jsonResult(result)
	})
}

// --- pnp_enumerate ---

type pnpEnumerateArgs struct {
	Connected          *bool  `json:"connected,omitempty" jsonschema:"Restrict devices to currently connected ones (default true)"`
	ClassFilter        string `json:"class_filter,omitempty" jsonschema:"Optional PnP class name or class GUID filter for devices (pnputil /enum-devices /class)"`
	InstanceID         string `json:"instance_id,omitempty" jsonschema:"Optional exact instance ID filter for devices (pnputil /enum-devices /instanceid)"`
	IncludeIDs         bool   `json:"include_ids,omitempty" jsonschema:"Include hardware IDs and compatible IDs for devices"`
	IncludeDrivers     bool   `json:"include_drivers,omitempty" jsonschema:"Include installed and matching driver details for devices"`
	InterfaceClassGUID string `json:"interface_class_guid,omitempty" jsonschema:"Optional interface-class GUID for interfaces (e.g. {4d1e55b2-f16f-11cf-88cb-001111000030})"`
	EnabledOnly        *bool  `json:"enabled_only,omitempty" jsonschema:"Restrict interfaces to enabled ones (default true)"`
}

func registerPnpEnumerate(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "pnp_enumerate",
		Description: "Enumerate PnP devices AND device-interface paths on the debuggee through pnputil, returning both in one structured response (devices + interfaces). Use this instead of ad-hoc PowerShell when you need instance IDs, class names, installed-driver info, or the runtime device path to open with CreateFile.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args pnpEnumerateArgs) (*gomcp.CallToolResult, any, error) {
		connected := true
		if args.Connected != nil {
			connected = *args.Connected
		}
		enabledOnly := true
		if args.EnabledOnly != nil {
			enabledOnly = *args.EnabledOnly
		}
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*PnpEnumerateResp, error) {
			return orch.PnpEnumerate(ctx, connected, args.ClassFilter, args.InstanceID, args.IncludeIDs, args.IncludeDrivers, args.InterfaceClassGUID, enabledOnly)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- pnp_restart_device ---

type pnpRestartDeviceArgs struct {
	InstanceID string `json:"instance_id" jsonschema:"required,Exact PnP device instance ID returned by pnp_enumerate"`
}

func registerPnpRestartDevice(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "pnp_restart_device",
		Description: "Restart one PnP device on the debuggee by exact instance ID. Use pnp_enumerate to obtain the ID. Returns the captured pnputil result and requires the target to be running.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args pnpRestartDeviceArgs) (*gomcp.CallToolResult, any, error) {
		result, err := runToolWithTimeout(ctx, 2*time.Minute, func(ctx context.Context) (*PnpRestartResult, error) {
			return orch.PnpRestartDevice(ctx, args.InstanceID)
		})
		if err != nil {
			if result != nil && result.ExecResult != nil {
				result.ExecResult.Error = err.Error()
				return jsonErrorResult(result)
			}
			return errResult(err), nil, nil
		}
		return jsonResult(result)
	})
}

// --- pnp_list_drivers ---

func registerPnpListDrivers(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "pnp_list_drivers",
		Description: "List third-party driver packages in the debuggee driver store via pnputil /enum-drivers, returning structured entries (published name, original name, provider, class, version, signer). Use before pnp_install_driver to check what is already staged.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, _ any) (*gomcp.CallToolResult, any, error) {
		resp, err := runToolWithTimeout(ctx, 2*time.Minute, orch.PnpListDrivers)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- pnp_install_driver ---

type pnpInstallDriverArgs struct {
	INFPath   string `json:"inf_path" jsonschema:"required,Local path on the MCP host to the INF file inside the driver package"`
	RemoteDir string `json:"remote_dir,omitempty" jsonschema:"Optional destination directory on the debuggee for the uploaded package"`
	Install   *bool  `json:"install,omitempty" jsonschema:"Whether to ask pnputil to install the package on matching devices (default true)"`
}

func registerPnpInstallDriver(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "pnp_install_driver",
		Description: "Upload a local Windows driver package directory to the debuggee and run pnputil /add-driver on the selected INF. This wraps the common upload + pnputil workflow used repeatedly during driver analysis.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args pnpInstallDriverArgs) (*gomcp.CallToolResult, any, error) {
		if args.INFPath == "" {
			return errResult(fmt.Errorf("inf_path is required")), nil, nil
		}
		install := true
		if args.Install != nil {
			install = *args.Install
		}
		resp, err := runToolWithTimeout(ctx, 5*time.Minute, func(ctx context.Context) (*DriverPackageInstallResult, error) {
			return orch.PnpInstallDriver(ctx, args.INFPath, args.RemoteDir, install)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(resp)
	})
}

// --- helpers ---

func jsonResult(v any) (*gomcp.CallToolResult, any, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errResult(fmt.Errorf("marshal result: %w", err)), nil, nil
	}
	return &gomcp.CallToolResult{
		Content: []gomcp.Content{
			&gomcp.TextContent{Text: string(data)},
		},
	}, nil, nil
}

func jsonErrorResult(v any) (*gomcp.CallToolResult, any, error) {
	result, meta, err := jsonResult(v)
	if result != nil {
		result.IsError = true
	}
	return result, meta, err
}

func errResult(err error) *gomcp.CallToolResult {
	log.Printf("tool error: %v", err)
	return &gomcp.CallToolResult{
		IsError: true,
		Content: []gomcp.Content{
			&gomcp.TextContent{Text: err.Error()},
		},
	}
}

func loadUploadContent(filePath string) ([]byte, error) {
	if filePath == "" {
		return nil, fmt.Errorf("file_path is required")
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read file_path %q: %w", filePath, err)
	}
	return data, nil
}

func runToolWithTimeout[T any](parent context.Context, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return fn(ctx)
}
