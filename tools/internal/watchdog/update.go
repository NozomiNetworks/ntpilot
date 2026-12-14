package watchdog

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Terminal update states. A stage that reached one of these is finished and
// must never be replayed.
const (
	updateStateRunning  = "running"
	updateStateAwaiting = "awaiting_confirmation"
	updateStateComplete = "complete"
	updateStateFailed   = "failed"
	updateStateRolled   = "rolled_back"
)

// keptUpdateStages bounds the staging directory, which holds a full copy of
// every replaced binary plus its backup.
const keptUpdateStages = 5

// unclaimedGrace bounds how long a stage that has not reached a terminal state
// still counts as in flight. The helper records its state within seconds of
// being launched and refreshes it at every step, so an older record means no
// helper is coming back to finish it: a power cut, a killed helper, or
// tooling that predates the state file. Without this bound one abandoned stage
// would refuse every future update forever.
const unclaimedGrace = 10 * time.Minute

// stageStale reports whether nothing has written to the stage recently enough
// for a helper to still be working on it.
func stageStale(stage string) bool {
	newest := time.Time{}
	for _, name := range []string{"manifest.json", "result.json"} {
		if info, err := os.Stat(filepath.Join(stage, name)); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest.IsZero() || time.Since(newest) > unclaimedGrace
}

func isTerminalUpdateState(state string) bool {
	switch state {
	case updateStateComplete, updateStateFailed, updateStateRolled:
		return true
	}
	return false
}

// RunSelfUpdateHelper completes an update from a staged watchdog executable.
// It is intentionally part of watchdog.exe so no permanent updater binary or
// PowerShell script is needed on managed guests.
//
// The helper runs from a throwaway scheduled task. If that task outlives the
// helper (a kill, a crash or a reboot mid-update), Windows runs it again at
// the next boot, so the first thing the helper does is claim the stage by
// writing its state. A stage that already carries a state is never replayed.
func RunSelfUpdateHelper(stage string, parentPID int) error {
	data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
	if err != nil {
		return fmt.Errorf("read update manifest: %w", err)
	}
	var manifest updateManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("parse update manifest: %w", err)
	}
	if state, err := readUpdateState(stage); err == nil {
		// Already claimed by an earlier run of this task. Drop the task so the
		// next boot is clean and leave the installation untouched.
		discardUpdateTask(manifest.ID)
		return fmt.Errorf("update %s was already applied (state %q)", manifest.ID, state.State)
	}
	writeUpdateState(stage, updateStateRunning, "")
	return runSelfUpdateHelper(stage, parentPID, manifest)
}

func readUpdateState(stage string) (updateState, error) {
	data, err := os.ReadFile(filepath.Join(stage, "result.json"))
	if err != nil {
		return updateState{}, err
	}
	var state updateState
	if err := json.Unmarshal(data, &state); err != nil {
		return updateState{}, err
	}
	return state, nil
}

func writeUpdateState(stage, state, message string) {
	value := updateState{State: state, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Error: message}
	data, _ := json.Marshal(value)
	_ = atomicWriteFile(filepath.Join(stage, "result.json"), append(data, '\n'), 0o600)
}

// activeUpdate reports the id of a staged update that has not reached a
// terminal state. The in-process flag cannot cover the whole transaction
// because the watchdog exits halfway through it, so the staging directory is
// the authority across the restart.
func activeUpdate(installDir string) (string, bool) {
	entries, err := os.ReadDir(filepath.Join(installDir, "updates"))
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stage := filepath.Join(installDir, "updates", entry.Name())
		if _, err := os.Stat(filepath.Join(stage, "manifest.json")); err != nil {
			continue
		}
		state, err := readUpdateState(stage)
		if err == nil && isTerminalUpdateState(state.State) {
			continue
		}
		if stageStale(stage) {
			continue // abandoned; no helper is going to finish it
		}
		return entry.Name(), true
	}
	return "", false
}

// pruneUpdateStages keeps the most recent settled stages and deletes the rest.
// Ids are timestamp-prefixed, so lexical order is chronological. Abandoned
// stages are settled too: leaving them would grow the directory without bound
// and, worse, keep tripping the in-flight check.
func pruneUpdateStages(installDir string, keep int) {
	root := filepath.Join(installDir, "updates")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var finished []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stage := filepath.Join(root, entry.Name())
		state, err := readUpdateState(stage)
		settled := (err == nil && isTerminalUpdateState(state.State)) || stageStale(stage)
		if !settled {
			continue
		}
		finished = append(finished, entry.Name())
	}
	sort.Strings(finished)
	if len(finished) <= keep {
		return
	}
	for _, name := range finished[:len(finished)-keep] {
		_ = os.RemoveAll(filepath.Join(root, name))
	}
}

var errNoUpdateSupport = errors.New("binary updates are supported only on Windows")

// updatableBinaries are the files an update may replace. Anything else is
// rejected before it is written to the staging directory.
var updatableBinaries = map[string]bool{
	"watchdog.exe":     true,
	"winexecutor.exe":  true,
	"windbgremote.exe": true,
	"dbgeng-rest.exe":  true,
}

func copyFile(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// awaitHelperClaim waits for the update helper to record that it has started.
// The helper writes its state before its first destructive step, so a stage
// that stays unclaimed means nothing is going to run.
func awaitHelperClaim(stage string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := readUpdateState(stage); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("update helper did not start within %s", timeout)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
