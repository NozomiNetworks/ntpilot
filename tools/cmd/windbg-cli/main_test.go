package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

func TestTryParseRemoteAddrSpec(t *testing.T) {
	tests := []struct {
		input    string
		wantHost string
		wantPort string
		wantSch  string
		wantOK   bool
	}{
		{"192.168.1.108:5006", "192.168.1.108", "5006", "https", true},
		{"https://192.168.1.108:5006", "192.168.1.108", "5006", "https", true},
		{"http://127.0.0.1:8080", "127.0.0.1", "8080", "http", true},
		{"debuggee.local:5006", "debuggee.local", "5006", "https", true},
		{"192.168.1.108:notaport", "", "", "", false},
		{"invalid", "", "", "", false},
	}

	for _, tc := range tests {
		got, ok := tryParseRemoteAddrSpec(tc.input)
		if ok != tc.wantOK {
			t.Errorf("tryParseRemoteAddrSpec(%q) ok = %v, want %v", tc.input, ok, tc.wantOK)
			continue
		}
		if ok {
			if got.Host != tc.wantHost || got.Port != tc.wantPort || got.Scheme != tc.wantSch {
				t.Errorf("tryParseRemoteAddrSpec(%q) = %+v, want Host=%s Port=%s Scheme=%s", tc.input, got, tc.wantHost, tc.wantPort, tc.wantSch)
			}
		}
	}
}

func TestParseTargetAndCommand(t *testing.T) {
	tests := []struct {
		args       []string
		defaultEp  string
		wantRemote string
		wantCmd    string
		wantSubLen int
		wantErr    bool
	}{
		{[]string{"192.168.1.108:5006", "status"}, "", "192.168.1.108:5006", "status", 0, false},
		{[]string{"status", "192.168.1.108:5006"}, "", "192.168.1.108:5006", "status", 0, false},
		{[]string{"192.168.1.108:5006", "run", "k"}, "", "192.168.1.108:5006", "run", 1, false},
		{[]string{"run", "192.168.1.108:5006", "!analyze", "-v"}, "", "192.168.1.108:5006", "run", 2, false},
		{[]string{"step", "192.168.1.108:5006", "pt"}, "", "192.168.1.108:5006", "step", 1, false},
		{[]string{"status"}, "10.0.0.1:5006", "10.0.0.1:5006", "status", 0, false},
		{[]string{"run", "k"}, "10.0.0.1:5006", "10.0.0.1:5006", "run", 1, false},
		{[]string{"step", "pt"}, "10.0.0.1:5006", "10.0.0.1:5006", "step", 1, false},
		{[]string{"192.168.1.108:5006", "status"}, "10.0.0.1:5006", "192.168.1.108:5006", "status", 0, false},
		{[]string{"192.168.1.108:5006"}, "", "", "", 0, true},
		{[]string{"status"}, "", "", "", 0, true},
	}

	for _, tc := range tests {
		rem, cmd, sub, err := parseTargetAndCommand(tc.args, tc.defaultEp)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseTargetAndCommand(%v, %q) err = %v, wantErr %v", tc.args, tc.defaultEp, err, tc.wantErr)
			continue
		}
		if !tc.wantErr {
			if rem != tc.wantRemote || cmd != tc.wantCmd || len(sub) != tc.wantSubLen {
				t.Errorf("parseTargetAndCommand(%v, %q) = (%q, %q, len=%d), want (%q, %q, len=%d)", tc.args, tc.defaultEp, rem, cmd, len(sub), tc.wantRemote, tc.wantCmd, tc.wantSubLen)
			}
		}
	}
}

func TestRunCommandsEndToEnd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "testuser" || pass != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/target/status":
			httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{
				SessionState: "attached",
				TargetState:  "stopped",
			})
		case "/target/resume":
			httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{
				SessionState: "attached",
				TargetState:  "running",
			})
		case "/target/interrupt":
			httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{
				SessionState:   "attached",
				TargetState:    "stopped",
				LastStopReason: "user break",
			})
		case "/step":
			var req mcp.CommandReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := fmt.Sprintf("stepped %s", req.Command)
			httpjson.Write(w, http.StatusOK, mcp.CommandResp{
				Output:            out,
				TargetStateBefore: "stopped",
				TargetStateAfter:  "stopped",
			})
		case "/command":
			var req mcp.CommandReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := fmt.Sprintf("executed %s", req.Command)
			httpjson.Write(w, http.StatusOK, mcp.CommandResp{
				Output:            out,
				TargetStateBefore: "stopped",
				TargetStateAfter:  "stopped",
			})
		case "/health":
			httpjson.Write(w, http.StatusOK, mcp.HealthResp{
				UptimeSeconds: 12.5,
				StartedAt:     time.Now().Format(time.RFC3339),
				GOOS:          "linux",
				GOArch:        "amd64",
				SessionState:  "attached",
				TargetState:   "stopped",
			})
		case "/reset", "/attach", "/detach":
			httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{
				SessionState: "attached",
				TargetState:  "stopped",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantOutput string
	}{
		{
			name:       "status command",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "status"},
			wantCode:   0,
			wantOutput: "session: attached\ntarget:  stopped\n",
		},
		{
			name:       "status inverted order",
			args:       []string{"-user", "testuser", "-pass", "secret", "status", srv.URL},
			wantCode:   0,
			wantOutput: "session: attached\ntarget:  stopped\n",
		},
		{
			name:       "resume command",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "resume"},
			wantCode:   0,
			wantOutput: "session: attached\ntarget:  running\n",
		},
		{
			name:       "stop command",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "stop"},
			wantCode:   0,
			wantOutput: "session: attached\ntarget:  stopped\nreason:  user break\n",
		},
		{
			name:       "step command default p",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "step"},
			wantCode:   0,
			wantOutput: "stepped p\n",
		},
		{
			name:       "step command pt",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "step", "pt"},
			wantCode:   0,
			wantOutput: "stepped pt\n",
		},
		{
			name:       "run command k",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "run", "k"},
			wantCode:   0,
			wantOutput: "executed k\n",
		},
		{
			name:       "health command",
			args:       []string{"-user", "testuser", "-pass", "secret", srv.URL, "health"},
			wantCode:   0,
			wantOutput: "uptime:  12.5s",
		},
		{
			name:       "status via endpoint flag",
			args:       []string{"-endpoint", srv.URL, "-user", "testuser", "-pass", "secret", "status"},
			wantCode:   0,
			wantOutput: "session: attached\ntarget:  stopped\n",
		},
		{
			name:       "run via host flag",
			args:       []string{"-host", srv.URL, "-user", "testuser", "-pass", "secret", "run", "k"},
			wantCode:   0,
			wantOutput: "executed k\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("run(%v) code = %d, want %d\nstderr: %s", tc.args, code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantOutput) {
				t.Errorf("run(%v) stdout = %q, want substring %q", tc.args, stdout.String(), tc.wantOutput)
			}
		})
	}
}
