package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
)

// screenshotTimeBudget bounds the whole tool call. The portal gives a capture
// its own 10 s deadline, so this only has to outlast a slow or retried connect.
const screenshotTimeBudget = 30 * time.Second

// VMScreenshot captures the current display of a lab VM. Unlike the guest
// tools it does not require a reachable guest service: a VNC screenshot is
// most useful precisely when the guest is hung, stopped in WinDBG, or still
// installing, so only the QEMU VM has to be running (the portal enforces that).
func (o *Orchestrator) VMScreenshot(ctx context.Context, machine Machine, opts portal.ScreenshotOptions) (*portal.Screenshot, error) {
	if o.Portal == nil {
		return nil, fmt.Errorf("VM_SCREENSHOT_UNAVAILABLE: vm-manager is not configured")
	}
	var name string
	switch machine {
	case MachineDebugger:
		name = o.Portal.DebuggerVM()
	case MachineDebuggee:
		name = o.Portal.DebuggeeVM()
	default:
		return nil, fmt.Errorf("INVALID_MACHINE: unknown machine %q; expected debugger or debuggee", machine)
	}
	return o.Portal.Screenshot(ctx, name, opts)
}

// --- vm_screenshot ---

type screenshotArgs struct {
	Machine       string   `json:"machine,omitempty" jsonschema:"Which machine to capture: debugger or debuggee. Defaults to debuggee."`
	Scale         *float64 `json:"scale,omitempty" jsonschema:"Downscale factor, 0 < scale <= 1. Defaults to 0.5; set 1 for native resolution."`
	MaxWidth      *int     `json:"max_width,omitempty" jsonschema:"Optional cap on the delivered image width in pixels. Omitted means no cap."`
	CompressLevel *int     `json:"compress_level,omitempty" jsonschema:"PNG deflate level 0-9. Defaults to 9 (smallest)."`
}

func registerVMScreenshot(server *gomcp.Server, orch *Orchestrator) {
	gomcp.AddTool(server, &gomcp.Tool{
		Name:        "vm_screenshot",
		Description: "Capture the current display of a lab VM as a small, compressed PNG read straight from its VNC framebuffer. Defaults to the debuggee; pass machine=debugger for the debugger VM. Works whenever the VM is powered on, including a guest that is hung, stopped in WinDBG, or still installing, because it does not go through the guest OS. The image is downscaled to half size by default; raise scale (max 1) or lower compress_level for more detail.",
	}, func(ctx context.Context, req *gomcp.CallToolRequest, args screenshotArgs) (*gomcp.CallToolResult, any, error) {
		machine := MachineDebuggee
		if strings.TrimSpace(args.Machine) != "" {
			parsed, err := ParseMachine(args.Machine)
			if err != nil {
				return errResult(err), nil, nil
			}
			machine = parsed
		}

		captureCtx, cancel := context.WithTimeout(ctx, screenshotTimeBudget)
		defer cancel()
		shot, err := orch.VMScreenshot(captureCtx, machine, portal.ScreenshotOptions{
			Scale:         args.Scale,
			MaxWidth:      args.MaxWidth,
			CompressLevel: args.CompressLevel,
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return screenshotResult(shot)
	})
}

// screenshotResult returns the PNG as MCP image content plus a small JSON
// metadata block, so a client that cannot render images still learns the
// delivered size and the byte count.
func screenshotResult(shot *portal.Screenshot) (*gomcp.CallToolResult, any, error) {
	meta, err := json.Marshal(map[string]any{
		"vm":     shot.VM,
		"width":  shot.Width,
		"height": shot.Height,
		"bytes":  len(shot.PNG),
	})
	if err != nil {
		return errResult(fmt.Errorf("marshal screenshot metadata: %w", err)), nil, nil
	}
	return &gomcp.CallToolResult{
		Content: []gomcp.Content{
			&gomcp.ImageContent{Data: shot.PNG, MIMEType: "image/png"},
			&gomcp.TextContent{Text: string(meta)},
		},
	}, nil, nil
}
