//go:build !windows

package winexecutor

import (
	"context"
	"os/exec"
)

func commandContext(ctx context.Context, command []string) *exec.Cmd {
	return exec.CommandContext(ctx, command[0], command[1:]...)
}
