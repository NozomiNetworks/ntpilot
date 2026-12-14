package windbgremote

import "time"

type SessionState string
type TargetState string

const (
	SessionStarting     SessionState = "starting"
	SessionAttached     SessionState = "attached"
	SessionDisconnected SessionState = "disconnected"
	SessionFailed       SessionState = "failed"
	SessionDetached     SessionState = "detached"
)

const (
	TargetRunning TargetState = "running"
	TargetStopped TargetState = "stopped"
	// TargetUnresponsive means a break-in provably failed to reach the
	// target: the debugger is attached locally but the kernel transport is
	// not answering (e.g. the debuggee is wedged at a completed bugcheck).
	TargetUnresponsive TargetState = "unresponsive"
	TargetUnknown      TargetState = "unknown"
)

// Config holds the windbgremote TLS-terminator settings. windbgremote
// terminates TLS/auth and delegates debugger control to a local dbgeng-rest
// helper. By default it launches and supervises that helper itself (deployed
// alongside windbgremote); set ManageHelper=false with an explicit BackendURL
// to point at an externally managed helper.
type Config struct {
	ListenAddr       string
	CertFile         string
	KeyFile          string
	BasicUser        string
	BasicPass        string
	ShutdownTimeout  time.Duration
	BackendURL       string
	BackendBasicUser string
	BackendBasicPass string

	// Managed dbgeng-rest helper.
	ManageHelper     bool
	HelperExe        string        // path to dbgeng-rest.exe; default: sibling of windbgremote
	HelperListen     string        // local address the helper binds (default 127.0.0.1:5007)
	HelperLogPath    string        // optional file capturing helper stdout/stderr
	KernelConnection string        // passed to the helper
	SymbolPath       string        // passed to the helper
	ExtensionPath    string        // passed to the helper
	StartupTimeout   time.Duration // passed to the helper; also bounds startup health wait
	CommandTimeout   time.Duration // passed to the helper
}

type Status struct {
	SessionState     SessionState `json:"session_state"`
	TargetState      TargetState  `json:"target_state"`
	LastStopReason   string       `json:"last_stop_reason,omitempty"`
	LastEvent        string       `json:"last_event,omitempty"`
	LastTransitionAt time.Time    `json:"last_transition_at,omitempty"`
	// TargetReachable reports wire-verified reachability, separately from
	// SessionState's local DbgEng ownership. A kernel attach arms KDNET and
	// reports "attached" without reaching the target, so attached/running is
	// not evidence that the debuggee is executing. Nil means the helper does
	// not report the field at all (an older dbgeng-rest), which is different
	// from a helper reporting false.
	TargetReachable *bool `json:"target_reachable,omitempty"`
	// LastWireEventAt is when the target last answered: a delivered event or a
	// break-in that landed. A pointer so an unset timestamp is omitted rather
	// than re-encoded as the zero time, which consumers would have to parse
	// and special-case.
	LastWireEventAt *time.Time `json:"last_wire_event_at,omitempty"`
}

// Reachable reports wire-verified reachability and whether the helper reported
// it at all. Callers that must distinguish "not reported" from "reported false"
// use the second return value; callers that only need a safe answer can treat
// unreported as unproven.
func (s Status) Reachable() (reachable bool, reported bool) {
	if s.TargetReachable == nil {
		return false, false
	}
	return *s.TargetReachable, true
}

// withdrawReachability returns the status with its reachability claim dropped,
// keeping the local session bookkeeping. Reachability is time-sensitive
// evidence: a cached "true" that can no longer be refreshed is exactly the
// stale claim this field exists to avoid.
func (s Status) withdrawReachability() Status {
	if s.TargetReachable != nil {
		unreachable := false
		s.TargetReachable = &unreachable
	}
	return s
}

type CommandResult struct {
	Output            string      `json:"output"`
	TargetStateBefore TargetState `json:"target_state_before"`
	TargetStateAfter  TargetState `json:"target_state_after"`
	TimedOut          bool        `json:"timed_out"`
}
