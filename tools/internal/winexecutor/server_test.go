package winexecutor

import (
	"strings"
	"testing"
)

func TestNewServerGeneratesDefaults(t *testing.T) {
	t.Parallel()

	storageRoot := t.TempDir()
	server, err := NewServer(Config{
		ListenAddr:          "127.0.0.1:0",
		StorageRoot:         storageRoot,
		JobOutputLimitBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}

	user, pass := server.BasicCredentials()
	if user != "nozomi" {
		t.Fatalf("user = %q, want %q", user, "nozomi")
	}
	if len(pass) != 32 {
		t.Fatalf("password len = %d, want 32", len(pass))
	}
	if server.httpServer.TLSConfig == nil || len(server.httpServer.TLSConfig.Certificates) != 1 {
		t.Fatal("expected generated TLS certificate")
	}
}

func TestNewServerGeneratesPasswordForProvidedUser(t *testing.T) {
	t.Parallel()

	server, err := NewServer(Config{
		ListenAddr:          "127.0.0.1:0",
		StorageRoot:         t.TempDir(),
		BasicUser:           "alice",
		JobOutputLimitBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}

	user, pass := server.BasicCredentials()
	if user != "alice" {
		t.Fatalf("user = %q, want %q", user, "alice")
	}
	if len(pass) != 32 {
		t.Fatalf("password len = %d, want 32", len(pass))
	}
}

func TestNewServerRejectsPasswordWithoutUser(t *testing.T) {
	t.Parallel()

	_, err := NewServer(Config{
		ListenAddr:          "127.0.0.1:0",
		StorageRoot:         t.TempDir(),
		BasicPass:           "secret",
		JobOutputLimitBytes: 1024,
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "basic-user is required") {
		t.Fatalf("unexpected error: %v", err)
	}
}
