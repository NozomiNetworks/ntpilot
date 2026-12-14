package windbgremote

import "time"

// REST route constants shared by the built-in server and proxy backend.
const (
	RouteAttach          = "/attach"
	RouteDetach          = "/detach"
	RouteReset           = "/reset"
	RouteTargetStatus    = "/target/status"
	RouteTargetInterrupt = "/target/interrupt"
	RouteTargetResume    = "/target/resume"
	RouteCommand         = "/command"
	RouteStep            = "/step"
	RouteHealth          = "/health"
)

// REST error code constants shared by the built-in server, proxy backend, and
// future external helpers that preserve the same API surface.
const (
	ErrCodeInvalidJSON      = "INVALID_JSON"
	ErrCodeAttachFailed     = "ATTACH_FAILED"
	ErrCodeDetachFailed     = "DETACH_FAILED"
	ErrCodeResetFailed      = "RESET_FAILED"
	ErrCodeInterruptFailed  = "INTERRUPT_FAILED"
	ErrCodeResumeFailed     = "RESUME_FAILED"
	ErrCodeCommandFailed    = "COMMAND_FAILED"
	ErrCodeSessionNotReady  = "SESSION_NOT_READY"
	ErrCodeTargetNotStopped = "TARGET_NOT_STOPPED"
	ErrCodeCommandRejected  = "COMMAND_REJECTED"
	// A break-in timed out without any event delivery: the target is not
	// answering on the kernel transport.
	ErrCodeTargetUnresponsive = "TARGET_UNRESPONSIVE"
	// The helper's bounded native/session worker wait expired. The command may
	// still be executing and its outcome is unknown; clients must not replay it.
	ErrCodeWorkerUnresponsive = "WORKER_UNRESPONSIVE"
)

// HealthStatus is the JSON shape returned by GET /health.
type HealthStatus struct {
	UptimeSeconds float64      `json:"uptime_seconds"`
	StartedAt     time.Time    `json:"started_at"`
	GOOS          string       `json:"goos"`
	GOARCH        string       `json:"goarch"`
	SessionState  SessionState `json:"session_state"`
	TargetState   TargetState  `json:"target_state"`
}
