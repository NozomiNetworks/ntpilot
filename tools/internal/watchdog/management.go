package watchdog

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/bootstrap"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
	"gopkg.in/yaml.v3"
)

const maxUpdateBody = 256 << 20

type managementServer struct {
	server *http.Server
	done   chan struct{}
}

type configPatch struct {
	Watchdog     servicePatch `json:"watchdog"`
	WinExecutor  servicePatch `json:"winexecutor"`
	WinDBGRemote servicePatch `json:"windbgremote"`
}

type servicePatch struct {
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
	Port     *int    `json:"port,omitempty"`
}

type updateFile struct {
	SHA256        string `json:"sha256"`
	ContentBase64 string `json:"content_base64"`
}

type updateRequest struct {
	Files map[string]updateFile `json:"files"`
}

type updateManifest struct {
	ID         string            `json:"id"`
	InstallDir string            `json:"install_dir"`
	TaskName   string            `json:"task_name"`
	Hashes     map[string]string `json:"hashes"`
}

type updateState struct {
	State     string `json:"state"`
	Timestamp string `json:"timestamp,omitempty"`
	Error     string `json:"error,omitempty"`
}

func (w *Watchdog) configSnapshot() Config {
	w.mu.Lock()
	defer w.mu.Unlock()
	return *w.cfg
}

func (w *Watchdog) startManagement() error {
	cfg := w.configSnapshot()
	if err := syncManagementFirewall(cfg.API); err != nil {
		log.Printf("management firewall update failed: %v", err)
	}
	if cfg.API.BasicUser == "" || cfg.API.BasicPass == "" {
		return errors.New("api.basic_user and api.basic_pass are required")
	}
	tlsConfig, err := bootstrap.BuildTLSConfig(cfg.API.CertFile, cfg.API.KeyFile)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", w.handleManagementHealth)
	mux.HandleFunc("GET /api/v1/config", w.handleGetConfig)
	mux.HandleFunc("PATCH /api/v1/config", w.handlePatchConfig)
	mux.HandleFunc("GET /api/v1/binaries", w.handleBinaries)
	mux.HandleFunc("POST /api/v1/updates", w.handleCreateUpdate)
	mux.HandleFunc("GET /api/v1/updates/{id}", w.handleUpdateState)
	mux.HandleFunc("POST /api/v1/updates/{id}/confirm", w.handleConfirmUpdate)
	mux.HandleFunc("/", func(rw http.ResponseWriter, _ *http.Request) {
		httpjson.WriteError(rw, http.StatusNotFound, "NOT_FOUND", "route not found")
	})
	handler := w.managementAuth(mux)
	srv := &http.Server{Addr: cfg.API.ListenAddr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, TLSConfig: tlsConfig}
	ms := &managementServer{server: srv, done: make(chan struct{})}
	w.mu.Lock()
	w.api = ms
	w.mu.Unlock()
	go func() {
		defer close(ms.done)
		if err := srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("watchdog management API error: %v", err)
		}
	}()
	log.Printf("watchdog management API listening on %s", cfg.API.ListenAddr)
	return nil
}

func (w *Watchdog) managementAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		cfg := w.configSnapshot().API
		valid := ok && len(user) == len(cfg.BasicUser) && len(pass) == len(cfg.BasicPass) &&
			subtle.ConstantTimeCompare([]byte(user), []byte(cfg.BasicUser)) == 1 &&
			subtle.ConstantTimeCompare([]byte(pass), []byte(cfg.BasicPass)) == 1
		if !valid {
			rw.Header().Set("WWW-Authenticate", `Basic realm="ntpilot-watchdog"`)
			http.Error(rw, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(rw, r)
	})
}

func (w *Watchdog) stopManagement() {
	w.mu.Lock()
	ms := w.api
	w.api = nil
	w.mu.Unlock()
	if ms == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ms.server.Shutdown(ctx)
	<-ms.done
}

func (w *Watchdog) restartManagement() error {
	w.stopManagement()
	return w.startManagement()
}

func (w *Watchdog) handleManagementHealth(rw http.ResponseWriter, _ *http.Request) {
	httpjson.Write(rw, http.StatusOK, map[string]any{"service": "watchdog", "ok": true})
}

// secretFlags carry credentials in a service's argv. The management response
// describes the running configuration, so the values are replaced rather than
// the flags dropped: a caller still sees that a password is configured.
var secretFlags = map[string]bool{"-basic-pass": true, "-basic-user": false}

func redactedServices(services []Service) []Service {
	out := make([]Service, len(services))
	for i, svc := range services {
		out[i] = svc
		out[i].Command = append([]string(nil), svc.Command...)
		for j := 1; j+1 < len(out[i].Command); j++ {
			if secretFlags[out[i].Command[j]] {
				out[i].Command[j+1] = "***"
			}
		}
	}
	return out
}

func publicConfig(cfg Config) map[string]any {
	host, portText, _ := net.SplitHostPort(cfg.API.ListenAddr)
	port, _ := strconv.Atoi(portText)
	return map[string]any{
		"watchdog": map[string]any{"username": cfg.API.BasicUser, "port": port, "listen_host": host, "has_password": cfg.API.BasicPass != ""},
		"services": redactedServices(cfg.Services),
	}
}

func (w *Watchdog) handleGetConfig(rw http.ResponseWriter, _ *http.Request) {
	httpjson.Write(rw, http.StatusOK, publicConfig(w.configSnapshot()))
}

// handleBinaries reports what is actually installed, which is the only way for
// a caller to confirm an update landed without trusting its own local report.
func (w *Watchdog) handleBinaries(rw http.ResponseWriter, _ *http.Request) {
	bin := filepath.Join(w.configSnapshot().API.InstallDir, "bin")
	installed := map[string]any{}
	for name := range updatableBinaries {
		path := filepath.Join(bin, name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		digest, err := fileSHA256(path)
		if err != nil {
			continue
		}
		installed[name] = map[string]any{
			"sha256":   digest,
			"size":     info.Size(),
			"modified": info.ModTime().UTC().Format(time.RFC3339),
		}
	}
	httpjson.Write(rw, http.StatusOK, map[string]any{"bin": bin, "binaries": installed})
}

func (w *Watchdog) handlePatchConfig(rw http.ResponseWriter, r *http.Request) {
	var patch configPatch
	if err := httpjson.Decode(r, &patch); err != nil {
		httpjson.WriteError(rw, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	cfg := w.configSnapshot()
	if err := applyConfigPatch(&cfg, patch); err != nil {
		httpjson.WriteError(rw, http.StatusBadRequest, "INVALID_CONFIG", err.Error())
		return
	}
	if w.configPath == "" {
		httpjson.WriteError(rw, http.StatusConflict, "CONFIG_NOT_WRITABLE", "watchdog was not started from a configuration file")
		return
	}
	data, err := yaml.Marshal(&cfg)
	if err == nil {
		err = atomicWriteFile(w.configPath, data, 0o600)
	}
	if err != nil {
		httpjson.WriteError(rw, http.StatusInternalServerError, "CONFIG_WRITE_FAILED", err.Error())
		return
	}
	httpjson.Write(rw, http.StatusOK, publicConfig(cfg))
}

func applyConfigPatch(cfg *Config, patch configPatch) error {
	if patch.Watchdog.Username != nil {
		if strings.TrimSpace(*patch.Watchdog.Username) == "" {
			return errors.New("watchdog username cannot be empty")
		}
		cfg.API.BasicUser = strings.TrimSpace(*patch.Watchdog.Username)
	}
	if patch.Watchdog.Password != nil {
		if *patch.Watchdog.Password == "" {
			return errors.New("watchdog password cannot be empty")
		}
		cfg.API.BasicPass = *patch.Watchdog.Password
	}
	if patch.Watchdog.Port != nil {
		if *patch.Watchdog.Port < 1 || *patch.Watchdog.Port > 65535 {
			return errors.New("watchdog port must be between 1 and 65535")
		}
		host, _, err := net.SplitHostPort(cfg.API.ListenAddr)
		if err != nil {
			return fmt.Errorf("invalid watchdog listen address: %w", err)
		}
		cfg.API.ListenAddr = net.JoinHostPort(host, strconv.Itoa(*patch.Watchdog.Port))
	}
	for name, change := range map[string]servicePatch{"winexecutor": patch.WinExecutor, "windbgremote": patch.WinDBGRemote} {
		if change.Username == nil && change.Password == nil && change.Port == nil {
			continue
		}
		var svc *Service
		for i := range cfg.Services {
			if cfg.Services[i].Name == name {
				svc = &cfg.Services[i]
				break
			}
		}
		if svc == nil {
			return fmt.Errorf("service %q is not configured", name)
		}
		if change.Username != nil {
			if strings.TrimSpace(*change.Username) == "" {
				return fmt.Errorf("%s username cannot be empty", name)
			}
			setFlag(svc.Command, "-basic-user", strings.TrimSpace(*change.Username))
		}
		if change.Password != nil {
			if *change.Password == "" {
				return fmt.Errorf("%s password cannot be empty", name)
			}
			setFlag(svc.Command, "-basic-pass", *change.Password)
		}
		if change.Port != nil {
			if *change.Port < 1 || *change.Port > 65535 {
				return fmt.Errorf("%s port must be between 1 and 65535", name)
			}
			idx := flagIndex(svc.Command, "-listen")
			host := "0.0.0.0"
			if idx >= 0 {
				if h, _, err := net.SplitHostPort(svc.Command[idx+1]); err == nil {
					host = h
				}
			}
			setFlag(svc.Command, "-listen", net.JoinHostPort(host, strconv.Itoa(*change.Port)))
		}
	}
	return nil
}

func flagIndex(command []string, flag string) int {
	for i := 1; i+1 < len(command); i++ {
		if command[i] == flag {
			return i
		}
	}
	return -1
}

func setFlag(command []string, flag, value string) {
	if i := flagIndex(command, flag); i >= 0 {
		command[i+1] = value
	}
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".watchdog-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(name, mode)
	return replaceFile(name, path)
}

func (w *Watchdog) handleCreateUpdate(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxUpdateBody)
	var request updateRequest
	if err := httpjson.Decode(r, &request); err != nil {
		httpjson.WriteError(rw, http.StatusBadRequest, "INVALID_UPDATE", err.Error())
		return
	}
	cfg := w.configSnapshot()
	// Two helpers racing over the same bin directory would interleave their
	// backups and leave an unrecoverable mix behind. The in-process claim
	// covers the window before this watchdog exits; the staging directory
	// covers the rest of the transaction, which outlives the process.
	if !w.claimUpdate() {
		httpjson.WriteError(rw, http.StatusConflict, "UPDATE_IN_PROGRESS", "another update is already running")
		return
	}
	if id, busy := activeUpdate(cfg.API.InstallDir); busy {
		w.releaseUpdate()
		httpjson.WriteError(rw, http.StatusConflict, "UPDATE_IN_PROGRESS", "update "+id+" has not finished")
		return
	}
	// Accepting an update commits this watchdog to stopping its services and
	// exiting, and only the scheduled task can start them again. Refusing here
	// keeps a guest whose task is missing or misnamed running instead of
	// trading it for a machine with nothing on it.
	if err := verifyWatchdogTask(cfg.API.TaskName); err != nil {
		w.releaseUpdate()
		httpjson.WriteError(rw, http.StatusConflict, "TASK_NOT_REGISTERED",
			fmt.Sprintf("scheduled task %q is not registered: %v", cfg.API.TaskName, err))
		return
	}
	id, stage, manifest, err := stageUpdate(cfg.API, request)
	if err != nil {
		w.releaseUpdate()
		httpjson.WriteError(rw, http.StatusBadRequest, "INVALID_UPDATE", err.Error())
		return
	}
	if err := launchUpdateHelper(stage, manifest, os.Getpid()); err != nil {
		w.releaseUpdate()
		httpjson.WriteError(rw, http.StatusInternalServerError, "UPDATE_LAUNCH_FAILED", err.Error())
		return
	}
	// Task Scheduler reports a start, not a running process. The helper claims
	// the stage by writing its state before it touches anything, so waiting for
	// that claim is the difference between handing the machine to a live helper
	// and shutting down for one that never ran.
	if err := awaitHelperClaim(stage, 30*time.Second); err != nil {
		discardUpdateTask(id)
		w.releaseUpdate()
		httpjson.WriteError(rw, http.StatusInternalServerError, "UPDATE_HELPER_SILENT", err.Error())
		return
	}
	httpjson.Write(rw, http.StatusAccepted, map[string]any{"id": id, "state": "staged"})
	go func() {
		time.Sleep(500 * time.Millisecond)
		w.stopAll()
		w.exit(0)
	}()
}

func stageUpdate(api APIConfig, request updateRequest) (string, string, updateManifest, error) {
	if len(request.Files) == 0 {
		return "", "", updateManifest{}, errors.New("at least one file is required")
	}
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return "", "", updateManifest{}, err
	}
	id := time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(random)
	stage := filepath.Join(api.InstallDir, "updates", id)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return "", "", updateManifest{}, err
	}
	manifest := updateManifest{ID: id, InstallDir: api.InstallDir, TaskName: api.TaskName, Hashes: map[string]string{}}
	for name, file := range request.Files {
		if !updatableBinaries[name] {
			return "", "", updateManifest{}, fmt.Errorf("unsupported file %q", name)
		}
		content, err := base64.StdEncoding.DecodeString(file.ContentBase64)
		if err != nil {
			return "", "", updateManifest{}, fmt.Errorf("decode %s: %w", name, err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(content))
		if !strings.EqualFold(digest, file.SHA256) {
			return "", "", updateManifest{}, fmt.Errorf("hash mismatch for %s", name)
		}
		if _, err := os.Stat(filepath.Join(api.InstallDir, "bin", name)); err != nil {
			return "", "", updateManifest{}, fmt.Errorf("installed %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(stage, name), content, 0o700); err != nil {
			return "", "", updateManifest{}, err
		}
		manifest.Hashes[name] = strings.ToLower(digest)
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), append(data, '\n'), 0o600); err != nil {
		return "", "", updateManifest{}, err
	}
	return id, stage, manifest, nil
}

// updateID matches the ids stageUpdate generates. Anything else is rejected
// outright: filepath.Base alone still accepts "..", which would walk the
// stage path back up into the installation directory.
var updateID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{12}$`)

func (w *Watchdog) updateStage(id string) (string, error) {
	if !updateID.MatchString(id) {
		return "", errors.New("invalid update id")
	}
	return filepath.Join(w.configSnapshot().API.InstallDir, "updates", id), nil
}

func (w *Watchdog) handleUpdateState(rw http.ResponseWriter, r *http.Request) {
	stage, err := w.updateStage(r.PathValue("id"))
	if err != nil {
		httpjson.WriteError(rw, 400, "INVALID_ID", err.Error())
		return
	}
	data, err := os.ReadFile(filepath.Join(stage, "result.json"))
	if err != nil {
		httpjson.WriteError(rw, 404, "NOT_FOUND", "update state not found")
		return
	}
	var state updateState
	if json.Unmarshal(data, &state) != nil {
		httpjson.WriteError(rw, 500, "INVALID_STATE", "update state is invalid")
		return
	}
	httpjson.Write(rw, 200, state)
}

func (w *Watchdog) handleConfirmUpdate(rw http.ResponseWriter, r *http.Request) {
	stage, err := w.updateStage(r.PathValue("id"))
	if err != nil {
		httpjson.WriteError(rw, 400, "INVALID_ID", err.Error())
		return
	}
	if _, err := os.Stat(filepath.Join(stage, "result.json")); err != nil {
		httpjson.WriteError(rw, 404, "NOT_FOUND", "update state not found")
		return
	}
	if err := os.WriteFile(filepath.Join(stage, "confirmed"), []byte("verified\n"), 0o600); err != nil {
		httpjson.WriteError(rw, 500, "CONFIRM_FAILED", err.Error())
		return
	}
	httpjson.Write(rw, 200, map[string]bool{"confirmed": true})
}
