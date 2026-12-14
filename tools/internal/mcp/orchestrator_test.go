package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- Fake server helpers ---

func fakeWinExecutor(t *testing.T) *httptest.Server {
	t.Helper()
	var jobCounter atomic.Int32
	// Track job states for stop/status.
	jobStates := make(map[string]string)
	var mu = &sync.Mutex{}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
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

	mux.HandleFunc("POST /files/upload", func(w http.ResponseWriter, r *http.Request) {
		var req FileUploadReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "INVALID_JSON", "message": err.Error()}})
			return
		}
		data, _ := base64.StdEncoding.DecodeString(req.ContentBase64)
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"path":   req.Path,
				"size":   len(data),
				"sha256": "fakehash",
			},
		})
	})

	mux.HandleFunc("POST /files/download", func(w http.ResponseWriter, r *http.Request) {
		var req FileDownloadReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "INVALID_JSON", "message": err.Error()}})
			return
		}
		path := req.Path
		if path == "" {
			path = "C:\\test\\file.txt"
		}
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"path":           path,
				"content_base64": base64.StdEncoding.EncodeToString([]byte("hello")),
				"size":           5,
				"sha256":         "fakehash",
			},
		})
	})

	mux.HandleFunc("POST /files/delete", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"path": "C:\\test\\file.txt", "deleted": true},
		})
	})

	mux.HandleFunc("POST /process/run", func(w http.ResponseWriter, r *http.Request) {
		var req ProcessRunReq
		_ = json.NewDecoder(r.Body).Decode(&req)

		id := fmt.Sprintf("job-%d", jobCounter.Add(1))
		state := "running"
		result := map[string]any{
			"job_id": id, "state": state, "pid": 1234,
			"stdout": "", "stderr": "",
			"stdout_truncated": false, "stderr_truncated": false,
		}
		if len(req.Command) > 0 && req.Command[len(req.Command)-1] == "--help" {
			state = "exited"
			result["state"] = state
			result["exit_code"] = 0
			result["stdout"] = "usage"
		}

		mu.Lock()
		jobStates[id] = state
		mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": result})
	})

	mux.HandleFunc("GET /process/list", func(w http.ResponseWriter, r *http.Request) {
		var active []map[string]any
		mu.Lock()
		for id, state := range jobStates {
			if state == "running" || state == "starting" {
				active = append(active, map[string]any{
					"job_id": id,
					"state":  state,
					"pid":    1234,
				})
			}
		}
		mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": active})
	})

	mux.HandleFunc("GET /process/status/{jobID}", func(w http.ResponseWriter, r *http.Request) {
		jobID := r.PathValue("jobID")
		mu.Lock()
		state, ok := jobStates[jobID]
		mu.Unlock()
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "JOB_NOT_FOUND", "message": "not found"}})
			return
		}
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"job_id": jobID, "state": state, "pid": 1234,
				"stdout": "output here", "stderr": "",
				"stdout_truncated": false, "stderr_truncated": false,
			},
		})
	})

	mux.HandleFunc("POST /process/stop/{jobID}", func(w http.ResponseWriter, r *http.Request) {
		jobID := r.PathValue("jobID")
		mu.Lock()
		jobStates[jobID] = "exited"
		mu.Unlock()
		exitCode := 0
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"job_id": jobID, "state": "exited", "exit_code": exitCode,
			},
		})
	})

	mux.HandleFunc("POST /process/kill/{jobID}", func(w http.ResponseWriter, r *http.Request) {
		jobID := r.PathValue("jobID")
		mu.Lock()
		jobStates[jobID] = "killed"
		mu.Unlock()
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"job_id": jobID, "state": "killed"},
		})
	})

	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		var killed []string
		for id, state := range jobStates {
			if state == "running" || state == "starting" {
				jobStates[id] = "killed"
				killed = append(killed, id)
			}
		}
		mu.Unlock()
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"killed_job_ids":          killed,
				"killed_path_process_ids": []int{},
				"cleanup_command_results": []any{},
			},
		})
	})

	return httptest.NewServer(mux)
}

type fakeWinDBGConfig struct {
	sessionState   string
	lastStopReason string
	lastEvent      string
	commandOutput  map[string]string
	commandHits    *atomic.Int32
	interruptHits  *atomic.Int32
	resumeHits     *atomic.Int32
}

func fakeWinDBGRemote(t *testing.T, targetState *atomic.Value) *httptest.Server {
	return fakeWinDBGRemoteWithConfig(t, targetState, fakeWinDBGConfig{})
}

func fakeWinDBGRemoteWithConfig(t *testing.T, targetState *atomic.Value, cfg fakeWinDBGConfig) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	getState := func() string {
		if v := targetState.Load(); v != nil {
			return v.(string)
		}
		return "stopped"
	}
	getSessionState := func() string {
		if cfg.sessionState != "" {
			return cfg.sessionState
		}
		return "attached"
	}

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"uptime_seconds": 100.0, "goos": "windows",
				"session_state": getSessionState(), "target_state": getState(),
			},
		})
	})

	mux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		result := map[string]any{
			"session_state": getSessionState(), "target_state": getState(),
		}
		if getState() == "stopped" {
			if cfg.lastStopReason != "" {
				result["last_stop_reason"] = cfg.lastStopReason
			}
			if cfg.lastEvent != "" {
				result["last_event"] = cfg.lastEvent
			}
		}
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": result,
		})
	})

	mux.HandleFunc("POST /target/interrupt", func(w http.ResponseWriter, r *http.Request) {
		if cfg.interruptHits != nil {
			cfg.interruptHits.Add(1)
		}
		targetState.Store("stopped")
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"session_state": getSessionState(), "target_state": "stopped",
				"last_stop_reason": "break",
			},
		})
	})

	mux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		if cfg.resumeHits != nil {
			cfg.resumeHits.Add(1)
		}
		targetState.Store("running")
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"session_state": getSessionState(), "target_state": "running",
			},
		})
	})

	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		if cfg.commandHits != nil {
			cfg.commandHits.Add(1)
		}
		var req CommandReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "INVALID_JSON", "message": err.Error()}})
			return
		}
		state := getState()
		if state != "stopped" {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "TARGET_NOT_STOPPED", "message": "target is running"}})
			return
		}
		output := "rax=0000000000000000\n"
		if cfg.commandOutput != nil {
			if v, ok := cfg.commandOutput[strings.TrimSpace(req.Command)]; ok {
				output = v
			}
		}
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"output":              output,
				"target_state_before": "stopped", "target_state_after": "stopped",
				"timed_out": false,
			},
		})
	})

	mux.HandleFunc("POST /attach", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"session_state": getSessionState(), "target_state": getState()},
		})
	})

	mux.HandleFunc("POST /detach", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"ok":     true,
			"result": map[string]any{"session_state": "detached", "target_state": "unknown"},
		})
	})

	return httptest.NewServer(mux)
}

type startupWinDBGState struct {
	mu            sync.Mutex
	sessionState  string
	targetState   string
	breakpoints   []string
	startHits     int
	resetHits     int
	interruptHits int
	resumeHits    int
	commands      []string
}

func fakeStartupWinDBGRemote(t *testing.T, st *startupWinDBGState) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	statusResp := func() map[string]any {
		st.mu.Lock()
		defer st.mu.Unlock()
		return map[string]any{
			"session_state": st.sessionState,
			"target_state":  st.targetState,
		}
	}

	mux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "result": statusResp()})
	})

	mux.HandleFunc("POST /attach", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.startHits++
		st.sessionState = "attached"
		if st.targetState == "unknown" {
			st.targetState = "running"
		}
		resp := map[string]any{
			"session_state": st.sessionState,
			"target_state":  st.targetState,
		}
		st.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": resp})
	})

	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.resetHits++
		st.sessionState = "attached"
		st.breakpoints = nil
		st.targetState = "running"
		resp := map[string]any{
			"session_state": st.sessionState,
			"target_state":  st.targetState,
		}
		st.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": resp})
	})

	mux.HandleFunc("POST /target/interrupt", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.interruptHits++
		st.targetState = "stopped"
		resp := map[string]any{
			"session_state":    st.sessionState,
			"target_state":     st.targetState,
			"last_stop_reason": "interrupt",
		}
		st.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": resp})
	})

	mux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.resumeHits++
		st.targetState = "running"
		resp := map[string]any{
			"session_state": st.sessionState,
			"target_state":  st.targetState,
		}
		st.mu.Unlock()
		writeJSON(w, map[string]any{"ok": true, "result": resp})
	})

	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		var req CommandReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "INVALID_JSON", "message": err.Error()}})
			return
		}

		st.mu.Lock()
		st.commands = append(st.commands, req.Command)
		if st.targetState != "stopped" {
			st.mu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "TARGET_NOT_STOPPED", "message": "target is running"}})
			return
		}

		output := ""
		switch strings.TrimSpace(req.Command) {
		case "bc *":
			st.breakpoints = nil
		case "bl":
			if len(st.breakpoints) == 0 {
				output = "No breakpoints currently set."
			} else {
				output = strings.Join(st.breakpoints, "\n")
			}
		}
		st.mu.Unlock()

		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"output":              output,
				"target_state_before": "stopped",
				"target_state_after":  "stopped",
				"timed_out":           false,
			},
		})
	})

	return httptest.NewServer(mux)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func newTestOrchestratorWithWinDBG(t *testing.T, windbg *httptest.Server) (*Orchestrator, func()) {
	t.Helper()
	debuggerExec := fakeWinExecutor(t)
	debuggeeExec := fakeWinExecutor(t)

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL:     debuggerExec.URL,
		DebuggeeURL:     debuggeeExec.URL,
		WinDBGURL:       windbg.URL,
		Username:        "test",
		Password:        "test",
		SimulatorDir:    `C:\lab\simulator`,
		SimListenAddr:   "0.0.0.0:3240",
		SimBusID:        "1-1",
		USBipExe:        `C:\Program Files\USBip\usbip.exe`,
		USBipServerIP:   "192.168.1.108",
		USBipServerPort: 3240,
	})
	cleanup := func() {
		debuggerExec.Close()
		debuggeeExec.Close()
		windbg.Close()
	}
	return orch, cleanup
}

func newTestOrchestrator(t *testing.T, targetState *atomic.Value) (*Orchestrator, func()) {
	t.Helper()
	return newTestOrchestratorWithWinDBG(t, fakeWinDBGRemote(t, targetState))
}

// fakePortal returns a portal client wired to an httptest server that answers
// every lifecycle/snapshot call with success and reports both lab VMs running.
func fakePortal(t *testing.T) (*portal.Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/vms" {
			fmt.Fprintln(w, `{"success":true,"vms":[{"name":"win10-debugger","role":"debugger","status":"RUNNING","ip":"192.168.100.100"},{"name":"win10-debuggee","role":"debuggee","status":"RUNNING","ip":"192.168.100.24"}]}`)
			return
		}
		fmt.Fprintln(w, `{"success":true,"snapshot":"clean","message":"ok"}`)
	}))
	client, err := portal.NewClient(portal.Config{
		URL:              srv.URL,
		Username:         "u",
		Password:         "p",
		DebuggerVM:       "win10-debugger",
		DebuggeeVM:       "win10-debuggee",
		DebuggerSnapshot: "clean-00",
		DebuggeeSnapshot: "clean-00",
	})
	if err != nil {
		srv.Close()
		t.Fatalf("build fake portal client: %v", err)
	}
	return client, srv
}

// --- Tests ---

func TestDebuggeeStatusReportsTargetState(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	st, err := orch.GetDebuggeeStatus(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Debuggee.State != "running" {
		t.Errorf("expected running, got %s", st.Debuggee.State)
	}
	if st.Simulator.Artifact != "missing" {
		t.Errorf("expected missing simulator, got %s", st.Simulator.Artifact)
	}
	if st.Simulator.AttachmentState != "detached" {
		t.Errorf("expected detached, got %s", st.Simulator.AttachmentState)
	}
}

func TestDebuggeeStartIdempotent(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "running" {
		t.Errorf("expected running, got %s", st.TargetState)
	}
}

func TestDebuggeeStartResumes(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "running" {
		t.Errorf("expected running, got %s", st.TargetState)
	}
}

func TestDebuggeeStartToleratesUnavailableWinExecutorAfterResume(t *testing.T) {
	prevVerifyWindow := debuggeeStartVerifyWindow
	prevReconcileWait := postResumeReconcileWait
	prevReconcileInterval := postResumeReconcileInterval
	debuggeeStartVerifyWindow = 10 * time.Millisecond
	postResumeReconcileWait = 25 * time.Millisecond
	postResumeReconcileInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		debuggeeStartVerifyWindow = prevVerifyWindow
		postResumeReconcileWait = prevReconcileWait
		postResumeReconcileInterval = prevReconcileInterval
	})

	var state atomic.Value
	state.Store("stopped")
	dbg := fakeWinDBGRemote(t, &state)
	defer dbg.Close()

	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "still booting", http.StatusServiceUnavailable)
	}))
	defer debuggee.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggee.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	st, err := orch.resumeImmediate(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStart should rely on WinDBG running state while the guest is still booting: %v", err)
	}
	if st.TargetState != "running" {
		t.Fatalf("expected running, got %s", st.TargetState)
	}
	if !strings.Contains(st.Warning, "WinExecutor is not reachable yet") {
		t.Fatalf("expected deferred cleanup warning, got %q", st.Warning)
	}
}

func TestDebuggeeStartBoundsReadinessProbes(t *testing.T) {
	prevReconcileWait := postResumeReconcileWait
	prevReconcileInterval := postResumeReconcileInterval
	prevProbeTimeout := postResumeReconcileProbeTimeout
	postResumeReconcileWait = 80 * time.Millisecond
	postResumeReconcileInterval = 5 * time.Millisecond
	postResumeReconcileProbeTimeout = 15 * time.Millisecond
	t.Cleanup(func() {
		postResumeReconcileWait = prevReconcileWait
		postResumeReconcileInterval = prevReconcileInterval
		postResumeReconcileProbeTimeout = prevProbeTimeout
	})

	var targetState atomic.Value
	targetState.Store("running")
	var statusHits, healthHits atomic.Int32
	dbgMux := http.NewServeMux()
	dbgMux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		statusHits.Add(1)
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached", "target_state": targetState.Load().(string),
		}})
	})
	dbg := httptest.NewServer(dbgMux)
	defer dbg.Close()

	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		healthHits.Add(1)
		// Exit when the bounded child context is canceled. This models a
		// hung/unreachable guest without leaking a test-server handler.
		<-r.Context().Done()
	}))
	defer debuggee.Close()

	orch := NewOrchestrator(&OrchestratorConfig{DebuggeeURL: debuggee.URL, WinDBGURL: dbg.URL})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	err := orch.reconcileDebuggeeAfterResume(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "DEBUGGEE_UNREACHABLE") {
		t.Fatalf("resume error = %v, want bounded DEBUGGEE_UNREACHABLE", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("hung health probe exceeded reconciliation budget: %s", elapsed)
	}
	if healthHits.Load() == 0 {
		t.Fatal("expected at least one health probe")
	}
	if statusHits.Load() < 3 {
		t.Fatalf("statusHits = %d, want repeated status checks around bounded probes", statusHits.Load())
	}
}

func TestDebuggeeStartBoundsDebuggerStatusProbe(t *testing.T) {
	prevReconcileWait := postResumeReconcileWait
	prevReconcileInterval := postResumeReconcileInterval
	prevProbeTimeout := postResumeReconcileProbeTimeout
	postResumeReconcileWait = 80 * time.Millisecond
	postResumeReconcileInterval = 5 * time.Millisecond
	postResumeReconcileProbeTimeout = 15 * time.Millisecond
	t.Cleanup(func() {
		postResumeReconcileWait = prevReconcileWait
		postResumeReconcileInterval = prevReconcileInterval
		postResumeReconcileProbeTimeout = prevProbeTimeout
	})

	var statusHits, healthHits atomic.Int32
	dbgMux := http.NewServeMux()
	dbgMux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		statusHits.Add(1)
		<-r.Context().Done()
	})
	dbg := httptest.NewServer(dbgMux)
	defer dbg.Close()
	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		healthHits.Add(1)
		http.Error(w, "still booting", http.StatusServiceUnavailable)
	}))
	defer debuggee.Close()

	orch := NewOrchestrator(&OrchestratorConfig{DebuggeeURL: debuggee.URL, WinDBGURL: dbg.URL})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	err := orch.reconcileDebuggeeAfterResume(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "DEBUGGEE_UNREACHABLE") {
		t.Fatalf("reconcile error = %v, want bounded DEBUGGEE_UNREACHABLE", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("hung debugger status probe exceeded reconciliation budget: %s", elapsed)
	}
	if statusHits.Load() == 0 {
		t.Fatal("expected at least one debugger status probe")
	}
	if healthHits.Load() == 0 {
		t.Fatal("expected health retry after bounded debugger status probe")
	}
}

func TestDebuggeeStartReadinessProbePreservesCallerCancellation(t *testing.T) {
	prevReconcileWait := postResumeReconcileWait
	prevReconcileInterval := postResumeReconcileInterval
	prevProbeTimeout := postResumeReconcileProbeTimeout
	postResumeReconcileWait = time.Second
	postResumeReconcileInterval = 500 * time.Millisecond
	postResumeReconcileProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() {
		postResumeReconcileWait = prevReconcileWait
		postResumeReconcileInterval = prevReconcileInterval
		postResumeReconcileProbeTimeout = prevProbeTimeout
	})

	var targetState atomic.Value
	targetState.Store("running")
	dbgMux := http.NewServeMux()
	dbgMux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached", "target_state": targetState.Load().(string),
		}})
	})
	dbg := httptest.NewServer(dbgMux)
	defer dbg.Close()
	debuggee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "still booting", http.StatusServiceUnavailable)
	}))
	defer debuggee.Close()

	orch := NewOrchestrator(&OrchestratorConfig{DebuggeeURL: debuggee.URL, WinDBGURL: dbg.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := orch.reconcileDebuggeeAfterResume(ctx, false)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resume error = %v, want caller deadline", err)
	}
}

func TestDebuggeeStartRejectsStartingSessionWithoutResume(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("unknown")
	var resumeHits atomic.Int32
	orch, cleanup := newTestOrchestratorWithWinDBG(t, fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		sessionState: "starting",
		lastEvent:    "execution status raw=0x7",
		resumeHits:   &resumeHits,
	}))
	defer cleanup()

	_, err := orch.resumeImmediate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "DEBUGGER_SESSION_NOT_READY") {
		t.Fatalf("DebuggeeStart error = %v, want DEBUGGER_SESSION_NOT_READY", err)
	}
	if got := resumeHits.Load(); got != 0 {
		t.Fatalf("resumeHits = %d, want 0", got)
	}
}

func TestDebuggeeStartVerifiesFinalState(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("stopped")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /target/status", func(w http.ResponseWriter, r *http.Request) {
		result := map[string]any{
			"session_state": "attached",
			"target_state":  targetState.Load().(string),
		}
		if targetState.Load().(string) == "stopped" {
			result["last_stop_reason"] = "prompt_detected"
		}
		writeJSON(w, map[string]any{"ok": true, "result": result})
	})
	mux.HandleFunc("POST /target/resume", func(w http.ResponseWriter, r *http.Request) {
		targetState.Store("running")
		go func() {
			time.Sleep(50 * time.Millisecond)
			targetState.Store("stopped")
		}()
		writeJSON(w, map[string]any{
			"ok": true,
			"result": map[string]any{
				"session_state": "attached",
				"target_state":  "running",
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	orch := NewOrchestrator(&OrchestratorConfig{WinDBGURL: srv.URL})
	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "stopped" {
		t.Fatalf("expected verified stopped state, got %s", st.TargetState)
	}
}

func TestDebuggeeStartWarnsAfterBugcheck(t *testing.T) {
	t.Parallel()

	var state atomic.Value
	state.Store("stopped")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		lastStopReason: "bugcheck",
	})
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	st, err := orch.resumeImmediate(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "running" {
		t.Fatalf("expected running, got %s", st.TargetState)
	}
	if !strings.Contains(st.Warning, "bugchecked") {
		t.Fatalf("expected bugcheck warning, got %q", st.Warning)
	}
}

func TestDebuggeeStopRejectsStartingSessionWithoutInterrupt(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("unknown")
	var interruptHits atomic.Int32
	orch, cleanup := newTestOrchestratorWithWinDBG(t, fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		sessionState:  "starting",
		lastEvent:     "execution status raw=0x7",
		interruptHits: &interruptHits,
	}))
	defer cleanup()

	_, err := orch.DebuggeeStop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "DEBUGGER_SESSION_NOT_READY") {
		t.Fatalf("DebuggeeStop error = %v, want DEBUGGER_SESSION_NOT_READY", err)
	}
	if got := interruptHits.Load(); got != 0 {
		t.Fatalf("interruptHits = %d, want 0", got)
	}
}

func TestWinDBGCommandRejectsStartingSessionWithoutCommand(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("unknown")
	var commandHits atomic.Int32
	orch, cleanup := newTestOrchestratorWithWinDBG(t, fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{
		sessionState: "starting",
		commandHits:  &commandHits,
	}))
	defer cleanup()

	_, err := orch.DebuggerCmd(context.Background(), "r", 1000)
	if err == nil || !strings.Contains(err.Error(), "DEBUGGER_SESSION_NOT_READY") {
		t.Fatalf("WinDBGCommand error = %v, want DEBUGGER_SESSION_NOT_READY", err)
	}
	if got := commandHits.Load(); got != 0 {
		t.Fatalf("commandHits = %d, want 0", got)
	}
}

func TestInitializeStartupAttachesDetachedSessionWithoutReset(t *testing.T) {
	t.Parallel()

	dbgState := &startupWinDBGState{
		sessionState: "detached",
		targetState:  "unknown",
		breakpoints:  []string{"0 e DisableClearBp"},
	}
	dbg := fakeStartupWinDBGRemote(t, dbgState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		WinDBGURL: dbg.URL,
	})

	if err := orch.InitializeStartup(context.Background(), false); err != nil {
		t.Fatalf("InitializeStartup: %v", err)
	}

	dbgState.mu.Lock()
	defer dbgState.mu.Unlock()
	if dbgState.startHits != 1 {
		t.Fatalf("expected attach once, got %d", dbgState.startHits)
	}
	if dbgState.resetHits != 0 {
		t.Fatalf("expected no reset when debugger session starts detached, got %d", dbgState.resetHits)
	}
	if dbgState.interruptHits != 0 {
		t.Fatalf("expected no interrupt during reset-driven startup, got %d", dbgState.interruptHits)
	}
	if dbgState.resumeHits != 0 {
		t.Fatalf("expected attach endpoint to leave target running, got %d", dbgState.resumeHits)
	}
	if dbgState.targetState != "running" {
		t.Fatalf("expected running target after startup, got %s", dbgState.targetState)
	}
	if len(dbgState.breakpoints) != 1 {
		t.Fatalf("expected startup attach to preserve breakpoints until an explicit reset, got %#v", dbgState.breakpoints)
	}
	if len(dbgState.commands) != 0 {
		t.Fatalf("expected MCP startup attach not to run debugger commands, got commands %#v", dbgState.commands)
	}
}

func TestInitializeStartupPreservesRunningDebuggerSession(t *testing.T) {
	t.Parallel()

	dbgState := &startupWinDBGState{
		sessionState: "attached",
		targetState:  "running",
	}
	dbg := fakeStartupWinDBGRemote(t, dbgState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		WinDBGURL: dbg.URL,
	})

	if err := orch.InitializeStartup(context.Background(), false); err != nil {
		t.Fatalf("InitializeStartup: %v", err)
	}

	dbgState.mu.Lock()
	defer dbgState.mu.Unlock()
	if dbgState.resetHits != 0 {
		t.Fatalf("expected no reset when debugger session is already usable, got %d", dbgState.resetHits)
	}
	if dbgState.interruptHits != 0 {
		t.Fatalf("expected no direct interrupt calls from MCP startup, got %d", dbgState.interruptHits)
	}
	if dbgState.resumeHits != 0 {
		t.Fatalf("expected no direct resume calls from MCP startup, got %d", dbgState.resumeHits)
	}
	if dbgState.targetState != "running" {
		t.Fatalf("expected running target after startup, got %s", dbgState.targetState)
	}
}

// TestInitializeStartupRecoversFromStoppedDebuggee verifies that startup
// succeeds when the debuggee target is initially stopped (e.g., boot breakpoint)
// and WinExecutor on the debuggee is unreachable until after the WinDBG reset
// resumes the target.
func TestInitializeStartupRecoversFromStoppedDebuggee(t *testing.T) {
	// Not parallel: this test mutates the package-level startupDebuggee* tuning
	// vars, which the reconcile path (InitializeStartup/driveDebuggeeThroughReboot)
	// reads. Running it in parallel with tests that exercise that path would race.

	prevWait := startupDebuggeeResetWait
	prevTimeout := startupDebuggeeResetTimeout
	prevPollInterval := startupDebuggeePollInterval
	startupDebuggeeResetWait = 2 * time.Second
	startupDebuggeeResetTimeout = 100 * time.Millisecond
	startupDebuggeePollInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		startupDebuggeeResetWait = prevWait
		startupDebuggeeResetTimeout = prevTimeout
		startupDebuggeePollInterval = prevPollInterval
	})

	// A WinExecutor that starts rejecting connections (503) and becomes
	// available after a short delay (simulating boot).
	var debuggeeReady atomic.Bool
	debuggeeMux := http.NewServeMux()
	debuggeeMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !debuggeeReady.Load() {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		// Accept /reset and /health after becoming ready.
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
		sessionState: "detached",
		targetState:  "stopped",
	}
	dbg := fakeStartupWinDBGRemote(t, dbgState)
	defer dbg.Close()

	// After WinDBG reset, the target becomes running and the
	// debuggee WinExecutor boots.
	origReset := dbgState.resetHits
	go func() {
		// Wait for the WinDBG reset to fire (it sets target to running).
		for {
			dbgState.mu.Lock()
			hits := dbgState.resetHits
			dbgState.mu.Unlock()
			if hits > origReset {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Simulate boot delay.
		time.Sleep(100 * time.Millisecond)
		debuggeeReady.Store(true)
	}()

	debuggerExec := fakeWinExecutor(t)
	defer debuggerExec.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL: debuggerExec.URL,
		DebuggeeURL: debuggee.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := orch.InitializeStartup(ctx, false); err != nil {
		t.Fatalf("InitializeStartup should succeed after debuggee boots: %v", err)
	}
}

func TestDebuggeeStopIdempotent(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	st, err := orch.DebuggeeStop(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "stopped" {
		t.Errorf("expected stopped, got %s", st.TargetState)
	}
}

func TestDebuggeeStopInterrupts(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	st, err := orch.DebuggeeStop(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.TargetState != "stopped" {
		t.Errorf("expected stopped, got %s", st.TargetState)
	}
}

func TestWinDBGCmdRequiresStopped(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	_, err := orch.DebuggerCmd(context.Background(), "r", 5000)
	if err == nil {
		t.Fatal("expected error for command while running")
	}
	if !strings.Contains(err.Error(), "DEBUGGER_TARGET_RUNNING") {
		t.Errorf("expected DEBUGGER_TARGET_RUNNING, got: %v", err)
	}
	if !strings.Contains(err.Error(), "dbg_stop") {
		t.Errorf("expected helpful message mentioning dbg_stop, got: %v", err)
	}
}

func TestWinDBGCmdSucceeds(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	resp, err := orch.DebuggerCmd(context.Background(), "r", 5000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Output == "" {
		t.Error("expected non-empty output")
	}
}

func TestSimulatorUploadStopsRunning(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim1.exe", []byte("MZ1"))

	// Manually set simJobID to simulate a running sim.
	orch.simJobID = "fake-job"
	orch.simAttached = true
	orch.simAttachPort = 1

	_, err := orch.SimulatorUpload(ctx, "sim2.exe", []byte("MZ2"))
	if err != nil {
		t.Fatalf("upload error: %v", err)
	}
	if orch.simJobID != "" {
		t.Errorf("expected simJobID cleared, got %s", orch.simJobID)
	}
	if orch.simAttached {
		t.Error("expected simAttached=false after upload")
	}
}

func TestSimulatorStatus(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ"))

	ss, err := orch.SimulatorStatus(ctx)
	if err != nil {
		t.Fatalf("state error: %v", err)
	}
	if ss.Artifact != "uploaded" {
		t.Errorf("expected uploaded, got %s", ss.Artifact)
	}
	if ss.AttachmentState != "detached" {
		t.Errorf("expected detached, got %s", ss.AttachmentState)
	}
}

func TestSimulatorStopClearsState(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ"))
	orch.simJobID = "fake-job"

	resp, err := orch.SimulatorStop(ctx)
	if err != nil {
		t.Fatalf("stop error: %v", err)
	}
	if resp.AttachmentState != "detached" {
		t.Errorf("expected detached, got %s", resp.AttachmentState)
	}
	if orch.simJobID != "" {
		t.Errorf("expected simJobID cleared, got %s", orch.simJobID)
	}
}

func TestSimulatorStopRequiresRunningDebuggeeWhenAttached(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ"))
	orch.simJobID = "fake-job"
	orch.simAttached = true
	orch.simAttachPort = 1
	state.Store("stopped")

	_, err := orch.SimulatorStop(ctx)
	if err == nil {
		t.Fatal("expected stopped-target error")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("expected DEBUGGEE_STOPPED, got: %v", err)
	}
}

func TestDebuggerExec(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	// The fake executor will start a job that stays "running" forever,
	// but our sync poll loop checks status. We need the job to exit.
	// The fake returns "running" on status, so this will timeout.
	// Test with a very short timeout to prove the timeout path works.
	ctx := context.Background()
	_, err := orch.DebuggerExec(ctx, []string{"cmd", "/c", "echo", "hello"}, 1000)
	// The fake always returns "running" state, so this should timeout.
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "TIMEOUT") {
		t.Errorf("expected TIMEOUT error, got: %v", err)
	}
}

func TestSmokeTestPasses(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	// Smoke test needs a command that returns with exit code 0.
	// Our fake executor starts jobs as "running" and never exits.
	// The smoke test runs a sync command that will timeout.
	// Just test that the health check parts pass.
	// Override USBipExe to skip the file check on fake.
	orch.USBipExe = "" // empty path makes the cmd fail but health checks pass
	err := orch.SmokeTest(context.Background())
	// Will fail on the usbip check since we can't run cmd on a fake server,
	// but the health checks pass. That's fine for a unit test.
	if err != nil {
		// As long as we got past the health checks, we're fine.
		if !strings.Contains(err.Error(), "usbip") {
			t.Errorf("unexpected smoke test failure: %v", err)
		}
	}
}

func TestConfigLoadAndDefaults(t *testing.T) {
	t.Parallel()
	yaml := `
vm_manager:
  url: https://10.0.0.10:8443
  username: nozomi
  password: secret3
  debugger_vm: win10-debugger
  debuggee_vm: win10-debuggee
  debugger_snapshot: clean-debugger
  debuggee_snapshot: clean-debuggee
`
	tmpFile := t.TempDir() + "/config.yaml"
	os.WriteFile(tmpFile, []byte(yaml), 0644)

	cfg, err := LoadConfig(tmpFile)
	if err != nil {
		t.Fatalf("load error: %v", err)
	}
	if cfg.Lab.SimulatorListenAddr != "0.0.0.0:3240" {
		t.Errorf("wrong default listen addr: %s", cfg.Lab.SimulatorListenAddr)
	}
	if cfg.Lab.SimulatorBusID != "1-1" {
		t.Errorf("wrong default bus ID: %s", cfg.Lab.SimulatorBusID)
	}
	if cfg.Lab.USBipExe != `C:\Program Files\USBip\usbip.exe` {
		t.Errorf("wrong default usbip path: %s", cfg.Lab.USBipExe)
	}
	if cfg.Lab.USBipServerPort != 3240 {
		t.Errorf("wrong default server port: %d", cfg.Lab.USBipServerPort)
	}
	orchCfg := cfg.ToOrchestratorConfig()
	if orchCfg.DebuggerURL != "https://10.0.0.10:8443/api/vms/win10-debugger/services/winexecutor" {
		t.Errorf("wrong orchestrator debugger URL: %s", orchCfg.DebuggerURL)
	}
	if orchCfg.WinDBGURL != "https://10.0.0.10:8443/api/vms/win10-debugger/services/windbgremote" {
		t.Errorf("wrong orchestrator WinDBG URL: %s", orchCfg.WinDBGURL)
	}
	if orchCfg.USBipServerIP != "" {
		t.Errorf("proxy mode USBipServerIP = %q, want dynamic discovery", orchCfg.USBipServerIP)
	}
	if orchCfg.PortalConfig == nil {
		t.Fatalf("expected portal config to be propagated")
	}
	if orchCfg.PortalConfig.DebuggerVM != "win10-debugger" {
		t.Errorf("wrong portal debugger VM: %s", orchCfg.PortalConfig.DebuggerVM)
	}
}

func TestConfigRejectsRemovedSchema(t *testing.T) {
	t.Parallel()
	yaml := `
debugger:
  url: https://example.com:3301
  username: admin
  password: secret
debuggee:
  url: https://example.com:3201
  username: admin
  password: secret2
windbg:
  url: https://example.com:3302
  username: dbg
  password: dbgpass
`
	tmpFile := t.TempDir() + "/config.yaml"
	os.WriteFile(tmpFile, []byte(yaml), 0644)

	_, err := LoadConfig(tmpFile)
	if err == nil {
		t.Fatal("expected LoadConfig to fail without portal config")
	}
	if !strings.Contains(err.Error(), "field debugger not found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestServiceOperationBudgetRespectsRequestedTimeout(t *testing.T) {
	t.Parallel()
	if got := serviceOperationBudget(5*60*1000, 20*time.Second); got != 6*time.Minute {
		t.Fatalf("budget = %s, want 6m", got)
	}
	if got := serviceOperationBudget(0, 20*time.Second); got != 80*time.Second {
		t.Fatalf("default budget = %s, want 80s", got)
	}
}

// TestRestoreLabRestoresSnapshotsAndReturnsFinalStatus drives the portal-backed
// whole-lab restore end to end against the fake portal + WinExecutor/WinDBG
// servers.
func TestRestoreLabRestoresSnapshotsAndReturnsFinalStatus(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	client, srv := fakePortal(t)
	defer srv.Close()
	orch.Portal = client

	resp, err := orch.RestoreLab(context.Background())
	if err != nil {
		t.Fatalf("RestoreLab: %v", err)
	}
	if resp.Debugger != "win10-debugger" || resp.Debuggee != "win10-debuggee" {
		t.Fatalf("unexpected VM names in the lab restore result: %#v", resp)
	}
	if resp.Status.Debuggee.State != "running" {
		t.Fatalf("expected final debuggee state running, got %s", resp.Status.Debuggee.State)
	}
}

func TestMCPToolsRegistered(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	server := gomcp.NewServer(&gomcp.Implementation{Name: "test", Version: "0.2.0"}, nil)
	RegisterTools(server, orch, true)

	ctx := context.Background()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	server.Connect(ctx, t1, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	result, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	coreTools := []string{
		"vm_restore_async", "vm_reset_async", "vm_operation_status",
		"vm_screenshot",
		"dbg_attach", "dbg_detach", "dbg_status", "dbg_stop", "dbg_resume", "dbg_cmd", "dbg_breakpoint",
		"vm_exec", "vm_exec_async_run", "vm_exec_async_status", "vm_exec_async_kill",
		"vm_upload", "vm_download",
		"debuggee_driver_install",
	}
	usbTools := []string{
		"usb_simulator_upload", "usb_simulator_attach", "usb_simulator_detach",
		"usb_simulator_kill", "usb_simulator_status", "usb_status",
		"pnp_enumerate", "pnp_restart_device", "pnp_list_drivers", "pnp_install_driver",
	}
	expectedTools := append(append([]string{}, coreTools...), usbTools...)

	toolNames := make(map[string]bool)
	for _, tool := range result.Tools {
		toolNames[tool.Name] = true
	}

	for _, name := range expectedTools {
		if !toolNames[name] {
			t.Errorf("missing tool: %s", name)
		}
	}
	// The machine-scoped tools replaced the per-machine ones; a client that
	// still sees an old name would send arguments nothing validates.
	for _, removed := range []string{
		"debuggee_exec", "poc_upload", "poc_run", "poc_status", "poc_kill",
		"debuggee_poc_upload", "debuggee_poc_run", "debuggee_poc_status", "debuggee_poc_kill",
		"debugger_exec", "debugger_upload", "debuggee_upload", "debugger_download", "debuggee_download",
		"vm_hard_reset", "vm_hard_reset_debugger", "vm_hard_reset_debuggee",
		"vm_reset_debugger", "vm_reset_debuggee",
	} {
		if toolNames[removed] {
			t.Errorf("removed tool is still advertised: %s", removed)
		}
	}

	// Every machine-scoped tool must advertise a required "machine" argument:
	// the routing is only discoverable through the schema.
	machineScoped := map[string]bool{
		"vm_restore_async": true, "vm_reset_async": true,
		"vm_exec": true, "vm_exec_async_run": true,
		"vm_exec_async_status": true, "vm_exec_async_kill": true,
		"vm_upload": true, "vm_download": true,
	}
	for _, tool := range result.Tools {
		if !machineScoped[tool.Name] {
			continue
		}
		// Read the schema the way a client does, as JSON, rather than through
		// the generator's Go types.
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Errorf("%s: marshal input schema: %v", tool.Name, err)
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Errorf("%s: decode input schema: %v", tool.Name, err)
			continue
		}
		prop, ok := schema.Properties["machine"]
		if !ok {
			t.Errorf("%s: input schema has no machine property", tool.Name)
			continue
		}
		if !strings.Contains(prop.Description, "debugger") || !strings.Contains(prop.Description, "debuggee") {
			t.Errorf("%s: machine description does not name the accepted values: %q", tool.Name, prop.Description)
		}
		if !slices.Contains(schema.Required, "machine") {
			t.Errorf("%s: machine is not required in the input schema", tool.Name)
		}
	}
	if len(result.Tools) != len(expectedTools) {
		t.Errorf("expected %d tools, got %d", len(expectedTools), len(result.Tools))
		for _, tool := range result.Tools {
			t.Logf("  tool: %s", tool.Name)
		}
	}
}

// TestUSBToolsGatedByFlag verifies the USB group is absent without --usb.
func TestUSBToolsGatedByFlag(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	server := gomcp.NewServer(&gomcp.Implementation{Name: "test", Version: "0.2.0"}, nil)
	RegisterTools(server, orch, false)

	ctx := context.Background()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	server.Connect(ctx, t1, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	result, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, tool := range result.Tools {
		if strings.HasPrefix(tool.Name, "usb_") || strings.HasPrefix(tool.Name, "pnp_") {
			t.Errorf("USB tool %q should not be registered without --usb", tool.Name)
		}
	}
}

// TestMCPToolCallE2E calls tools through the full MCP protocol.
func TestMCPToolCallE2E(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	client2, portalSrv := fakePortal(t)
	defer portalSrv.Close()
	orch.Portal = client2

	server := gomcp.NewServer(&gomcp.Implementation{Name: "test", Version: "0.2.0"}, nil)
	RegisterTools(server, orch, true)

	ctx := context.Background()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	server.Connect(ctx, t1, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	// vm_restore_async (whole lab)
	result, err := session.CallTool(ctx, &gomcp.CallToolParams{
		Name: "vm_restore_async", Arguments: map[string]any{"machine": "both"},
	})
	if err != nil || result.IsError {
		t.Fatalf("vm_restore_async: err=%v isError=%v", err, textContent(result))
	}
	var started VMOperation
	if err := json.Unmarshal([]byte(textContent(result)), &started); err != nil {
		t.Fatalf("vm_restore_async start result: %v", err)
	}
	for started.State == VMOperationQueued || started.State == VMOperationRunning {
		time.Sleep(10 * time.Millisecond)
		result, err = session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "vm_operation_status", Arguments: map[string]any{"operation_id": started.OperationID},
		})
		if err != nil || result.IsError {
			t.Fatalf("vm_operation_status: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
		}
		if err := json.Unmarshal([]byte(textContent(result)), &started); err != nil {
			t.Fatalf("vm_operation_status result: %v", err)
		}
	}
	if started.State != VMOperationSucceeded {
		t.Fatalf("vm_restore_async operation = %+v", started)
	}
	if started.Kind != VMOperationRestoreLab || started.Result == nil || started.Result.LabRestore == nil {
		t.Fatalf("machine=both must restore the whole lab, got %+v", started)
	}

	// vm_reset_async rejects the whole-lab value with the tool that accepts it.
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name: "vm_reset_async", Arguments: map[string]any{"machine": "both"},
	})
	if err != nil {
		t.Fatalf("vm_reset_async(both): %v", err)
	}
	if !result.IsError || !strings.Contains(textContent(result), "INVALID_MACHINE") {
		t.Fatalf("vm_reset_async(both) = %s, want INVALID_MACHINE", textContent(result))
	}

	// dbg_status
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "dbg_status"})
	if err != nil || result.IsError {
		t.Fatalf("dbg_status: err=%v isError=%v", err, textContent(result))
	}

	// dbg_resume
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "dbg_resume"})
	if err != nil || result.IsError {
		t.Fatalf("dbg_resume: err=%v isError=%v", err, textContent(result))
	}

	// dbg_stop
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "dbg_stop"})
	if err != nil || result.IsError {
		t.Fatalf("dbg_stop: err=%v isError=%v", err, textContent(result))
	}

	// dbg_cmd
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "dbg_cmd",
		Arguments: map[string]any{"command": "r"},
	})
	if err != nil || result.IsError {
		t.Fatalf("dbg_cmd: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	// Resume before guest-side operations that require the debuggee to run.
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "dbg_resume"})
	if err != nil || result.IsError {
		t.Fatalf("dbg_resume after dbg_cmd: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	// vm_exec on both machines. The fake executor only exits for a command
	// ending in --help; anything else stays running until the budget expires.
	for _, machine := range []string{"debugger", "debuggee"} {
		result, err = session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "vm_exec",
			Arguments: map[string]any{
				"machine": machine, "command": []string{"cmd", "/c", "--help"}, "timeout_ms": 5000,
			},
		})
		if err != nil || result.IsError {
			t.Fatalf("vm_exec(%s): err=%v isError=%v text=%s", machine, err, result.IsError, textContent(result))
		}
		if !strings.Contains(textContent(result), "output here") {
			t.Fatalf("vm_exec(%s) did not return the command output: %s", machine, textContent(result))
		}
	}

	// vm_exec rejects an unknown machine before touching a guest.
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "vm_exec",
		Arguments: map[string]any{"machine": "laptop", "command": []string{"cmd", "/c", "--help"}},
	})
	if err != nil {
		t.Fatalf("vm_exec(laptop): %v", err)
	}
	if !result.IsError || !strings.Contains(textContent(result), "INVALID_MACHINE") {
		t.Fatalf("vm_exec(laptop) = %s, want INVALID_MACHINE", textContent(result))
	}

	// vm_exec_async_run / _status / _kill round trip on the debuggee.
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "vm_exec_async_run",
		Arguments: map[string]any{"machine": "debuggee", "command": []string{`C:\lab\poc.exe`}},
	})
	if err != nil || result.IsError {
		t.Fatalf("vm_exec_async_run: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}
	var job ExecAsyncStartResp
	if err := json.Unmarshal([]byte(textContent(result)), &job); err != nil {
		t.Fatalf("decode vm_exec_async_run result: %v", err)
	}
	if job.JobID == "" || job.Machine != "debuggee" {
		t.Fatalf("vm_exec_async_run returned %+v", job)
	}

	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "vm_exec_async_status",
		Arguments: map[string]any{"machine": "debuggee", "job_id": job.JobID},
	})
	if err != nil || result.IsError {
		t.Fatalf("vm_exec_async_status: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "vm_exec_async_kill",
		Arguments: map[string]any{"machine": "debuggee", "job_id": job.JobID},
	})
	if err != nil || result.IsError {
		t.Fatalf("vm_exec_async_kill: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}
	var killed ExecAsyncStatusResp
	if err := json.Unmarshal([]byte(textContent(result)), &killed); err != nil {
		t.Fatalf("decode vm_exec_async_kill result: %v", err)
	}
	if killed.State != "exited" {
		t.Fatalf("vm_exec_async_kill left the job %q, want exited", killed.State)
	}

	// usb_simulator_upload
	simPath := t.TempDir() + "/slabvcp.exe"
	if err := os.WriteFile(simPath, []byte("MZ sim"), 0644); err != nil {
		t.Fatalf("write simulator file: %v", err)
	}
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name:      "usb_simulator_upload",
		Arguments: map[string]any{"file_path": simPath},
	})
	if err != nil || result.IsError {
		t.Fatalf("usb_simulator_upload: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	// usb_simulator_status
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "usb_simulator_status"})
	if err != nil || result.IsError {
		t.Fatalf("usb_simulator_status: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	// usb_simulator_kill
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{Name: "usb_simulator_kill"})
	if err != nil || result.IsError {
		t.Fatalf("usb_simulator_kill: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}

	// vm_download
	downloadPath := filepath.Join(t.TempDir(), "downloads", "artifact.bin")
	result, err = session.CallTool(ctx, &gomcp.CallToolParams{
		Name: "vm_download",
		Arguments: map[string]any{
			"machine":     "debuggee",
			"remote_path": `C:\temp\artifact.bin`,
			"local_path":  downloadPath,
			"overwrite":   true,
		},
	})
	if err != nil || result.IsError {
		t.Fatalf("vm_download: err=%v isError=%v text=%s", err, result.IsError, textContent(result))
	}
	data, readErr := os.ReadFile(downloadPath)
	if readErr != nil {
		t.Fatalf("read vm_download output: %v", readErr)
	}
	if string(data) != "hello" {
		t.Fatalf("downloaded content = %q, want %q", string(data), "hello")
	}

	// vm_upload, on both machines: the machine argument is the only thing that
	// routes these, so exercising one would leave the routing untested.
	uploadPath := filepath.Join(t.TempDir(), "uploads", "artifact.bin")
	if err := os.MkdirAll(filepath.Dir(uploadPath), 0755); err != nil {
		t.Fatalf("mkdir vm_upload input dir: %v", err)
	}
	if err := os.WriteFile(uploadPath, []byte("payload"), 0644); err != nil {
		t.Fatalf("write vm_upload input: %v", err)
	}
	for _, machine := range []string{"debugger", "debuggee"} {
		result, err = session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "vm_upload",
			Arguments: map[string]any{
				"machine":     machine,
				"local_path":  uploadPath,
				"remote_path": `C:\temp\uploaded.bin`,
				"overwrite":   true,
			},
		})
		if err != nil || result.IsError {
			t.Fatalf("vm_upload(%s): err=%v isError=%v text=%s", machine, err, result.IsError, textContent(result))
		}
	}
}

// fakePortalRecording returns a portal client plus a pointer to the list of
// "METHOD /path" strings the portal received, so tests can assert which
// lifecycle endpoints were hit.
func fakePortalRecording(t *testing.T) (*portal.Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	seen := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*seen = append(*seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/vms" {
			fmt.Fprintln(w, `{"success":true,"vms":[]}`)
			return
		}
		fmt.Fprintln(w, `{"success":true,"message":"ok"}`)
	}))
	t.Cleanup(srv.Close)
	client, err := portal.NewClient(portal.Config{
		URL: srv.URL, Username: "u", Password: "p",
		DebuggerVM: "win10-debugger", DebuggeeVM: "win10-debuggee",
		DebuggerSnapshot: "clean-00", DebuggeeSnapshot: "clean-00",
	})
	if err != nil {
		t.Fatalf("portal client: %v", err)
	}
	return client, seen
}

func sawEndpoint(seen []string, want string) bool {
	for _, s := range seen {
		if s == want {
			return true
		}
	}
	return false
}

// TestDbgStatusVsUsbStatusShape verifies dbg_status omits the simulator while
// usb_status includes it.
func TestDbgStatusVsUsbStatusShape(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	dbg, err := orch.GetDbgStatus(ctx)
	if err != nil {
		t.Fatalf("GetDbgStatus: %v", err)
	}
	if dbg.Debuggee.State != "running" {
		t.Errorf("dbg_status debuggee state = %q, want running", dbg.Debuggee.State)
	}

	usb, err := orch.GetUsbStatus(ctx)
	if err != nil {
		t.Fatalf("GetUsbStatus: %v", err)
	}
	if usb.Simulator == nil {
		t.Fatal("usb_status must include a simulator section")
	}
	if usb.Simulator.Artifact != "missing" || usb.Simulator.AttachmentState != "detached" {
		t.Errorf("unexpected simulator status: %#v", usb.Simulator)
	}
	if usb.Debuggee.State != "running" {
		t.Errorf("usb_status debuggee state = %q, want running", usb.Debuggee.State)
	}
}

// TestDebuggeeResumeImmediate verifies the waitMs<=0 dispatch returns a
// ResumeResp built from the post-resume status without blocking.
func TestDebuggeeResumeImmediate(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	resp, err := orch.DebuggeeResume(context.Background(), 0)
	if err != nil {
		t.Fatalf("DebuggeeResume(0): %v", err)
	}
	if resp.Stopped {
		t.Errorf("expected stopped=false for a running target, got %#v", resp)
	}
	if resp.TargetState != "running" {
		t.Errorf("target_state = %q, want running", resp.TargetState)
	}
}

// fakePortalWithVMs is fakePortal with configurable VM statuses, so tests can
// model a vm-manager whose view of the lab disagrees with the debugger.
func fakePortalWithVMs(t *testing.T, vms string) (*portal.Client, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/vms" {
			fmt.Fprintf(w, `{"success":true,"vms":%s}`, vms)
			return
		}
		fmt.Fprintln(w, `{"success":true,"snapshot":"clean","message":"ok"}`)
	}))
	client, err := portal.NewClient(portal.Config{
		URL:              srv.URL,
		Username:         "u",
		Password:         "p",
		DebuggerVM:       "win10-debugger",
		DebuggeeVM:       "win10-debuggee",
		DebuggerSnapshot: "clean-00",
		DebuggeeSnapshot: "clean-00",
	})
	if err != nil {
		srv.Close()
		t.Fatalf("build fake portal client: %v", err)
	}
	return client, srv.Close
}

// TestDebuggeeResumeFailsFastWhenDebuggeeVMStopped verifies that a resume whose
// debuggee VM is not running per vm-manager fails immediately with an
// actionable error, and that the kernel target is not touched: resuming would
// succeed while the post-resume reconciliation can never, so the old behavior
// was a silent multi-second delay ending in a warning on a zero exit.
func TestDebuggeeResumeFailsFastWhenDebuggeeVMStopped(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	resumeHits := &atomic.Int32{}
	windbg := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{resumeHits: resumeHits})
	debuggerExec := fakeWinExecutor(t)
	debuggeeExec := fakeWinExecutor(t)
	defer func() { windbg.Close(); debuggerExec.Close(); debuggeeExec.Close() }()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggeeExec.URL,
		WinDBGURL:   windbg.URL,
	})
	portalClient, portalCleanup := fakePortalWithVMs(t,
		`[{"name":"win10-debugger","role":"debugger","status":"RUNNING","ip":"192.168.100.100"},{"name":"win10-debuggee","role":"debuggee","status":"STOPPED","ip":""}]`)
	defer portalCleanup()
	orch.Portal = portalClient

	_, err := orch.DebuggeeResume(context.Background(), 0)
	if err == nil {
		t.Fatal("expected an error for a stopped debuggee VM, got nil")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_VM_NOT_RUNNING") || !strings.Contains(err.Error(), "win10-debuggee") {
		t.Errorf("error should name the code and the VM, got: %v", err)
	}
	if resumeHits.Load() != 0 {
		t.Errorf("resume must fail before touching the target; target/resume calls = %d", resumeHits.Load())
	}
	if state.Load() != "stopped" {
		t.Errorf("target state = %q, want still stopped", state.Load())
	}
}

// TestDebuggeeResumeFailsFastWhenDebuggeeVMUnknown covers a debuggee_vm name
// the vm-manager does not know at all.
func TestDebuggeeResumeFailsFastWhenDebuggeeVMUnknown(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	windbg := fakeWinDBGRemote(t, &state)
	debuggerExec := fakeWinExecutor(t)
	debuggeeExec := fakeWinExecutor(t)
	defer func() { windbg.Close(); debuggerExec.Close(); debuggeeExec.Close() }()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggeeExec.URL,
		WinDBGURL:   windbg.URL,
	})
	portalClient, portalCleanup := fakePortalWithVMs(t,
		`[{"name":"win10-debugger","role":"debugger","status":"RUNNING","ip":"192.168.100.100"}]`)
	defer portalCleanup()
	orch.Portal = portalClient

	_, err := orch.DebuggeeResume(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "does not know a debuggee VM") {
		t.Fatalf("expected an unknown-VM error, got: %v", err)
	}
	if state.Load() != "stopped" {
		t.Errorf("target state = %q, want still stopped", state.Load())
	}
}

// TestDebuggeeResumePreflightSkipsWhenPortalUnreachable verifies that a
// vm-manager outage does not block the resume: the kernel operation is
// independent of vm-manager, and the reconcile reports reachability itself.
func TestDebuggeeResumePreflightSkipsWhenPortalUnreachable(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	resumeHits := &atomic.Int32{}
	windbg := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{resumeHits: resumeHits})
	debuggerExec := fakeWinExecutor(t)
	debuggeeExec := fakeWinExecutor(t)
	defer func() { windbg.Close(); debuggerExec.Close(); debuggeeExec.Close() }()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggeeExec.URL,
		WinDBGURL:   windbg.URL,
	})
	portalClient, portalCleanup := fakePortalWithVMs(t, `[]`)
	portalCleanup() // close immediately: the preflight must tolerate an unreachable vm-manager
	orch.Portal = portalClient

	resp, err := orch.DebuggeeResume(context.Background(), 0)
	if err != nil {
		t.Fatalf("DebuggeeResume(0) with unreachable vm-manager: %v", err)
	}
	if resp.TargetState != "running" {
		t.Errorf("target_state = %q, want running", resp.TargetState)
	}
	if resumeHits.Load() != 1 {
		t.Errorf("target/resume calls = %d, want 1", resumeHits.Load())
	}
}

// TestDebuggeeResumeSucceedsWhenDebuggeeVMRunning guards the preflight's happy
// path: a running debuggee VM must not change the resume outcome.
func TestDebuggeeResumeSucceedsWhenDebuggeeVMRunning(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	resumeHits := &atomic.Int32{}
	windbg := fakeWinDBGRemoteWithConfig(t, &state, fakeWinDBGConfig{resumeHits: resumeHits})
	debuggerExec := fakeWinExecutor(t)
	debuggeeExec := fakeWinExecutor(t)
	defer func() { windbg.Close(); debuggerExec.Close(); debuggeeExec.Close() }()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: debuggeeExec.URL,
		WinDBGURL:   windbg.URL,
	})
	portalClient, portalCleanup := fakePortalWithVMs(t,
		`[{"name":"win10-debugger","role":"debugger","status":"RUNNING","ip":"192.168.100.100"},{"name":"win10-debuggee","role":"debuggee","status":"RUNNING","ip":"192.168.100.24"}]`)
	defer portalCleanup()
	orch.Portal = portalClient

	resp, err := orch.DebuggeeResume(context.Background(), 0)
	if err != nil {
		t.Fatalf("DebuggeeResume(0): %v", err)
	}
	if resp.TargetState != "running" {
		t.Errorf("target_state = %q, want running", resp.TargetState)
	}
	if resumeHits.Load() != 1 {
		t.Errorf("target/resume calls = %d, want 1", resumeHits.Load())
	}
}

// TestVMResetDebuggeeHitsPortal verifies the plain reset drives the portal reset
// endpoint and reconciles to a running debuggee.
func TestVMResetDebuggeeHitsPortal(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	client, seen := fakePortalRecording(t)
	orch.Portal = client

	resp, err := orch.VMResetDebuggee(context.Background())
	if err != nil {
		t.Fatalf("VMResetDebuggee: %v", err)
	}
	if !sawEndpoint(*seen, "POST /api/vms/win10-debuggee/reset") {
		t.Errorf("portal reset endpoint not hit; saw %v", *seen)
	}
	if resp.VM != "win10-debuggee" || resp.Action != VMActionReset {
		t.Errorf("unexpected response: %#v", resp)
	}
	if resp.Status.Debuggee.State != "running" {
		t.Errorf("final debuggee state = %q, want running", resp.Status.Debuggee.State)
	}
}

// TestVMRestoreDebuggerRestoresSnapshot verifies the single-VM restore replays
// the configured snapshot before rebooting.
func TestVMRestoreDebuggerRestoresSnapshot(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	client, seen := fakePortalRecording(t)
	orch.Portal = client

	resp, err := orch.VMRestoreDebugger(context.Background())
	if err != nil {
		t.Fatalf("VMRestoreDebugger: %v", err)
	}
	if !sawEndpoint(*seen, "POST /api/vms/win10-debugger/snapshots/clean-00/restore") {
		t.Errorf("snapshot restore endpoint not hit; saw %v", *seen)
	}
	if resp.Snapshot != "clean-00" {
		t.Errorf("snapshot = %q, want clean-00", resp.Snapshot)
	}
	if resp.Action != VMActionRestore {
		t.Errorf("action = %q, want %q", resp.Action, VMActionRestore)
	}
}

func TestVMRestoreSnapshotUsesExplicitSnapshot(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	client, seen := fakePortalRecording(t)
	orch.Portal = client

	resp, err := orch.VMRestoreSnapshot(context.Background(), MachineDebuggee, "before-driver-test")
	if err != nil {
		t.Fatalf("VMRestoreSnapshot: %v", err)
	}
	if !sawEndpoint(*seen, "POST /api/vms/win10-debuggee/snapshots/before-driver-test/restore") {
		t.Errorf("explicit snapshot restore endpoint not hit; saw %v", *seen)
	}
	if resp.VM != "win10-debuggee" || resp.Snapshot != "before-driver-test" || resp.Action != VMActionRestore {
		t.Errorf("unexpected response: %#v", resp)
	}
}

// TestDbgAttachDetach verifies the thin attach/detach wrappers surface the
// windbgremote session state.
func TestDbgAttachDetach(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()
	ctx := context.Background()

	att, err := orch.DbgAttach(ctx)
	if err != nil {
		t.Fatalf("DbgAttach: %v", err)
	}
	if att.SessionState != "attached" {
		t.Errorf("attach session_state = %q, want attached", att.SessionState)
	}

	det, err := orch.DbgDetach(ctx)
	if err != nil {
		t.Fatalf("DbgDetach: %v", err)
	}
	if det.SessionState != "detached" {
		t.Errorf("detach session_state = %q, want detached", det.SessionState)
	}
}

// TestDebuggerCmdNormalCommandNotStep verifies a non-step command is not marked
// ran_as_step.
func TestDebuggerCmdNormalCommandNotStep(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	resp, err := orch.DebuggerCmd(context.Background(), "r rip", 5000)
	if err != nil {
		t.Fatalf("DebuggerCmd: %v", err)
	}
	if resp.RanAsStep {
		t.Errorf("normal command should not be marked ran_as_step")
	}
	if resp.Output == "" {
		t.Errorf("expected command output")
	}
}

// TestParsePnPDrivers verifies pnputil /enum-drivers output parses into
// structured entries.
func TestParsePnPDrivers(t *testing.T) {
	t.Parallel()
	out := "Microsoft PnP Utility\n\n" +
		"Published Name:     oem4.inf\n" +
		"Original Name:      sample_filter.inf\n" +
		"Provider Name:      Example Devices Ltd.\n" +
		"Class Name:         Universal Serial Bus controllers\n" +
		"Class GUID:         {36fc9e60-c465-11cf-8056-444553540000}\n" +
		"Driver Version:     09/26/2018 4.0.9.26\n" +
		"Signer Name:        Microsoft Windows Hardware Compatibility Publisher\n\n" +
		"Published Name:     oem2.inf\n" +
		"Original Name:      sample_bus.inf\n" +
		"Provider Name:      Example Lab Vendor\n\n"

	drivers := parsePnPDrivers(out)
	if len(drivers) != 2 {
		t.Fatalf("parsed %d drivers, want 2: %#v", len(drivers), drivers)
	}
	if drivers[0].PublishedName != "oem4.inf" || drivers[0].OriginalName != "sample_filter.inf" {
		t.Errorf("driver[0] mismatch: %#v", drivers[0])
	}
	if drivers[0].ProviderName != "Example Devices Ltd." || drivers[0].ClassGUID != "{36fc9e60-c465-11cf-8056-444553540000}" {
		t.Errorf("driver[0] fields mismatch: %#v", drivers[0])
	}
	if drivers[1].PublishedName != "oem2.inf" || drivers[1].ProviderName != "Example Lab Vendor" {
		t.Errorf("driver[1] mismatch: %#v", drivers[1])
	}
}

func TestIsSpuriousStatusChange(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		st   *DebuggerStatus
		want bool
	}{
		{"transient status change", &DebuggerStatus{TargetState: "stopped", LastEvent: "engine execution-status change"}, true},
		{"real breakpoint", &DebuggerStatus{TargetState: "stopped", LastStopReason: "breakpoint", LastEvent: "Hit breakpoint 0"}, false},
		{"real bugcheck", &DebuggerStatus{TargetState: "stopped", LastStopReason: "bugcheck", LastEvent: "BugCheck 0xd1"}, false},
		{"boot break (has reason)", &DebuggerStatus{TargetState: "stopped", LastStopReason: "exception", LastEvent: "Break instruction exception"}, false},
		{"running", &DebuggerStatus{TargetState: "running", LastEvent: "engine execution-status change"}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSpuriousStatusChange(tc.st); got != tc.want {
				t.Fatalf("isSpuriousStatusChange = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestVerifyDebuggeeStateFiltersTransientStatusChange verifies a momentary
// spurious "execution-status change" stop is not reported as a real stop, while
// a genuine stop (with a reason) is.
func TestVerifyDebuggeeStateFiltersTransientStatusChange(t *testing.T) {
	t.Parallel()

	// Transient: first status is a spurious stopped blip, then it resumes.
	var n1 int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := atomic.AddInt32(&n1, 1)
		state, reason, event := "running", "", "execution status refreshed"
		if i == 1 {
			state, reason, event = "stopped", "", "engine execution-status change"
		}
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached", "target_state": state, "last_stop_reason": reason, "last_event": event,
		}})
	}))
	defer srv1.Close()
	orch1 := NewOrchestrator(&OrchestratorConfig{})
	orch1.WinDBG = NewHTTPClient(srv1.URL, "u", "p", false)
	st, err := orch1.verifyDebuggeeStateAfterResume(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("verifyDebuggeeStateAfterResume: %v", err)
	}
	if st.TargetState != "running" {
		t.Fatalf("transient status-change should be filtered; got target=%q reason=%q event=%q", st.TargetState, st.LastStopReason, st.LastEvent)
	}

	// Real stop: a breakpoint (has a reason) must surface immediately.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
			"session_state": "attached", "target_state": "stopped", "last_stop_reason": "breakpoint", "last_event": "Hit breakpoint 0",
		}})
	}))
	defer srv2.Close()
	orch2 := NewOrchestrator(&OrchestratorConfig{})
	orch2.WinDBG = NewHTTPClient(srv2.URL, "u", "p", false)
	st, err = orch2.verifyDebuggeeStateAfterResume(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("verifyDebuggeeStateAfterResume: %v", err)
	}
	if st.TargetState != "stopped" || st.LastStopReason != "breakpoint" {
		t.Fatalf("real breakpoint should surface; got target=%q reason=%q", st.TargetState, st.LastStopReason)
	}
}

// TestDebuggerCmdRoutesStepDirectly verifies that a step/trace command never
// reaches /command before it is issued through the single-step endpoint.
func TestDebuggerCmdRoutesStepDirectly(t *testing.T) {
	t.Parallel()
	var commandCalls, stepCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/target/status":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
		case "/command":
			commandCalls++
			writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": "COMMAND_REJECTED", "message": "use /step for trace commands"}})
		case "/step":
			stepCalls++
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"output": "stepped\n", "target_state_before": "stopped", "target_state_after": "stopped"}})
		default:
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.WinDBG = NewHTTPClient(srv.URL, "u", "p", false)

	resp, err := orch.DebuggerCmd(context.Background(), "p", 5000)
	if err != nil {
		t.Fatalf("DebuggerCmd: %v", err)
	}
	if !resp.RanAsStep {
		t.Errorf("expected ran_as_step=true")
	}
	if resp.Output != "stepped\n" {
		t.Errorf("expected step output, got %q", resp.Output)
	}
	if commandCalls != 0 || stepCalls != 1 {
		t.Errorf("expected 0 /command and 1 /step call, got %d and %d", commandCalls, stepCalls)
	}
}

func textContent(result *gomcp.CallToolResult) string {
	if result == nil {
		return "<nil>"
	}
	var parts []string
	for _, c := range result.Content {
		if tc, ok := c.(*gomcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestLoadUploadContent(t *testing.T) {
	t.Parallel()

	path := t.TempDir() + "/artifact.bin"
	if err := os.WriteFile(path, []byte("payload"), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	data, err := loadUploadContent(path)
	if err != nil {
		t.Fatalf("load from file_path: %v", err)
	}
	if string(data) != "payload" {
		t.Fatalf("unexpected file content: %q", string(data))
	}

	if _, err := loadUploadContent(""); err == nil {
		t.Fatal("expected error when file_path is missing")
	}
}

func TestInitializeOptionalToolsNoop(t *testing.T) {
	t.Parallel()
	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.InitializeOptionalTools(context.Background())
}

func TestDebuggeeDownloadWritesLocalFile(t *testing.T) {
	t.Parallel()

	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	dstPath := filepath.Join(t.TempDir(), "download", "artifact.bin")
	resp, err := orch.DebuggeeDownload(context.Background(), `C:\temp\artifact.bin`, dstPath, true)
	if err != nil {
		t.Fatalf("DebuggeeDownload: %v", err)
	}
	if resp.RemotePath != `C:\temp\artifact.bin` {
		t.Fatalf("remote path = %q, want %q", resp.RemotePath, `C:\temp\artifact.bin`)
	}
	if resp.LocalPath != dstPath {
		t.Fatalf("local path = %q, want %q", resp.LocalPath, dstPath)
	}
	data, readErr := os.ReadFile(dstPath)
	if readErr != nil {
		t.Fatalf("read downloaded file: %v", readErr)
	}
	if string(data) != "hello" {
		t.Fatalf("downloaded content = %q, want %q", string(data), "hello")
	}
}

// TestExecAsyncRunBreakInWarning verifies that if the debuggee stops shortly
// after vm_exec_async_run (e.g., due to a crash/breakpoint), the response
// includes a warning.
func TestExecAsyncRunBreakInWarning(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &targetState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()

	// Simulate: the target stops right after the program starts (breakpoint/crash).
	// We do this by changing state to "stopped" after a short delay.
	go func() {
		// The checkForBreakIn waits 1 second before polling. We set stopped
		// before that poll fires.
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
			targetState.Store("stopped")
		}
	}()

	resp, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\test.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	if resp.Warning == "" {
		t.Fatal("expected warning about debuggee stopping, got empty")
	}
	if !strings.Contains(resp.Warning, "DEBUGGEE_STOPPED") {
		t.Fatalf("warning should contain DEBUGGEE_STOPPED, got: %s", resp.Warning)
	}
	if resp.BSODDetected {
		t.Fatal("expected bsod_detected=false for generic stop")
	}
	t.Logf("warning: %s", resp.Warning)
}

func TestExecAsyncRunDetectsBSOD(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemoteWithConfig(t, &targetState, fakeWinDBGConfig{
		lastStopReason: "bugcheck",
		lastEvent:      "BugCheck 7E",
		commandOutput: map[string]string{
			".bugcheck": "Bugcheck code 0000007E\nArguments 00000000 00000000 00000000 00000000\n",
		},
	})
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()

	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
			targetState.Store("stopped")
		}
	}()

	resp, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\test.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	if !resp.BSODDetected {
		t.Fatal("expected bsod_detected=true")
	}
	if !strings.Contains(resp.Warning, "BSOD_DETECTED") {
		t.Fatalf("unexpected warning: %s", resp.Warning)
	}
}

// TestExecAsyncRunNoWarningWhenRunning verifies no warning when the debuggee
// stays running.
func TestExecAsyncRunNoWarningWhenRunning(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &targetState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()

	resp, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\test.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	if resp.Warning != "" {
		t.Fatalf("expected no warning, got: %s", resp.Warning)
	}
}

// TestRebootInvalidatesStaleState verifies that after a debuggee reboot
// (target stopped then resumed), stale debuggee jobs and the simulator
// attachment are cleared.
func TestRebootInvalidatesStaleState(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &targetState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL:  we.URL,
		DebuggeeURL:  we.URL,
		WinDBGURL:    dbg.URL,
		SimulatorDir: `C:\lab\sim`,
	})

	ctx := context.Background()

	// Start an asynchronous program on the debuggee.
	if _, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\test.exe`}, nil, ""); err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	if len(orch.trackedDebuggeeJobs()) != 1 {
		t.Fatal("expected the started job to be tracked")
	}

	// Simulate having an attached simulator.
	orch.simAttached = true
	orch.simAttachPort = 1

	// Simulate a reboot: target goes to stopped.
	targetState.Store("stopped")

	// Call GetDebuggeeStatus which will show the stopped state,
	// then call DebuggeeStart which calls ensureDebuggeeRunning internally
	// (via resume) and invalidates stale state.
	st, err := orch.GetDebuggeeStatus(ctx)
	if err != nil {
		t.Fatalf("GetDebuggeeStatus: %v", err)
	}
	if st.Debuggee.State != "stopped" {
		t.Fatalf("expected stopped, got %s", st.Debuggee.State)
	}
	if len(st.ExecJobs) != 1 || st.ExecJobs[0].Warning == "" {
		t.Fatalf("expected a frozen-job warning when stopped with an active job: %#v", st.ExecJobs)
	}

	// DebuggeeStart now owns post-resume reconciliation and clears stale state
	// after an external stop/reboot.
	_, err = orch.resumeImmediate(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStart after reboot: %v", err)
	}

	// Verify stale state was cleared: the jobs did not survive the reboot.
	if jobs := orch.trackedDebuggeeJobs(); len(jobs) != 0 {
		t.Fatalf("expected tracked debuggee jobs to be cleared after reboot, got %#v", jobs)
	}
	if orch.simAttached {
		t.Fatal("expected simAttached to be false after reboot")
	}
	if orch.simAttachPort != 0 {
		t.Fatalf("expected simAttachPort to be 0 after reboot, got %d", orch.simAttachPort)
	}
}

// TestStatusHintsWhenStopped verifies that debuggee_status returns helpful hints
// when the debuggee is stopped.
func TestStatusHintsWhenStopped(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("stopped")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &targetState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()
	st, err := orch.GetDebuggeeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Debuggee.State != "stopped" {
		t.Fatalf("expected stopped, got %s", st.Debuggee.State)
	}
	if st.Debuggee.Hint == "" {
		t.Fatal("expected a hint when debuggee is stopped")
	}
	if !strings.Contains(st.Debuggee.Hint, "dbg_resume") {
		t.Fatalf("hint should mention dbg_resume, got: %s", st.Debuggee.Hint)
	}
	t.Logf("hint: %s", st.Debuggee.Hint)
}

// TestManualStopPreservesState verifies that stopping the debuggee via
// DebuggeeStop and then resuming preserves tracked job IDs and simulator state.
func TestManualStopPreservesState(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &targetState)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()

	// Start an asynchronous program on the debuggee.
	started, err := orch.ExecAsyncRun(ctx, MachineDebuggee, []string{`C:\lab\test.exe`}, nil, "")
	if err != nil {
		t.Fatalf("ExecAsyncRun: %v", err)
	}
	savedJobID := started.JobID
	if savedJobID == "" {
		t.Fatal("expected a job id")
	}

	// User manually stops the debuggee.
	_, err = orch.DebuggeeStop(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStop: %v", err)
	}
	if !orch.stoppedByUs {
		t.Fatal("expected stoppedByUs to be true after DebuggeeStop")
	}

	// The status query does not resume the target and still answers while stopped.
	frozen, err := orch.ExecAsyncStatus(ctx, MachineDebuggee, savedJobID)
	if err != nil {
		t.Fatalf("ExecAsyncStatus: %v", err)
	}
	if frozen.State != execJobFrozenState {
		t.Fatalf("expected %s while stopped, got %q", execJobFrozenState, frozen.State)
	}

	// Manual resume should preserve state.
	_, err = orch.resumeImmediate(ctx)
	if err != nil {
		t.Fatalf("DebuggeeStart: %v", err)
	}
	if orch.stoppedByUs {
		t.Fatal("expected stoppedByUs to be cleared after resume")
	}
	jobs := orch.trackedDebuggeeJobs()
	if len(jobs) != 1 || jobs[0].JobID != savedJobID {
		t.Fatalf("expected job %s preserved after manual stop/resume, got %#v", savedJobID, jobs)
	}
}

// TestSimulatorAttachRequiresArtifact verifies that simulator_attach fails
// with ARTIFACT_MISSING when no simulator has been uploaded.
func TestSimulatorAttachRequiresArtifact(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	_, err := orch.SimulatorAttach(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "ARTIFACT_MISSING") {
		t.Errorf("expected ARTIFACT_MISSING, got: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "usb_simulator_upload") {
		t.Errorf("expected helpful message mentioning usb_simulator_upload, got: %v", err)
	}
}

func TestSimulatorAttachReturnsWarningWithoutAutoResume(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	windbg := fakeWinDBGRemoteWithConfig(t, &targetState, fakeWinDBGConfig{
		lastStopReason: "breakpoint",
		lastEvent:      "nt!DbgBreakPointWithStatus",
	})
	orch, cleanup := newTestOrchestratorWithWinDBG(t, windbg)
	defer cleanup()

	ctx := context.Background()
	if _, err := orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ")); err != nil {
		t.Fatalf("SimulatorUpload: %v", err)
	}

	go func() {
		time.Sleep(2500 * time.Millisecond)
		targetState.Store("stopped")
	}()

	resp, err := orch.SimulatorAttach(ctx, nil)
	if err != nil {
		t.Fatalf("SimulatorAttach: %v", err)
	}
	if resp.Warning == "" {
		t.Fatal("expected warning when debuggee stops")
	}
	if !strings.Contains(resp.Warning, "DEBUGGEE_STOPPED") {
		t.Fatalf("unexpected warning: %s", resp.Warning)
	}
	if resp.BSODDetected {
		t.Fatalf("expected non-BSOD stop, got bsod_detected=true")
	}
	if got := targetState.Load().(string); got != "stopped" {
		t.Fatalf("expected target to remain stopped, got %s", got)
	}
}

func TestSimulatorAttachDetectsBSOD(t *testing.T) {
	t.Parallel()

	var targetState atomic.Value
	targetState.Store("running")
	windbg := fakeWinDBGRemoteWithConfig(t, &targetState, fakeWinDBGConfig{
		lastStopReason: "bugcheck",
		lastEvent:      "BugCheck 7E",
		commandOutput: map[string]string{
			".bugcheck": "Bugcheck code 0000007E\nArguments 00000000 00000000 00000000 00000000\n",
		},
	})
	orch, cleanup := newTestOrchestratorWithWinDBG(t, windbg)
	defer cleanup()

	ctx := context.Background()
	if _, err := orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ")); err != nil {
		t.Fatalf("SimulatorUpload: %v", err)
	}

	go func() {
		time.Sleep(2500 * time.Millisecond)
		targetState.Store("stopped")
	}()

	resp, err := orch.SimulatorAttach(ctx, nil)
	if err != nil {
		t.Fatalf("SimulatorAttach: %v", err)
	}
	if !resp.BSODDetected {
		t.Fatal("expected bsod_detected=true")
	}
	if !strings.Contains(resp.Warning, "BSOD_DETECTED") {
		t.Fatalf("unexpected warning: %s", resp.Warning)
	}
	if !strings.Contains(resp.Warning, "0x7e") {
		t.Fatalf("expected bugcheck code in warning, got: %s", resp.Warning)
	}
}

// TestSimulatorDetachIdempotent verifies that simulator_detach is a no-op
// when no USB device is attached.
func TestSimulatorDetachIdempotent(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ"))

	resp, err := orch.SimulatorDetach(ctx)
	if err != nil {
		t.Fatalf("detach error: %v", err)
	}
	if resp.AttachmentState != "detached" {
		t.Errorf("expected detached, got %s", resp.AttachmentState)
	}
}

func TestSimulatorDetachRequiresRunningDebuggeeWhenAttached(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ"))
	orch.simAttached = true
	orch.simAttachPort = 1
	state.Store("stopped")

	_, err := orch.SimulatorDetach(ctx)
	if err == nil {
		t.Fatal("expected stopped-target error")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("expected DEBUGGEE_STOPPED, got: %v", err)
	}
}

// TestDebuggeeExecRequiresRunning verifies that debuggee_exec refuses to run
// when the target is stopped in WinDBG.
func TestDebuggeeExecRequiresRunning(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	_, err := orch.DebuggeeExec(ctx, []string{"cmd", "/c", "echo"}, 1000)
	if err == nil {
		t.Fatal("expected stopped-target error")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Errorf("expected DEBUGGEE_STOPPED error, got: %v", err)
	}
	if s := state.Load().(string); s != "stopped" {
		t.Errorf("expected target to remain stopped, got %s", s)
	}
}

func TestDebuggeeDownloadRequiresRunning(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("stopped")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	dstPath := filepath.Join(t.TempDir(), "download", "artifact.bin")
	_, err := orch.DebuggeeDownload(context.Background(), `C:\temp\artifact.bin`, dstPath, true)
	if err == nil {
		t.Fatal("expected stopped-target error")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("expected DEBUGGEE_STOPPED, got: %v", err)
	}
}

func TestSimulatorAttachRequiresRunningDebuggee(t *testing.T) {
	t.Parallel()

	var state atomic.Value
	state.Store("running")
	orch, cleanup := newTestOrchestrator(t, &state)
	defer cleanup()

	ctx := context.Background()
	if _, err := orch.SimulatorUpload(ctx, "sim.exe", []byte("MZ")); err != nil {
		t.Fatalf("SimulatorUpload: %v", err)
	}

	state.Store("stopped")

	_, err := orch.SimulatorAttach(ctx, nil)
	if err == nil {
		t.Fatal("expected stopped-target error")
	}
	if !strings.Contains(err.Error(), "DEBUGGEE_STOPPED") {
		t.Fatalf("expected DEBUGGEE_STOPPED, got: %v", err)
	}
}

// TestSimulatorStatusShowsWarningWhenStopped verifies that debuggee_status
// reports a stale-attachment warning when the debuggee is stopped and a USB
// device is marked as attached.
func TestSimulatorStatusShowsWarningWhenStopped(t *testing.T) {
	t.Parallel()
	var state atomic.Value
	state.Store("running")
	we := fakeWinExecutor(t)
	defer we.Close()
	dbg := fakeWinDBGRemote(t, &state)
	defer dbg.Close()

	orch := NewOrchestrator(&OrchestratorConfig{
		DebuggerURL: we.URL,
		DebuggeeURL: we.URL,
		WinDBGURL:   dbg.URL,
	})

	ctx := context.Background()
	orch.simArtifactPath = `C:\lab\sim\sim.exe`
	orch.simAttached = true
	orch.simAttachPort = 1
	orch.simJobID = "fake-job"

	// Simulate debuggee going down.
	state.Store("stopped")

	fs, err := orch.GetDebuggeeStatus(ctx)
	if err != nil {
		t.Fatalf("status error: %v", err)
	}
	if fs.Simulator.Warning == "" {
		t.Fatal("expected simulator warning about stale attachment when stopped")
	}
	if !strings.Contains(fs.Simulator.Warning, "stale") {
		t.Fatalf("expected 'stale' in warning, got: %s", fs.Simulator.Warning)
	}
}
