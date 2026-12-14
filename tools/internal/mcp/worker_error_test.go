package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDebuggerWorkerFailureIsNotRejectionOrReplay(t *testing.T) {
	for _, code := range []string{"WORKER_UNRESPONSIVE", "COMMAND_FAILED"} {
		t.Run(code, func(t *testing.T) {
			var commands, steps atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/target/status":
					writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"session_state": "attached", "target_state": "stopped"}})
				case "/command":
					commands.Add(1)
					writeJSON(w, map[string]any{"ok": false, "error": map[string]any{"code": code, "message": "worker failure"}})
				case "/step":
					steps.Add(1)
				}
			}))
			defer server.Close()
			orch := NewOrchestrator(&OrchestratorConfig{})
			orch.WinDBG = NewHTTPClient(server.URL, "u", "p", false)
			_, err := orch.DebuggerCmd(context.Background(), "r", 20)
			if err == nil || !strings.Contains(err.Error(), code) || strings.Contains(err.Error(), "REJECTED") {
				t.Fatalf("classification: %v", err)
			}
			if commands.Load() != 1 || steps.Load() != 0 {
				t.Fatalf("replayed unknown-outcome command: commands=%d steps=%d", commands.Load(), steps.Load())
			}
		})
	}
}
