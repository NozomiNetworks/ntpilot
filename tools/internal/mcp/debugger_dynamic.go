package mcp

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Tuning for the blocking resume path. The wait window is how long we block for
// the target to hit its next event before returning with it still running.
var (
	debuggeeContinueDefaultWait = 30 * time.Second
	debuggeeContinueMaxWait     = 10 * time.Minute
)

// ResumeResp reports the outcome of resuming the debuggee and (optionally)
// waiting for its next stop. Stopped distinguishes "hit a
// breakpoint/exception/bugcheck" from "wait window elapsed while still running".
type ResumeResp struct {
	Stopped      bool   `json:"stopped"`
	TargetState  string `json:"target_state"`
	StopReason   string `json:"stop_reason,omitempty"`
	LastEvent    string `json:"last_event,omitempty"`
	BugcheckCode string `json:"bugcheck_code,omitempty"`
	BSODDetected bool   `json:"bsod_detected,omitempty"`
	WaitedMs     int    `json:"waited_ms"`
	Warning      string `json:"warning,omitempty"`
}

// resumeAndWait resumes the debuggee (if stopped) and blocks until it next stops
// or the wait window elapses, classifying the stop (breakpoint/exception/
// bugcheck) in one call. It backs the waitMs > 0 path of DebuggeeResume.
func (o *Orchestrator) resumeAndWait(ctx context.Context, waitMs int) (*ResumeResp, error) {
	o.dbgMu.Lock()

	if o.WinDBG == nil {
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}

	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	if st.SessionState != "attached" {
		o.dbgMu.Unlock()
		return nil, debuggerSessionNotReadyError(st, "continue")
	}

	switch st.TargetState {
	case "stopped":
		// Release execution to reach the next event. Clear stoppedByUs first:
		// if the wait elapses with the target running, it is running freely.
		o.stoppedByUs = false
		if _, err = o.WinDBG.TargetResume(ctx, &TimeoutReq{TimeoutMs: 10000}); err != nil {
			o.dbgMu.Unlock()
			return nil, fmt.Errorf("DEBUGGER_RESUME_FAILED: %w", err)
		}
	case "running":
		// Already executing: just wait for the next event.
	default:
		o.dbgMu.Unlock()
		return nil, fmt.Errorf("DEBUGGER_TARGET_STATE_UNKNOWN: target is %s; cannot continue", st.TargetState)
	}
	o.dbgMu.Unlock()

	wait := time.Duration(waitMs) * time.Millisecond
	if wait <= 0 {
		wait = debuggeeContinueDefaultWait
	}
	if wait > debuggeeContinueMaxWait {
		wait = debuggeeContinueMaxWait
	}

	// verifyDebuggeeStateAfterResume polls TargetStatus (a lock-free read) until
	// the target leaves "running" or the window elapses, so we do not hold dbgMu
	// across the long wait and starve status/other tools.
	start := time.Now()
	final, err := o.verifyDebuggeeStateAfterResume(ctx, wait)
	if err != nil {
		return nil, err
	}
	resp := &ResumeResp{
		TargetState: final.TargetState,
		StopReason:  final.LastStopReason,
		LastEvent:   strings.TrimSpace(final.LastEvent),
		WaitedMs:    int(time.Since(start) / time.Millisecond),
	}

	switch final.TargetState {
	case "running":
		resp.Warning = fmt.Sprintf("target still running after %s; no breakpoint or event fired. Call dbg_resume again to keep waiting, or dbg_stop to force a break.", wait)
		return resp, nil
	case "unresponsive":
		resp.Warning = "target is unresponsive: the kernel transport is not answering (often a completed bugcheck). Recovery usually requires power-cycling the debuggee (vm_reset_async, or vm_restore_async for a clean snapshot)."
		return resp, nil
	}

	// Stopped at an event.
	resp.Stopped = true
	if final.LastStopReason == "bugcheck" {
		resp.BSODDetected = true
		resp.BugcheckCode = o.fetchBugcheckCode(ctx)
		resp.Warning = "the debuggee bugchecked; use dbg_cmd (e.g. !analyze -v) to investigate, then dbg_resume to reboot/resume"
		// Leave stoppedByUs false: a bugcheck means a reboot is pending, so the
		// next resume must reconcile and invalidate stale simulator/job state.
		return resp, nil
	}

	// A clean kernel break (breakpoint/exception/interrupt) preserves guest
	// state, so a later dbg_resume must not invalidate it.
	o.dbgMu.Lock()
	o.stoppedByUs = true
	o.dbgMu.Unlock()
	return resp, nil
}

// fetchBugcheckCode asks the debugger for the current bugcheck code. Best
// effort: returns "" if unavailable.
func (o *Orchestrator) fetchBugcheckCode(ctx context.Context) string {
	if o.WinDBG == nil {
		return ""
	}
	o.dbgMu.Lock()
	resp, err := o.WinDBG.Command(ctx, &CommandReq{Command: ".bugcheck", TimeoutMs: 5000})
	o.dbgMu.Unlock()
	if err == nil && resp != nil {
		if code, ok := parseBugcheckCode(resp.Output); ok {
			return code
		}
	}
	return ""
}

// --- Structured breakpoints ---

// BreakpointInfo is one parsed entry from WinDbg `bl` output.
type BreakpointInfo struct {
	ID       int    `json:"id"`
	Enabled  bool   `json:"enabled"`
	Deferred bool   `json:"deferred,omitempty"`
	Address  string `json:"address,omitempty"`
	Location string `json:"location,omitempty"`
	Raw      string `json:"raw"`
}

// BreakpointResp is the result of a windbg_breakpoint action.
type BreakpointResp struct {
	Action      string           `json:"action"`
	Command     string           `json:"command,omitempty"`
	Breakpoints []BreakpointInfo `json:"breakpoints"`
	Output      string           `json:"output,omitempty"`
	Note        string           `json:"note,omitempty"`
}

// WinDBGBreakpoint manages kernel breakpoints through a structured interface.
// It emits the correct WinDbg command for the request (defaulting symbolic
// targets to a deferred `bu` breakpoint that arms on module load, which is the
// reliable choice for dynamically-loaded drivers where a plain `bp` may never
// bind) and parses `bl` back into structured entries. The target must be
// stopped, like dbg_cmd.
func (o *Orchestrator) WinDBGBreakpoint(ctx context.Context, action, location string, hardware bool, access string, size int, id string) (*BreakpointResp, error) {
	o.dbgMu.Lock()
	defer o.dbgMu.Unlock()

	if o.WinDBG == nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: WinDBGRemote is not configured")
	}

	st, err := o.WinDBG.TargetStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("DEBUGGER_UNAVAILABLE: cannot reach WinDBGRemote: %w", err)
	}
	if st.SessionState != "attached" {
		return nil, debuggerSessionNotReadyError(st, "manage breakpoints")
	}
	if st.TargetState != "stopped" {
		return nil, fmt.Errorf("DEBUGGER_TARGET_RUNNING: target is %s, must be stopped to manage breakpoints; use dbg_stop first", st.TargetState)
	}

	resp := &BreakpointResp{Action: action}

	switch action {
	case "set":
		cmd, err := breakpointSetCommand(location, hardware, access, size)
		if err != nil {
			return nil, err
		}
		resp.Command = cmd
		out, err := o.runBreakpointCommand(ctx, cmd)
		if err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			resp.Note = trimmed
		}
	case "clear":
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, fmt.Errorf("BREAKPOINT_ID_REQUIRED: action=clear needs an id from the breakpoint list, or * to clear all")
		}
		cmd := "bc " + id
		resp.Command = cmd
		out, err := o.runBreakpointCommand(ctx, cmd)
		if err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			resp.Note = trimmed
		}
	case "list":
		// Handled by the shared bl below.
	default:
		return nil, fmt.Errorf("BREAKPOINT_ACTION_INVALID: action must be set, list, or clear (got %q)", action)
	}

	// Always return the resulting breakpoint list.
	blOut, err := o.runBreakpointCommand(ctx, "bl")
	if err != nil {
		return nil, err
	}
	resp.Output = blOut
	resp.Breakpoints = parseBreakpointList(blOut)
	return resp, nil
}

func (o *Orchestrator) runBreakpointCommand(ctx context.Context, cmd string) (string, error) {
	resp, err := o.WinDBG.Command(ctx, &CommandReq{Command: cmd, TimeoutMs: 20000})
	if err != nil {
		return "", fmt.Errorf("DEBUGGER_COMMAND_FAILED: %q: %w", cmd, err)
	}
	return resp.Output, nil
}

// breakpointSetCommand builds the WinDbg command for a set request. Symbolic
// software targets use `bu` (deferred, resolves on module load); raw addresses
// use `bp`; hardware targets use `ba <access> <size> <target>`.
func breakpointSetCommand(location string, hardware bool, access string, size int) (string, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return "", fmt.Errorf("BREAKPOINT_LOCATION_REQUIRED: action=set needs a location (module!symbol or address)")
	}

	if hardware {
		access = strings.ToLower(strings.TrimSpace(access))
		if access == "" {
			access = "e"
		}
		switch access {
		case "e", "r", "w", "i":
		default:
			return "", fmt.Errorf("BREAKPOINT_ACCESS_INVALID: hardware access must be e, r, w, or i (got %q)", access)
		}
		if size == 0 {
			size = 1
		}
		switch size {
		case 1, 2, 4, 8:
		default:
			return "", fmt.Errorf("BREAKPOINT_SIZE_INVALID: hardware size must be 1, 2, 4, or 8 (got %d)", size)
		}
		return fmt.Sprintf("ba %s %d %s", access, size, location), nil
	}

	if breakpointLooksLikeAddress(location) {
		return "bp " + location, nil
	}
	return "bu " + location, nil
}

// breakpointLooksLikeAddress reports whether a location is a bare address
// (all hex, optional 0x prefix and backtick separator) rather than a symbol.
func breakpointLooksLikeAddress(loc string) bool {
	l := strings.ToLower(strings.TrimSpace(loc))
	l = strings.TrimPrefix(l, "0x")
	l = strings.ReplaceAll(l, "`", "")
	if l == "" {
		return false
	}
	for _, r := range l {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

var (
	blLineRe   = regexp.MustCompile(`^\s*(\d+)\s+([edu])\b(.*)$`)
	blAddrRe   = regexp.MustCompile("([0-9a-fA-F]+`[0-9a-fA-F]+|0x[0-9a-fA-F]+)")
	blSymbolRe = regexp.MustCompile(`(\S+![^\s()]+)`)
)

// parseBreakpointList parses WinDbg `bl` output into structured entries. It is
// lenient across WinDbg build variations and always preserves the raw line.
func parseBreakpointList(output string) []BreakpointInfo {
	var out []BreakpointInfo
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		m := blLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		rest := m[3]
		bp := BreakpointInfo{
			ID:       id,
			Enabled:  m[2] == "e",
			Deferred: m[2] == "u" || strings.Contains(strings.ToLower(line), "deferred"),
			Raw:      strings.TrimSpace(line),
		}
		if addr := blAddrRe.FindString(rest); addr != "" {
			bp.Address = addr
		}
		if sym := blSymbolRe.FindString(rest); sym != "" {
			bp.Location = sym
		}
		out = append(out, bp)
	}
	return out
}
