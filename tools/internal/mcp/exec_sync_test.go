package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecoverableExecReturnsJobAndSupportsRequestLookup(t *testing.T) {
	var starts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process/run":
			var req ProcessRunReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.RequestID != "repro-key" || req.TimeoutMs != 90000 {
				t.Errorf("launch options: %+v", req)
			}
			starts.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"job_id": "job-1", "request_id": "repro-key", "state": "running"}})
		case "/process/status/job-1":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"job_id": "job-1", "request_id": "repro-key", "state": "running", "stdout": "partial"}})
		case "/process/by-request/repro-key":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"job_id": "job-1", "request_id": "repro-key", "state": "running"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	orch := &Orchestrator{Debugger: NewHTTPClient(server.URL, "", "", true)}
	start := time.Now()
	result, err := orch.execRecoverableWithWait(context.Background(), MachineDebugger, []string{"cmd", "/c", "long"}, 90000, "repro-key", 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("response took %s", elapsed)
	}
	if result.JobID != "job-1" || result.RequestID != "repro-key" || result.State != "running" || result.Stdout != "partial" {
		t.Fatalf("result = %+v", result)
	}
	status, err := orch.ExecAsyncStatusByRequest(context.Background(), MachineDebugger, "repro-key")
	if err != nil || status.JobID != "job-1" {
		t.Fatalf("recovered status = %+v, %v", status, err)
	}
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
}

func TestRecoverableExecRejectsUnacknowledgedRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"job_id": "job-old", "state": "running"}})
	}))
	defer server.Close()
	orch := &Orchestrator{Debugger: NewHTTPClient(server.URL, "", "", true)}
	result, err := orch.execRecoverableWithWait(context.Background(), MachineDebugger, []string{"cmd", "/c", "echo hi"}, 30000, "retry-key", time.Millisecond)
	if err == nil || result == nil || result.JobID != "job-old" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
