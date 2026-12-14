package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseMachine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		want  Machine
	}{
		{"debugger", MachineDebugger},
		{"debuggee", MachineDebuggee},
		{"  Debuggee ", MachineDebuggee},
	} {
		got, err := ParseMachine(tc.value)
		if err != nil || got != tc.want {
			t.Errorf("ParseMachine(%q) = %q, %v; want %q", tc.value, got, err, tc.want)
		}
	}

	// "both" is a real value on another tool, so its rejection has to say which
	// one accepts it rather than reading as a typo.
	_, err := ParseMachine("both")
	if err == nil || !strings.Contains(err.Error(), "INVALID_MACHINE") || !strings.Contains(err.Error(), "vm_restore_async") {
		t.Errorf("ParseMachine(both) = %v; want an INVALID_MACHINE error naming vm_restore_async", err)
	}
	for _, value := range []string{"", "laptop", "debug"} {
		if _, err := ParseMachine(value); err == nil || !strings.Contains(err.Error(), "INVALID_MACHINE") {
			t.Errorf("ParseMachine(%q) = %v; want INVALID_MACHINE", value, err)
		}
	}
}

func TestParseLabMachineAcceptsBoth(t *testing.T) {
	t.Parallel()

	got, err := ParseLabMachine("both")
	if err != nil || got != MachineBoth {
		t.Fatalf("ParseLabMachine(both) = %q, %v", got, err)
	}
	if _, err := ParseLabMachine("lab"); err == nil || !strings.Contains(err.Error(), "INVALID_MACHINE") {
		t.Fatalf("ParseLabMachine(lab) = %v; want INVALID_MACHINE", err)
	}
}

func TestRestoreAndResetOperationKinds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		machine Machine
		want    string
	}{
		{MachineDebugger, VMOperationRestoreDebugger},
		{MachineDebuggee, VMOperationRestoreDebuggee},
		{MachineBoth, VMOperationRestoreLab},
	} {
		got, err := RestoreOperationKind(tc.machine)
		if err != nil || got != tc.want {
			t.Errorf("RestoreOperationKind(%q) = %q, %v; want %q", tc.machine, got, err, tc.want)
		}
	}
	if _, err := ResetOperationKind(MachineBoth); err == nil {
		t.Error("ResetOperationKind(both) must fail; a reset addresses one VM")
	}
}

// TestExecAsyncRunTracksOnlyDebuggeeJobs pins the status contract: dbg_status
// reports the target under test, so a debugger-side job must not appear there
// even though vm_exec_async_status answers for it by job id.
func TestExecAsyncRunTracksOnlyDebuggeeJobs(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	debuggerJob, err := orch.ExecAsyncRun(ctx, MachineDebugger, []string{`C:\lab\helper.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun(debugger): %v", err)
	}
	debuggeeJob, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`, "--flag"}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun(debuggee): %v", err)
	}

	st, err := orch.GetDbgStatus(ctx)
	if err != nil {
		t.Fatalf("GetDbgStatus: %v", err)
	}
	if len(st.ExecJobs) != 1 {
		t.Fatalf("dbg_status exec_jobs = %#v; want only the debuggee job", st.ExecJobs)
	}
	job := st.ExecJobs[0]
	if job.JobID != debuggeeJob.JobID {
		t.Fatalf("dbg_status reported job %q, want the debuggee job %q", job.JobID, debuggeeJob.JobID)
	}
	if job.State != "running" {
		t.Errorf("job state = %q, want running", job.State)
	}
	if len(job.Command) != 2 || job.Command[1] != "--flag" {
		t.Errorf("job command = %#v; want the command as started", job.Command)
	}

	// The debugger job is still addressable by id, it is simply not in the view.
	status, err := orch.ExecAsyncStatus(ctx, MachineDebugger, debuggerJob.JobID)
	if err != nil {
		t.Fatalf("ExecAsyncStatus(debugger): %v", err)
	}
	if status.State != "running" || status.Machine != string(MachineDebugger) {
		t.Fatalf("debugger job status = %#v", status)
	}
}

func TestExecAsyncStatusReportsOutputAndTruncation(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	started, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`}, map[string]string{"FOO": "bar"}, `C:\lab`)
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	status, err := orch.ExecAsyncStatus(ctx, MachineDebuggee, started.JobID)
	if err != nil {
		t.Fatalf("ExecAsyncStatus: %v", err)
	}
	if status.Stdout != "output here" {
		t.Errorf("stdout = %q, want the captured output", status.Stdout)
	}
	if status.StdoutTruncated || status.StderrTruncated {
		t.Errorf("unexpected truncation flags: %#v", status)
	}
}

func TestExecAsyncStatusRejectsUnknownJob(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	_, err := orch.ExecAsyncStatus(context.Background(), MachineDebuggee, "job-does-not-exist")
	if err == nil || !strings.Contains(err.Error(), "JOB_NOT_FOUND") {
		t.Fatalf("status of an unknown job = %v; want JOB_NOT_FOUND", err)
	}
	if _, err := orch.ExecAsyncStatus(context.Background(), MachineDebuggee, "  "); err == nil {
		t.Fatal("expected an error for an empty job_id")
	}
}

// TestExecAsyncStatusWhileStoppedDoesNotProbeBugcheck verifies the status path
// reports a frozen job without issuing debugger commands: a status read must
// not perturb a halted kernel.
func TestExecAsyncStatusWhileStoppedDoesNotProbeBugcheck(t *testing.T) {
	t.Parallel()

	var state atomic.Value
	state.Store("stopped")
	var commandHits atomic.Int32

	orch, cleanup := newTestOrchestratorWithWinDBG(t, fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		lastStopReason: "bugcheck",
		commandHits:    &commandHits,
	}))
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := orch.ExecAsyncStatus(ctx, MachineDebuggee, "job-1")
	if err != nil {
		t.Fatalf("ExecAsyncStatus: %v", err)
	}
	if resp.State != execJobFrozenState {
		t.Fatalf("state = %q, want %s", resp.State, execJobFrozenState)
	}
	if !strings.Contains(resp.Warning, "DEBUGGEE_STOPPED") {
		t.Fatalf("expected stopped warning, got %q", resp.Warning)
	}
	if hits := commandHits.Load(); hits != 0 {
		t.Fatalf("expected no WinDBG command probes on the status path, got %d", hits)
	}
}

func TestExecAsyncKillStopsTheJob(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	started, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	resp, err := orch.ExecAsyncKill(ctx, MachineDebuggee, started.JobID)
	if err != nil {
		t.Fatalf("ExecAsyncKill: %v", err)
	}
	if resp.State != "exited" {
		t.Fatalf("state after kill = %q, want exited", resp.State)
	}

	// Killing it again is a no-op rather than an error, so cleanup can be retried.
	if _, err := orch.ExecAsyncKill(ctx, MachineDebuggee, started.JobID); err != nil {
		t.Fatalf("second ExecAsyncKill: %v", err)
	}
}

func TestExecAsyncRequiresRunningDebuggee(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	started, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}

	state.Store("stopped")

	for name, call := range map[string]func() error{
		"run": func() error {
			_, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`}, nil, "")
			return err
		},
		"kill": func() error { _, err := orch.ExecAsyncKill(ctx, MachineDebuggee, started.JobID); return err },
		"exec": func() error {
			_, err := orch.Exec(ctx, MachineDebuggee, []string{"cmd", "/c", "echo"}, 1000)
			return err
		},
		"upload": func() error {
			_, err := orch.Upload(ctx, MachineDebuggee, "/nonexistent", `C:\lab\x.bin`, true)
			return err
		},
		"download": func() error {
			_, err := orch.Download(ctx, MachineDebuggee, `C:\lab\x.bin`, "/tmp/x.bin", true)
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
			t.Errorf("%s while stopped = %v; want DEBUGGEE_STOPPED", name, err)
		}
	}

	// The debugger is a different machine and keeps working while the kernel
	// target is halted. The fake executor only exits for a --help command.
	if _, err := orch.Exec(ctx, MachineDebugger, []string{"cmd", "/c", "--help"}, 2000); err != nil {
		t.Errorf("debugger exec while the debuggee is stopped: %v", err)
	}
	if s := state.Load().(string); s != "stopped" {
		t.Errorf("expected the target to remain stopped, got %s", s)
	}
}

func TestExecAsyncRunRequiresCommand(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	for _, command := range [][]string{nil, {}, {""}} {
		if _, err := orch.ExecAsyncRun(context.Background(), MachineDebuggee, command, nil, ""); err == nil {
			t.Errorf("ExecAsyncRun(%#v) succeeded; want a command error", command)
		}
	}
}

// TestExecJobHistoryIsBounded keeps dbg_status cheap: it queries every tracked
// job, so the history is a recent-jobs window rather than a full log.
func TestExecJobHistoryIsBounded(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	var lastID string
	for i := 0; i < execJobHistoryLimit+3; i++ {
		started, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\poc.exe`}, nil, "")
		if err != nil {
			t.Fatalf("ExecAsyncRun #%d: %v", i, err)
		}
		lastID = started.JobID
	}

	tracked := orch.trackedDebuggeeJobs()
	if len(tracked) != execJobHistoryLimit {
		t.Fatalf("tracked %d jobs, want the %d most recent", len(tracked), execJobHistoryLimit)
	}
	if tracked[len(tracked)-1].JobID != lastID {
		t.Fatalf("newest tracked job = %q, want %q", tracked[len(tracked)-1].JobID, lastID)
	}
}

// recordingExecutor is a WinExecutor whose answers identify the machine, so a
// routing mistake shows up as the wrong machine's payload rather than as an
// identical success.
func recordingExecutor(t *testing.T, name string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /files/upload", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req FileUploadReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"path": req.Path, "size": 1, "sha256": name},
		})
	})
	mux.HandleFunc("POST /files/download", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"path":           `C:\lab\x.bin`,
				"content_base64": base64.StdEncoding.EncodeToString([]byte(name)),
				"size":           len(name),
				"sha256":         name,
			},
		})
	})
	mux.HandleFunc("POST /process/run", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"job_id": name + "-job", "state": "running", "pid": 1},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestMachineRoutingSendsWorkToTheNamedMachine is the whole point of the
// machine argument: one tool, two destinations.
func TestMachineRoutingSendsWorkToTheNamedMachine(t *testing.T) {
	t.Parallel()

	var debuggerCalls, debuggeeCalls atomic.Int32
	debuggerSrv := recordingExecutor(t, "debugger", &debuggerCalls)
	debuggeeSrv := recordingExecutor(t, "debuggee", &debuggeeCalls)

	var state atomic.Value
	state.Store("running")
	windbg := fakeWinDBGRemote(t, &state)
	defer windbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL: debuggerSrv.URL,
		DebuggeeURL: debuggeeSrv.URL,
		WinDBGURL:   windbg.URL,
	})
	ctx := context.Background()

	local := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(local, []byte("payload"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	for _, machine := range []Machine{MachineDebugger, MachineDebuggee} {
		other := &debuggeeCalls
		mine := &debuggerCalls
		if machine == MachineDebuggee {
			mine, other = other, mine
		}
		mine.Store(0)
		other.Store(0)

		up, err := orch.Upload(ctx, machine, local, `C:\lab\payload.bin`, true)
		if err != nil {
			t.Fatalf("Upload(%s): %v", machine, err)
		}
		if up.SHA256 != string(machine) {
			t.Errorf("Upload(%s) was answered by %q", machine, up.SHA256)
		}

		back := filepath.Join(t.TempDir(), string(machine)+".bin")
		down, err := orch.Download(ctx, machine, `C:\lab\payload.bin`, back, true)
		if err != nil {
			t.Fatalf("Download(%s): %v", machine, err)
		}
		if down.SHA256 != string(machine) {
			t.Errorf("Download(%s) was answered by %q", machine, down.SHA256)
		}
		content, err := os.ReadFile(back)
		if err != nil || string(content) != string(machine) {
			t.Errorf("Download(%s) wrote %q (%v)", machine, string(content), err)
		}

		started, err := orch.ExecAsyncRun(ctx, machine, []string{`C:\lab\payload.bin`}, nil, "")
		if err != nil {
			t.Fatalf("ExecAsyncRun(%s): %v", machine, err)
		}
		if started.JobID != string(machine)+"-job" || started.Machine != string(machine) {
			t.Errorf("ExecAsyncRun(%s) = %#v", machine, started)
		}

		if other.Load() != 0 {
			t.Errorf("%s work reached the other machine %d time(s)", machine, other.Load())
		}
		if mine.Load() != 3 {
			t.Errorf("%s received %d calls, want 3", machine, mine.Load())
		}
	}
}

// TestDebuggeeResetKillsTrackedJobImages pins the reset's cleanup sweep:
// it kills processes started from the binaries we launched, not only the
// jobs themselves.
func TestDebuggeeResetKillsTrackedJobImages(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	for _, command := range [][]string{
		{`C:\lab\poc.exe`, "--flag"},
		{`C:\lab\poc.exe`}, // same image twice: one prefix is enough
		{"powershell", "-Command", "Start-Sleep 60"},
	} {
		if _, err := orch.ExecAsyncRun(ctx, MachineDebuggee, command, nil, ""); err != nil {
			t.Fatalf("ExecAsyncRun(%v): %v", command, err)
		}
	}

	paths := orch.trackedDebuggeeJobImagePaths()
	if len(paths) != 1 || paths[0] != `C:\lab\poc.exe` {
		t.Fatalf("kill prefixes = %#v; want the one absolute image path", paths)
	}
}
