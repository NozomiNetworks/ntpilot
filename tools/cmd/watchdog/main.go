package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"

	"github.com/NozomiNetworks/ntpilot/internal/watchdog"
)

func main() {
	configFile := flag.String("config", "", "Path to YAML config file (required)")
	selfUpdateStage := flag.String("self-update-stage", "", "Internal: staged update directory")
	// Zero means "no parent to wait for": a bootstrap staged from outside
	// leaves the previous watchdog running, and the helper ends its task
	// instead of waiting on a pid.
	selfUpdateParent := flag.String("self-update-parent", "0", "Internal: parent watchdog PID, 0 if none")
	flag.Parse()
	if *selfUpdateStage != "" {
		pid, err := strconv.Atoi(*selfUpdateParent)
		if err != nil {
			log.Fatalf("invalid self-update parent: %v", err)
		}
		if err := watchdog.RunSelfUpdateHelper(*selfUpdateStage, pid); err != nil {
			log.Fatalf("self-update failed: %v", err)
		}
		return
	}

	if *configFile == "" {
		fmt.Fprintf(os.Stderr, "Usage: %s -config config.yaml\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Monitors and restarts services defined in the YAML config.\n\n")
		fmt.Fprintf(os.Stderr, "Example config:\n")
		fmt.Fprintf(os.Stderr, "  check_interval_sec: 10\n")
		fmt.Fprintf(os.Stderr, "  services:\n")
		fmt.Fprintf(os.Stderr, "    - name: winexecutor\n")
		fmt.Fprintf(os.Stderr, "      command: [\"C:\\\\path\\\\to\\\\winexecutor.exe\", \"-listen\", \"0.0.0.0:8443\"]\n")
		os.Exit(1)
	}

	wd, err := watchdog.NewFromFile(*configFile)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	log.Printf("watchdog starting with live configuration %s", *configFile)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := wd.Run(ctx); err != nil {
		log.Fatalf("watchdog error: %v", err)
	}
}
