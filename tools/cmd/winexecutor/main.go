package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/winexecutor"
)

func main() {
	cfg := winexecutor.Config{}

	flag.StringVar(&cfg.ListenAddr, "listen", "0.0.0.0:8443", "HTTPS listen address")
	flag.StringVar(&cfg.CertFile, "cert", "", "Path to TLS certificate file")
	flag.StringVar(&cfg.KeyFile, "key", "", "Path to TLS private key file")
	flag.StringVar(&cfg.BasicUser, "basic-user", "", "HTTP Basic auth username")
	flag.StringVar(&cfg.BasicPass, "basic-pass", "", "HTTP Basic auth password / pre-shared key")
	flag.StringVar(&cfg.StorageRoot, "storage-root", ".", "Root directory for file operations")
	flag.IntVar(&cfg.JobOutputLimitBytes, "job-output-limit-bytes", 1024*1024, "Maximum captured stdout or stderr bytes per job")
	flag.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", 10*time.Second, "Graceful shutdown timeout")
	flag.Parse()

	server, err := winexecutor.NewServer(cfg)
	if err != nil {
		log.Fatalf("create server: %v", err)
	}
	basicUser, _ := server.BasicCredentials()
	log.Printf("winexecutor listening on %s", cfg.ListenAddr)
	log.Printf("basic auth username: %s", basicUser)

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
