package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// recordingServer answers every portal call with success and records the
// method+path of each request so tests can assert the right endpoint was hit.
func recordingServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/vms" {
			_, _ = w.Write([]byte(`{"success":true,"vms":[{"name":"win10-debugger","role":"debugger","status":"RUNNING","ip":"192.168.100.100"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"ok"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func testClient(t *testing.T, url string) *Client {
	t.Helper()
	c, err := NewClient(Config{
		URL:              url,
		Username:         "u",
		Password:         "p",
		DebuggerVM:       "win10-debugger",
		DebuggeeVM:       "win10-debuggee",
		DebuggerSnapshot: "clean-debugger",
		DebuggeeSnapshot: "clean-debuggee",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestClientLifecycleEndpoints(t *testing.T) {
	srv, seen := recordingServer(t)
	c := testClient(t, srv.URL)
	ctx := context.Background()

	if err := c.ResetVM(ctx, "win10-debuggee"); err != nil {
		t.Fatalf("ResetVM: %v", err)
	}
	if err := c.StartVM(ctx, "win10-debugger"); err != nil {
		t.Fatalf("StartVM: %v", err)
	}
	if err := c.StopVM(ctx, "win10-debugger"); err != nil {
		t.Fatalf("StopVM: %v", err)
	}
	if err := c.RestoreSnapshot(ctx, "win10-debugger", "clean-00"); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}

	want := []string{
		"POST /api/vms/win10-debuggee/reset",
		"POST /api/vms/win10-debugger/start",
		"POST /api/vms/win10-debugger/stop",
		"POST /api/vms/win10-debugger/snapshots/clean-00/restore",
	}
	if len(*seen) != len(want) {
		t.Fatalf("recorded %v, want %v", *seen, want)
	}
	for i, w := range want {
		if (*seen)[i] != w {
			t.Errorf("request %d = %q, want %q", i, (*seen)[i], w)
		}
	}
}

func TestValidateConfiguredSnapshots(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "win10-debugger") {
			_, _ = w.Write([]byte(`{"success":true,"snapshots":[{"id":"1","tag":"clean-debugger"}]}`))
		} else {
			_, _ = w.Write([]byte(`{"success":true,"snapshots":[{"id":"1","tag":"clean-debuggee"}]}`))
		}
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if err := c.ValidateConfiguredSnapshots(context.Background()); err != nil {
		t.Fatalf("ValidateConfiguredSnapshots: %v", err)
	}
}

func TestValidateConfiguredSnapshotsRejectsMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"snapshots":[]}`))
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	if err := c.ValidateConfiguredSnapshots(context.Background()); err == nil {
		t.Fatal("expected missing configured snapshot error")
	}
}

func TestClientErrorEnvelopeSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"success":false,"error":"vm-manager exploded"}`))
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)

	err := c.ResetVM(context.Background(), "win10-debuggee")
	if err == nil {
		t.Fatal("expected error from success:false response")
	}
	if !strings.Contains(err.Error(), "vm-manager exploded") {
		t.Errorf("error should carry the portal message, got: %v", err)
	}
}

func TestClientUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // now nothing is listening

	c := testClient(t, url)
	if err := c.ResetVM(context.Background(), "win10-debuggee"); err == nil {
		t.Fatal("expected error when portal is unreachable")
	}
}

func TestRestoreSnapshotRequiresName(t *testing.T) {
	srv, seen := recordingServer(t)
	c := testClient(t, srv.URL)
	if err := c.RestoreSnapshot(context.Background(), "win10-debugger", "  "); err == nil {
		t.Fatal("expected error for blank snapshot name")
	}
	if len(*seen) != 0 {
		t.Errorf("no HTTP call should be made for a blank snapshot; saw %v", *seen)
	}
}

func TestSnapshotEndpoints(t *testing.T) {
	var seen []string
	var createBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"success":true,"snapshots":[{"id":"2","tag":"before-test","vmSize":"1.5 GiB","date":"2026-09-17 09:00:00","vmClock":"00:03:12.000"}]}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/vms/win10-debugger/snapshots" {
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
			if err := json.NewDecoder(r.Body).Decode(&createBody); err != nil {
				t.Errorf("decode create body: %v", err)
			}
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"ok"}`))
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	ctx := context.Background()

	snapshots, err := c.ListSnapshots(ctx, "win10-debugger")
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if len(snapshots) != 1 || snapshots[0].Tag != "before-test" || snapshots[0].VMSize != "1.5 GiB" {
		t.Fatalf("snapshots = %#v", snapshots)
	}
	if err := c.CreateSnapshot(ctx, "win10-debugger", "new-snapshot"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if createBody["snapshot"] != "new-snapshot" {
		t.Fatalf("create body = %#v", createBody)
	}
	if err := c.RestoreSnapshot(ctx, "win10-debugger", "new-snapshot"); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	if err := c.DeleteSnapshot(ctx, "win10-debugger", "new-snapshot"); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}

	want := []string{
		"GET /api/vms/win10-debugger/snapshots",
		"POST /api/vms/win10-debugger/snapshots",
		"POST /api/vms/win10-debugger/snapshots/new-snapshot/restore",
		"DELETE /api/vms/win10-debugger/snapshots/new-snapshot",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests = %v, want %v", seen, want)
	}
}

func TestSnapshotNamesValidatedBeforeRequest(t *testing.T) {
	srv, seen := recordingServer(t)
	c := testClient(t, srv.URL)
	for _, call := range []struct {
		name string
		fn   func() error
	}{
		{"create", func() error { return c.CreateSnapshot(context.Background(), "vm", "bad/name") }},
		{"restore", func() error { return c.RestoreSnapshot(context.Background(), "vm", "bad name") }},
		{"delete", func() error { return c.DeleteSnapshot(context.Background(), "vm", "") }},
	} {
		t.Run(call.name, func(t *testing.T) {
			if err := call.fn(); err == nil || !strings.Contains(err.Error(), "invalid snapshot name") {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if len(*seen) != 0 {
		t.Fatalf("invalid names made HTTP requests: %v", *seen)
	}
}

func TestListVMsParses(t *testing.T) {
	srv, _ := recordingServer(t)
	c := testClient(t, srv.URL)
	vms, err := c.ListVMs(context.Background())
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(vms) != 1 || vms[0].Name != "win10-debugger" || vms[0].Status != "RUNNING" {
		t.Fatalf("unexpected vm list: %#v", vms)
	}
}

func TestConfigValidate(t *testing.T) {
	base := Config{URL: "https://x:8443", Username: "u", Password: "p", DebuggerVM: "d", DebuggeeVM: "e", DebuggerSnapshot: "ds", DebuggeeSnapshot: "es"}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"no url", func(c *Config) { c.URL = "" }, "vm_manager.url is required"},
		{"no user", func(c *Config) { c.Username = "" }, "vm_manager.username is required"},
		{"no pass", func(c *Config) { c.Password = "" }, "vm_manager.password is required"},
		{"no debugger vm", func(c *Config) { c.DebuggerVM = "" }, "vm_manager.debugger_vm is required"},
		{"no debuggee vm", func(c *Config) { c.DebuggeeVM = "" }, "vm_manager.debuggee_vm is required"},
		{"no debugger snapshot", func(c *Config) { c.DebuggerSnapshot = "" }, "vm_manager.debugger_snapshot is required"},
		{"no debuggee snapshot", func(c *Config) { c.DebuggeeSnapshot = "" }, "vm_manager.debuggee_snapshot is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestClientScreenshot(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	var mu sync.Mutex
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path, query = r.URL.Path, r.URL.RawQuery
		mu.Unlock()
		if r.URL.Path == "/api/vms/lab-debuggee/screenshot" {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("X-Screenshot-Width", "960")
			w.Header().Set("X-Screenshot-Height", "540")
			_, _ = w.Write(png)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"success":false,"error":"VM 'missing' is not running or its VNC port is unknown.","code":"VM_NOT_RUNNING"}`))
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	ctx := context.Background()

	// Unset options must not be sent, so the portal's own defaults apply.
	shot, err := c.Screenshot(ctx, "lab-debuggee", ScreenshotOptions{})
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if query != "" {
		t.Errorf("unset options sent query %q, want none", query)
	}
	if !bytes.Equal(shot.PNG, png) || shot.Width != 960 || shot.Height != 540 || shot.VM != "lab-debuggee" {
		t.Fatalf("screenshot = %+v", shot)
	}

	scale, maxWidth, compressLevel := 0.25, 640, 1
	if _, err := c.Screenshot(ctx, "lab-debuggee", ScreenshotOptions{
		Scale: &scale, MaxWidth: &maxWidth, CompressLevel: &compressLevel,
	}); err != nil {
		t.Fatalf("Screenshot with options: %v", err)
	}
	if want := "compress_level=1&max_width=640&scale=0.25"; query != want {
		t.Errorf("query = %q, want %q", query, want)
	}

	_, err = c.Screenshot(ctx, "missing", ScreenshotOptions{})
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("error = %v, want the portal message", err)
	}
	if path != "/api/vms/missing/screenshot" {
		t.Errorf("path = %q", path)
	}
}
