package winexecutor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProcessRunAndStatusHandlers(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	runRec := requestJSON(t, http.MethodPost, "/process/run", runProcessRequest{
		Command:    shellPrint("handler-output"),
		StdoutMode: "capture",
		StderrMode: "capture",
	}, http.HandlerFunc(server.handleProcessRun))
	if runRec.Code != http.StatusOK {
		t.Fatalf("run status = %d body=%s", runRec.Code, runRec.Body.String())
	}

	var runResp struct {
		OK     bool `json:"ok"`
		Result Job  `json:"result"`
	}
	if err := json.Unmarshal(runRec.Body.Bytes(), &runResp); err != nil {
		t.Fatalf("decode run response: %v", err)
	}

	waitForJobState(t, server.jobs, runResp.Result.ID, 5*time.Second, JobExited)

	req := httptest.NewRequest(http.MethodGet, "/process/status/"+runResp.Result.ID, nil)
	req.SetPathValue("jobID", runResp.Result.ID)
	rec := httptest.NewRecorder()
	server.handleProcessStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}

	var statusResp struct {
		OK     bool `json:"ok"`
		Result Job  `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	if strings.TrimSpace(statusResp.Result.Stdout) != "handler-output" {
		t.Fatalf("stdout = %q, want %q", statusResp.Result.Stdout, "handler-output")
	}
}

func TestProcessKillMissingJob(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/process/kill/job-999", nil)
	req.SetPathValue("jobID", "job-999")
	rec := httptest.NewRecorder()

	server.handleProcessKill(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProcessByRequestAfterLostLaunchResponse(t *testing.T) {
	t.Parallel()
	server := newTestServer(t)
	request := runProcessRequest{Command: shellPrint("once"), RequestID: "retry-key", StdoutMode: "capture", StderrMode: "capture"}
	first := requestJSON(t, http.MethodPost, "/process/run", request, http.HandlerFunc(server.handleProcessRun))
	second := requestJSON(t, http.MethodPost, "/process/run", request, http.HandlerFunc(server.handleProcessRun))
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("launch responses: %d %d", first.Code, second.Code)
	}
	var a, b struct {
		Result Job `json:"result"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if a.Result.ID != b.Result.ID {
		t.Fatalf("replayed launch made two jobs: %q vs %q", a.Result.ID, b.Result.ID)
	}
	req := httptest.NewRequest(http.MethodGet, "/process/by-request/retry-key", nil)
	req.SetPathValue("requestID", "retry-key")
	rec := httptest.NewRecorder()
	server.handleProcessByRequest(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), a.Result.ID) {
		t.Fatalf("lookup: %d %s", rec.Code, rec.Body.String())
	}
	request.Command = shellPrint("different")
	conflict := requestJSON(t, http.MethodPost, "/process/run", request, http.HandlerFunc(server.handleProcessRun))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict: %d %s", conflict.Code, conflict.Body.String())
	}
}
