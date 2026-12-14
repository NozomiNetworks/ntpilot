package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

func TestVMListUsesMCPConfigAndManagerCredentials(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		if r.Method != http.MethodGet || r.URL.Path != "/api/vms" {
			t.Errorf("request = %s %s, want GET /api/vms", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":true,"vms":[{"name":"lab-debugger","role":"debugger","status":"RUNNING","ip":"10.0.0.10"}]}`)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", writeConfig(t, server.URL), "vm", "list"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	for _, want := range []string{"NAME", "lab-debugger", "RUNNING", "10.0.0.10"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output missing %q:\n%s", want, stdout.String())
		}
	}
}

// TestVMListMarksConfiguredDebuggerAndDebuggee verifies `vm list` marks the
// machines selected in the config with (*) — and only those.
func TestVMListMarksConfiguredDebuggerAndDebuggee(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":true,"vms":[`+
			`{"name":"lab-debugger","role":"debugger","status":"RUNNING","ip":"10.0.0.10"},`+
			`{"name":"lab-debuggee","role":"debuggee","status":"RUNNING","ip":"10.0.0.11"},`+
			`{"name":"other-vm","role":"debuggee","status":"STOPPED","ip":""}]}`)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", writeConfig(t, server.URL), "vm", "list"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"lab-debugger (*)", "lab-debuggee (*)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "other-vm (*)") {
		t.Errorf("unconfigured VM should not be marked:\n%s", out)
	}
}

func TestVMStartResolvesConfiguredAlias(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		if r.Method != http.MethodPost || r.URL.Path != "/api/vms/lab-debuggee/start" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"success":true}`)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", writeConfig(t, server.URL), "vm", "start", "debuggee"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	if got := stdout.String(); got != "start requested for lab-debuggee\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestVMSnapshotListCreateAndProtectedDelete(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/vms/lab-debugger/snapshots":
			fmt.Fprint(w, `{"success":true,"snapshots":[{"id":"1","tag":"clean-debugger","vmSize":"2 GiB","date":"2026-09-17 08:00:00","vmClock":"00:01:00.000"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/vms/lab-debugger/snapshots":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["snapshot"] != "before-test" {
				t.Errorf("create body = %#v, err = %v", body, err)
			}
			fmt.Fprint(w, `{"success":true}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/vms/lab-debugger/snapshots/clean-debugger":
			fmt.Fprint(w, `{"success":true}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	configPath := writeConfig(t, server.URL)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", configPath, "vm", "snapshot", "list", "debugger"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "clean-debugger") || !strings.Contains(stdout.String(), "yes") {
		t.Fatalf("list code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-config", configPath, "vm", "snapshot", "create", "debugger", "before-test"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "snapshot before-test created") {
		t.Fatalf("create code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-config", configPath, "vm", "snapshot", "delete", "debugger", "clean-debugger"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "pass -force") {
		t.Fatalf("protected delete code = %d, stderr = %q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-config", configPath, "vm", "snapshot", "delete", "-force", "debugger", "clean-debugger"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "snapshot clean-debugger deleted") {
		t.Fatalf("forced delete code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	deleteCount := 0
	for _, request := range requests {
		if strings.HasPrefix(request, "DELETE ") {
			deleteCount++
		}
	}
	if deleteCount != 1 {
		t.Fatalf("DELETE requests = %d, all requests = %v", deleteCount, requests)
	}
}

func TestExecUsesManagerServiceProxyAndReturnsGuestExitCode(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		switch r.URL.Path {
		case "/api/vms/lab-debugger/services/windbgremote/target/status":
			httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{SessionState: "attached", TargetState: "running"})
		case "/api/vms/lab-debuggee/services/winexecutor/process/run":
			httpjson.Write(w, http.StatusOK, mcp.JobStatus{JobID: "job-1", State: "running"})
		case "/api/vms/lab-debuggee/services/winexecutor/process/status/job-1":
			exitCode := 7
			httpjson.Write(w, http.StatusOK, mcp.JobStatus{
				JobID: "job-1", State: "exited", ExitCode: &exitCode,
				Stdout: "partial output\r\n", Stderr: "command failed\r\n",
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"-config", writeConfig(t, server.URL), "exec", "debuggee", "cmd.exe", "/c", "exit", "7",
	}, &stdout, &stderr)
	if code != 7 {
		t.Fatalf("code = %d, want 7; stderr = %s", code, stderr.String())
	}
	if stdout.String() != "partial output" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if stderr.String() != "command failed" {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestExecAsyncRunStatusAndKillAcrossInvocations(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	stopped := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		base := "/api/vms/lab-debugger/services/winexecutor"
		switch r.URL.Path {
		case base + "/process/run":
			if r.Method != http.MethodPost {
				t.Errorf("run method = %s", r.Method)
			}
			var request mcp.ProcessRunReq
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode run request: %v", err)
			}
			if request.Cwd != `C:\work` || request.Env["MODE"] != "test" || len(request.Command) != 2 {
				t.Errorf("run request = %+v", request)
			}
			httpjson.Write(w, http.StatusOK, mcp.JobStatus{JobID: "job-42", State: "running"})
		case base + "/process/status/job-42":
			mu.Lock()
			isStopped := stopped
			mu.Unlock()
			if isStopped {
				exitCode := -1
				httpjson.Write(w, http.StatusOK, mcp.JobStatus{JobID: "job-42", State: "killed", ExitCode: &exitCode, Stdout: "ready\n"})
			} else {
				httpjson.Write(w, http.StatusOK, mcp.JobStatus{JobID: "job-42", State: "running", Stdout: "ready\n"})
			}
		case base + "/process/stop/job-42":
			mu.Lock()
			stopped = true
			mu.Unlock()
			exitCode := -1
			httpjson.Write(w, http.StatusOK, mcp.JobStatus{JobID: "job-42", State: "killed", ExitCode: &exitCode})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	configPath := writeConfig(t, server.URL)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"-config", configPath, "exec", "async", "run", "-cwd", `C:\work`, "-env", "MODE=test",
		"debugger", "worker.exe", "--serve",
	}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "job_id: job-42") {
		t.Fatalf("run code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-config", configPath, "exec", "async", "status", "debugger", "job-42"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "state:  running") || !strings.Contains(stdout.String(), "ready") {
		t.Fatalf("status code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-config", configPath, "exec", "async", "kill", "debugger", "job-42"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "state:  killed") {
		t.Fatalf("kill code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

func TestDBGStatusUsesConfiguredDebuggerProxy(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		if r.URL.Path != "/api/vms/lab-debugger/services/windbgremote/target/status" {
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		httpjson.Write(w, http.StatusOK, mcp.DebuggerStatus{
			SessionState: "attached", TargetState: "stopped", LastStopReason: "breakpoint",
		})
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", writeConfig(t, server.URL), "dbg", "status"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	for _, want := range []string{"target: stopped", "reason: breakpoint", "hint:"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout missing %q: %q", want, stdout.String())
		}
	}
}

func TestUSBSubcommandIsNotAvailable(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-config", writeConfig(t, server.URL), "usb", "status"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), `unknown subcommand "usb"`) {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
}

func TestConfigIsRequired(t *testing.T) {
	t.Setenv("MCP_CONFIG", "")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"vm", "list"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "-config or MCP_CONFIG is required") {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
}

func writeConfig(t *testing.T, managerURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "live.yaml")
	contents := fmt.Sprintf(`vm_manager:
  url: %q
  username: manager-user
  password: manager-pass
  verify_ssl: false
  debugger_vm: lab-debugger
  debuggee_vm: lab-debuggee
  debugger_snapshot: clean-debugger
  debuggee_snapshot: clean-debuggee
`, managerURL)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func assertBasicAuth(t *testing.T, r *http.Request) {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != "manager-user" || pass != "manager-pass" {
		t.Errorf("basic auth = (%q, %q, %v)", user, pass, ok)
	}
}

func TestVMScreenshotWritesPNGAndForwardsOptions(t *testing.T) {
	t.Parallel()
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x7f}
	var mu sync.Mutex
	var path, query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertBasicAuth(t, r)
		mu.Lock()
		path, query = r.URL.Path, r.URL.RawQuery
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("X-Screenshot-Width", "240")
		w.Header().Set("X-Screenshot-Height", "135")
		_, _ = w.Write(png)
	}))
	defer server.Close()

	out := filepath.Join(t.TempDir(), "shot.png")
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"-config", writeConfig(t, server.URL),
		"vm", "screenshot", "-o", out, "-scale", "0.25", "-compress-level", "3", "debuggee",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	if path != "/api/vms/lab-debuggee/screenshot" {
		t.Fatalf("path = %q", path)
	}
	// Only the two flags the caller set are forwarded; max_width keeps the
	// portal default.
	if !strings.Contains(query, "scale=0.25") || !strings.Contains(query, "compress_level=3") || strings.Contains(query, "max_width") {
		t.Fatalf("query = %q", query)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read screenshot: %v", err)
	}
	if !bytes.Equal(data, png) {
		t.Fatalf("file bytes = %v, want %v", data, png)
	}
	if !strings.Contains(stdout.String(), "240x135") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}
