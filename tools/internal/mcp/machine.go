package mcp

import (
	"context"
	"fmt"
	"strings"
)

// Machine names a lab VM in the machine-scoped tool surface (vm_exec,
// vm_exec_async_*, vm_upload, vm_download, vm_reset_async, vm_restore_async).
// One tool with a machine argument keeps the surface flat: a per-machine tool
// pair doubles the tool count for every operation an agent has to choose from.
type Machine string

const (
	MachineDebugger Machine = "debugger"
	MachineDebuggee Machine = "debuggee"
	// MachineBoth addresses the whole lab. Only vm_restore_async accepts it;
	// every guest-scoped operation acts on exactly one machine.
	MachineBoth Machine = "both"
)

// ParseMachine accepts the two guest machines. It rejects "both" with the tool
// that does accept it, because an agent that asks for both here has picked the
// wrong tool rather than the wrong value.
func ParseMachine(value string) (Machine, error) {
	machine := Machine(strings.ToLower(strings.TrimSpace(value)))
	switch machine {
	case MachineDebugger, MachineDebuggee:
		return machine, nil
	case "":
		return "", fmt.Errorf("INVALID_MACHINE: machine is required (debugger or debuggee)")
	case MachineBoth:
		return "", fmt.Errorf("INVALID_MACHINE: machine %q addresses the whole lab and is only accepted by vm_restore_async; this tool acts on one machine (debugger or debuggee)", value)
	default:
		return "", fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger or debuggee", value)
	}
}

// ParseLabMachine additionally accepts "both" for operations that can address
// the whole lab.
func ParseLabMachine(value string) (Machine, error) {
	machine := Machine(strings.ToLower(strings.TrimSpace(value)))
	switch machine {
	case MachineDebugger, MachineDebuggee, MachineBoth:
		return machine, nil
	case "":
		return "", fmt.Errorf("INVALID_MACHINE: machine is required (debugger, debuggee, or both)")
	default:
		return "", fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger, debuggee, or both", value)
	}
}

// machineClient returns the WinExecutor client for a machine after asserting it
// can take guest work. The debuggee's WinExecutor is unreachable while the
// kernel is halted in WinDBG, so that gate lives here instead of in every
// caller.
func (o *Orchestrator) machineClient(ctx context.Context, machine Machine) (*HTTPClient, error) {
	switch machine {
	case MachineDebugger:
		if o.Debugger == nil {
			return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: debugger WinExecutor is not configured")
		}
		return o.Debugger, nil
	case MachineDebuggee:
		if err := o.requireDebuggeeRunning(ctx); err != nil {
			return nil, err
		}
		return o.Debuggee, nil
	default:
		return nil, fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger or debuggee", machine)
	}
}

// machineClientForQuery returns the client for a read-only query. Unlike
// machineClient it does not require a running debuggee: reporting that a job is
// frozen at a breakpoint is more useful than refusing to answer.
func (o *Orchestrator) machineClientForQuery(machine Machine) (*HTTPClient, error) {
	switch machine {
	case MachineDebugger:
		if o.Debugger == nil {
			return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: debugger WinExecutor is not configured")
		}
		return o.Debugger, nil
	case MachineDebuggee:
		if o.Debuggee == nil {
			return nil, fmt.Errorf("DEBUGGEE_UNREACHABLE: debuggee WinExecutor is not configured")
		}
		return o.Debuggee, nil
	default:
		return nil, fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger or debuggee", machine)
	}
}
