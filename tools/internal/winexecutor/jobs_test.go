package winexecutor

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRequestIDLaunchIsIdempotentUnderConcurrency(t *testing.T) {
	t.Parallel()
	m := NewJobManager(1024)
	command := shellSleep(5)
	const count = 8
	ids := make([]string, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			job, err := m.StartWithOptions(command, "", nil, "same-request", 0)
			errs[i] = err
			if job != nil {
				ids[i] = job.ID
			}
		}(i)
	}
	wg.Wait()
	defer m.Kill(ids[0])
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("launch %d: id=%q err=%v; first=%q", i, ids[i], errs[i], ids[0])
		}
	}
	if job := m.ByRequestID("same-request"); job == nil || job.ID != ids[0] {
		t.Fatalf("lookup = %#v", job)
	}
	if _, err := m.StartWithOptions(shellPrint("different"), "", nil, "same-request", 0); err != ErrRequestConflict {
		t.Fatalf("conflict = %v", err)
	}
}

func TestGuestRuntimeTimeoutStopsJob(t *testing.T) {
	t.Parallel()
	m := NewJobManager(1024)
	job, err := m.StartWithOptions(shellSleep(5), "", nil, "timed-request", 100)
	if err != nil {
		t.Fatal(err)
	}
	finished := waitForJobNotState(t, m, job.ID, 5*time.Second, JobRunning)
	if !finished.TimedOut {
		t.Fatalf("timeout not reported: %#v", finished)
	}
}

func TestJobManagerReportsPartialOutputWhileRunning(t *testing.T) {
	t.Parallel()

	var command []string
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", "[Console]::Out.Write('stdout-overflow'); [Console]::Error.Write('stderr-overflow'); Start-Sleep -Seconds 5"}
	} else {
		command = shellCommand("printf stdout-overflow; printf stderr-overflow >&2; sleep 5")
	}

	manager := NewJobManager(8)
	job, err := manager.Start(command, "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	defer manager.Kill(job.ID)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		status := manager.Clone(job.ID)
		if status != nil && status.State == JobRunning && status.Stdout == "stdout-o" && status.Stderr == "stderr-o" {
			if !status.StdoutTruncated || !status.StderrTruncated {
				t.Fatalf("partial output missing truncation flags: %#v", status)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}

	status := manager.Clone(job.ID)
	t.Fatalf("running job did not expose partial output: %#v", status)
}

func TestJobManagerStartAndCaptureOutput(t *testing.T) {
	t.Parallel()

	manager := NewJobManager(1024)
	job, err := manager.Start(shellPrint("hello"), "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}

	finished := waitForJobState(t, manager, job.ID, 5*time.Second, JobExited)
	if strings.TrimSpace(finished.Stdout) != "hello" {
		t.Fatalf("stdout = %q, want %q", finished.Stdout, "hello")
	}
	if finished.ExitCode == nil || *finished.ExitCode != 0 {
		t.Fatalf("exit code = %v, want 0", finished.ExitCode)
	}
}

func TestJobManagerMarksStartFailure(t *testing.T) {
	t.Parallel()

	manager := NewJobManager(1024)
	job, err := manager.Start([]string{"definitely-not-a-real-command-12345"}, "", nil)
	if err == nil {
		t.Fatal("expected command start to fail")
	}
	if job == nil {
		t.Fatal("expected failed job to be returned")
	}
	if job.State != JobFailed {
		t.Fatalf("state = %q, want %q", job.State, JobFailed)
	}
}

func TestJobManagerTruncatesOutput(t *testing.T) {
	t.Parallel()

	manager := NewJobManager(4)
	job, err := manager.Start(shellPrint("abcdef"), "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}

	finished := waitForJobState(t, manager, job.ID, 5*time.Second, JobExited)
	if finished.Stdout != "abcd" {
		t.Fatalf("stdout = %q, want %q", finished.Stdout, "abcd")
	}
	if !finished.StdoutTruncated {
		t.Fatal("expected stdout to be truncated")
	}
}

func TestJobManagerKillStopsRunningJob(t *testing.T) {
	t.Parallel()

	manager := NewJobManager(1024)
	job, err := manager.Start(shellSleep(5), "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}

	if _, err := manager.Kill(job.ID); err != nil {
		t.Fatalf("kill job: %v", err)
	}

	finished := waitForJobNotState(t, manager, job.ID, 5*time.Second, JobRunning)
	if finished.State == JobRunning {
		t.Fatal("expected job to stop running")
	}
	if finished.EndedAt == nil {
		t.Fatal("expected ended_at to be set")
	}
}

func waitForJobState(t *testing.T, manager *JobManager, jobID string, timeout time.Duration, want JobState) *Job {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		job := manager.Clone(jobID)
		if job != nil && job.State == want {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}

	job := manager.Clone(jobID)
	t.Fatalf("job %s did not reach state %q, got %#v", jobID, want, job)
	return nil
}

func waitForJobNotState(t *testing.T, manager *JobManager, jobID string, timeout time.Duration, current JobState) *Job {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		job := manager.Clone(jobID)
		if job != nil && job.State != current {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}

	job := manager.Clone(jobID)
	t.Fatalf("job %s remained in state %q, got %#v", jobID, current, job)
	return nil
}
