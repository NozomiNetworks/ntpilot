package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/windbgremote"
)

func main() {
	cfg := windbgremote.Config{}

	flag.StringVar(&cfg.ListenAddr, "listen", "0.0.0.0:5006", "HTTPS listen address")
	flag.StringVar(&cfg.CertFile, "cert", "", "Path to TLS certificate file")
	flag.StringVar(&cfg.KeyFile, "key", "", "Path to TLS private key file")
	flag.StringVar(&cfg.BasicUser, "basic-user", "", "HTTP Basic auth username")
	flag.StringVar(&cfg.BasicPass, "basic-pass", "", "HTTP Basic auth password / pre-shared key")
	flag.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", 10*time.Second, "Graceful shutdown timeout")

	// Managed dbgeng-rest helper (default). windbgremote launches the native
	// helper next to itself and proxies to it over a local-only address.
	flag.BoolVar(&cfg.ManageHelper, "manage-helper", true, "Launch and supervise the local dbgeng-rest helper")
	flag.StringVar(&cfg.HelperExe, "helper-exe", "", "Path to dbgeng-rest helper (default: sibling of windbgremote)")
	flag.StringVar(&cfg.HelperListen, "helper-listen", "127.0.0.1:5007", "Local address the dbgeng-rest helper binds")
	flag.StringVar(&cfg.HelperLogPath, "helper-log", "", "Optional file capturing dbgeng-rest stdout/stderr")
	flag.StringVar(&cfg.KernelConnection, "kernel-connection", "", "Kernel debugger connection string passed to the helper")
	flag.StringVar(&cfg.SymbolPath, "symbol-path", "", "Symbol path passed to the helper")
	flag.StringVar(&cfg.ExtensionPath, "extension-path", "", "Debugger extension search path passed to the helper")
	flag.DurationVar(&cfg.StartupTimeout, "startup-timeout", 10*time.Minute, "Helper session startup timeout")
	flag.DurationVar(&cfg.CommandTimeout, "command-timeout", 3*time.Minute, "Default helper command timeout")

	// External helper (used when -manage-helper=false).
	flag.StringVar(&cfg.BackendURL, "backend-url", "", "Base URL of an externally managed dbgeng-rest helper")
	flag.StringVar(&cfg.BackendBasicUser, "backend-basic-user", "", "HTTP Basic auth username for an external helper")
	flag.StringVar(&cfg.BackendBasicPass, "backend-basic-pass", "", "HTTP Basic auth password for an external helper")
	if err := flag.CommandLine.Parse(normalizeBoolFlagArgs(os.Args[1:], "manage-helper")); err != nil {
		log.Fatalf("parse flags: %v", err)
	}

	server, err := windbgremote.NewServer(cfg)
	if err != nil {
		log.Fatalf("create server: %v", err)
	}
	user, _ := server.BasicCredentials()
	log.Printf("windbgremote listening on %s", cfg.ListenAddr)
	if cfg.ManageHelper {
		log.Printf("supervising dbgeng-rest helper on %s", cfg.HelperListen)
	} else {
		log.Printf("proxying debugger control to %s", cfg.BackendURL)
	}
	log.Printf("basic auth username: %s", user)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServeTLS()
	}()

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("server error: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Fatalf("shutdown error: %v", err)
		}
	}
}

func normalizeBoolFlagArgs(args []string, names ...string) []string {
	boolFlags := make(map[string]struct{}, len(names)*2)
	for _, name := range names {
		boolFlags["-"+name] = struct{}{}
		boolFlags["--"+name] = struct{}{}
	}

	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if _, ok := boolFlags[arg]; ok && i+1 < len(args) && isBoolLiteral(args[i+1]) {
			out = append(out, arg+"="+args[i+1])
			i++
			continue
		}
		out = append(out, arg)
	}
	return out
}

func isBoolLiteral(value string) bool {
	switch strings.ToLower(value) {
	case "1", "t", "true", "0", "f", "false":
		return true
	default:
		return false
	}
}
