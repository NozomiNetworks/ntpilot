//go:build !windows

package windbgremote

import "os/exec"

// superviseChild is a no-op on non-Windows platforms. windbgremote runs in
// production on Windows, where the job-object variant ties the helper lifetime
// to the parent.
func superviseChild(cmd *exec.Cmd) (func(), error) {
	_ = cmd
	return nil, nil
}
