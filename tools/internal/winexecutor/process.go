package winexecutor

import (
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

type runProcessRequest struct {
	Command    []string          `json:"command"`
	RequestID  string            `json:"request_id,omitempty"`
	TimeoutMS  int               `json:"timeout_ms,omitempty"`
	CWD        string            `json:"cwd"`
	Env        map[string]string `json:"env"`
	StdoutMode string            `json:"stdout_mode"`
	StderrMode string            `json:"stderr_mode"`
}

var processRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type stopProcessRequest struct {
	TimeoutMS int `json:"timeout_ms"`
}

func (s *Server) handleProcessRun(w http.ResponseWriter, r *http.Request) {
	var req runProcessRequest
	if err := httpjson.Decode(r, &req); err != nil {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.StdoutMode != "" && req.StdoutMode != "capture" {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_STDOUT_MODE", "only capture is currently supported")
		return
	}
	if req.StderrMode != "" && req.StderrMode != "capture" {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_STDERR_MODE", "only capture is currently supported")
		return
	}
	if req.RequestID != "" && !processRequestIDPattern.MatchString(req.RequestID) {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST_ID", "request_id must contain 1-128 letters, digits, underscores, or hyphens")
		return
	}
	if req.TimeoutMS < 0 || req.TimeoutMS > 86400000 {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_TIMEOUT", "timeout_ms must be between 0 and 86400000")
		return
	}

	job, err := s.jobs.StartWithOptions(req.Command, req.CWD, req.Env, req.RequestID, req.TimeoutMS)
	if err != nil {
		if errors.Is(err, ErrRequestConflict) {
			httpjson.WriteError(w, http.StatusConflict, "REQUEST_ID_CONFLICT", err.Error())
			return
		}
		httpjson.WriteError(w, http.StatusInternalServerError, "JOB_START_FAILED", err.Error())
		return
	}

	httpjson.Write(w, http.StatusOK, job)
}

func (s *Server) handleProcessByRequest(w http.ResponseWriter, r *http.Request) {
	requestID := r.PathValue("requestID")
	if !processRequestIDPattern.MatchString(requestID) {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST_ID", "invalid request_id")
		return
	}
	job := s.jobs.ByRequestID(requestID)
	if job == nil {
		httpjson.WriteError(w, http.StatusNotFound, "JOB_NOT_FOUND", "request_id not found")
		return
	}
	httpjson.Write(w, http.StatusOK, job)
}

func (s *Server) handleProcessList(w http.ResponseWriter, r *http.Request) {
	httpjson.Write(w, http.StatusOK, s.jobs.ListActive())
}

func (s *Server) handleProcessStatus(w http.ResponseWriter, r *http.Request) {
	job := s.jobs.Clone(r.PathValue("jobID"))
	if job == nil {
		httpjson.WriteError(w, http.StatusNotFound, "JOB_NOT_FOUND", "job not found")
		return
	}
	httpjson.Write(w, http.StatusOK, job)
}

func (s *Server) handleProcessStop(w http.ResponseWriter, r *http.Request) {
	var req stopProcessRequest
	if err := httpjson.Decode(r, &req); err != nil {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	job, err := s.jobs.Stop(r.PathValue("jobID"), time.Duration(req.TimeoutMS)*time.Millisecond)
	if err != nil {
		if err.Error() == "job not found" {
			httpjson.WriteError(w, http.StatusNotFound, "JOB_NOT_FOUND", err.Error())
			return
		}
		httpjson.WriteError(w, http.StatusInternalServerError, "JOB_STOP_FAILED", err.Error())
		return
	}

	httpjson.Write(w, http.StatusOK, job)
}

func (s *Server) handleProcessKill(w http.ResponseWriter, r *http.Request) {
	job, err := s.jobs.Kill(r.PathValue("jobID"))
	if err != nil {
		if err.Error() == "job not found" {
			httpjson.WriteError(w, http.StatusNotFound, "JOB_NOT_FOUND", err.Error())
			return
		}
		httpjson.WriteError(w, http.StatusInternalServerError, "JOB_KILL_FAILED", err.Error())
		return
	}

	httpjson.Write(w, http.StatusOK, job)
}
