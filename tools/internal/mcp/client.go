// Package mcp implements the MCP orchestrator for USB device testing.
package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// apiResponse is the standard envelope returned by WinExecutor and WinDBGRemote.
type apiResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *APIError       `json:"error,omitempty"`
}

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// --- WinExecutor types ---

type FileUploadReq struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	Overwrite     bool   `json:"overwrite"`
	CreateDirs    bool   `json:"create_dirs"`
}

type FileUploadResp struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type FileDownloadReq struct {
	Path string `json:"path"`
}

type FileDownloadResp struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
}

type FileDeleteReq struct {
	Path      string `json:"path"`
	MissingOK bool   `json:"missing_ok"`
}

type FileDeleteResp struct {
	Path    string `json:"path"`
	Deleted bool   `json:"deleted"`
}

type ProcessRunReq struct {
	Command    []string          `json:"command"`
	RequestID  string            `json:"request_id,omitempty"`
	TimeoutMs  int               `json:"timeout_ms,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	StdoutMode string            `json:"stdout_mode,omitempty"`
	StderrMode string            `json:"stderr_mode,omitempty"`
}

type JobStatus struct {
	JobID           string    `json:"job_id"`
	RequestID       string    `json:"request_id,omitempty"`
	State           string    `json:"state"`
	TimedOut        bool      `json:"timed_out,omitempty"`
	PID             int       `json:"pid,omitempty"`
	ExitCode        *int      `json:"exit_code,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	StartedAt       time.Time `json:"started_at,omitempty"`
	EndedAt         time.Time `json:"ended_at,omitempty"`
	Stdout          string    `json:"stdout"`
	Stderr          string    `json:"stderr"`
	StdoutTruncated bool      `json:"stdout_truncated"`
	StderrTruncated bool      `json:"stderr_truncated"`
}

type ProcessStopReq struct {
	TimeoutMs int `json:"timeout_ms"`
}

type ProcessResetReq struct {
	KillAllJobs      bool       `json:"kill_all_jobs"`
	KillPathPrefixes []string   `json:"kill_path_prefixes,omitempty"`
	CleanupCommands  [][]string `json:"cleanup_commands,omitempty"`
}

type CleanupCommandResult struct {
	Command  []string `json:"command"`
	ExitCode int      `json:"exit_code"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"`
}

type ProcessResetResp struct {
	KilledJobIDs          []string               `json:"killed_job_ids"`
	KilledPathProcessIDs  []int                  `json:"killed_path_process_ids"`
	CleanupCommandResults []CleanupCommandResult `json:"cleanup_command_results,omitempty"`
}

// --- WinDBGRemote types ---

type DebuggerStatus struct {
	SessionState     string `json:"session_state"`
	TargetState      string `json:"target_state"`
	LastStopReason   string `json:"last_stop_reason,omitempty"`
	LastEvent        string `json:"last_event,omitempty"`
	LastTransitionAt string `json:"last_transition_at,omitempty"`
	// TargetReachable separates wire-verified reachability from SessionState,
	// which only describes local DbgEng ownership. Nil means the helper does
	// not report it (an older dbgeng-rest); false means it reports the target
	// as not having answered.
	TargetReachable *bool  `json:"target_reachable,omitempty"`
	LastWireEventAt string `json:"last_wire_event_at,omitempty"`
	Warning         string `json:"warning,omitempty"`
}

// WireReachable reports whether the target has proven itself on the wire, and
// whether the helper reported reachability at all. "attached/running" on its
// own is never proof: a kernel attach arms KDNET without reaching the target
// and the engine then answers GO from cache.
func (s *DebuggerStatus) WireReachable() (reachable bool, reported bool) {
	if s == nil || s.TargetReachable == nil {
		return false, false
	}
	return *s.TargetReachable, true
}

type TimeoutReq struct {
	TimeoutMs int `json:"timeout_ms"`
}

type CommandReq struct {
	Command   string `json:"command"`
	TimeoutMs int    `json:"timeout_ms"`
}

type CommandResp struct {
	Output            string `json:"output"`
	TargetStateBefore string `json:"target_state_before"`
	TargetStateAfter  string `json:"target_state_after"`
	TimedOut          bool   `json:"timed_out"`
}

type HealthResp struct {
	UptimeSeconds float64 `json:"uptime_seconds"`
	StartedAt     string  `json:"started_at"`
	GOOS          string  `json:"goos"`
	GOArch        string  `json:"goarch"`
	// WinExecutor-specific
	JobStorageOK *bool `json:"job_storage_ok,omitempty"`
	// WinDBGRemote-specific
	SessionState string `json:"session_state,omitempty"`
	TargetState  string `json:"target_state,omitempty"`
}

// HTTPClient wraps HTTP calls to a WinExecutor or WinDBGRemote server.
type HTTPClient struct {
	BaseURL  string
	Username string
	Password string
	client   *http.Client
}

// NewHTTPClient creates a service client for the given vm-manager route with
// basic auth, and controls whether the endpoint certificate is verified.
func NewHTTPClient(baseURL, username, password string, verifySSL bool) *HTTPClient {
	return &HTTPClient{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Username: username,
		Password: password,
		client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: !verifySSL},
			},
		},
	}
}

func (c *HTTPClient) do(ctx context.Context, method, path string, body any, result any) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Username != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("http request to %s: %w", path, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	var envelope apiResponse
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		text := strings.TrimSpace(string(respBody))
		if len(text) > 160 {
			text = text[:160] + "..."
		}
		if text != "" {
			return fmt.Errorf("non-JSON response from %s (status %d): %s", path, resp.StatusCode, text)
		}
		return fmt.Errorf("decode response from %s (status %d): %w", path, resp.StatusCode, err)
	}
	if !envelope.OK {
		if envelope.Error != nil {
			return envelope.Error
		}
		return fmt.Errorf("request to %s failed (status %d)", path, resp.StatusCode)
	}
	if result != nil && len(envelope.Result) > 0 {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			return fmt.Errorf("decode result from %s: %w", path, err)
		}
	}
	return nil
}

// --- WinExecutor methods ---

func (c *HTTPClient) Health(ctx context.Context) (*HealthResp, error) {
	var r HealthResp
	if err := c.do(ctx, "GET", "/health", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) FileUpload(ctx context.Context, req *FileUploadReq) (*FileUploadResp, error) {
	var r FileUploadResp
	if err := c.do(ctx, "POST", "/files/upload", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) FileDownload(ctx context.Context, req *FileDownloadReq) (*FileDownloadResp, error) {
	var r FileDownloadResp
	if err := c.do(ctx, "POST", "/files/download", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) FileDelete(ctx context.Context, req *FileDeleteReq) (*FileDeleteResp, error) {
	var r FileDeleteResp
	if err := c.do(ctx, "POST", "/files/delete", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessRun(ctx context.Context, req *ProcessRunReq) (*JobStatus, error) {
	var r JobStatus
	if err := c.do(ctx, "POST", "/process/run", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessList(ctx context.Context) ([]JobStatus, error) {
	var r []JobStatus
	if err := c.do(ctx, "GET", "/process/list", nil, &r); err != nil {
		return nil, err
	}
	return r, nil
}

func (c *HTTPClient) ProcessStatus(ctx context.Context, jobID string) (*JobStatus, error) {
	var r JobStatus
	if err := c.do(ctx, "GET", "/process/status/"+jobID, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessByRequest(ctx context.Context, requestID string) (*JobStatus, error) {
	var r JobStatus
	if err := c.do(ctx, "GET", "/process/by-request/"+requestID, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessReset(ctx context.Context, req *ProcessResetReq) (*ProcessResetResp, error) {
	var r ProcessResetResp
	if err := c.do(ctx, "POST", "/reset", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessKill(ctx context.Context, jobID string) (*JobStatus, error) {
	var r JobStatus
	if err := c.do(ctx, "POST", "/process/kill/"+jobID, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) ProcessStop(ctx context.Context, jobID string, req *ProcessStopReq) (*JobStatus, error) {
	var r JobStatus
	if err := c.do(ctx, "POST", "/process/stop/"+jobID, req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// --- WinDBGRemote methods ---

// Attach starts the debugger session: on a managed windbgremote this starts a
// dbgeng-rest helper if needed, then attaches (always non-breaking) to the
// kernel target.
func (c *HTTPClient) Attach(ctx context.Context) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "POST", "/attach", struct{}{}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Detach ends the debugger session and, on a managed windbgremote, kills the
// dbgeng-rest helper, releasing the kernel transport until the next Attach.
func (c *HTTPClient) Detach(ctx context.Context) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "POST", "/detach", struct{}{}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) TargetStatus(ctx context.Context) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "GET", "/target/status", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) TargetInterrupt(ctx context.Context, req *TimeoutReq) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "POST", "/target/interrupt", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) TargetResume(ctx context.Context, req *TimeoutReq) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "POST", "/target/resume", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) Command(ctx context.Context, req *CommandReq) (*CommandResp, error) {
	var r CommandResp
	if err := c.do(ctx, "POST", "/command", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) DebuggerReset(ctx context.Context) (*DebuggerStatus, error) {
	var r DebuggerStatus
	if err := c.do(ctx, "POST", "/reset", struct{}{}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (c *HTTPClient) StepCommand(ctx context.Context, req *CommandReq) (*CommandResp, error) {
	var r CommandResp
	if err := c.do(ctx, "POST", "/step", req, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
