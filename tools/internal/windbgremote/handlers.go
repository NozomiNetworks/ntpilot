package windbgremote

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

type timeoutRequest struct {
	TimeoutMS int `json:"timeout_ms"`
}

type commandRequest struct {
	Command   string `json:"command"`
	TimeoutMS int    `json:"timeout_ms"`
}

func (s *Server) handleAttach(w http.ResponseWriter, r *http.Request) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	// Attach is always non-breaking and takes no options; the body is ignored.
	if s.managesHelper() {
		if s.helperStopped() {
			// Detached after a previous /detach: start a fresh helper, then
			// explicitly attach through the backend below.
			if err := s.launchHelperProcess(); err != nil {
				httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeAttachFailed, err.Error())
				return
			}
		}
	}
	status, err := s.backend.Attach(r.Context())
	if err != nil {
		if s.managesHelper() && s.helperExited() {
			status, err = s.restartAndAttach(r.Context(), err)
		}
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeAttachFailed, err.Error())
			return
		}
	}
	s.noteAttached(status)
	httpjson.Write(w, http.StatusOK, status)
}

func (s *Server) handleDetach(w http.ResponseWriter, r *http.Request) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	status, err := s.backend.Detach(r.Context())
	if err != nil && !s.managesHelper() {
		httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeDetachFailed, err.Error())
		return
	}
	if s.managesHelper() {
		// Detach also releases the kernel transport: kill the supervised
		// dbgeng-rest (the engine detach above already ran, and the lifeline
		// covers unclean deaths) and stay down until the next /attach.
		if err := s.stopHelperProcess(); err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeDetachFailed, err.Error())
			return
		}
		status = Status{SessionState: SessionDetached, TargetState: TargetUnknown, LastEvent: "detached; helper stopped"}
	}
	s.noteDetached()
	httpjson.Write(w, http.StatusOK, status)
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.managesHelper() {
		if s.helperStopped() || s.status().SessionState == SessionDetached {
			httpjson.WriteError(w, http.StatusConflict, ErrCodeSessionNotReady, "detached; POST /attach first")
			return
		}
		status, err := s.restartAndAttach(r.Context(), errors.New("managed helper reset requested"))
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeResetFailed, err.Error())
			return
		}
		s.noteAttached(status)
		httpjson.Write(w, http.StatusOK, status)
		return
	}
	status, err := s.backend.Reset(r.Context())
	if err != nil {
		httpjson.WriteError(w, http.StatusInternalServerError, ErrCodeResetFailed, err.Error())
		return
	}
	s.noteAttached(status)
	httpjson.Write(w, http.StatusOK, status)
}

func (s *Server) handleTargetStatus(w http.ResponseWriter, r *http.Request) {
	httpjson.Write(w, http.StatusOK, s.status())
}

func (s *Server) handleTargetInterrupt(w http.ResponseWriter, r *http.Request) {
	var req timeoutRequest
	if err := httpjson.Decode(r, &req); err != nil && !errors.Is(err, context.Canceled) {
		httpjson.WriteError(w, http.StatusBadRequest, ErrCodeInvalidJSON, err.Error())
		return
	}
	status, err := s.backend.Interrupt(r.Context(), timeoutFromRequest(req.TimeoutMS, 20*time.Second))
	if err != nil {
		s.scheduleManagedRecovery(err)
		httpjson.WriteError(w, http.StatusConflict, controlErrorCode(err, ErrCodeInterruptFailed), err.Error())
		return
	}
	httpjson.Write(w, http.StatusOK, status)
}

func (s *Server) handleTargetResume(w http.ResponseWriter, r *http.Request) {
	var req timeoutRequest
	if err := httpjson.Decode(r, &req); err != nil && !errors.Is(err, context.Canceled) {
		httpjson.WriteError(w, http.StatusBadRequest, ErrCodeInvalidJSON, err.Error())
		return
	}
	if err := s.waitForManagedRecovery(r.Context()); err != nil {
		httpjson.WriteError(w, http.StatusConflict, ErrCodeSessionNotReady, "debugger recovery is still running: "+err.Error())
		return
	}
	status, err := s.backend.Resume(r.Context(), timeoutFromRequest(req.TimeoutMS, 20*time.Second))
	if err != nil {
		s.scheduleManagedRecovery(err)
		httpjson.WriteError(w, http.StatusConflict, controlErrorCode(err, ErrCodeResumeFailed), err.Error())
		return
	}
	httpjson.Write(w, http.StatusOK, status)
}

func controlErrorCode(err error, fallback string) string {
	switch {
	case errors.Is(err, errSessionNotReady):
		return ErrCodeSessionNotReady
	case errors.Is(err, errTargetNotStopped):
		return ErrCodeTargetNotStopped
	case errors.Is(err, errTargetUnresponsive):
		return ErrCodeTargetUnresponsive
	case errors.Is(err, errWorkerUnresponsive):
		return ErrCodeWorkerUnresponsive
	default:
		return fallback
	}
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	var req commandRequest
	if err := httpjson.Decode(r, &req); err != nil {
		httpjson.WriteError(w, http.StatusBadRequest, ErrCodeInvalidJSON, err.Error())
		return
	}
	result, err := s.backend.ExecuteCommand(r.Context(), req.Command, timeoutFromRequest(req.TimeoutMS, 3*time.Minute))
	if err != nil {
		s.scheduleManagedRecovery(err)
		code := ErrCodeCommandFailed
		status := http.StatusConflict
		switch {
		case errors.Is(err, errSessionNotReady):
			code = ErrCodeSessionNotReady
		case errors.Is(err, errTargetNotStopped):
			code = ErrCodeTargetNotStopped
		case errors.Is(err, errWorkerUnresponsive):
			code = ErrCodeWorkerUnresponsive
		default:
			if strings.HasPrefix(err.Error(), "command rejected") {
				code = ErrCodeCommandRejected
				status = http.StatusBadRequest
			}
		}
		httpjson.WriteError(w, status, code, err.Error())
		return
	}
	httpjson.Write(w, http.StatusOK, result)
}

func (s *Server) handleStepCommand(w http.ResponseWriter, r *http.Request) {
	var req commandRequest
	if err := httpjson.Decode(r, &req); err != nil {
		httpjson.WriteError(w, http.StatusBadRequest, ErrCodeInvalidJSON, err.Error())
		return
	}
	result, err := s.backend.StepCommand(r.Context(), req.Command, timeoutFromRequest(req.TimeoutMS, 3*time.Minute))
	if err != nil {
		s.scheduleManagedRecovery(err)
		code := ErrCodeCommandFailed
		status := http.StatusConflict
		switch {
		case errors.Is(err, errSessionNotReady):
			code = ErrCodeSessionNotReady
		case errors.Is(err, errTargetNotStopped):
			code = ErrCodeTargetNotStopped
		case errors.Is(err, errWorkerUnresponsive):
			code = ErrCodeWorkerUnresponsive
		default:
			if strings.HasPrefix(err.Error(), "command rejected") {
				code = ErrCodeCommandRejected
				status = http.StatusBadRequest
			}
		}
		httpjson.WriteError(w, status, code, err.Error())
		return
	}
	httpjson.Write(w, http.StatusOK, result)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	status := s.status()
	httpjson.Write(w, http.StatusOK, HealthStatus{
		UptimeSeconds: time.Since(s.startedAt).Seconds(),
		StartedAt:     s.startedAt,
		GOOS:          runtime.GOOS,
		GOARCH:        runtime.GOARCH,
		SessionState:  status.SessionState,
		TargetState:   status.TargetState,
	})
}

func timeoutFromRequest(ms int, fallback time.Duration) time.Duration {
	if ms <= 0 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}
