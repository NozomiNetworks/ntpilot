//go:build windows

package watchdog

import (
	"fmt"
	"net"
	"os/exec"
)

func syncServiceFirewall(svc Service) error {
	rule := ""
	switch svc.Name {
	case "winexecutor":
		rule = "NTPilot-WinExecutor"
	case "windbgremote":
		rule = "NTPilot-WinDBGRemote"
	default:
		return nil
	}
	listen := commandFlag(svc.Command, "-listen")
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return fmt.Errorf("invalid -listen address %q", listen)
	}
	// The name must match the installers', or a port change would add a second
	// rule and leave the installer's own rule holding the previous port open.
	// Deleting an absent rule is harmless. Recreating the installer-owned rule
	// keeps a live port change reachable as soon as the service restarts.
	_ = exec.Command("netsh.exe", "advfirewall", "firewall", "delete", "rule", "name="+rule).Run()
	if output, err := exec.Command("netsh.exe", "advfirewall", "firewall", "add", "rule",
		"name="+rule, "dir=in", "action=allow", "protocol=tcp", "localport="+port).CombinedOutput(); err != nil {
		return fmt.Errorf("netsh: %w: %s", err, output)
	}
	return nil
}

func syncManagementFirewall(api APIConfig) error {
	_, port, err := net.SplitHostPort(api.ListenAddr)
	if err != nil || port == "" {
		return fmt.Errorf("invalid management listen address %q", api.ListenAddr)
	}
	rule := "NTPilot-Watchdog"
	_ = exec.Command("netsh.exe", "advfirewall", "firewall", "delete", "rule", "name="+rule).Run()
	if output, err := exec.Command("netsh.exe", "advfirewall", "firewall", "add", "rule",
		"name="+rule, "dir=in", "action=allow", "protocol=tcp", "localport="+port).CombinedOutput(); err != nil {
		return fmt.Errorf("netsh: %w: %s", err, output)
	}
	return nil
}

func commandFlag(command []string, flag string) string {
	for i := 0; i+1 < len(command); i++ {
		if command[i] == flag {
			return command[i+1]
		}
	}
	return ""
}
