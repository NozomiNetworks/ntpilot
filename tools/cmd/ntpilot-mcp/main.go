package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
)

func main() {
	var (
		configFile = flag.String("config", envOr("MCP_CONFIG", ""), "Path to YAML config file")
		httpAddr   = flag.String("http-addr", envOr("MCP_HTTP_ADDR", ""), "Serve MCP over streamable HTTP on this address instead of stdio")
		httpPath   = flag.String("http-path", envOr("MCP_HTTP_PATH", "/mcp"), "HTTP path for the streamable MCP endpoint when -http-addr is set")
		noSmoke    = flag.Bool("no-smoke", false, "Skip startup smoke test")
		usbTools   = flag.Bool("usb", envOr("MCP_USB", "") != "", "Register the USB-specific tools (usb_simulator_*, usb_status, pnp_*)")
	)
	flag.Parse()

	log.SetOutput(os.Stderr) // MCP uses stdout for JSON-RPC

	var orchCfg *mcp.OrchestratorConfig

	if *configFile != "" {
		cfg, err := mcp.LoadConfig(*configFile)
		if err != nil {
			log.Fatalf("failed to load config: %v", err)
		}
		orchCfg = cfg.ToOrchestratorConfig()
		log.Printf("loaded config from %s", *configFile)
	} else {
		fmt.Fprintf(os.Stderr, "Usage: %s -config config.yaml [-usb]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "A YAML config file is required (normally vm-manager credentials plus VM and snapshot names).\n\n")
		flag.PrintDefaults()
		os.Exit(1)
	}

	orch := mcp.NewOrchestrator(orchCfg)
	if orch.Portal != nil {
		checkCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := orch.Portal.ValidateConfiguredSnapshots(checkCtx); err != nil {
			cancel()
			log.Fatalf("CONFIGURED SNAPSHOT CHECK FAILED: %v", err)
		}
		cancel()
	}

	// Startup reconciliation first: this resets stale state from the previous
	// session and resumes the debuggee if it's stopped at a boot breakpoint.
	log.Printf("reconciling debugger startup state...")
	startupCtx, startupCancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer startupCancel()
	if err := orch.InitializeStartup(startupCtx, false); err != nil {
		log.Fatalf("STARTUP RECONCILIATION FAILED:\n%v", err)
	}

	// Smoke test after reconciliation; the debuggee should be running now.
	if !*noSmoke {
		log.Printf("running smoke test...")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := orch.SmokeTest(ctx); err != nil {
			log.Fatalf("SMOKE TEST FAILED:\n%v", err)
		}
	}

	optionalCtx, optionalCancel := context.WithTimeout(context.Background(), 5*time.Second)
	orch.InitializeOptionalTools(optionalCtx)
	optionalCancel()

	server := gomcp.NewServer(&gomcp.Implementation{
		Name:    "ntpilot-mcp",
		Version: "0.2.0",
	}, nil)

	mcp.RegisterTools(server, orch, *usbTools)
	if *usbTools {
		log.Printf("USB tools enabled (usb_simulator_*, usb_status, pnp_*)")
	}

	log.Printf("starting MCP orchestrator")
	if *httpAddr != "" {
		streamableHandler := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server {
			return server
		}, &gomcp.StreamableHTTPOptions{JSONResponse: true, Stateless: true})
		mux := http.NewServeMux()
		mux.Handle(*httpPath, streamableHandler)
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		})
		httpServer := &http.Server{
			Addr:              *httpAddr,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			// hard_reset is allowed to run up to 15 minutes, so the HTTP server
			// must allow responses to remain open longer than that contract.
			WriteTimeout: 20 * time.Minute,
		}
		log.Printf("streamable MCP listening on http://%s%s", *httpAddr, *httpPath)
		log.Printf("health check listening on http://%s/healthz", *httpAddr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server failed: %v", err)
		}
		return
	}

	if err := server.Run(context.Background(), &gomcp.StdioTransport{}); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
