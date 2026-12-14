package mcp

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
	"gopkg.in/yaml.v3"
)

// Config is the top-level MCP configuration. Every guest call goes through
// vm-manager, which owns VM discovery and holds the guest credentials, so the
// MCP never addresses a guest directly and never carries its password.
type Config struct {
	VMManager portal.Config `yaml:"vm_manager"`
	Lab       LabConfig     `yaml:"lab"`
}

// LabConfig contains guest-layout overrides. The normal installed lab uses
// these defaults and does not need this block.
type LabConfig struct {
	SimulatorDir        string `yaml:"simulator_dir"`
	SimulatorListenAddr string `yaml:"simulator_listen_addr"`
	SimulatorBusID      string `yaml:"simulator_bus_id"`
	USBipExe            string `yaml:"usbip_exe"`
	USBipServerPort     int    `yaml:"usbip_server_port"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Lab.SimulatorDir == "" {
		c.Lab.SimulatorDir = `C:\lab\simulator`
	}
	if c.Lab.SimulatorListenAddr == "" {
		c.Lab.SimulatorListenAddr = "0.0.0.0:3240"
	}
	if c.Lab.SimulatorBusID == "" {
		c.Lab.SimulatorBusID = "1-1"
	}
	if c.Lab.USBipExe == "" {
		c.Lab.USBipExe = `C:\Program Files\USBip\usbip.exe`
	}
	if c.Lab.USBipServerPort == 0 {
		c.Lab.USBipServerPort = 3240
	}
}

func (c *Config) validate() error {
	return c.VMManager.Validate()
}

func proxyServiceURL(managerURL, vmName, service string) string {
	return strings.TrimRight(strings.TrimSpace(managerURL), "/") +
		"/api/vms/" + url.PathEscape(vmName) + "/services/" + service
}

func (c *Config) ToOrchestratorConfig() *OrchestratorConfig {
	manager := c.VMManager
	orchCfg := &OrchestratorConfig{
		SimulatorDir:    c.Lab.SimulatorDir,
		SimListenAddr:   c.Lab.SimulatorListenAddr,
		SimBusID:        c.Lab.SimulatorBusID,
		USBipExe:        c.Lab.USBipExe,
		USBipServerPort: c.Lab.USBipServerPort,

		DebuggerURL: proxyServiceURL(manager.URL, manager.DebuggerVM, "winexecutor"),
		DebuggeeURL: proxyServiceURL(manager.URL, manager.DebuggeeVM, "winexecutor"),
		WinDBGURL:   proxyServiceURL(manager.URL, manager.DebuggerVM, "windbgremote"),

		// One endpoint, one identity: every service call authenticates to
		// vm-manager, which resolves the VM and substitutes the guest
		// credentials it owns. USBipServerIP is left empty so the debugger
		// address is discovered from vm-manager rather than pinned in config.
		Username:  manager.Username,
		Password:  manager.Password,
		VerifySSL: manager.VerifySSL,
	}
	orchCfg.PortalConfig = &manager
	return orchCfg
}
