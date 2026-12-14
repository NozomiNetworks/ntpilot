package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
)

type remoteSpec struct {
	Scheme string
	Host   string
	Port   string
}

type cliConfig struct {
	Endpoint string
	User     string
	Pass     string
	Timeout  time.Duration
	JSON     bool
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("windbg-cli", flag.ContinueOnError)
	fs.SetOutput(stderr)

	cfg := cliConfig{}
	fs.StringVar(&cfg.Endpoint, "endpoint", envOr("WINDBG_ENDPOINT", envOr("WINDBG_HOST", "")), "WinDBGRemote endpoint (host:port)")
	fs.StringVar(&cfg.Endpoint, "host", envOr("WINDBG_ENDPOINT", envOr("WINDBG_HOST", "")), "Alias for -endpoint (host:port)")
	fs.StringVar(&cfg.User, "user", envOr("WINDBG_USER", "nozomi"), "HTTP Basic auth username")
	fs.StringVar(&cfg.Pass, "pass", envOr("WINDBG_PASS", ""), "HTTP Basic auth password")
	fs.DurationVar(&cfg.Timeout, "timeout", envDurationOr("WINDBG_TIMEOUT", 30*time.Second), "Command timeout for exec")
	fs.BoolVar(&cfg.JSON, "json", false, "Output in JSON format")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] status\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] health\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] resume\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] stop\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] step [p|t|pt|tt|pa|wt]\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] run <command> [args...]\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] reset\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] attach\n")
		fmt.Fprintf(stderr, "  windbg-cli [flags] [<host:port>] detach\n\n")
		fmt.Fprintf(stderr, "Aliases:\n")
		fmt.Fprintf(stderr, "  - run: cmd, exec\n")
		fmt.Fprintf(stderr, "  - stop: interrupt, break\n")
		fmt.Fprintf(stderr, "  - resume: continue\n\n")
		fmt.Fprintf(stderr, "Examples:\n")
		fmt.Fprintf(stderr, "  windbg-cli 192.168.1.108:5006 status\n")
		fmt.Fprintf(stderr, "  windbg-cli -endpoint 192.168.1.108:5006 status\n")
		fmt.Fprintf(stderr, "  export WINDBG_ENDPOINT=192.168.1.108:5006; windbg-cli resume\n")
		fmt.Fprintf(stderr, "  windbg-cli 192.168.1.108:5006 step pt\n")
		fmt.Fprintf(stderr, "  windbg-cli 192.168.1.108:5006 stop\n")
		fmt.Fprintf(stderr, "  windbg-cli 192.168.1.108:5006 run k\n")
		fmt.Fprintf(stderr, "  windbg-cli 192.168.1.108:5006 run !analyze -v\n\n")
		fmt.Fprintf(stderr, "Notes:\n")
		fmt.Fprintf(stderr, "  - Target endpoint can be set via -endpoint / -host flag, WINDBG_ENDPOINT / WINDBG_HOST env var, or positional argument.\n")
		fmt.Fprintf(stderr, "  - Command and <host:port> order can be inverted (e.g. windbg-cli run 192.168.1.108:5006 k).\n\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	args := fs.Args()
	if len(args) == 0 {
		fs.Usage()
		return 2
	}
	if cfg.Pass == "" {
		fmt.Fprintln(stderr, "error: -pass or WINDBG_PASS is required")
		return 2
	}

	remoteSpecStr, cmd, subArgs, err := parseTargetAndCommand(args, cfg.Endpoint)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n\n", err)
		fs.Usage()
		return 2
	}

	remote, ok := tryParseRemoteAddrSpec(remoteSpecStr)
	if !ok {
		fmt.Fprintf(stderr, "error: invalid host:port spec %q\n\n", remoteSpecStr)
		return 2
	}

	client := newClient(cfg, remote)
	ctx := context.Background()

	switch cmd {
	case "status":
		return runStatus(ctx, client, cfg, stdout, stderr)
	case "health":
		return runHealth(ctx, client, cfg, stdout, stderr)
	case "resume", "continue":
		return runResume(ctx, client, cfg, stdout, stderr)
	case "stop", "interrupt", "break":
		return runInterrupt(ctx, client, cfg, stdout, stderr)
	case "step":
		return runStep(ctx, client, cfg, subArgs, stdout, stderr)
	case "run", "cmd", "exec":
		return runCommand(ctx, client, cfg, subArgs, stdout, stderr)
	case "reset":
		return runReset(ctx, client, cfg, stdout, stderr)
	case "attach":
		return runAttach(ctx, client, cfg, stdout, stderr)
	case "detach":
		return runDetach(ctx, client, cfg, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "error: unknown command %q\n\n", cmd)
		fs.Usage()
		return 2
	}
}

func parseTargetAndCommand(args []string, defaultEndpoint string) (remote string, cmd string, subArgs []string, err error) {
	if len(args) == 0 {
		return "", "", nil, errors.New("no command specified")
	}

	// Case 1: <host:port> <command> [subArgs...]
	if len(args) >= 2 && !isCommand(args[0]) && isCommand(args[1]) {
		return args[0], strings.ToLower(args[1]), args[2:], nil
	}

	// Case 2: <command> ...
	if isCommand(args[0]) {
		cmdName := strings.ToLower(args[0])
		if len(args) >= 2 {
			if _, isAddr := tryParseRemoteAddrSpec(args[1]); isAddr {
				if defaultEndpoint == "" || !takesSubArgs(cmdName) {
					return args[1], cmdName, args[2:], nil
				}
			}
		}
		if defaultEndpoint != "" {
			return defaultEndpoint, cmdName, args[1:], nil
		}
		if len(args) >= 2 {
			return args[1], cmdName, args[2:], nil
		}
		return "", "", nil, errors.New("no endpoint specified (use -endpoint flag, WINDBG_ENDPOINT/WINDBG_HOST env var, or pass <host:port> argument)")
	}

	if len(args) == 1 {
		return "", "", nil, fmt.Errorf("unknown command %q", args[0])
	}
	return args[0], strings.ToLower(args[1]), args[2:], nil
}

func takesSubArgs(cmd string) bool {
	switch cmd {
	case "run", "cmd", "exec", "step":
		return true
	default:
		return false
	}
}

func isCommand(s string) bool {
	switch strings.ToLower(s) {
	case "status", "health", "resume", "continue", "stop", "interrupt", "break", "step", "run", "cmd", "exec", "reset", "attach", "detach":
		return true
	default:
		return false
	}
}

func tryParseRemoteAddrSpec(spec string) (remoteSpec, bool) {
	scheme := "https"
	if strings.HasPrefix(spec, "http://") {
		scheme = "http"
		spec = strings.TrimPrefix(spec, "http://")
	} else if strings.HasPrefix(spec, "https://") {
		scheme = "https"
		spec = strings.TrimPrefix(spec, "https://")
	}
	host, port, err := net.SplitHostPort(spec)
	if err != nil || host == "" || !isNumeric(port) {
		parts := strings.SplitN(spec, ":", 2)
		if len(parts) < 2 || parts[0] == "" || !isNumeric(parts[1]) {
			return remoteSpec{}, false
		}
		return remoteSpec{Scheme: scheme, Host: parts[0], Port: parts[1]}, true
	}
	return remoteSpec{Scheme: scheme, Host: host, Port: port}, true
}

func newClient(cfg cliConfig, remote remoteSpec) *mcp.HTTPClient {
	scheme := "https://"
	if remote.Scheme != "" {
		scheme = remote.Scheme + "://"
	}
	return mcp.NewHTTPClient(scheme+net.JoinHostPort(remote.Host, remote.Port), cfg.User, cfg.Pass, false)
}

func runStatus(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	status, err := client.TargetStatus(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func runHealth(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	resp, err := client.Health(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "health: %v\n", err)
		return 1
	}
	if cfg.JSON {
		data, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Fprintf(stdout, "%s\n", data)
		return 0
	}
	fmt.Fprintf(stdout, "uptime:  %.1fs\n", resp.UptimeSeconds)
	fmt.Fprintf(stdout, "started: %s\n", resp.StartedAt)
	fmt.Fprintf(stdout, "os/arch: %s/%s\n", resp.GOOS, resp.GOArch)
	if resp.SessionState != "" {
		fmt.Fprintf(stdout, "session: %s\n", resp.SessionState)
	}
	if resp.TargetState != "" {
		fmt.Fprintf(stdout, "target:  %s\n", resp.TargetState)
	}
	return 0
}

func runResume(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	req := &mcp.TimeoutReq{TimeoutMs: int(cfg.Timeout.Milliseconds())}
	status, err := client.TargetResume(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "resume: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func runInterrupt(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	req := &mcp.TimeoutReq{TimeoutMs: int(cfg.Timeout.Milliseconds())}
	status, err := client.TargetInterrupt(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "stop: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func runStep(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, subArgs []string, stdout, stderr io.Writer) int {
	cmdStr := "p"
	if len(subArgs) > 0 {
		cmdStr = strings.Join(subArgs, " ")
	}
	req := &mcp.CommandReq{
		Command:   cmdStr,
		TimeoutMs: int(cfg.Timeout.Milliseconds()),
	}
	resp, err := client.StepCommand(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "step: %v\n", err)
		return 1
	}
	if cfg.JSON {
		data, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Fprintf(stdout, "%s\n", data)
		if resp.TimedOut {
			return 124
		}
		return 0
	}
	if resp != nil {
		if resp.Output != "" {
			_, _ = io.WriteString(stdout, resp.Output)
			if !strings.HasSuffix(resp.Output, "\n") {
				_, _ = io.WriteString(stdout, "\n")
			}
		}
		if resp.TimedOut {
			fmt.Fprintf(stderr, "warning: step timed out\n")
			return 124
		}
	}
	return 0
}

func runCommand(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, subArgs []string, stdout, stderr io.Writer) int {
	if len(subArgs) == 0 {
		fmt.Fprintln(stderr, "error: run requires a command string (e.g. run k)")
		return 2
	}
	cmdStr := strings.Join(subArgs, " ")
	req := &mcp.CommandReq{
		Command:   cmdStr,
		TimeoutMs: int(cfg.Timeout.Milliseconds()),
	}
	resp, err := client.Command(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 1
	}
	if cfg.JSON {
		data, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Fprintf(stdout, "%s\n", data)
		if resp.TimedOut {
			return 124
		}
		return 0
	}
	if resp != nil {
		if resp.Output != "" {
			_, _ = io.WriteString(stdout, resp.Output)
			if !strings.HasSuffix(resp.Output, "\n") {
				_, _ = io.WriteString(stdout, "\n")
			}
		}
		if resp.TimedOut {
			fmt.Fprintf(stderr, "warning: command timed out\n")
			return 124
		}
	}
	return 0
}

func runReset(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	status, err := client.DebuggerReset(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "reset: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func runAttach(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	status, err := client.Attach(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "attach: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func runDetach(ctx context.Context, client *mcp.HTTPClient, cfg cliConfig, stdout, stderr io.Writer) int {
	status, err := client.Detach(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "detach: %v\n", err)
		return 1
	}
	printDebuggerStatus(stdout, status, cfg.JSON)
	return 0
}

func printDebuggerStatus(w io.Writer, status *mcp.DebuggerStatus, asJSON bool) {
	if status == nil {
		return
	}
	if asJSON {
		data, _ := json.MarshalIndent(status, "", "  ")
		fmt.Fprintf(w, "%s\n", data)
		return
	}
	fmt.Fprintf(w, "session: %s\n", status.SessionState)
	fmt.Fprintf(w, "target:  %s\n", status.TargetState)
	if status.LastStopReason != "" {
		fmt.Fprintf(w, "reason:  %s\n", status.LastStopReason)
	}
	if status.LastEvent != "" {
		fmt.Fprintf(w, "event:   %s\n", status.LastEvent)
	}
	if status.LastTransitionAt != "" {
		fmt.Fprintf(w, "at:      %s\n", status.LastTransitionAt)
	}
	if status.Warning != "" {
		fmt.Fprintf(w, "warning: %s\n", status.Warning)
	}
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envDurationOr(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}
