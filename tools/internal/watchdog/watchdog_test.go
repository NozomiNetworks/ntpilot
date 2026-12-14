package watchdog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReloadIfChangedUsesNewServiceCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watchdog.yaml")
	write := func(port string) {
		t.Helper()
		content := "check_interval_sec: 1\nservices:\n  - name: winexecutor\n    command: [winexecutor, -listen, '0.0.0.0:" + port + "']\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("8443")
	w, err := NewFromFile(path)
	if err != nil {
		t.Fatal(err)
	}

	write("9443")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	w.reloadIfChanged()

	if got := w.cfg.Services[0].Command[2]; got != "0.0.0.0:9443" {
		t.Fatalf("reloaded listen address = %q", got)
	}
}
