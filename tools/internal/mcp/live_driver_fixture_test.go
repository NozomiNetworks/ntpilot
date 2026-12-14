package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const liveDriverINFEnv = "NTPILOT_LIVE_DRIVER_INF"

func liveDriverStagingDir(t *testing.T, orch *Orchestrator, label string) string {
	t.Helper()
	guestDir := fmt.Sprintf(`C:\lab\ntpilot-%s-%d`, label, time.Now().UnixNano())
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err := orch.DebuggeeExec(cleanupCtx, []string{
			"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"$ErrorActionPreference='Stop'; if (Test-Path -LiteralPath '" + guestDir + "') { Remove-Item -LiteralPath '" + guestDir + "' -Recurse -Force }",
		}, 60000)
		if err != nil {
			t.Errorf("remove temporary driver staging directory %s: %v", guestDir, err)
		}
	})
	return guestDir
}

func configuredLiveDriverINF(t *testing.T) string {
	t.Helper()
	configured := strings.TrimSpace(os.Getenv(liveDriverINFEnv))
	if configured == "" {
		return ""
	}
	path := configured
	if !filepath.IsAbs(path) {
		path = filepath.Join(moduleRoot(t), path)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("%s: resolve host-local INF %q: %v", liveDriverINFEnv, configured, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s must name a readable host-local .inf file (%q): %v", liveDriverINFEnv, path, err)
	}
	if info.IsDir() || !strings.EqualFold(filepath.Ext(path), ".inf") {
		t.Fatalf("%s must name a host-local .inf file, got %q", liveDriverINFEnv, path)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("%s INF is not readable (%q): %v", liveDriverINFEnv, path, err)
	}
	_ = file.Close()
	return path
}

// liveDriverPackageINF returns the explicitly configured host package when
// present. Otherwise it exports the lab's installed USB/IP package to a
// temporary guest directory and downloads the complete package to t.TempDir.
func liveDriverPackageINF(t *testing.T, orch *Orchestrator, ctx context.Context) string {
	t.Helper()

	if path := configuredLiveDriverINF(t); path != "" {
		return path
	}

	drivers, err := orch.PnpListDrivers(ctx)
	if err != nil {
		t.Fatalf("discover installed USB/IP driver package: %v", err)
	}
	var candidates []DebuggeeDriverInfo
	for _, driver := range drivers {
		if strings.Contains(strings.ToLower(driver.ProviderName), "usbip-win2") &&
			strings.EqualFold(driver.OriginalName, "usbip2_filter.inf") {
			candidates = append(candidates, driver)
		}
	}
	if len(candidates) == 0 {
		t.Fatalf("no installed USB/IP package was found (expected provider USBIP-WIN2 and original INF usbip2_filter.inf); install that lab package or set %s to a host-local package INF", liveDriverINFEnv)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return strings.ToLower(candidates[i].PublishedName) < strings.ToLower(candidates[j].PublishedName)
	})
	selected := candidates[0]

	// Cleanup is registered before export so partial failures still remove only
	// this test-owned staging directory.
	guestDir := liveDriverStagingDir(t, orch, "driver-fixture")

	createScript := "New-Item -ItemType Directory -Path '" + guestDir + "' -Force | Out-Null"
	if _, err := orch.DebuggeeExec(ctx, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", createScript}, 60000); err != nil {
		t.Fatalf("create temporary driver fixture directory %s: %v", guestDir, err)
	}
	if _, err := orch.DebuggeeExec(ctx, []string{"pnputil.exe", "/export-driver", selected.PublishedName, guestDir}, 120000); err != nil {
		t.Fatalf("export installed USB/IP package %s (%s): %v", selected.PublishedName, selected.OriginalName, err)
	}
	listScript := "$ErrorActionPreference='Stop'; Get-ChildItem -LiteralPath '" + guestDir + "' -File -Recurse | ForEach-Object { $_.FullName }"
	listed, err := orch.DebuggeeExec(ctx, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", listScript}, 60000)
	if err != nil {
		t.Fatalf("list exported USB/IP package files: %v", err)
	}
	remoteFiles := strings.FieldsFunc(listed.Stdout, func(r rune) bool { return r == '\r' || r == '\n' })
	if len(remoteFiles) == 0 {
		t.Fatalf("exported USB/IP package %s (%s) contains no files", selected.PublishedName, selected.OriginalName)
	}

	localRoot := t.TempDir()
	var infPath string
	for _, remote := range remoteFiles {
		remote = strings.TrimSpace(remote)
		if remote == "" {
			continue
		}
		prefix := strings.TrimRight(guestDir, `\`) + `\`
		if !strings.HasPrefix(strings.ToLower(remote), strings.ToLower(prefix)) {
			t.Fatalf("exported package listed a path outside its staging directory: %q", remote)
		}
		rel := remote[len(prefix):]
		local := filepath.Join(localRoot, filepath.FromSlash(strings.ReplaceAll(rel, `\`, "/")))
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			t.Fatalf("create local package directory: %v", err)
		}
		if _, err := orch.DebuggeeDownload(ctx, remote, local, true); err != nil {
			t.Fatalf("download exported package file %s: %v", remote, err)
		}
		if strings.EqualFold(filepath.Base(local), selected.OriginalName) {
			infPath = local
		}
	}
	if infPath == "" {
		t.Fatalf("exported USB/IP package %s (%s) did not contain its original INF", selected.PublishedName, selected.OriginalName)
	}
	return infPath
}
