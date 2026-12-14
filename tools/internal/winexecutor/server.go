package winexecutor

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/bootstrap"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpauth"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httplog"
	"github.com/NozomiNetworks/ntpilot/internal/shared/httpmw"
)

type Config struct {
	ListenAddr          string
	CertFile            string
	KeyFile             string
	BasicUser           string
	BasicPass           string
	StorageRoot         string
	JobOutputLimitBytes int
	ShutdownTimeout     time.Duration
}

type Server struct {
	httpServer *http.Server
	jobs       *JobManager
	startedAt  time.Time
	basicUser  string
	basicPass  string
}

func NewServer(cfg Config) (*Server, error) {
	if cfg.JobOutputLimitBytes <= 0 {
		return nil, errors.New("job-output-limit-bytes must be positive")
	}

	storageRoot, err := filepath.Abs(cfg.StorageRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(storageRoot, 0o755); err != nil {
		return nil, err
	}

	authMaterial, err := bootstrap.ResolveBasicAuth(cfg.BasicUser, cfg.BasicPass)
	if err != nil {
		return nil, err
	}

	tlsConfig, err := bootstrap.BuildTLSConfig(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, err
	}

	s := &Server{
		jobs:      NewJobManager(cfg.JobOutputLimitBytes),
		startedAt: time.Now().UTC(),
		basicUser: authMaterial.User,
		basicPass: authMaterial.Pass,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /files/upload", s.handleFileUpload(storageRoot))
	mux.HandleFunc("POST /files/download", s.handleFileDownload(storageRoot))
	mux.HandleFunc("POST /files/delete", s.handleFileDelete(storageRoot))
	mux.HandleFunc("POST /process/run", s.handleProcessRun)
	mux.HandleFunc("GET /process/list", s.handleProcessList)
	mux.HandleFunc("GET /process/status/{jobID}", s.handleProcessStatus)
	mux.HandleFunc("GET /process/by-request/{requestID}", s.handleProcessByRequest)
	mux.HandleFunc("POST /process/stop/{jobID}", s.handleProcessStop)
	mux.HandleFunc("POST /process/kill/{jobID}", s.handleProcessKill)
	mux.HandleFunc("POST /reset", s.handleReset)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpjson.WriteError(w, http.StatusNotFound, "NOT_FOUND", "route not found")
	})

	logger := log.New(os.Stdout, "winexecutor ", log.LstdFlags|log.LUTC)
	handler := httpmw.Chain(
		mux,
		httplog.Middleware(logger),
		httpauth.Middleware(authMaterial.User, authMaterial.Pass),
	)

	s.httpServer = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsConfig,
	}

	return s, nil
}

func (s *Server) ListenAndServeTLS() error {
	return s.httpServer.ListenAndServeTLS("", "")
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) BasicCredentials() (string, string) {
	return s.basicUser, s.basicPass
}
