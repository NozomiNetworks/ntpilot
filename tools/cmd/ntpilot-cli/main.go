package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
	"github.com/NozomiNetworks/ntpilot/internal/portal"
)

type cli struct {
	cfg    *mcp.Config
	orch   *mcp.Orchestrator
	json   bool
	stdout io.Writer
	stderr io.Writer
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ntpilot-cli", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", envOr("MCP_CONFIG", ""), "Path to the same YAML config used by ntpilot-mcp")
	jsonOutput := fs.Bool("json", false, "Print structured results as JSON")
	fs.Usage = func() { printUsage(stderr, fs) }
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *configPath == "" {
		fmt.Fprintln(stderr, "error: -config or MCP_CONFIG is required")
		fs.Usage()
		return 2
	}
	if len(fs.Args()) == 0 {
		fs.Usage()
		return 2
	}

	cfg, err := mcp.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: load config: %v\n", err)
		return 1
	}
	c := &cli{
		cfg:    cfg,
		orch:   mcp.NewOrchestrator(cfg.ToOrchestratorConfig()),
		json:   *jsonOutput,
		stdout: stdout,
		stderr: stderr,
	}

	args := fs.Args()
	switch args[0] {
	case "vm":
		return c.runVM(ctx, args[1:])
	case "exec":
		return c.runExec(ctx, args[1:])
	case "dbg":
		return c.runDBG(ctx, args[1:])
	default:
		fmt.Fprintf(stderr, "error: unknown subcommand %q (expected vm, exec, or dbg)\n", args[0])
		return 2
	}
}

func printUsage(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm list")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm status <debugger|debuggee|vm-name>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm <start|stop> <debugger|debuggee|vm-name>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm reset <debugger|debuggee>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm restore <debugger|debuggee|both>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm snapshot list <debugger|debuggee|vm-name>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm snapshot create <debugger|debuggee|vm-name> <snapshot>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm snapshot restore <debugger|debuggee> <snapshot>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm snapshot delete [-force] <debugger|debuggee|vm-name> <snapshot>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] vm screenshot [-o path] [-scale f] [-max-width px] [-compress-level 0-9] <debugger|debuggee|vm-name>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] exec [-timeout duration] <debugger|debuggee> <command> [args...]")
	fmt.Fprintln(w, "  ntpilot-cli [flags] exec async run [-cwd path] [-env KEY=VALUE] <debugger|debuggee> <command> [args...]")
	fmt.Fprintln(w, "  ntpilot-cli [flags] exec async <status|kill> <debugger|debuggee> <job-id>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] dbg <status|stop|attach|detach>")
	fmt.Fprintln(w, "  ntpilot-cli [flags] dbg resume [-wait duration]")
	fmt.Fprintln(w, "  ntpilot-cli [flags] dbg cmd [-timeout duration] <WinDbg command>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	fs.PrintDefaults()
}

func (c *cli) runVM(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(c.stderr, "error: vm requires an action: list, status, start, stop, reset, restore, snapshot, or screenshot")
		return 2
	}
	if c.orch.Portal == nil {
		fmt.Fprintln(c.stderr, "error: vm-manager is not configured")
		return 1
	}

	switch args[0] {
	case "snapshot":
		return c.runVMSnapshot(ctx, args[1:])
	case "screenshot":
		return c.runVMScreenshot(ctx, args[1:])
	case "list":
		if len(args) != 1 {
			return c.usageError("vm list takes no arguments")
		}
		vms, err := c.orch.Portal.ListVMs(ctx)
		if err != nil {
			return c.commandError("vm list", err)
		}
		return c.printVMs(vms)
	case "status":
		if len(args) != 2 {
			return c.usageError("vm status requires <debugger|debuggee|vm-name>")
		}
		name := c.resolveVMName(args[1])
		vms, err := c.orch.Portal.ListVMs(ctx)
		if err != nil {
			return c.commandError("vm status", err)
		}
		for _, vm := range vms {
			if vm.Name == name {
				if c.json {
					return c.printJSON(vm)
				}
				return c.printVMs([]portal.VMInfo{vm})
			}
		}
		return c.commandError("vm status", fmt.Errorf("VM_NOT_FOUND: no VM %q", name))
	case "start", "stop":
		if len(args) != 2 {
			return c.usageError("vm " + args[0] + " requires <debugger|debuggee|vm-name>")
		}
		name := c.resolveVMName(args[1])
		var err error
		if args[0] == "start" {
			err = c.orch.Portal.StartVM(ctx, name)
		} else {
			err = c.orch.Portal.StopVM(ctx, name)
		}
		if err != nil {
			return c.commandError("vm "+args[0], err)
		}
		return c.printAction(map[string]any{"vm": name, "action": args[0]}, fmt.Sprintf("%s requested for %s", args[0], name))
	case "reset":
		if len(args) != 2 {
			return c.usageError("vm reset requires <debugger|debuggee>")
		}
		machine, err := c.configuredMachine(args[1], false)
		if err != nil {
			return c.commandError("vm reset", err)
		}
		var result *mcp.VMResetResp
		if machine == mcp.MachineDebugger {
			result, err = c.orch.VMResetDebugger(ctx)
		} else {
			result, err = c.orch.VMResetDebuggee(ctx)
		}
		if err != nil {
			return c.commandError("vm reset", err)
		}
		return c.printLifecycle(result)
	case "restore":
		if len(args) != 2 {
			return c.usageError("vm restore requires <debugger|debuggee|both>")
		}
		machine, err := c.configuredMachine(args[1], true)
		if err != nil {
			return c.commandError("vm restore", err)
		}
		if machine == mcp.MachineBoth {
			result, restoreErr := c.orch.RestoreLab(ctx)
			if restoreErr != nil {
				return c.commandError("vm restore", restoreErr)
			}
			if c.json {
				return c.printJSON(result)
			}
			fmt.Fprintf(c.stdout, "restored %s and %s to their configured snapshots\n", result.Debugger, result.Debuggee)
			return 0
		}
		var result *mcp.VMResetResp
		if machine == mcp.MachineDebugger {
			result, err = c.orch.VMRestoreDebugger(ctx)
		} else {
			result, err = c.orch.VMRestoreDebuggee(ctx)
		}
		if err != nil {
			return c.commandError("vm restore", err)
		}
		return c.printLifecycle(result)
	default:
		return c.usageError(fmt.Sprintf("unknown vm action %q", args[0]))
	}
}

func (c *cli) runVMSnapshot(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.usageError("vm snapshot requires an action: list, create, restore, or delete")
	}
	switch args[0] {
	case "list":
		if len(args) != 2 {
			return c.usageError("vm snapshot list requires <debugger|debuggee|vm-name>")
		}
		name := c.resolveVMName(args[1])
		snapshots, err := c.orch.Portal.ListSnapshots(ctx, name)
		if err != nil {
			return c.commandError("vm snapshot list", err)
		}
		return c.printSnapshots(name, snapshots)
	case "create":
		if len(args) != 3 {
			return c.usageError("vm snapshot create requires <debugger|debuggee|vm-name> <snapshot>")
		}
		name := c.resolveVMName(args[1])
		if err := c.orch.Portal.CreateSnapshot(ctx, name, args[2]); err != nil {
			return c.commandError("vm snapshot create", err)
		}
		return c.printAction(
			map[string]any{"vm": name, "action": "snapshot-create", "snapshot": args[2]},
			fmt.Sprintf("snapshot %s created for %s", args[2], name),
		)
	case "restore":
		if len(args) != 3 {
			return c.usageError("vm snapshot restore requires <debugger|debuggee> <snapshot>")
		}
		machine, err := c.configuredMachine(args[1], false)
		if err != nil {
			return c.commandError("vm snapshot restore", err)
		}
		result, err := c.orch.VMRestoreSnapshot(ctx, machine, args[2])
		if err != nil {
			return c.commandError("vm snapshot restore", err)
		}
		return c.printLifecycle(result)
	case "delete":
		fs := flag.NewFlagSet("vm snapshot delete", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		force := fs.Bool("force", false, "Allow deletion of the snapshot configured for this machine")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		remaining := fs.Args()
		if len(remaining) != 2 {
			return c.usageError("vm snapshot delete requires <debugger|debuggee|vm-name> <snapshot>")
		}
		name := c.resolveVMName(remaining[0])
		if configured, ok := c.configuredSnapshot(name); ok && configured == remaining[1] && !*force {
			return c.commandError("vm snapshot delete", fmt.Errorf("refusing to delete configured snapshot %q for %s; pass -force to confirm", configured, name))
		}
		if err := c.orch.Portal.DeleteSnapshot(ctx, name, remaining[1], *force); err != nil {
			return c.commandError("vm snapshot delete", err)
		}
		return c.printAction(
			map[string]any{"vm": name, "action": "snapshot-delete", "snapshot": remaining[1]},
			fmt.Sprintf("snapshot %s deleted from %s", remaining[1], name),
		)
	default:
		return c.usageError(fmt.Sprintf("unknown vm snapshot action %q", args[0]))
	}
}

func (c *cli) runVMScreenshot(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("vm screenshot", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	output := fs.String("o", "", "Where to write the PNG; - writes it to stdout (default screenshot-<vm>.png)")
	scale := fs.Float64("scale", 0.5, "Downscale factor, 0 < scale <= 1; 1 is native resolution")
	maxWidth := fs.Int("max-width", 0, "Cap the delivered image width in pixels; 0 leaves it uncapped")
	compressLevel := fs.Int("compress-level", 9, "PNG deflate level, 0-9")
	timeout := fs.Duration("timeout", 30*time.Second, "Maximum time to wait for the capture")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	remaining := fs.Args()
	if len(remaining) != 1 {
		return c.usageError("vm screenshot requires <debugger|debuggee|vm-name>")
	}
	name := c.resolveVMName(remaining[0])

	// Only forward options the caller set, so an omitted flag keeps the
	// portal's own default rather than a copy that can drift from it.
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	opts := portal.ScreenshotOptions{}
	if set["scale"] {
		opts.Scale = scale
	}
	if set["max-width"] {
		opts.MaxWidth = maxWidth
	}
	if set["compress-level"] {
		opts.CompressLevel = compressLevel
	}

	captureCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	shot, err := c.orch.Portal.Screenshot(captureCtx, name, opts)
	if err != nil {
		return c.commandError("vm screenshot", err)
	}

	if *output == "-" {
		if _, err := c.stdout.Write(shot.PNG); err != nil {
			return c.commandError("vm screenshot", err)
		}
		return 0
	}
	path := *output
	if path == "" {
		path = fmt.Sprintf("screenshot-%s.png", name)
	}
	if err := os.WriteFile(path, shot.PNG, 0o644); err != nil {
		return c.commandError("vm screenshot", err)
	}
	if c.json {
		return c.printJSON(map[string]any{
			"vm":     name,
			"path":   path,
			"bytes":  len(shot.PNG),
			"width":  shot.Width,
			"height": shot.Height,
		})
	}
	fmt.Fprintf(c.stdout, "saved %s (%d bytes, %dx%d)\n", path, len(shot.PNG), shot.Width, shot.Height)
	return 0
}

func (c *cli) runExec(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "async" {
		return c.runExecAsync(ctx, args[1:])
	}
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	timeout := fs.Duration("timeout", 30*time.Second, "Maximum time to wait for the command")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args = fs.Args()
	if len(args) < 2 {
		return c.usageError("exec requires <debugger|debuggee> <command> [args...]")
	}
	machine, err := c.configuredMachine(args[0], false)
	if err != nil {
		return c.commandError("exec", err)
	}
	if *timeout <= 0 {
		return c.usageError("exec timeout must be greater than zero")
	}
	commandCtx, cancel := context.WithTimeout(ctx, *timeout+10*time.Second)
	defer cancel()
	result, execErr := c.orch.Exec(commandCtx, machine, args[1:], int(timeout.Milliseconds()))
	if c.json && result != nil {
		if code := c.printJSON(result); code != 0 {
			return code
		}
	} else if result != nil {
		_, _ = io.WriteString(c.stdout, result.Stdout)
		_, _ = io.WriteString(c.stderr, result.Stderr)
	}
	if result != nil && result.TimedOut {
		fmt.Fprintf(c.stderr, "exec: command timed out after %s\n", *timeout)
		return 124
	}
	if result != nil && result.ExitCode != nil && *result.ExitCode != 0 {
		return *result.ExitCode
	}
	if execErr != nil {
		return c.commandError("exec", execErr)
	}
	return 0
}

type environmentFlags map[string]string

func (e *environmentFlags) String() string { return "" }

func (e *environmentFlags) Set(value string) error {
	key, val, ok := strings.Cut(value, "=")
	key = strings.TrimSpace(key)
	if !ok || key == "" {
		return fmt.Errorf("environment entry must be KEY=VALUE")
	}
	if *e == nil {
		*e = make(map[string]string)
	}
	(*e)[key] = val
	return nil
}

func (c *cli) runExecAsync(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.usageError("exec async requires an action: run, status, or kill")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("exec async run", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		cwd := fs.String("cwd", "", "Working directory on the remote machine")
		var environment environmentFlags
		fs.Var(&environment, "env", "Environment variable as KEY=VALUE (repeatable)")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		remaining := fs.Args()
		if len(remaining) < 2 {
			return c.usageError("exec async run requires <debugger|debuggee> <command> [args...]")
		}
		machine, err := c.configuredMachine(remaining[0], false)
		if err != nil {
			return c.commandError("exec async run", err)
		}
		commandCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		result, err := c.orch.ExecAsyncRun(commandCtx, machine, remaining[1:], environment, *cwd)
		if err != nil {
			return c.commandError("exec async run", err)
		}
		if c.json {
			return c.printJSON(result)
		}
		fmt.Fprintf(c.stdout, "job_id: %s\nstate:  %s\n", result.JobID, result.State)
		if result.Warning != "" {
			fmt.Fprintf(c.stderr, "warning: %s\n", result.Warning)
		}
		return 0
	case "status", "kill":
		if len(args) != 3 {
			return c.usageError("exec async " + args[0] + " requires <debugger|debuggee> <job-id>")
		}
		machine, err := c.configuredMachine(args[1], false)
		if err != nil {
			return c.commandError("exec async "+args[0], err)
		}
		commandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var result *mcp.ExecAsyncStatusResp
		if args[0] == "status" {
			result, err = c.orch.ExecAsyncStatus(commandCtx, machine, args[2])
		} else {
			result, err = c.orch.ExecAsyncKill(commandCtx, machine, args[2])
		}
		if err != nil {
			return c.commandError("exec async "+args[0], err)
		}
		return c.printAsyncStatus(result)
	default:
		return c.usageError(fmt.Sprintf("unknown exec async action %q", args[0]))
	}
}

func (c *cli) printAsyncStatus(result *mcp.ExecAsyncStatusResp) int {
	if c.json {
		return c.printJSON(result)
	}
	fmt.Fprintf(c.stdout, "job_id: %s\nstate:  %s\n", result.JobID, result.State)
	if result.ExitCode != nil {
		fmt.Fprintf(c.stdout, "exit_code: %d\n", *result.ExitCode)
	}
	if result.Stdout != "" {
		fmt.Fprintf(c.stdout, "stdout:\n%s", result.Stdout)
		if !strings.HasSuffix(result.Stdout, "\n") {
			fmt.Fprintln(c.stdout)
		}
	}
	if result.Stderr != "" {
		fmt.Fprintf(c.stderr, "stderr:\n%s", result.Stderr)
		if !strings.HasSuffix(result.Stderr, "\n") {
			fmt.Fprintln(c.stderr)
		}
	}
	if result.Warning != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", result.Warning)
	}
	return 0
}

func (c *cli) runDBG(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.usageError("dbg requires an action: status, stop, resume, cmd, attach, or detach")
	}
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return c.usageError("dbg status takes no arguments")
		}
		commandCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		result, err := c.orch.GetDbgStatus(commandCtx)
		if err != nil {
			return c.commandError("dbg status", err)
		}
		if c.json {
			return c.printJSON(result)
		}
		fmt.Fprintf(c.stdout, "target: %s\n", result.Debuggee.State)
		if result.Debuggee.StopReason != "" {
			fmt.Fprintf(c.stdout, "reason: %s\n", result.Debuggee.StopReason)
		}
		if result.Debuggee.Hint != "" {
			fmt.Fprintf(c.stdout, "hint:   %s\n", result.Debuggee.Hint)
		}
		return 0
	case "stop", "attach", "detach":
		if len(args) != 1 {
			return c.usageError("dbg " + args[0] + " takes no arguments")
		}
		commandCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		var result *mcp.DebuggerStatus
		var err error
		switch args[0] {
		case "stop":
			result, err = c.orch.DebuggeeStop(commandCtx)
		case "attach":
			result, err = c.orch.DbgAttach(commandCtx)
		case "detach":
			result, err = c.orch.DbgDetach(commandCtx)
		}
		if err != nil {
			return c.commandError("dbg "+args[0], err)
		}
		return c.printDebuggerStatus(result)
	case "resume":
		fs := flag.NewFlagSet("dbg resume", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		wait := fs.Duration("wait", 0, "Wait for the target to stop again")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if len(fs.Args()) != 0 || *wait < 0 || *wait > 10*time.Minute {
			return c.usageError("dbg resume accepts only -wait between 0 and 10m")
		}
		waitMs := int(wait.Milliseconds())
		budget := 3 * time.Minute
		if *wait > 0 {
			budget = *wait + time.Minute
		}
		commandCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		result, err := c.orch.DebuggeeResume(commandCtx, waitMs)
		if err != nil {
			return c.commandError("dbg resume", err)
		}
		if c.json {
			return c.printJSON(result)
		}
		fmt.Fprintf(c.stdout, "target: %s\n", result.TargetState)
		if result.StopReason != "" {
			fmt.Fprintf(c.stdout, "reason: %s\n", result.StopReason)
		}
		if result.Warning != "" {
			fmt.Fprintf(c.stderr, "warning: %s\n", result.Warning)
		}
		return 0
	case "cmd", "run":
		fs := flag.NewFlagSet("dbg cmd", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		timeout := fs.Duration("timeout", 3*time.Minute, "WinDbg command timeout")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if len(fs.Args()) == 0 {
			return c.usageError("dbg cmd requires a WinDbg command")
		}
		if *timeout <= 0 {
			return c.usageError("dbg cmd timeout must be greater than zero")
		}
		commandCtx, cancel := context.WithTimeout(ctx, *timeout+time.Minute)
		defer cancel()
		result, err := c.orch.DebuggerCmd(commandCtx, strings.Join(fs.Args(), " "), int(timeout.Milliseconds()))
		if err != nil {
			return c.commandError("dbg cmd", err)
		}
		if c.json {
			return c.printJSON(result)
		}
		if result.Output != "" {
			fmt.Fprintln(c.stdout, strings.TrimRight(result.Output, "\r\n"))
		}
		return 0
	default:
		return c.usageError(fmt.Sprintf("unknown dbg action %q", args[0]))
	}
}

func (c *cli) resolveVMName(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debugger":
		return c.cfg.VMManager.DebuggerVM
	case "debuggee":
		return c.cfg.VMManager.DebuggeeVM
	default:
		return value
	}
}

func (c *cli) configuredMachine(value string, allowBoth bool) (mcp.Machine, error) {
	normalized := strings.TrimSpace(value)
	switch {
	case strings.EqualFold(normalized, c.cfg.VMManager.DebuggerVM):
		normalized = string(mcp.MachineDebugger)
	case strings.EqualFold(normalized, c.cfg.VMManager.DebuggeeVM):
		normalized = string(mcp.MachineDebuggee)
	}
	if allowBoth {
		return mcp.ParseLabMachine(normalized)
	}
	return mcp.ParseMachine(normalized)
}

func (c *cli) configuredSnapshot(vmName string) (string, bool) {
	switch {
	case vmName == c.cfg.VMManager.DebuggerVM:
		return c.cfg.VMManager.DebuggerSnapshot, true
	case vmName == c.cfg.VMManager.DebuggeeVM:
		return c.cfg.VMManager.DebuggeeSnapshot, true
	default:
		return "", false
	}
}

func (c *cli) printVMs(vms []portal.VMInfo) int {
	if c.json {
		return c.printJSON(vms)
	}
	w := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tROLE\tSTATUS\tIP")
	for _, vm := range vms {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", c.vmDisplayName(vm), vm.Role, vm.Status, vm.IP)
	}
	_ = w.Flush()
	return 0
}

// vmDisplayName marks the machines the config selects as debugger and debuggee
// with (*), so `vm list` shows which entries the dbg/exec commands and the
// snapshot settings actually address. Matching is case-insensitive like the
// alias resolution in resolveVMName.
func (c *cli) vmDisplayName(vm portal.VMInfo) string {
	if strings.EqualFold(vm.Name, c.cfg.VMManager.DebuggerVM) ||
		strings.EqualFold(vm.Name, c.cfg.VMManager.DebuggeeVM) {
		return vm.Name + " (*)"
	}
	return vm.Name
}

func (c *cli) printSnapshots(vmName string, snapshots []portal.SnapshotInfo) int {
	if c.json {
		return c.printJSON(snapshots)
	}
	configured, hasConfigured := c.configuredSnapshot(vmName)
	w := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTAG\tCONFIGURED\tVM SIZE\tDATE\tVM CLOCK")
	for _, snapshot := range snapshots {
		marker := ""
		if hasConfigured && snapshot.Tag == configured {
			marker = "yes"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			snapshot.ID, snapshot.Tag, marker, snapshot.VMSize, snapshot.Date, snapshot.VMClock)
	}
	_ = w.Flush()
	return 0
}

func (c *cli) printDebuggerStatus(status *mcp.DebuggerStatus) int {
	if c.json {
		return c.printJSON(status)
	}
	fmt.Fprintf(c.stdout, "session: %s\ntarget:  %s\n", status.SessionState, status.TargetState)
	if status.LastStopReason != "" {
		fmt.Fprintf(c.stdout, "reason:  %s\n", status.LastStopReason)
	}
	if status.Warning != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", status.Warning)
	}
	return 0
}

func (c *cli) printLifecycle(result *mcp.VMResetResp) int {
	if c.json {
		return c.printJSON(result)
	}
	if result.Snapshot != "" {
		fmt.Fprintf(c.stdout, "%s completed for %s using snapshot %s\n", result.Action, result.VM, result.Snapshot)
	} else {
		fmt.Fprintf(c.stdout, "%s completed for %s\n", result.Action, result.VM)
	}
	return 0
}

func (c *cli) printAction(value any, human string) int {
	if c.json {
		return c.printJSON(value)
	}
	fmt.Fprintln(c.stdout, human)
	return 0
}

func (c *cli) printJSON(value any) int {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return c.commandError("encode output", err)
	}
	fmt.Fprintf(c.stdout, "%s\n", data)
	return 0
}

func (c *cli) usageError(message string) int {
	fmt.Fprintf(c.stderr, "error: %s\n", message)
	return 2
}

func (c *cli) commandError(operation string, err error) int {
	fmt.Fprintf(c.stderr, "%s: %v\n", operation, err)
	return 1
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
