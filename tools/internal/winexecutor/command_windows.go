package winexecutor

import (
	"context"
	"os/exec"
	"syscall"
)

func commandContext(ctx context.Context, command []string) *exec.Cmd {
	commandLine, isCmd := cmdCommandLine(command)
	if !isCmd {
		return exec.CommandContext(ctx, command[0], command[1:]...)
	}

	// Supplying Args would make os/exec quote the command with C-runtime rules.
	// Give CreateProcess the cmd.exe command line ourselves instead.
	cmd := exec.CommandContext(ctx, command[0])
	cmd.Args = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: commandLine}
	return cmd
}
