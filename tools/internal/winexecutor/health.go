package winexecutor

import (
	"net/http"
	"runtime"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	httpjson.Write(w, http.StatusOK, struct {
		UptimeSeconds float64   `json:"uptime_seconds"`
		StartedAt     time.Time `json:"started_at"`
		GOOS          string    `json:"goos"`
		GOARCH        string    `json:"goarch"`
		JobStorageOK  bool      `json:"job_storage_ok"`
	}{
		UptimeSeconds: time.Since(s.startedAt).Seconds(),
		StartedAt:     s.startedAt,
		GOOS:          runtime.GOOS,
		GOARCH:        runtime.GOARCH,
		JobStorageOK:  s.jobs != nil,
	})
}
