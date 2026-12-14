// Package portal is the vm-manager HTTP client used by the MCP orchestrator.
// See docs/portal-api.md for the endpoint reference.
package portal

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Config describes the vm-manager endpoint and the two lab VMs used by MCP.
type Config struct {
	URL       string `yaml:"url"`
	Username  string `yaml:"username"`
	Password  string `yaml:"password"`
	VerifySSL bool   `yaml:"verify_ssl"`

	DebuggerVM       string `yaml:"debugger_vm"`
	DebuggeeVM       string `yaml:"debuggee_vm"`
	DebuggerSnapshot string `yaml:"debugger_snapshot"`
	DebuggeeSnapshot string `yaml:"debuggee_snapshot"`
}

// Enabled reports whether the portal block is populated enough to build a client.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.URL) != ""
}

// Validate checks the fields required for every vm-manager operation.
func (c Config) Validate() error {
	if strings.TrimSpace(c.URL) == "" {
		return fmt.Errorf("vm_manager.url is required")
	}
	if strings.TrimSpace(c.Username) == "" {
		return fmt.Errorf("vm_manager.username is required")
	}
	if strings.TrimSpace(c.Password) == "" {
		return fmt.Errorf("vm_manager.password is required")
	}
	if strings.TrimSpace(c.DebuggerVM) == "" {
		return fmt.Errorf("vm_manager.debugger_vm is required")
	}
	if strings.TrimSpace(c.DebuggeeVM) == "" {
		return fmt.Errorf("vm_manager.debuggee_vm is required")
	}
	if strings.TrimSpace(c.DebuggerSnapshot) == "" {
		return fmt.Errorf("vm_manager.debugger_snapshot is required")
	}
	if strings.TrimSpace(c.DebuggeeSnapshot) == "" {
		return fmt.Errorf("vm_manager.debuggee_snapshot is required")
	}
	return nil
}

// Client talks to vm-manager over HTTPS with Basic auth.
type Client struct {
	cfg     Config
	baseURL string
	client  *http.Client
}

// NewClient builds a vm-manager client from config. Request contexts are the
// sole timeout authority so lifecycle operations are not cut off mid-restore.
func NewClient(cfg Config) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Client{
		cfg:     cfg,
		baseURL: strings.TrimRight(strings.TrimSpace(cfg.URL), "/"),
		client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: !cfg.VerifySSL},
			},
		},
	}, nil
}

// DebuggerVM / DebuggeeVM expose the configured VM names.
func (c *Client) DebuggerVM() string       { return c.cfg.DebuggerVM }
func (c *Client) DebuggeeVM() string       { return c.cfg.DebuggeeVM }
func (c *Client) DebuggerSnapshot() string { return c.cfg.DebuggerSnapshot }
func (c *Client) DebuggeeSnapshot() string { return c.cfg.DebuggeeSnapshot }

// envelope is the standard portal JSON response wrapper.
type envelope struct {
	Success   bool            `json:"success"`
	Error     string          `json:"error"`
	Code      string          `json:"code"`
	Message   string          `json:"message"`
	Output    string          `json:"output"`
	VMs       json.RawMessage `json:"vms"`
	Snapshots json.RawMessage `json:"snapshots"`
}

// VMInfo is one entry from GET /api/vms (only the fields we consume).
type VMInfo struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Status string `json:"status"`
	IP     string `json:"ip"`
}

// SnapshotInfo is one qcow2 internal snapshot returned by vm-manager.
type SnapshotInfo struct {
	ID          string `json:"id"`
	Tag         string `json:"tag"`
	VMSize      string `json:"vmSize"`
	VMStateSize int64  `json:"vmStateSize"`
	Date        string `json:"date"`
	VMClock     string `json:"vmClock"`
}

var snapshotNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func validateSnapshotName(snapshot string) error {
	if !snapshotNamePattern.MatchString(snapshot) {
		return fmt.Errorf("invalid snapshot name %q: expected 1-128 letters, numbers, dots, hyphens, or underscores", snapshot)
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string) (*envelope, error) {
	return c.doJSON(ctx, method, path, nil)
}

func (c *Client) doJSON(ctx context.Context, method, path string, requestBody any) (*envelope, error) {
	var bodyReader io.Reader
	if requestBody != nil {
		body, err := json.Marshal(requestBody)
		if err != nil {
			return nil, fmt.Errorf("encode portal request: %w", err)
		}
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth(c.cfg.Username, c.cfg.Password)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("portal request to %s: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read portal response: %w", err)
	}

	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode portal response from %s (status %d): %w", path, resp.StatusCode, err)
	}
	if !env.Success {
		if env.Error != "" {
			return &env, fmt.Errorf("portal %s failed: %s", path, env.Error)
		}
		return &env, fmt.Errorf("portal %s failed (status %d)", path, resp.StatusCode)
	}
	return &env, nil
}

// ResetVM issues a lifecycle reset (reboot) for the named VM.
func (c *Client) ResetVM(ctx context.Context, name string) error {
	_, err := c.do(ctx, http.MethodPost, "/api/vms/"+url.PathEscape(name)+"/reset")
	return err
}

// StartVM powers the named VM on.
func (c *Client) StartVM(ctx context.Context, name string) error {
	_, err := c.do(ctx, http.MethodPost, "/api/vms/"+url.PathEscape(name)+"/start")
	return err
}

// StopVM powers the named VM off.
func (c *Client) StopVM(ctx context.Context, name string) error {
	_, err := c.do(ctx, http.MethodPost, "/api/vms/"+url.PathEscape(name)+"/stop")
	return err
}

// RestoreSnapshot restores the named qcow2 snapshot on the VM.
func (c *Client) RestoreSnapshot(ctx context.Context, name, snapshot string) error {
	if err := validateSnapshotName(snapshot); err != nil {
		return err
	}
	path := "/api/vms/" + url.PathEscape(name) + "/snapshots/" + url.PathEscape(snapshot) + "/restore"
	_, err := c.do(ctx, http.MethodPost, path)
	return err
}

// ListSnapshots returns the qcow2 internal snapshots belonging to a VM.
func (c *Client) ListSnapshots(ctx context.Context, name string) ([]SnapshotInfo, error) {
	path := "/api/vms/" + url.PathEscape(name) + "/snapshots"
	env, err := c.do(ctx, http.MethodGet, path)
	if err != nil {
		return nil, err
	}
	var snapshots []SnapshotInfo
	if len(env.Snapshots) > 0 {
		if err := json.Unmarshal(env.Snapshots, &snapshots); err != nil {
			return nil, fmt.Errorf("decode snapshot list: %w", err)
		}
	}
	return snapshots, nil
}

// CreateSnapshot creates a live or offline qcow2 snapshot for a VM.
func (c *Client) CreateSnapshot(ctx context.Context, name, snapshot string) error {
	if err := validateSnapshotName(snapshot); err != nil {
		return err
	}
	path := "/api/vms/" + url.PathEscape(name) + "/snapshots"
	_, err := c.doJSON(ctx, http.MethodPost, path, map[string]string{"snapshot": snapshot})
	return err
}

// DeleteSnapshot removes a qcow2 snapshot from a VM.
func (c *Client) DeleteSnapshot(ctx context.Context, name, snapshot string, force ...bool) error {
	if err := validateSnapshotName(snapshot); err != nil {
		return err
	}
	path := "/api/vms/" + url.PathEscape(name) + "/snapshots/" + url.PathEscape(snapshot)
	if len(force) > 0 && force[0] {
		path += "?force=true"
	}
	_, err := c.do(ctx, http.MethodDelete, path)
	return err
}

// ValidateConfiguredSnapshots checks both restore baselines before MCP serves tools.
func (c *Client) ValidateConfiguredSnapshots(ctx context.Context) error {
	for _, item := range []struct{ vm, tag string }{
		{c.cfg.DebuggerVM, c.cfg.DebuggerSnapshot},
		{c.cfg.DebuggeeVM, c.cfg.DebuggeeSnapshot},
	} {
		snapshots, err := c.ListSnapshots(ctx, item.vm)
		if err != nil {
			return fmt.Errorf("list snapshots for %s: %w", item.vm, err)
		}
		matches := 0
		for _, snapshot := range snapshots {
			if snapshot.Tag == item.tag {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("configured snapshot %q for %s has %d matches; expected exactly one", item.tag, item.vm, matches)
		}
	}
	return nil
}

// ListVMs returns the current VM inventory with live status.
func (c *Client) ListVMs(ctx context.Context) ([]VMInfo, error) {
	env, err := c.do(ctx, http.MethodGet, "/api/vms")
	if err != nil {
		return nil, err
	}
	var vms []VMInfo
	if len(env.VMs) > 0 {
		if err := json.Unmarshal(env.VMs, &vms); err != nil {
			return nil, fmt.Errorf("decode vm list: %w", err)
		}
	}
	return vms, nil
}

// ScreenshotOptions tunes a VNC capture. A nil field is left to the portal's
// own default (scale 0.5, no width cap, maximum compression); set Scale to 1
// for native pixels, or CompressLevel to 0 for no compression.
type ScreenshotOptions struct {
	Scale         *float64
	MaxWidth      *int
	CompressLevel *int
}

// Screenshot is a captured VM display, already scaled and PNG-encoded by the
// portal. Width/Height describe the delivered image, not the guest screen.
type Screenshot struct {
	VM     string
	PNG    []byte
	Width  int
	Height int
}

// Screenshot captures the current display of the named VM from its VNC server.
// It only needs the QEMU VM running; the guest OS and its services may be
// hung, stopped in the debugger, or still booting.
func (c *Client) Screenshot(ctx context.Context, name string, opts ScreenshotOptions) (*Screenshot, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("vm name is required")
	}

	query := url.Values{}
	if opts.Scale != nil {
		query.Set("scale", strconv.FormatFloat(*opts.Scale, 'f', -1, 64))
	}
	if opts.MaxWidth != nil {
		query.Set("max_width", strconv.Itoa(*opts.MaxWidth))
	}
	if opts.CompressLevel != nil {
		query.Set("compress_level", strconv.Itoa(*opts.CompressLevel))
	}
	path := "/api/vms/" + url.PathEscape(name) + "/screenshot"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.SetBasicAuth(c.cfg.Username, c.cfg.Password)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("portal request to %s: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read portal response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var env envelope
		if json.Unmarshal(body, &env) == nil && env.Error != "" {
			return nil, fmt.Errorf("portal %s failed: %s", path, env.Error)
		}
		return nil, fmt.Errorf("portal %s failed (status %d)", path, resp.StatusCode)
	}

	shot := &Screenshot{VM: name, PNG: body}
	shot.Width, _ = strconv.Atoi(resp.Header.Get("X-Screenshot-Width"))
	shot.Height, _ = strconv.Atoi(resp.Header.Get("X-Screenshot-Height"))
	return shot, nil
}
