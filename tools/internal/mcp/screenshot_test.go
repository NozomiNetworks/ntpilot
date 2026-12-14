package mcp

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NozomiNetworks/ntpilot/internal/portal"
)

var testScreenshotPNG = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x42}

// The screenshot tool is machine-scoped like the exec tools, but it must
// default to the debuggee and reach the debugger on request.
func TestVMScreenshotTool(t *testing.T) {
	var mu sync.Mutex
	var paths, queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("X-Screenshot-Width", "960")
		w.Header().Set("X-Screenshot-Height", "540")
		_, _ = w.Write(testScreenshotPNG)
	}))
	defer server.Close()

	client, err := portal.NewClient(portal.Config{
		URL:              server.URL,
		Username:         "u",
		Password:         "p",
		DebuggerVM:       "lab-debugger",
		DebuggeeVM:       "lab-debuggee",
		DebuggerSnapshot: "clean-debugger",
		DebuggeeSnapshot: "clean-debuggee",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	orch := NewOrchestrator(&OrchestratorConfig{})
	orch.Portal = client

	mcpServer := gomcp.NewServer(&gomcp.Implementation{Name: "test", Version: "0.2.0"}, nil)
	RegisterTools(mcpServer, orch, false)
	ctx := context.Background()
	mcpClient := gomcp.NewClient(&gomcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	t1, t2 := gomcp.NewInMemoryTransports()
	if _, err := mcpServer.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcpClient.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer session.Close()

	call := func(args map[string]any) *gomcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &gomcp.CallToolParams{Name: "vm_screenshot", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		return result
	}
	lastRequest := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return paths[len(paths)-1], queries[len(queries)-1]
	}

	// No machine given: the debuggee is the default, and the PNG comes back as
	// image content with a metadata block beside it.
	result := call(map[string]any{})
	if result.IsError {
		t.Fatalf("default vm_screenshot errored: %s", textContent(result))
	}
	if len(result.Content) != 2 {
		t.Fatalf("content = %#v, want image + text", result.Content)
	}
	image, ok := result.Content[0].(*gomcp.ImageContent)
	if !ok || image.MIMEType != "image/png" {
		t.Fatalf("first content = %#v, want image/png", result.Content[0])
	}
	if !bytes.Equal(image.Data, testScreenshotPNG) {
		t.Fatalf("image bytes = %v", image.Data)
	}
	if meta := textContent(result); !strings.Contains(meta, "960") || !strings.Contains(meta, "540") {
		t.Fatalf("metadata = %s", meta)
	}
	if path, query := lastRequest(); path != "/api/vms/lab-debuggee/screenshot" || query != "" {
		t.Fatalf("default request = %s?%s", path, query)
	}

	// Explicit debugger plus tuning options: resolved to the debugger VM and
	// forwarded as query parameters.
	result = call(map[string]any{"machine": "debugger", "scale": 0.25, "max_width": 640, "compress_level": 1})
	if result.IsError {
		t.Fatalf("debugger vm_screenshot errored: %s", textContent(result))
	}
	if path, query := lastRequest(); path != "/api/vms/lab-debugger/screenshot" ||
		!strings.Contains(query, "scale=0.25") || !strings.Contains(query, "max_width=640") || !strings.Contains(query, "compress_level=1") {
		t.Fatalf("debugger request = %s?%s", path, query)
	}

	// "both" addresses the whole lab and is not valid here.
	result = call(map[string]any{"machine": "both"})
	if !result.IsError || !strings.Contains(textContent(result), "INVALID_MACHINE") {
		t.Fatalf("machine=both result = %v / %s", result.IsError, textContent(result))
	}
}
