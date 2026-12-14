package watchdog

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level YAML configuration for the watchdog.
type Config struct {
	CheckIntervalSec int       `yaml:"check_interval_sec"`
	API              APIConfig `yaml:"api"`
	Services         []Service `yaml:"services"`
}

// APIConfig controls the watchdog's own HTTPS management endpoint.
type APIConfig struct {
	ListenAddr string `yaml:"listen"`
	BasicUser  string `yaml:"basic_user"`
	BasicPass  string `yaml:"basic_pass"`
	CertFile   string `yaml:"cert_file,omitempty"`
	KeyFile    string `yaml:"key_file,omitempty"`
	InstallDir string `yaml:"install_dir"`
	TaskName   string `yaml:"task_name"`
}

// Service defines a process to monitor and restart. The JSON tags shape the
// management API's configuration response; credentials live inside Command
// and are redacted before it is served.
type Service struct {
	Name        string            `yaml:"name" json:"name"`
	Command     []string          `yaml:"command" json:"command"`
	Cwd         string            `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	HealthURL   string            `yaml:"health_url,omitempty" json:"health_url,omitempty"`     // optional HTTP health check
	HealthUser  string            `yaml:"health_user,omitempty" json:"health_user,omitempty"`   // basic auth user
	HealthPass  string            `yaml:"health_pass,omitempty" json:"-"`                       // basic auth pass
	MaxRestarts int               `yaml:"max_restarts,omitempty" json:"max_restarts,omitempty"` // 0 = unlimited
}

// LoadConfig reads and parses a YAML config file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	normalizeConfig(&cfg)
	return &cfg, nil
}

func normalizeConfig(cfg *Config) {
	if cfg.CheckIntervalSec <= 0 {
		cfg.CheckIntervalSec = 10
	}
	if cfg.API.ListenAddr == "" {
		cfg.API.ListenAddr = "0.0.0.0:8444"
	}
	if cfg.API.BasicUser == "" {
		cfg.API.BasicUser = "nozomi"
	}
	if cfg.API.BasicPass == "" {
		cfg.API.BasicPass = "nozomi"
	}
	if cfg.API.InstallDir == "" {
		cfg.API.InstallDir = `C:\lab`
	}
	if cfg.API.TaskName == "" {
		cfg.API.TaskName = "NTPilot-Watchdog"
	}
}

// Watchdog monitors and restarts services.
type Watchdog struct {
	cfg            *Config
	configPath     string
	configModified time.Time
	procs          map[string]*managedProc
	mu             sync.Mutex
	api            *managementServer
	exit           func(int)
	updating       atomic.Bool
}

// claimUpdate reserves the single update slot, so a second request cannot
// stage over a transaction that is already under way.
func (w *Watchdog) claimUpdate() bool { return w.updating.CompareAndSwap(false, true) }

func (w *Watchdog) releaseUpdate() { w.updating.Store(false) }

type managedProc struct {
	svc       Service
	cmd       *exec.Cmd
	restarts  int
	lastStart time.Time
}

// New creates a new watchdog from config.
func New(cfg *Config) *Watchdog {
	normalizeConfig(cfg)
	return &Watchdog{
		cfg:   cfg,
		procs: make(map[string]*managedProc),
		exit:  os.Exit,
	}
}

// NewFromFile creates a watchdog which reloads changed service definitions.
// This lets an authenticated WinExecutor upload apply connection settings
// without rebooting Windows or restarting the watchdog itself.
func NewFromFile(path string) (*Watchdog, error) {
	cfg, err := LoadConfig(path)
	if err != nil {
		return nil, err
	}
	w := New(cfg)
	w.configPath = path
	if info, err := os.Stat(path); err == nil {
		w.configModified = info.ModTime()
	}
	return w, nil
}

// Run starts all services and monitors them. Blocks until ctx is cancelled.
func (w *Watchdog) Run(ctx context.Context) error {
	w.housekeeping()
	if err := w.startManagement(); err != nil {
		return fmt.Errorf("start management API: %w", err)
	}
	defer w.stopManagement()
	// Start all services.
	for _, svc := range w.cfg.Services {
		if err := w.startService(svc); err != nil {
			log.Printf("[%s] initial start failed: %v", svc.Name, err)
		}
	}

	ticker := time.NewTicker(time.Duration(w.cfg.CheckIntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.stopAll()
			return nil
		case <-ticker.C:
			w.reloadIfChanged()
			w.checkAll(ctx)
		}
	}
}

// housekeeping runs once per watchdog start. A machine that lost power or was
// reset in the middle of an update comes back with a throwaway update task
// still registered and staging directories nobody will read again.
func (w *Watchdog) housekeeping() {
	installDir := w.configSnapshot().API.InstallDir
	sweepOrphanUpdateTasks(installDir)
	pruneUpdateStages(installDir, keptUpdateStages)
}

func (w *Watchdog) reloadIfChanged() {
	if w.configPath == "" {
		return
	}
	info, err := os.Stat(w.configPath)
	if err != nil || !info.ModTime().After(w.configModified) {
		return
	}
	next, err := LoadConfig(w.configPath)
	if err != nil {
		log.Printf("config reload rejected: %v", err)
		return
	}

	w.mu.Lock()
	old := make(map[string]Service, len(w.cfg.Services))
	for _, svc := range w.cfg.Services {
		old[svc.Name] = svc
	}
	nextByName := make(map[string]Service, len(next.Services))
	for _, svc := range next.Services {
		nextByName[svc.Name] = svc
	}
	apiChanged := !reflect.DeepEqual(w.cfg.API, next.API)
	w.cfg = next
	w.configModified = info.ModTime()
	for name, mp := range w.procs {
		nextSvc, exists := nextByName[name]
		if exists && reflect.DeepEqual(old[name], nextSvc) {
			continue
		}
		if mp.cmd != nil && mp.cmd.Process != nil && mp.cmd.ProcessState == nil {
			log.Printf("[%s] configuration changed; restarting", name)
			stopManagedProcess(mp)
		}
		if !exists {
			delete(w.procs, name)
		} else {
			mp.svc = nextSvc
			mp.restarts = 0
		}
	}
	w.mu.Unlock()
	if apiChanged {
		if err := w.restartManagement(); err != nil {
			log.Printf("management API restart failed: %v", err)
		}
	}
	log.Printf("reloaded configuration from %s", w.configPath)
}

func stopManagedProcess(mp *managedProc) {
	if mp == nil || mp.cmd == nil || mp.cmd.Process == nil || mp.cmd.ProcessState != nil {
		return
	}
	if err := mp.cmd.Process.Signal(os.Interrupt); err != nil {
		_ = mp.cmd.Process.Kill()
		return
	}
	process := mp.cmd.Process
	go func() {
		time.Sleep(5 * time.Second)
		_ = process.Kill()
	}()
}

func (w *Watchdog) startService(svc Service) error {
	if len(svc.Command) == 0 {
		return fmt.Errorf("empty command")
	}
	if err := syncServiceFirewall(svc); err != nil {
		log.Printf("[%s] firewall update failed: %v", svc.Name, err)
	}

	cmd := exec.Command(svc.Command[0], svc.Command[1:]...)
	if svc.Cwd != "" {
		cmd.Dir = svc.Cwd
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if len(svc.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range svc.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", svc.Name, err)
	}

	w.mu.Lock()
	mp, exists := w.procs[svc.Name]
	if !exists {
		mp = &managedProc{svc: svc}
		w.procs[svc.Name] = mp
	}
	mp.svc = svc
	mp.cmd = cmd
	mp.lastStart = time.Now()
	w.mu.Unlock()

	log.Printf("[%s] started (pid %d)", svc.Name, cmd.Process.Pid)

	// Reap the process in background.
	go func() {
		_ = cmd.Wait()
		log.Printf("[%s] exited", svc.Name)
	}()

	return nil
}

func (w *Watchdog) checkAll(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for _, svc := range w.cfg.Services {
		mp, ok := w.procs[svc.Name]
		if !ok {
			// Never started; try now.
			w.mu.Unlock()
			if err := w.startService(svc); err != nil {
				log.Printf("[%s] start failed: %v", svc.Name, err)
			}
			w.mu.Lock()
			continue
		}

		alive := mp.cmd != nil && mp.cmd.ProcessState == nil
		if alive {
			continue
		}

		// Process has exited; restart.
		if svc.MaxRestarts > 0 && mp.restarts >= svc.MaxRestarts {
			log.Printf("[%s] max restarts (%d) reached, not restarting", svc.Name, svc.MaxRestarts)
			continue
		}

		mp.restarts++
		log.Printf("[%s] restarting (attempt %d)", svc.Name, mp.restarts)
		w.mu.Unlock()
		if err := w.startService(svc); err != nil {
			log.Printf("[%s] restart failed: %v", svc.Name, err)
		}
		w.mu.Lock()
	}
}

func (w *Watchdog) stopAll() {
	w.mu.Lock()
	defer w.mu.Unlock()

	for name, mp := range w.procs {
		if mp.cmd != nil && mp.cmd.Process != nil && mp.cmd.ProcessState == nil {
			log.Printf("[%s] stopping (pid %d)", name, mp.cmd.Process.Pid)
			_ = mp.cmd.Process.Signal(os.Interrupt)
			// Give it a moment to exit gracefully.
			done := make(chan struct{})
			go func() { _ = mp.cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = mp.cmd.Process.Signal(os.Kill)
			}
		}
	}
}
