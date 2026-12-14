package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type DebuggerCommandFailure struct {
	Code            string `json:"code"`
	Message         string `json:"message"`
	OutcomeUnknown  bool   `json:"outcome_unknown,omitempty"`
	RecoveryState   string `json:"recovery_state,omitempty"`
	SessionState    string `json:"session_state,omitempty"`
	TargetState     string `json:"target_state,omitempty"`
	RecommendedTool string `json:"recommended_tool,omitempty"`
	cause           error
}

func (e *DebuggerCommandFailure) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *DebuggerCommandFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func debuggerCommandWord(command string) string {
	fields := strings.Fields(strings.TrimSpace(command))
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(fields[0])
}

func isDebuggerStepCommand(command string) bool {
	if strings.ContainsAny(command, ";\r\n") {
		return false
	}
	switch debuggerCommandWord(command) {
	case "t", "p", "pt", "tt", "pa", "wt":
		return true
	default:
		return false
	}
}

func preflightDebuggerCommand(command string) error {
	if debuggerCommandWord(command) == "" {
		return &DebuggerCommandFailure{Code: "DEBUGGER_COMMAND_REQUIRED", Message: "command is required"}
	}

	shellCommands := map[string]struct{}{
		"cmd": {}, "powershell": {}, "pwsh": {}, "sc": {}, "reg": {},
		"tasklist": {}, "pnputil": {}, "net": {}, "dir": {}, "type": {},
	}
	// Every segment of a `;`-separated command runs, so every segment has to be
	// checked. Judging the first word alone let "r; g" (and even a bare "g;",
	// whose first word is "g;" and matches nothing) resume the target through
	// dbg_cmd: the orchestrator went on believing the target was stopped and
	// the stop it was waiting for was lost.
	segments := strings.FieldsFunc(command, func(r rune) bool { return r == ';' || r == '\r' || r == '\n' })
	for _, segment := range segments {
		segmentWord := debuggerCommandWord(segment)
		switch segmentWord {
		case "g", "gc", "gu":
			return &DebuggerCommandFailure{
				Code:            "DEBUGGER_RESUME_COMMAND",
				Message:         fmt.Sprintf("%q resumes execution; use dbg_resume so target-state transitions are tracked safely", segmentWord),
				RecommendedTool: "dbg_resume",
			}
		}
		if _, shell := shellCommands[segmentWord]; shell {
			return &DebuggerCommandFailure{
				Code:            "DEBUGGER_SHELL_COMMAND",
				Message:         fmt.Sprintf("%q is a Windows shell command, but dbg_cmd accepts WinDbg commands only; run machine commands with vm_exec", strings.TrimSpace(segment)),
				RecommendedTool: "vm_exec",
			}
		}
	}
	return nil
}

// debuggerTimeoutHint tells the caller how to get more room when a debugger
// command reports that it hit its timeout. It names the value actually used,
// so a retry is concrete instead of a guess.
func debuggerTimeoutHint(timeoutMs int) string {
	return fmt.Sprintf(
		"the command hit its %d ms timeout_ms limit; retry with a larger timeout_ms if it legitimately needs longer (symbol-heavy extensions such as !analyze -v or !drvobj can take minutes)",
		timeoutMs,
	)
}

func (o *Orchestrator) debuggerWorkerFailure(ctx context.Context, err error) *DebuggerCommandFailure {
	failure := &DebuggerCommandFailure{
		Code:           "DEBUGGER_WORKER_UNRESPONSIVE",
		Message:        "the debugger worker did not answer within its budget; the command outcome is unknown and was not replayed",
		OutcomeUnknown: true,
		RecoveryState:  "unavailable",
		cause:          err,
	}
	if o.WinDBG == nil {
		return failure
	}

	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	healthCtx, cancelHealth := context.WithTimeout(probeCtx, 5*time.Second)
	_, healthErr := o.WinDBG.Health(healthCtx)
	cancelHealth()
	if healthErr != nil {
		failure.Message += fmt.Sprintf("; bounded health probe failed: %v", healthErr)
		return failure
	}
	failure.RecoveryState = "service_healthy"
	for {
		statusCtx, cancelStatus := context.WithTimeout(probeCtx, 5*time.Second)
		status, statusErr := o.WinDBG.TargetStatus(statusCtx)
		cancelStatus()
		if statusErr == nil && status != nil {
			failure.SessionState = status.SessionState
			failure.TargetState = status.TargetState
			if status.SessionState == "attached" {
				failure.RecoveryState = "target_unverified"
				if (status.TargetState == "running" || status.TargetState == "stopped") &&
					(status.TargetReachable == nil || *status.TargetReachable) {
					failure.RecoveryState = "ready_for_caller_retry"
					return failure
				}
			} else {
				failure.RecoveryState = "session_recovering"
			}
		}
		select {
		case <-probeCtx.Done():
			if statusErr != nil {
				failure.Message += fmt.Sprintf("; recovery status unavailable: %v", statusErr)
			}
			return failure
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func isKDNETBreakpointNoise(st *DebuggerStatus) bool {
	if st == nil || !strings.EqualFold(st.LastStopReason, "exception") {
		return false
	}
	event := strings.ToLower(st.LastEvent)
	return strings.Contains(event, "80000003") &&
		(strings.Contains(event, "kdnic") || strings.Contains(event, "dbgbreakpointwithstatus"))
}
