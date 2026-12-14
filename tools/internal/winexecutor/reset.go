package winexecutor

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf16"

	"github.com/NozomiNetworks/ntpilot/internal/shared/httpjson"
)

type resetRequest struct {
	KillAllJobs      bool       `json:"kill_all_jobs"`
	KillPathPrefixes []string   `json:"kill_path_prefixes,omitempty"`
	CleanupCommands  [][]string `json:"cleanup_commands,omitempty"`
}

type cleanupCommandResult struct {
	Command  []string `json:"command"`
	ExitCode int      `json:"exit_code"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"`
}

type resetResponse struct {
	KilledJobIDs          []string               `json:"killed_job_ids"`
	KilledPathProcessIDs  []int                  `json:"killed_path_process_ids"`
	CleanupCommandResults []cleanupCommandResult `json:"cleanup_command_results,omitempty"`
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	var req resetRequest
	if err := httpjson.Decode(r, &req); err != nil {
		httpjson.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	resp := resetResponse{}
	if req.KillAllJobs {
		resp.KilledJobIDs = s.jobs.ResetRunning()
	}

	var err error
	if len(req.KillPathPrefixes) > 0 {
		resp.KilledPathProcessIDs, err = killProcessesByPathPrefixes(req.KillPathPrefixes)
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, "RESET_FAILED", err.Error())
			return
		}
	}

	for _, cmd := range req.CleanupCommands {
		res, err := runCleanupCommand(cmd)
		if err != nil {
			httpjson.WriteError(w, http.StatusInternalServerError, "RESET_FAILED", err.Error())
			return
		}
		resp.CleanupCommandResults = append(resp.CleanupCommandResults, res)
	}

	httpjson.Write(w, http.StatusOK, resp)
}

func killProcessesByPathPrefixes(prefixes []string) ([]int, error) {
	prefixes = normalizePrefixes(prefixes)
	if len(prefixes) == 0 {
		return nil, nil
	}
	if runtime.GOOS != "windows" {
		return nil, nil
	}

	script := buildKillByPrefixScript(prefixes)
	cmd := exec.Command("powershell", "-NoProfile", "-EncodedCommand", encodePowerShell(script))
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kill processes by prefix: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	out := strings.TrimSpace(stdout.String())
	if out == "" {
		return nil, nil
	}
	var ids []int
	for _, field := range strings.Fields(out) {
		var id int
		if _, err := fmt.Sscanf(field, "%d", &id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func normalizePrefixes(prefixes []string) []string {
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		out = append(out, strings.ToLower(prefix))
	}
	return out
}

func buildKillByPrefixScript(prefixes []string) string {
	quoted := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		quoted = append(quoted, "'"+strings.ReplaceAll(prefix, "'", "''")+"'")
	}
	return strings.Join([]string{
		"$prefixes = @(" + strings.Join(quoted, ",") + ")",
		"$killed = @()",
		"Get-CimInstance Win32_Process | ForEach-Object {",
		"  $path = $_.ExecutablePath",
		"  if ($path) {",
		"    $path = $path.ToLowerInvariant()",
		"    foreach ($prefix in $prefixes) {",
		"      if ($path.StartsWith($prefix)) {",
		"        $killed += [int]$_.ProcessId",
		"        Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue",
		"        break",
		"      }",
		"    }",
		"  }",
		"}",
		"$killed -join ' '",
	}, "\n")
}

func encodePowerShell(script string) string {
	u16 := utf16.Encode([]rune(strings.ToValidUTF8(script, "")))
	buf := make([]byte, 0, len(u16)*2)
	for _, r := range u16 {
		buf = append(buf, byte(r), byte(r>>8))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func runCleanupCommand(command []string) (cleanupCommandResult, error) {
	if len(command) == 0 {
		return cleanupCommandResult{}, fmt.Errorf("cleanup command is empty")
	}
	cmd := exec.Command(command[0], command[1:]...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := cleanupCommandResult{
		Command: command,
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
	}
	if err == nil {
		return res, nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		res.ExitCode = exitErr.ExitCode()
		return res, fmt.Errorf("cleanup command failed (%d): %s", res.ExitCode, strings.TrimSpace(stderr.String()))
	}
	return res, err
}
