package watchdog

import (
	"encoding/json"
	"testing"
)

func TestPublicConfigRedactsServicePasswords(t *testing.T) {
	cfg := Config{Services: []Service{{
		Name:    "winexecutor",
		Command: []string{`C:\lab\bin\winexecutor.exe`, "-listen", "0.0.0.0:8443", "-basic-user", "nozomi", "-basic-pass", "hunter2"},
	}}}
	normalizeConfig(&cfg)

	data, err := json.Marshal(publicConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if contains := indexOfString(body, "hunter2"); contains >= 0 {
		t.Fatalf("configuration response leaked the service password: %s", body)
	}
	if indexOfString(body, `"-basic-pass","***"`) < 0 {
		t.Fatalf("expected a redacted password flag, got: %s", body)
	}
	if indexOfString(body, "nozomi") < 0 {
		t.Fatalf("redaction also removed the username: %s", body)
	}
	// The caller's own copy must not be rewritten in place.
	if cfg.Services[0].Command[6] != "hunter2" {
		t.Fatal("redaction mutated the live configuration")
	}
}

func indexOfString(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func TestApplyConfigPatchUpdatesServiceFlagsAndAPI(t *testing.T) {
	cfg := Config{Services: []Service{{
		Name:    "winexecutor",
		Command: []string{`C:\lab\bin\winexecutor.exe`, "-listen", "0.0.0.0:8443", "-basic-user", "nozomi", "-basic-pass", "old"},
	}}}
	normalizeConfig(&cfg)
	user, pass, port := "admin", "new", 9443
	watchdogPort := 9444

	patch := configPatch{
		Watchdog:    servicePatch{Port: &watchdogPort},
		WinExecutor: servicePatch{Username: &user, Password: &pass, Port: &port},
	}
	if err := applyConfigPatch(&cfg, patch); err != nil {
		t.Fatalf("applyConfigPatch() error = %v", err)
	}

	command := cfg.Services[0].Command
	if command[2] != "0.0.0.0:9443" || command[4] != "admin" || command[6] != "new" {
		t.Fatalf("patched command = %v", command)
	}
	if cfg.API.ListenAddr != "0.0.0.0:9444" {
		t.Fatalf("management listen = %q", cfg.API.ListenAddr)
	}
}

func TestApplyConfigPatchRejectsInvalidValues(t *testing.T) {
	blank, zero := "", 0
	unknown := "nobody"
	cases := map[string]configPatch{
		"empty watchdog user":    {Watchdog: servicePatch{Username: &blank}},
		"empty watchdog pass":    {Watchdog: servicePatch{Password: &blank}},
		"watchdog port zero":     {Watchdog: servicePatch{Port: &zero}},
		"unconfigured service":   {WinDBGRemote: servicePatch{Username: &unknown}},
		"service port zero":      {WinExecutor: servicePatch{Port: &zero}},
		"empty service password": {WinExecutor: servicePatch{Password: &blank}},
	}
	for name, patch := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := Config{Services: []Service{{
				Name:    "winexecutor",
				Command: []string{`C:\lab\bin\winexecutor.exe`, "-listen", "0.0.0.0:8443", "-basic-pass", "old"},
			}}}
			normalizeConfig(&cfg)
			if err := applyConfigPatch(&cfg, patch); err == nil {
				t.Fatal("applyConfigPatch() accepted an invalid patch")
			}
		})
	}
}
