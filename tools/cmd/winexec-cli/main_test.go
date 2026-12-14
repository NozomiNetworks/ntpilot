package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTryParseRemotePathSpecDrivePath(t *testing.T) {
	t.Parallel()

	remote, ok := tryParseRemotePathSpec(`192.168.1.108:8000:C:\Users\user\Desktop\file.zip`)
	if !ok {
		t.Fatal("expected remote path spec to parse")
	}
	if remote.Host != "192.168.1.108" || remote.Port != "8000" {
		t.Fatalf("remote = %+v", remote)
	}
	if remote.Path != `C:\Users\user\Desktop\file.zip` {
		t.Fatalf("path = %q", remote.Path)
	}
}

func TestTryParseRemotePathSpecSlashDrivePath(t *testing.T) {
	t.Parallel()

	remote, ok := tryParseRemotePathSpec(`192.168.1.108:8000:/c/users/user/desktop/file.zip`)
	if !ok {
		t.Fatal("expected remote path spec to parse")
	}
	if remote.Path != `C:\users\user\desktop\file.zip` {
		t.Fatalf("path = %q", remote.Path)
	}
}

func TestTryParseRemotePathSpecBackslashDrivePath(t *testing.T) {
	t.Parallel()

	remote, ok := tryParseRemotePathSpec(`192.168.1.108:8000:\c\users\user\desktop\file.zip`)
	if !ok {
		t.Fatal("expected remote path spec to parse")
	}
	if remote.Path != `C:\users\user\desktop\file.zip` {
		t.Fatalf("path = %q", remote.Path)
	}
}

func TestTryParseRemoteAddrSpec(t *testing.T) {
	t.Parallel()

	remote, ok := tryParseRemoteAddrSpec(`debuggee.local:8443`)
	if !ok {
		t.Fatal("expected remote address spec to parse")
	}
	if remote.Path != "" {
		t.Fatalf("path = %q, want empty", remote.Path)
	}
}

func TestRemoteJoin(t *testing.T) {
	t.Parallel()

	if got := remoteJoin(`C:\Temp\`, "payload.exe"); got != `C:\Temp\payload.exe` {
		t.Fatalf("got %q", got)
	}
	if got := remoteJoin(`C:`, "payload.exe"); got != `C:\payload.exe` {
		t.Fatalf("got %q", got)
	}
}

func TestRemoteBase(t *testing.T) {
	t.Parallel()

	if got := remoteBase(`C:\Users\user\Desktop\file.zip`); got != "file.zip" {
		t.Fatalf("got %q", got)
	}
	if got := remoteBase(`C:\`); got != "C" {
		t.Fatalf("got %q", got)
	}
}

func TestResolveLocalDestination(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	if got := resolveLocalDestination(tmp, `C:\Temp\file.txt`); got != filepath.Join(tmp, "file.txt") {
		t.Fatalf("got %q", got)
	}
}

func TestSanitizeRemoteTempBase(t *testing.T) {
	t.Parallel()

	if got := sanitizeRemoteTempBase(`bad:name?.ps1`); got != "bad_name_.ps1" {
		t.Fatalf("got %q", got)
	}
}

func TestDefaultRemotePS1Path(t *testing.T) {
	t.Parallel()

	got := defaultRemotePS1Path(`/tmp/apply-update`)
	if !strings.HasPrefix(got, `C:\Windows\Temp\winexec-cli-`) {
		t.Fatalf("got %q", got)
	}
	if !strings.HasSuffix(got, `-apply-update.ps1`) {
		t.Fatalf("got %q", got)
	}
}

func TestDetachedPowerShellLauncherQuotesArgs(t *testing.T) {
	t.Parallel()

	got := detachedPowerShellLauncher(`C:\Temp\apply.ps1`, []string{`plain`, `it's quoted`})
	for _, want := range []string{
		"Start-Process -FilePath 'powershell.exe'",
		`'C:\Temp\apply.ps1'`,
		`'plain'`,
		`'it''s quoted'`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("launcher missing %q in:\n%s", want, got)
		}
	}
}
