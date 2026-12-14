package windbgremote

import "errors"

var ErrUnsupportedBackend = errors.New("unsupported backend")

// Sentinel errors shared by the backend proxy and HTTP handlers so command and
// step failures can be mapped to their REST error codes.
var (
	errSessionNotReady    = errors.New("session not ready")
	errTargetNotStopped   = errors.New("target not stopped")
	errTargetUnresponsive = errors.New("target unresponsive")
	errWorkerUnresponsive = errors.New("worker unresponsive")
)
