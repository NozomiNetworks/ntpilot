package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitializeStartupSkipsSlowDebuggeeReset(t *testing.T) {
	prevWait := startupDebuggeeResetWait
	prevTimeout := startupDebuggeeResetTimeout
	prevPollInterval := startupDebuggeePollInterval
	startupDebuggeeResetWait = 500 * time.Millisecond
	startupDebuggeeResetTimeout = 50 * time.Millisecond
	startupDebuggeePollInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		startupDebuggeeResetWait = prevWait
		startupDebuggeeResetTimeout = prevTimeout
		startupDebuggeePollInterval = prevPollInterval
	})

	debuggeeMux := http.NewServeMux()
	debuggeeMux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"uptime_seconds": 100.0,
				"goos":           "windows",
				"goarch":         "amd64",
				"job_storage_ok": true,
			},
		})
	})
	debuggeeMux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"killed_job_ids":          []string{},
				"killed_path_process_ids": []int{},
				"cleanup_command_results": []any{},
			},
		})
	})
	debuggee := httptest.NewServer(debuggeeMux)
	defer debuggee.Close()

	dbgState := &startupWinDBGState{
		sessionState: "attached",
		targetState:  "running",
	}
	dbg := fakeStartupWinDBGRemote(t, dbgState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggee.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	if err := orch.InitializeStartup(ctx, false); err != nil {
		t.Fatalf("InitializeStartup should skip a slow debuggee reset: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
		t.Fatalf("InitializeStartup took too long: %s", elapsed)
	}
}

func TestInitializeStartupRecoversAfterResetTimeoutOnceSessionSettles(t *testing.T) {
	prevResetTimeout := startupWinDBGResetTimeout
	prevSettleWait := startupWinDBGSettleWait
	prevPollInterval := startupWinDBGPollInterval
	startupWinDBGResetTimeout = 50 * time.Millisecond
	startupWinDBGSettleWait = 500 * time.Millisecond
	startupWinDBGPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		startupWinDBGResetTimeout = prevResetTimeout
		startupWinDBGSettleWait = prevSettleWait
		startupWinDBGPollInterval = prevPollInterval
	})

	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/reset":
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"killed_job_ids":          []string{},
					"killed_path_process_ids": []int{},
					"cleanup_command_results": []any{},
				},
			})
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
		default:
			http.NotFound(w, r)
		}
	}))
	defer debuggee.Close()

	var statusHits atomic.Int32
	var sessionStarts atomic.Int32
	dbg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/target/status":
			hit := statusHits.Add(1)
			resp := map[string]any{
				"session_state": "detached",
				"target_state":  "unknown",
			}
			if sessionStarts.Load() > 0 || hit >= 3 {
				resp["session_state"] = "attached"
				resp["target_state"] = "running"
			}
			writeJSON(w, map[string]any{"ok": true, "result": resp})
		case r.Method == http.MethodPost && r.URL.Path == "/attach":
			sessionStarts.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"session_state": "attached",
				"target_state":  "running",
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			writeJSON(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"uptime_seconds": 100.0,
					"started_at":     time.Now().UTC(),
					"goos":           "windows",
					"goarch":         "amd64",
					"session_state":  "attached",
					"target_state":   "running",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/reset":
			time.Sleep(150 * time.Millisecond)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggee.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := orch.InitializeStartup(ctx, false); err != nil {
		t.Fatalf("InitializeStartup should recover after a reset timeout once the session settles: %v", err)
	}
	if got := sessionStarts.Load(); got != 1 {
		t.Fatalf("sessionStarts = %d, want 1", got)
	}
	if got := statusHits.Load(); got < 1 {
		t.Fatalf("statusHits = %d, want at least 1 poll", got)
	}
}

func TestInitializeStartupWaitsForSlowResetAttachConvergence(t *testing.T) {
	prev := []*time.Duration{
		&startupWinDBGResetTimeout,
		&startupWinDBGSettleWait, &startupWinDBGPollInterval,
		&startupDebuggeeResetWait,
	}
	saved := make([]time.Duration, len(prev))
	for i, p := range prev {
		saved[i] = *p
	}
	startupWinDBGResetTimeout = 100 * time.Millisecond
	startupWinDBGSettleWait = 200 * time.Millisecond
	startupWinDBGPollInterval = 10 * time.Millisecond
	startupDebuggeeResetWait = 200 * time.Millisecond
	t.Cleanup(func() {
		for i, p := range prev {
			*p = saved[i]
		}
	})

	var debuggeeRuns atomic.Int32
	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"uptime_seconds": 500.0, "job_storage_ok": true,
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/process/run":
			debuggeeRuns.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"job_id": "unexpected", "state": "exited", "exit_code": 0,
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/reset":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"killed_job_ids": []string{}, "killed_path_process_ids": []int{}, "cleanup_command_results": []any{},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer debuggee.Close()

	var statusPolls atomic.Int32
	dbg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, target := "starting", "unknown"
		if statusPolls.Load() >= 4 {
			session, target = "attached", "running"
		}
		switch {
		case r.URL.Path == "/target/status" && r.Method == http.MethodGet:
			statusPolls.Add(1)
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": session, "target_state": target}})
		case r.URL.Path == "/health" && r.Method == http.MethodGet:
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"uptime_seconds": 100.0, "session_state": session, "target_state": target,
			}})
		case r.URL.Path == "/reset" && r.Method == http.MethodPost:
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "starting", "target_state": "unknown"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggee.URL,
		WinDBGURL:   dbg.URL,
		USBipExe:    `C:\Program Files\USBip\usbip.exe`,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := orch.InitializeStartup(ctx, false); err != nil {
		t.Fatalf("InitializeStartup should wait for slow reset attach convergence: %v", err)
	}
	if got := debuggeeRuns.Load(); got != 0 {
		t.Fatalf("expected no debuggee process runs during debugger attach convergence, got %d", got)
	}
}
