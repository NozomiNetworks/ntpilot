package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/NozomiNetworks/ntpilot/internal/mcp"
)

type remoteSpec struct {
	Host string
	Port string
	Path string
}

type cliConfig struct {
	User    string
	Pass    string
	Timeout time.Duration
}

type remotePathInfo struct {
	Exists bool   `json:"exists"`
	Path   string `json:"path"`
	Name   string `json:"name"`
	IsDir  bool   `json:"is_dir"`
	Size   int64  `json:"size"`
}

type remoteListEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsDir      bool   `json:"is_dir"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modified_at"`
}

type remoteTreeDir struct {
	RelativePath string `json:"relative_path"`
}

type remoteTreeFile struct {
	RelativePath string `json:"relative_path"`
	Path         string `json:"path"`
	Size         int64  `json:"size"`
}

type remoteTreeManifest struct {
	Root  string           `json:"root"`
	Dirs  []remoteTreeDir  `json:"dirs"`
	Files []remoteTreeFile `json:"files"`
}

type copyStats struct {
	Files int
	Dirs  int
	Bytes int64
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("winexec-cli", flag.ContinueOnError)
	fs.SetOutput(stderr)

	cfg := cliConfig{}
	fs.StringVar(&cfg.User, "user", envOr("WINEXEC_USER", "nozomi"), "HTTP Basic auth username")
	fs.StringVar(&cfg.Pass, "pass", envOr("WINEXEC_PASS", ""), "HTTP Basic auth password")
	fs.DurationVar(&cfg.Timeout, "timeout", envDurationOr("WINEXEC_TIMEOUT", 30*time.Second), "Command timeout for exec")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] cp [-r] <src> <dst>\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] ls <host:port:path>\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] rm [-r] <host:port:path>\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] mkdir [-p] <host:port:path>\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] exec <host:port> <command> [args...]\n\n")
		fmt.Fprintf(stderr, "  winexec-cli [flags] ps1 [-detach] [-keep] [-remote-path <path>] <host:port> <script.ps1> [args...]\n\n")
		fmt.Fprintf(stderr, "Examples:\n")
		fmt.Fprintf(stderr, "  winexec-cli cp '192.168.1.108:8000:/c/users/user/desktop/file.zip' .\n")
		fmt.Fprintf(stderr, "  winexec-cli cp ./file.zip '192.168.1.108:8000:C:/Users/user/Desktop/file.zip'\n")
		fmt.Fprintf(stderr, "  winexec-cli cp -r ./driver '192.168.1.108:8000:/c/temp/'\n")
		fmt.Fprintf(stderr, "  winexec-cli ls '192.168.1.108:8000:/c/'\n")
		fmt.Fprintf(stderr, "  winexec-cli mkdir -p '192.168.1.108:8000:/c/temp/newdir'\n")
		fmt.Fprintf(stderr, "  winexec-cli rm -r '192.168.1.108:8000:/c/temp/olddir'\n")
		fmt.Fprintf(stderr, "  winexec-cli exec 192.168.1.108:8000 whoami\n\n")
		fmt.Fprintf(stderr, "  winexec-cli ps1 192.168.1.108:8000 ./apply.ps1 arg1\n")
		fmt.Fprintf(stderr, "  winexec-cli ps1 -detach 192.168.1.108:8000 ./restart-self.ps1\n\n")
		fmt.Fprintf(stderr, "Notes:\n")
		fmt.Fprintf(stderr, "  - Remote paths use host:port:path.\n")
		fmt.Fprintf(stderr, "  - Path forms supported: C:\\..., C:/..., \\c\\..., /c/...\n\n")
		fmt.Fprintf(stderr, "  - ps1 removes uploaded scripts after synchronous runs unless -keep is set; detached scripts remain on disk.\n\n")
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
		fmt.Fprintln(stderr, "error: -pass or WINEXEC_PASS is required")
		return 2
	}

	switch args[0] {
	case "cp":
		return runCPCommand(cfg, args[1:], stdout, stderr)
	case "ls":
		return runLSCommand(cfg, args[1:], stdout, stderr)
	case "rm":
		return runRMCommand(cfg, args[1:], stdout, stderr)
	case "mkdir":
		return runMkdirCommand(cfg, args[1:], stdout, stderr)
	case "exec":
		return runExecCommand(cfg, args[1:], stdout, stderr)
	case "ps1":
		return runPS1Command(cfg, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "error: unknown command %q\n\n", args[0])
		fs.Usage()
		return 2
	}
}

func runCPCommand(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	recursive := fs.Bool("r", false, "Copy directories recursively")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args := fs.Args()
	if len(args) != 2 {
		fmt.Fprintln(stderr, "error: cp requires <src> <dst>")
		return 2
	}
	if err := runCP(cfg, *recursive, args[0], args[1], stdout); err != nil {
		fmt.Fprintf(stderr, "cp: %v\n", err)
		return 1
	}
	return 0
}

func runLSCommand(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	if len(argv) != 1 {
		fmt.Fprintln(stderr, "error: ls requires <host:port:path>")
		return 2
	}
	if err := runLS(cfg, argv[0], stdout); err != nil {
		fmt.Fprintf(stderr, "ls: %v\n", err)
		return 1
	}
	return 0
}

func runRMCommand(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	fs.SetOutput(stderr)
	recursive := fs.Bool("r", false, "Remove directories recursively")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args := fs.Args()
	if len(args) != 1 {
		fmt.Fprintln(stderr, "error: rm requires <host:port:path>")
		return 2
	}
	if err := runRM(cfg, *recursive, args[0], stdout); err != nil {
		fmt.Fprintf(stderr, "rm: %v\n", err)
		return 1
	}
	return 0
}

func runMkdirCommand(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mkdir", flag.ContinueOnError)
	fs.SetOutput(stderr)
	parents := fs.Bool("p", false, "Create parent directories as needed")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args := fs.Args()
	if len(args) != 1 {
		fmt.Fprintln(stderr, "error: mkdir requires <host:port:path>")
		return 2
	}
	if err := runMkdir(cfg, *parents, args[0], stdout); err != nil {
		fmt.Fprintf(stderr, "mkdir: %v\n", err)
		return 1
	}
	return 0
}

func runExecCommand(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	if len(argv) < 2 {
		fmt.Fprintln(stderr, "error: exec requires <host:port> <command> [args...]")
		return 2
	}
	code, err := runExec(cfg, argv[0], argv[1:], stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "exec: %v\n", err)
	}
	return code
}

func runPS1Command(cfg cliConfig, argv []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ps1", flag.ContinueOnError)
	fs.SetOutput(stderr)
	detach := fs.Bool("detach", false, "Start the script in a detached powershell.exe process and return after launch")
	keep := fs.Bool("keep", false, "Keep the uploaded script on the remote host after execution")
	remotePath := fs.String("remote-path", "", "Remote path to upload the script to (default: C:\\Windows\\Temp\\winexec-cli-*.ps1)")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	args := fs.Args()
	if len(args) < 2 {
		fmt.Fprintln(stderr, "error: ps1 requires <host:port> <script.ps1> [args...]")
		return 2
	}
	code, err := runPS1(cfg, args[0], args[1], args[2:], *remotePath, *detach, *keep, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "ps1: %v\n", err)
	}
	return code
}

func runCP(cfg cliConfig, recursive bool, src, dst string, stdout io.Writer) error {
	srcRemote, srcIsRemote := tryParseRemotePathSpec(src)
	dstRemote, dstIsRemote := tryParseRemotePathSpec(dst)

	switch {
	case srcIsRemote && dstIsRemote:
		return fmt.Errorf("exactly one side of cp must be remote")
	case !srcIsRemote && !dstIsRemote:
		return fmt.Errorf("exactly one side of cp must be remote")
	case srcIsRemote:
		client := newClient(cfg, srcRemote)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		info, err := remoteStat(ctx, client, srcRemote.Path)
		if err != nil {
			return err
		}
		if !info.Exists {
			return fmt.Errorf("remote path not found: %s", srcRemote.Path)
		}
		if info.IsDir {
			if !recursive {
				return fmt.Errorf("%s is a directory; use cp -r", srcRemote.Path)
			}
			stats, err := downloadDirToLocal(ctx, client, info.Path, dst)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "downloaded directory %s (%d dirs, %d files, %d bytes)\n", info.Path, stats.Dirs, stats.Files, stats.Bytes)
			return nil
		}
		return downloadFileToLocal(ctx, client, info.Path, dst, stdout)
	default:
		client := newClient(cfg, dstRemote)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		info, err := os.Stat(src)
		if err != nil {
			return fmt.Errorf("stat local path %s: %w", src, err)
		}
		if info.IsDir() {
			if !recursive {
				return fmt.Errorf("%s is a directory; use cp -r", src)
			}
			stats, err := uploadDirFromLocal(ctx, client, src, dstRemote.Path)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "uploaded directory %s (%d dirs, %d files, %d bytes)\n", src, stats.Dirs, stats.Files, stats.Bytes)
			return nil
		}
		return uploadFileFromLocal(ctx, client, src, dstRemote.Path, stdout)
	}
}

func runLS(cfg cliConfig, spec string, stdout io.Writer) error {
	remote, ok := tryParseRemotePathSpec(spec)
	if !ok {
		return fmt.Errorf("invalid remote path %q", spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	entries, err := remoteList(ctx, newClient(cfg, remote), remote.Path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		kind := "FILE"
		size := entry.Size
		if entry.IsDir {
			kind = "DIR "
			size = 0
		}
		fmt.Fprintf(stdout, "%s\t%12d\t%s\n", kind, size, entry.Name)
	}
	return nil
}

func runRM(cfg cliConfig, recursive bool, spec string, stdout io.Writer) error {
	remote, ok := tryParseRemotePathSpec(spec)
	if !ok {
		return fmt.Errorf("invalid remote path %q", spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := remoteRemove(ctx, newClient(cfg, remote), remote.Path, recursive); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "removed %s\n", remote.Path)
	return nil
}

func runMkdir(cfg cliConfig, parents bool, spec string, stdout io.Writer) error {
	remote, ok := tryParseRemotePathSpec(spec)
	if !ok {
		return fmt.Errorf("invalid remote path %q", spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := remoteMkdir(ctx, newClient(cfg, remote), remote.Path, parents); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created %s\n", remote.Path)
	return nil
}

func runPS1(cfg cliConfig, spec, localScript string, scriptArgs []string, remotePath string, detach, keep bool, stdout, stderr io.Writer) (int, error) {
	remote, ok := tryParseRemoteAddrSpec(spec)
	if !ok {
		return 2, fmt.Errorf("invalid remote address %q", spec)
	}
	if remotePath == "" {
		remotePath = defaultRemotePS1Path(localScript)
	}
	content, err := os.ReadFile(localScript)
	if err != nil {
		return 1, fmt.Errorf("read PowerShell script %s: %w", localScript, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout+2*time.Minute)
	defer cancel()
	client := newClient(cfg, remote)
	if _, err := client.FileUpload(ctx, &mcp.FileUploadReq{
		Path:          remotePath,
		ContentBase64: base64.StdEncoding.EncodeToString(content),
		Overwrite:     true,
		CreateDirs:    true,
	}); err != nil {
		return 1, fmt.Errorf("upload PowerShell script: %w", err)
	}
	fmt.Fprintf(stdout, "uploaded %s -> %s (%d bytes)\n", localScript, remotePath, len(content))

	if !keep && !detach {
		defer func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cleanupCancel()
			_ = remoteRemove(cleanupCtx, client, remotePath, false)
		}()
	}

	if detach {
		script := detachedPowerShellLauncher(remotePath, scriptArgs)
		job, timedOut, err := runSync(ctx, client, powerShellCommand(script), cfg.Timeout)
		if err != nil {
			return 1, err
		}
		if job != nil {
			if job.Stdout != "" {
				_, _ = io.WriteString(stdout, job.Stdout)
			}
			if job.Stderr != "" {
				_, _ = io.WriteString(stderr, job.Stderr)
			}
		}
		if timedOut {
			return 124, fmt.Errorf("detached PowerShell launcher timed out after %s", cfg.Timeout)
		}
		if job == nil || job.ExitCode == nil {
			return 1, fmt.Errorf("detached PowerShell launcher finished without an exit code")
		}
		if *job.ExitCode != 0 {
			return *job.ExitCode, nil
		}
		fmt.Fprintf(stdout, "started detached PowerShell script %s\n", remotePath)
		return 0, nil
	}

	command := []string{"powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", remotePath}
	command = append(command, scriptArgs...)
	job, timedOut, err := runSync(ctx, client, command, cfg.Timeout)
	if err != nil {
		return 1, err
	}
	if job != nil {
		if job.Stdout != "" {
			_, _ = io.WriteString(stdout, job.Stdout)
		}
		if job.Stderr != "" {
			_, _ = io.WriteString(stderr, job.Stderr)
		}
	}
	if timedOut {
		return 124, fmt.Errorf("PowerShell script timed out after %s", cfg.Timeout)
	}
	if job == nil || job.ExitCode == nil {
		return 1, fmt.Errorf("PowerShell script finished without an exit code")
	}
	if *job.ExitCode != 0 {
		return *job.ExitCode, nil
	}
	return 0, nil
}

func runExec(cfg cliConfig, spec string, command []string, stdout, stderr io.Writer) (int, error) {
	remote, ok := tryParseRemoteAddrSpec(spec)
	if !ok {
		return 2, fmt.Errorf("invalid remote address %q", spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout+10*time.Second)
	defer cancel()

	job, timedOut, err := runSync(ctx, newClient(cfg, remote), command, cfg.Timeout)
	if err != nil {
		return 1, err
	}
	if job != nil {
		if job.Stdout != "" {
			_, _ = io.WriteString(stdout, job.Stdout)
		}
		if job.Stderr != "" {
			_, _ = io.WriteString(stderr, job.Stderr)
		}
	}
	if timedOut {
		return 124, fmt.Errorf("command timed out after %s", cfg.Timeout)
	}
	if job == nil || job.ExitCode == nil {
		return 1, fmt.Errorf("command finished without an exit code")
	}
	if *job.ExitCode != 0 {
		return *job.ExitCode, nil
	}
	return 0, nil
}

func newClient(cfg cliConfig, remote remoteSpec) *mcp.HTTPClient {
	return mcp.NewHTTPClient("https://"+net.JoinHostPort(remote.Host, remote.Port), cfg.User, cfg.Pass, false)
}

func downloadFileToLocal(ctx context.Context, client *mcp.HTTPClient, remotePath, localPath string, stdout io.Writer) error {
	resp, err := client.FileDownload(ctx, &mcp.FileDownloadReq{Path: remotePath})
	if err != nil {
		return err
	}
	content, err := base64.StdEncoding.DecodeString(resp.ContentBase64)
	if err != nil {
		return fmt.Errorf("decode downloaded content: %w", err)
	}
	dst := resolveLocalDestination(localPath, remotePath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create local directories for %s: %w", dst, err)
	}
	if err := os.WriteFile(dst, content, 0o644); err != nil {
		return fmt.Errorf("write local file %s: %w", dst, err)
	}
	fmt.Fprintf(stdout, "downloaded %s -> %s (%d bytes)\n", remotePath, dst, len(content))
	return nil
}

func uploadFileFromLocal(ctx context.Context, client *mcp.HTTPClient, localPath, remotePath string, stdout io.Writer) error {
	content, err := os.ReadFile(localPath)
	if err != nil {
		return fmt.Errorf("read local file %s: %w", localPath, err)
	}
	remoteDst, err := resolveRemoteFileDestination(ctx, client, remotePath, filepath.Base(localPath))
	if err != nil {
		return err
	}
	resp, err := client.FileUpload(ctx, &mcp.FileUploadReq{
		Path:          remoteDst,
		ContentBase64: base64.StdEncoding.EncodeToString(content),
		Overwrite:     true,
		CreateDirs:    true,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "uploaded %s -> %s (%d bytes)\n", localPath, resp.Path, len(content))
	return nil
}

func downloadDirToLocal(ctx context.Context, client *mcp.HTTPClient, remotePath, localPath string) (copyStats, error) {
	manifest, err := remoteTree(ctx, client, remotePath)
	if err != nil {
		return copyStats{}, err
	}
	localRoot := resolveLocalDestination(localPath, remotePath)
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return copyStats{}, fmt.Errorf("create local root %s: %w", localRoot, err)
	}
	stats := copyStats{}
	for _, dir := range manifest.Dirs {
		dst := localRoot
		if dir.RelativePath != "" {
			dst = filepath.Join(append([]string{localRoot}, splitRemoteRelative(dir.RelativePath)...)...)
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return copyStats{}, fmt.Errorf("create local directory %s: %w", dst, err)
		}
		stats.Dirs++
	}
	for _, file := range manifest.Files {
		resp, err := client.FileDownload(ctx, &mcp.FileDownloadReq{Path: file.Path})
		if err != nil {
			return copyStats{}, err
		}
		content, err := base64.StdEncoding.DecodeString(resp.ContentBase64)
		if err != nil {
			return copyStats{}, fmt.Errorf("decode downloaded content for %s: %w", file.Path, err)
		}
		dst := filepath.Join(append([]string{localRoot}, splitRemoteRelative(file.RelativePath)...)...)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return copyStats{}, fmt.Errorf("create local directories for %s: %w", dst, err)
		}
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			return copyStats{}, fmt.Errorf("write local file %s: %w", dst, err)
		}
		stats.Files++
		stats.Bytes += int64(len(content))
	}
	return stats, nil
}

func uploadDirFromLocal(ctx context.Context, client *mcp.HTTPClient, localPath, remotePath string) (copyStats, error) {
	remoteRoot, err := resolveRemoteDirDestination(ctx, client, remotePath, filepath.Base(localPath))
	if err != nil {
		return copyStats{}, err
	}
	if err := remoteMkdir(ctx, client, remoteRoot, true); err != nil {
		return copyStats{}, err
	}
	stats := copyStats{}
	err = filepath.WalkDir(localPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(localPath, path)
		if err != nil {
			return err
		}
		if rel == "." {
			stats.Dirs++
			return nil
		}
		remoteTarget := remoteJoinAll(remoteRoot, rel)
		if d.IsDir() {
			stats.Dirs++
			return remoteMkdir(ctx, client, remoteTarget, true)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read local file %s: %w", path, err)
		}
		if _, err := client.FileUpload(ctx, &mcp.FileUploadReq{
			Path:          remoteTarget,
			ContentBase64: base64.StdEncoding.EncodeToString(content),
			Overwrite:     true,
			CreateDirs:    true,
		}); err != nil {
			return err
		}
		stats.Files++
		stats.Bytes += int64(len(content))
		return nil
	})
	if err != nil {
		return copyStats{}, err
	}
	return stats, nil
}

func resolveRemoteFileDestination(ctx context.Context, client *mcp.HTTPClient, remotePath, localBase string) (string, error) {
	if remotePath == "" {
		return localBase, nil
	}
	if strings.HasSuffix(remotePath, "\\") || strings.HasSuffix(remotePath, "/") || strings.HasSuffix(remotePath, ":") {
		return remoteJoin(remotePath, localBase), nil
	}
	info, err := remoteStat(ctx, client, remotePath)
	if err != nil {
		return "", err
	}
	if info.Exists && info.IsDir {
		return remoteJoin(remotePath, localBase), nil
	}
	return remotePath, nil
}

func resolveRemoteDirDestination(ctx context.Context, client *mcp.HTTPClient, remotePath, localBase string) (string, error) {
	if remotePath == "" {
		return localBase, nil
	}
	if strings.HasSuffix(remotePath, "\\") || strings.HasSuffix(remotePath, "/") || strings.HasSuffix(remotePath, ":") {
		return remoteJoin(remotePath, localBase), nil
	}
	info, err := remoteStat(ctx, client, remotePath)
	if err != nil {
		return "", err
	}
	if !info.Exists {
		return remotePath, nil
	}
	if !info.IsDir {
		return "", fmt.Errorf("remote destination exists as a file: %s", remotePath)
	}
	return remoteJoin(remotePath, localBase), nil
}

func remoteStat(ctx context.Context, client *mcp.HTTPClient, path string) (*remotePathInfo, error) {
	script := fmt.Sprintf(`
$path = '%s'
if (-not (Test-Path -LiteralPath $path)) {
  [Console]::Out.Write('{"exists":false}')
  exit 0
}
$item = Get-Item -LiteralPath $path -Force
$obj = [pscustomobject]@{
  exists = $true
  path = $item.FullName
  name = $item.Name
  is_dir = [bool]$item.PSIsContainer
  size = $(if ($item.PSIsContainer) { 0 } else { [int64]$item.Length })
}
[Console]::Out.Write(($obj | ConvertTo-Json -Compress -Depth 4))
`, psSingleQuote(path))
	var out remotePathInfo
	if err := runPowerShellJSON(ctx, client, script, 30*time.Second, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func remoteList(ctx context.Context, client *mcp.HTTPClient, path string) ([]remoteListEntry, error) {
	script := fmt.Sprintf(`
$path = '%s'
if (-not (Test-Path -LiteralPath $path)) {
  Write-Error "path not found: $path"
  exit 1
}
$item = Get-Item -LiteralPath $path -Force
if (-not $item.PSIsContainer) {
  $entries = @([pscustomobject]@{
    name = $item.Name
    path = $item.FullName
    is_dir = $false
    size = [int64]$item.Length
    modified_at = $item.LastWriteTimeUtc.ToString('o')
  })
} else {
  $entries = @(Get-ChildItem -LiteralPath $item.FullName -Force |
    Sort-Object Name |
    ForEach-Object {
      [pscustomobject]@{
        name = $_.Name
        path = $_.FullName
        is_dir = [bool]$_.PSIsContainer
        size = $(if ($_.PSIsContainer) { 0 } else { [int64]$_.Length })
        modified_at = $_.LastWriteTimeUtc.ToString('o')
      }
    })
}
if ($entries.Count -eq 0) {
  [Console]::Out.Write('[]')
} else {
  [Console]::Out.Write((ConvertTo-Json -Compress -Depth 4 -InputObject @($entries)))
}
`, psSingleQuote(path))
	var out []remoteListEntry
	if err := runPowerShellJSON(ctx, client, script, 30*time.Second, &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func remoteTree(ctx context.Context, client *mcp.HTTPClient, path string) (*remoteTreeManifest, error) {
	script := fmt.Sprintf(`
$path = '%s'
if (-not (Test-Path -LiteralPath $path)) {
  Write-Error "path not found: $path"
  exit 1
}
$rootItem = Get-Item -LiteralPath $path -Force
if (-not $rootItem.PSIsContainer) {
  Write-Error "path is not a directory: $path"
  exit 1
}
$root = $rootItem.FullName.TrimEnd('\')
$dirs = @([pscustomobject]@{ relative_path = '' })
$childDirs = @(Get-ChildItem -LiteralPath $rootItem.FullName -Force -Recurse -Directory | Sort-Object FullName)
foreach ($dir in $childDirs) {
  $rel = $dir.FullName.Substring($root.Length).TrimStart('\\')
  $dirs += [pscustomobject]@{ relative_path = $rel }
}
$files = @(Get-ChildItem -LiteralPath $rootItem.FullName -Force -Recurse -File |
  Sort-Object FullName |
  ForEach-Object {
    [pscustomobject]@{
      relative_path = $_.FullName.Substring($root.Length).TrimStart('\\')
      path = $_.FullName
      size = [int64]$_.Length
    }
  })
$obj = [pscustomobject]@{
  root = $rootItem.FullName
  dirs = $dirs
  files = $files
}
[Console]::Out.Write(($obj | ConvertTo-Json -Compress -Depth 6))
`, psSingleQuote(path))
	var out remoteTreeManifest
	if err := runPowerShellJSON(ctx, client, script, 2*time.Minute, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func remoteMkdir(ctx context.Context, client *mcp.HTTPClient, path string, parents bool) error {
	var script string
	if parents {
		script = fmt.Sprintf(`
$path = '%s'
New-Item -ItemType Directory -Force -Path $path | Out-Null
[Console]::Out.Write('{"ok":true}')
`, psSingleQuote(path))
	} else {
		script = fmt.Sprintf(`
$path = '%s'
New-Item -ItemType Directory -Path $path -ErrorAction Stop | Out-Null
[Console]::Out.Write('{"ok":true}')
`, psSingleQuote(path))
	}
	return runPowerShellVoid(ctx, client, script, 30*time.Second)
}

func remoteRemove(ctx context.Context, client *mcp.HTTPClient, path string, recursive bool) error {
	var script string
	if recursive {
		script = fmt.Sprintf(`
$path = '%s'
if (-not (Test-Path -LiteralPath $path)) {
  Write-Error "path not found: $path"
  exit 1
}
Remove-Item -LiteralPath $path -Recurse -Force -ErrorAction Stop
[Console]::Out.Write('{"ok":true}')
`, psSingleQuote(path))
	} else {
		script = fmt.Sprintf(`
$path = '%s'
if (-not (Test-Path -LiteralPath $path)) {
  Write-Error "path not found: $path"
  exit 1
}
Remove-Item -LiteralPath $path -Force -ErrorAction Stop
[Console]::Out.Write('{"ok":true}')
`, psSingleQuote(path))
	}
	return runPowerShellVoid(ctx, client, script, 5*time.Minute)
}

func runPowerShellJSON(ctx context.Context, client *mcp.HTTPClient, script string, timeout time.Duration, out any) error {
	job, timedOut, err := runSync(ctx, client, powerShellCommand(script), timeout)
	if err != nil {
		return err
	}
	if timedOut {
		return fmt.Errorf("remote PowerShell timed out after %s", timeout)
	}
	if job == nil || job.ExitCode == nil {
		return fmt.Errorf("remote PowerShell finished without an exit code")
	}
	if *job.ExitCode != 0 {
		msg := strings.TrimSpace(job.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(job.Stdout)
		}
		if msg == "" {
			msg = fmt.Sprintf("exit code %d", *job.ExitCode)
		}
		return fmt.Errorf("remote PowerShell failed: %s", msg)
	}
	data := strings.TrimSpace(job.Stdout)
	if data == "" {
		return fmt.Errorf("remote PowerShell returned empty output")
	}
	if err := json.Unmarshal([]byte(data), out); err != nil {
		return fmt.Errorf("decode remote PowerShell JSON: %w; output=%q", err, data)
	}
	return nil
}

func runPowerShellVoid(ctx context.Context, client *mcp.HTTPClient, script string, timeout time.Duration) error {
	var out map[string]any
	return runPowerShellJSON(ctx, client, script, timeout, &out)
}

func powerShellCommand(script string) []string {
	return []string{"powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(script)}
}

func defaultRemotePS1Path(localScript string) string {
	base := filepath.Base(localScript)
	if idx := strings.LastIndexAny(base, `\/`); idx >= 0 {
		base = base[idx+1:]
	}
	base = sanitizeRemoteTempBase(base)
	if base == "" {
		base = "script.ps1"
	}
	if !strings.HasSuffix(strings.ToLower(base), ".ps1") {
		base += ".ps1"
	}
	return fmt.Sprintf(`C:\Windows\Temp\winexec-cli-%d-%s`, time.Now().UnixNano(), base)
}

func sanitizeRemoteTempBase(base string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*':
			return '_'
		default:
			if r < 32 {
				return '_'
			}
			return r
		}
	}, base)
}

func detachedPowerShellLauncher(remotePath string, args []string) string {
	commandArgs := append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", remotePath}, args...)
	literals := make([]string, 0, len(commandArgs))
	for _, arg := range commandArgs {
		literals = append(literals, "'"+psSingleQuote(arg)+"'")
	}
	return fmt.Sprintf(`$arguments = @(%s)
Start-Process -FilePath 'powershell.exe' -ArgumentList $arguments -WindowStyle Hidden
[Console]::Out.Write('started')
`, strings.Join(literals, ", "))
}

func encodePowerShell(script string) string {
	encoded := utf16.Encode([]rune(script))
	buf := make([]byte, len(encoded)*2)
	for i, r := range encoded {
		binary.LittleEndian.PutUint16(buf[i*2:], r)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func psSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func runSync(ctx context.Context, client *mcp.HTTPClient, command []string, timeout time.Duration) (*mcp.JobStatus, bool, error) {
	job, err := client.ProcessRun(ctx, &mcp.ProcessRunReq{
		Command:    command,
		StdoutMode: "capture",
		StderrMode: "capture",
	})
	if err != nil {
		return nil, false, fmt.Errorf("start remote command: %w", err)
	}

	deadline := time.Now().Add(timeout)
	for {
		job, err = client.ProcessStatus(ctx, job.JobID)
		if err != nil {
			return nil, false, fmt.Errorf("poll remote command: %w", err)
		}
		switch job.State {
		case "exited", "failed", "killed", "lost":
			return job, false, nil
		}
		if time.Now().After(deadline) {
			_, _ = client.ProcessStop(ctx, job.JobID, &mcp.ProcessStopReq{TimeoutMs: 3000})
			return job, true, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func tryParseRemoteAddrSpec(spec string) (remoteSpec, bool) {
	if strings.HasPrefix(spec, "[") {
		end := strings.Index(spec, "]:")
		if end < 0 {
			return remoteSpec{}, false
		}
		host := spec[1:end]
		rest := spec[end+2:]
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) == 0 || !isNumeric(parts[0]) {
			return remoteSpec{}, false
		}
		remote := remoteSpec{Host: host, Port: parts[0]}
		if len(parts) == 2 {
			remote.Path = normalizeRemotePath(parts[1])
		}
		return remote, true
	}

	parts := strings.SplitN(spec, ":", 3)
	if len(parts) < 2 || parts[0] == "" || !isNumeric(parts[1]) {
		return remoteSpec{}, false
	}
	remote := remoteSpec{Host: parts[0], Port: parts[1]}
	if len(parts) == 3 {
		remote.Path = normalizeRemotePath(parts[2])
	}
	return remote, true
}

func tryParseRemotePathSpec(spec string) (remoteSpec, bool) {
	remote, ok := tryParseRemoteAddrSpec(spec)
	if !ok || remote.Path == "" {
		return remoteSpec{}, false
	}
	return remote, true
}

func normalizeRemotePath(path string) string {
	if path == "" {
		return ""
	}
	path = strings.ReplaceAll(path, "/", "\\")
	if len(path) >= 3 && path[0] == '\\' && isAlpha(path[1]) && path[2] == '\\' {
		return strings.ToUpper(path[1:2]) + ":" + path[2:]
	}
	if len(path) == 2 && isAlpha(path[0]) && path[1] == ':' {
		return strings.ToUpper(path[:1]) + ":"
	}
	return path
}

func resolveLocalDestination(localPath, remotePath string) string {
	if localPath == "." {
		return filepath.Join(localPath, remoteBase(remotePath))
	}
	if hasTrailingPathSeparator(localPath) {
		return filepath.Join(localPath, remoteBase(remotePath))
	}
	if info, err := os.Stat(localPath); err == nil && info.IsDir() {
		return filepath.Join(localPath, remoteBase(remotePath))
	}
	return localPath
}

func remoteJoin(base, name string) string {
	base = normalizeRemotePath(base)
	if base == "" {
		return name
	}
	if strings.HasSuffix(base, ":") {
		return base + "\\" + name
	}
	return strings.TrimRight(base, "\\/") + "\\" + name
}

func remoteJoinAll(base, rel string) string {
	parts := splitRemoteRelative(rel)
	cur := normalizeRemotePath(base)
	for _, part := range parts {
		cur = remoteJoin(cur, part)
	}
	return cur
}

func remoteBase(path string) string {
	path = normalizeRemotePath(strings.TrimSpace(path))
	trimmed := strings.TrimRight(path, "\\/")
	if len(trimmed) == 2 && isAlpha(trimmed[0]) && trimmed[1] == ':' {
		return strings.ToUpper(trimmed[:1])
	}
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, "\\/")
	if idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

func splitRemoteRelative(rel string) []string {
	parts := strings.FieldsFunc(rel, func(r rune) bool { return r == '\\' || r == '/' })
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func hasTrailingPathSeparator(path string) bool {
	return strings.HasSuffix(path, "/") || strings.HasSuffix(path, "\\") || strings.HasSuffix(path, string(filepath.Separator))
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

func isAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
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
