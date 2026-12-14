//go:build windows

package watchdog

import (
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const updateTaskPrefix = "NTPilot-Update-"

func updateTaskName(id string) string { return updateTaskPrefix + id }

func launchUpdateHelper(stage string, manifest updateManifest, parentPID int) error {
	helper := filepath.Join(stage, "watchdog.exe")
	if _, ok := manifest.Hashes["watchdog.exe"]; !ok {
		return fmt.Errorf("watchdog.exe is required for self-contained updates")
	}
	// A watchdog launched by Task Scheduler and all of its children share the
	// task's job object. Starting the helper directly would make Task Scheduler
	// kill it as soon as the parent watchdog exits. A short-lived sibling task
	// gives the helper an independent lifetime without requiring PowerShell or
	// a permanently installed updater executable.
	task := updateTaskName(manifest.ID)
	// The standard installation path and generated update ID contain no spaces.
	// Avoid nested quotes here: schtasks.exe's /TR parser preserves them in a
	// surprising way when invoked through CreateProcess rather than cmd.exe.
	commandLine := fmt.Sprintf(`%s -self-update-stage %s -self-update-parent %d`, helper, stage, parentPID)
	if err := taskCommand("/create", "/tn", task, "/tr", commandLine, "/sc", "ONSTART", "/ru", "SYSTEM", "/rl", "HIGHEST", "/f"); err != nil {
		return err
	}
	if err := taskCommand("/run", "/tn", task); err != nil {
		_ = taskCommand("/delete", "/tn", task, "/f")
		return err
	}
	return nil
}

func runSelfUpdateHelper(stage string, parentPID int, manifest updateManifest) (resultErr error) {
	defer func() { discardUpdateTask(manifest.ID) }()
	logPath := filepath.Join(stage, "update.log")
	logf, _ := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if logf != nil {
		defer logf.Close()
	}
	logLine := func(message string) {
		if logf != nil {
			_, _ = fmt.Fprintf(logf, "%s %s\n", time.Now().UTC().Format(time.RFC3339Nano), message)
		}
	}
	// Nothing below can be undone without this task: the helper stops every
	// managed service and Task Scheduler is the only way it starts them again.
	// Checking first turns a wrong or missing task name into a no-op instead
	// of an installation left with nothing running.
	if err := verifyWatchdogTask(manifest.TaskName); err != nil {
		err = fmt.Errorf("watchdog task %q is not registered, refusing to stop services: %w", manifest.TaskName, err)
		logLine(err.Error())
		writeUpdateState(stage, updateStateFailed, err.Error())
		return err
	}
	backup := filepath.Join(stage, "backup")
	bin := filepath.Join(manifest.InstallDir, "bin")
	if err := os.MkdirAll(backup, 0o700); err != nil {
		writeUpdateState(stage, updateStateFailed, err.Error())
		return err
	}
	for name, expected := range manifest.Hashes {
		staged := filepath.Join(stage, name)
		if digest, err := fileSHA256(staged); err != nil || !strings.EqualFold(digest, expected) {
			if err == nil {
				err = fmt.Errorf("staged hash mismatch: %s", name)
			}
			writeUpdateState(stage, updateStateFailed, err.Error())
			return err
		}
		if err := copyFile(filepath.Join(bin, name), filepath.Join(backup, name)); err != nil {
			writeUpdateState(stage, updateStateFailed, err.Error())
			return err
		}
	}
	logLine(fmt.Sprintf("backed up %d binaries; waiting for watchdog pid %d to exit", len(manifest.Hashes), parentPID))
	// A watchdog that launched this helper exits on its own; a bootstrap from
	// the outside (parent 0) leaves the previous one running.
	waitForProcessExit(parentPID, 30*time.Second)
	if err := taskCommand("/end", "/tn", manifest.TaskName); err != nil {
		// Not fatal on its own (the task may already have finished), but it
		// is the first sign of a task name that does not match the machine.
		logLine("end task: " + err.Error())
	}
	stopInstalledProcesses(manifest, logLine)
	time.Sleep(2 * time.Second)
	changed := false
	// Every path that reaches rollback has already stopped the services, so it
	// always restarts the task, including when nothing was replaced yet.
	// Reporting a failure is no reason to leave the machine with nothing
	// running, which is the one outcome an update must never produce.
	rollback := func(cause error) error {
		logLine("update failed: " + cause.Error())
		state := updateStateFailed
		if changed {
			_ = taskCommand("/end", "/tn", manifest.TaskName)
			stopInstalledProcesses(manifest, logLine)
			time.Sleep(2 * time.Second)
			for name := range manifest.Hashes {
				if err := replaceWithRetry(filepath.Join(backup, name), filepath.Join(bin, name), 30*time.Second); err != nil {
					writeUpdateState(stage, updateStateFailed, "rollback failed: "+err.Error())
					return err
				}
			}
			state = updateStateRolled
		}
		if err := startWatchdogTask(manifest.TaskName, 90*time.Second); err != nil {
			logLine("restart after failure: " + err.Error())
		}
		writeUpdateState(stage, state, cause.Error())
		return cause
	}
	for name, expected := range manifest.Hashes {
		if err := replaceWithRetry(filepath.Join(stage, name), filepath.Join(bin, name), 30*time.Second); err != nil {
			return rollback(err)
		}
		changed = true
		if digest, err := fileSHA256(filepath.Join(bin, name)); err != nil || !strings.EqualFold(digest, expected) {
			if err == nil {
				err = fmt.Errorf("installed hash mismatch: %s", name)
			}
			return rollback(err)
		}
	}
	if err := startWatchdogTask(manifest.TaskName, 90*time.Second); err != nil {
		return rollback(err)
	}
	writeUpdateState(stage, updateStateAwaiting, "")
	logLine("new watchdog started; waiting for external confirmation")
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(stage, "confirmed")); err == nil {
			writeUpdateState(stage, updateStateComplete, "")
			logLine("update committed")
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return rollback(fmt.Errorf("external verification deadline exceeded"))
}

// stopInstalledProcesses terminates whatever still holds the binaries that are
// about to be replaced. Ending the scheduled task is not enough on its own:
// Task Scheduler stops the launcher it started and leaves the watchdog's own
// children running, and MoveFileEx cannot replace a running image. The
// watchdog goes first, because an orphaned one restarts every service killed
// after it. This helper runs as watchdog.exe too, so its own pid is always
// excluded.
func stopInstalledProcesses(manifest updateManifest, logLine func(string)) {
	self := os.Getpid()
	order := []string{"watchdog.exe"}
	for name := range manifest.Hashes {
		if name != "watchdog.exe" {
			order = append(order, name)
		}
	}
	for _, name := range order {
		if _, ok := manifest.Hashes[name]; !ok {
			continue
		}
		// /T also takes down what a service spawned itself, such as the
		// dbgeng-rest helper under windbgremote.
		output, err := exec.Command("taskkill.exe", "/F", "/T",
			"/FI", "IMAGENAME eq "+name, "/FI", fmt.Sprintf("PID ne %d", self)).CombinedOutput()
		// taskkill reports "no tasks matching" as a failure; nothing to stop
		// is the normal case when the parent watchdog already shut down.
		logLine(fmt.Sprintf("stop %s: %s", name, strings.TrimSpace(string(output))))
		_ = err
	}
}

// otherWatchdogRunning reports whether a watchdog process besides this helper
// exists. tasklist prints "INFO: No tasks are running..." when nothing matches,
// so the image name appearing at all is the signal.
func otherWatchdogRunning() bool {
	output, err := exec.Command("tasklist.exe", "/FI", "IMAGENAME eq watchdog.exe",
		"/FI", fmt.Sprintf("PID ne %d", os.Getpid()), "/FO", "CSV", "/NH").Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(output)), "watchdog.exe")
}

// startWatchdogTask starts the watchdog task and waits for a process to prove
// it. schtasks exits 0 even when Task Scheduler silently declines to start the
// task, most often because the instance ended moments earlier and has not
// been reaped yet, so its exit code is not evidence that anything ran. Only a
// live process is, and getting this wrong leaves the machine with no services
// at all, which is the one outcome an update must never produce.
func startWatchdogTask(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		last := taskCommand("/run", "/tn", name)
		if last == nil {
			appeared := time.Now().Add(20 * time.Second)
			for time.Now().Before(appeared) {
				if otherWatchdogRunning() {
					return nil
				}
				time.Sleep(time.Second)
			}
			last = fmt.Errorf("task %s reported success but no watchdog process started", name)
		}
		if time.Now().After(deadline) {
			return last
		}
		// Clear a half-finished instance before asking again.
		_ = taskCommand("/end", "/tn", name)
		time.Sleep(3 * time.Second)
	}
}

// verifyWatchdogTask fails unless the scheduled task is registered.
func verifyWatchdogTask(name string) error {
	return taskCommand("/query", "/tn", name)
}

// waitForProcessExit blocks until the process exits or the timeout elapses. A
// pid that cannot be opened has already gone.
func waitForProcessExit(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(handle)
	_, _ = windows.WaitForSingleObject(handle, uint32(timeout/time.Millisecond))
}

func discardUpdateTask(id string) {
	_ = taskCommand("/delete", "/tn", updateTaskName(id), "/f")
}

// sweepOrphanUpdateTasks deletes throwaway update tasks left behind by a
// helper that never reached its own cleanup. They are registered ONSTART, so
// an orphan would otherwise fire on every boot.
func sweepOrphanUpdateTasks(installDir string) {
	output, err := exec.Command("schtasks.exe", "/query", "/fo", "csv", "/nh").Output()
	if err != nil {
		return
	}
	reader := csv.NewReader(strings.NewReader(string(output)))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		return
	}
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(record[0]), `\`)
		if !strings.HasPrefix(name, updateTaskPrefix) {
			continue
		}
		id := strings.TrimPrefix(name, updateTaskPrefix)
		state, err := readUpdateState(filepath.Join(installDir, "updates", id))
		if err == nil && !isTerminalUpdateState(state.State) {
			continue // a helper is still working on this stage
		}
		log.Printf("removing leftover update task %s", name)
		discardUpdateTask(id)
	}
}

func taskCommand(args ...string) error {
	output, err := exec.Command("schtasks.exe", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func replaceWithRetry(source, target string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		tmp := target + fmt.Sprintf(".update-%d", os.Getpid())
		if err := copyFile(source, tmp); err == nil {
			if err = replaceFile(tmp, target); err == nil {
				return nil
			}
			last = err
		} else {
			last = err
		}
		_ = os.Remove(tmp)
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("replace %s: %w", target, last)
}
