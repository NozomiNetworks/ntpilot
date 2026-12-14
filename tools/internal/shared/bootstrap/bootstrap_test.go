package bootstrap

import "testing"

func TestResolveBasicAuthDefaults(t *testing.T) {
	t.Parallel()

	auth, err := ResolveBasicAuth("", "")
	if err != nil {
		t.Fatalf("ResolveBasicAuth() error = %v", err)
	}
	if auth.User != "nozomi" {
		t.Fatalf("user = %q, want nozomi", auth.User)
	}
	if len(auth.Pass) != 32 {
		t.Fatalf("password len = %d, want 32", len(auth.Pass))
	}
}

func TestBuildTLSConfigGeneratesCertificate(t *testing.T) {
	t.Parallel()

	cfg, err := BuildTLSConfig("", "")
	if err != nil {
		t.Fatalf("BuildTLSConfig() error = %v", err)
	}
	if cfg == nil || len(cfg.Certificates) != 1 {
		t.Fatal("expected one generated certificate")
	}
}
