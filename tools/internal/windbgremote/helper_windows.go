//go:build windows

package windbgremote

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// superviseChild ties the helper process lifetime to windbgremote via a Windows
// job object configured to kill its members when the last handle closes. The
// job handle is also duplicated into the helper itself: if only windbgremote
// held it, an abrupt windbgremote death (TerminateProcess closes its handle
// table) would kill the helper instantly, before it could observe the stdin
// lifeline EOF and EndSession(ACTIVE_DETACH) the kernel target. With the
// helper holding a reference too, kill-on-close only fires once the helper is
// gone as well, and the helper's own post-EOF hard-exit deadline bounds how
// long that takes, so an orphan can never squat on the debug transport.
func superviseChild(cmd *exec.Cmd) (func(), error) {
	if cmd.Process == nil {
		return nil, nil
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_DUP_HANDLE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	defer windows.CloseHandle(proc)

	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	// Park a second job reference in the helper's handle table (the helper
	// never sees the value; it closes automatically when the helper exits).
	var childJob windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), job, proc, &childJob, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	// Keep the job handle open for windbgremote's lifetime.
	return func() { _ = windows.CloseHandle(job) }, nil
}
