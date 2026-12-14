package winexecutor

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHandleProcessListShowsOnlyActiveJobs(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	job, err := server.jobs.Start(shellSleep(2), "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	finished, err := server.jobs.Start(shellPrint("done"), "", nil)
	if err != nil {
		t.Fatalf("start finished job: %v", err)
	}
	_ = waitForJobState(t, server.jobs, finished.ID, 5*time.Second, JobExited)

	rec := requestJSON(t, http.MethodGet, "/process/list", nil, http.HandlerFunc(server.handleProcessList))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var envelope struct {
		OK     bool   `json:"ok"`
		Result []*Job `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !envelope.OK {
		t.Fatal("expected ok response")
	}
	if len(envelope.Result) != 1 {
		t.Fatalf("active jobs = %d, want 1", len(envelope.Result))
	}
	if envelope.Result[0].ID != job.ID {
		t.Fatalf("job id = %q, want %q", envelope.Result[0].ID, job.ID)
	}
}

func TestHandleResetKillsRunningJobs(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	job, err := server.jobs.Start(shellSleep(5), "", nil)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}

	rec := requestJSON(t, http.MethodPost, "/reset", map[string]any{
		"kill_all_jobs": true,
	}, http.HandlerFunc(server.handleReset))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			KilledJobIDs []string `json:"killed_job_ids"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !envelope.OK {
		t.Fatal("expected ok response")
	}
	if len(envelope.Result.KilledJobIDs) != 1 || envelope.Result.KilledJobIDs[0] != job.ID {
		t.Fatalf("killed jobs = %#v, want [%q]", envelope.Result.KilledJobIDs, job.ID)
	}

	stopped := waitForJobNotState(t, server.jobs, job.ID, 5*time.Second, JobRunning)
	if stopped.State == JobRunning {
		t.Fatal("expected job to be stopped by reset")
	}
}

func TestHandleResetRunsCleanupCommand(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	rec := requestJSON(t, http.MethodPost, "/reset", map[string]any{
		"cleanup_commands": [][]string{shellPrint("cleanup-ok")},
	}, http.HandlerFunc(server.handleReset))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}

	if !strings.Contains(rec.Body.String(), "cleanup-ok") {
		t.Fatalf("expected cleanup output in response, got %s", rec.Body.String())
	}
}
