package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSmokeTestSkipsSlowDebuggeeReset(t *testing.T) {
	prevWait := preSmokeResetWait
	prevTimeout := preSmokeResetTimeout
	preSmokeResetWait = 500 * time.Millisecond
	preSmokeResetTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		preSmokeResetWait = prevWait
		preSmokeResetTimeout = prevTimeout
	})

	debugger := fakeWinExecutor(t)
	defer debugger.Close()

	var jobCounter atomic.Int32
	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"uptime_seconds": 100.0,
					"goos":           "windows",
					"goarch":         "amd64",
					"job_storage_ok": true,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/reset":
			time.Sleep(200 * time.Millisecond)
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"killed_job_ids":          []string{},
					"killed_path_process_ids": []int{},
					"cleanup_command_results": []any{},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/process/run":
			id := fmt.Sprintf("job-%d", jobCounter.Add(1))
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"job_id":           id,
					"state":            "exited",
					"pid":              1234,
					"exit_code":        0,
					"stdout":           "usage",
					"stderr":           "",
					"stdout_truncated": false,
					"stderr_truncated": false,
				},
			})
		case r.Method == http.MethodGet && len(r.URL.Path) > len("/process/status/") && r.URL.Path[:len("/process/status/")] == "/process/status/":
			jobID := r.URL.Path[len("/process/status/"):]
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"job_id":           jobID,
					"state":            "exited",
					"pid":              1234,
					"exit_code":        0,
					"stdout":           "usage",
					"stderr":           "",
					"stdout_truncated": false,
					"stderr_truncated": false,
				},
			})
		case r.Method == http.MethodPost && len(r.URL.Path) > len("/process/stop/") && r.URL.Path[:len("/process/stop/")] == "/process/stop/":
			jobID := r.URL.Path[len("/process/stop/"):]
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"job_id":    jobID,
					"state":     "exited",
					"exit_code": 0,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer debuggee.Close()

	var targetState atomic.Value
	targetState.Store("running")
	windbg := fakeWinDBGRemote(t, &targetState)
	defer windbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL:     debugger.URL,
		DebuggeeURL:     debuggee.URL,
		WinDBGURL:       windbg.URL,
		Username:        "test",
		Password:        "test",
		USBipExe:        `C:\Program Files\USBip\usbip.exe`,
		USBipServerIP:   "192.168.1.108",
		USBipServerPort: 3240,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := orch.SmokeTest(ctx); err != nil {
		t.Fatalf("SmokeTest should tolerate a slow debuggee reset when health checks pass: %v", err)
	}
}
