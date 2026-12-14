package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	DriverInstallPnPExisting = "pnp_existing"
	DriverInstallPnPRoot     = "pnp_root"
	DriverInstallLegacy      = "legacy_service"
)

type DriverInstallRequest struct {
	Mode        string
	INFPath     string
	SysPath     string
	RemoteDir   string
	HardwareID  string
	ServiceName string
	DisplayName string
	Start       bool
}

type DriverInstallStep struct {
	Name     string `json:"name"`
	Outcome  string `json:"outcome"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
}

type DriverInstallResult struct {
	Mode             string                      `json:"mode"`
	RemoteDir        string                      `json:"remote_dir,omitempty"`
	RemotePath       string                      `json:"remote_path,omitempty"`
	RemoteINFPath    string                      `json:"remote_inf_path,omitempty"`
	PublishedINF     string                      `json:"published_inf,omitempty"`
	ServiceName      string                      `json:"service_name,omitempty"`
	ServiceState     string                      `json:"service_state,omitempty"`
	HardwareID       string                      `json:"hardware_id,omitempty"`
	DeviceInstanceID string                      `json:"device_instance_id,omitempty"`
	DeviceState      string                      `json:"device_state,omitempty"`
	LoadedModule     bool                        `json:"loaded_module,omitempty"`
	RebootRequired   bool                        `json:"reboot_required,omitempty"`
	Warning          string                      `json:"warning,omitempty"`
	UploadedFiles    []FileUploadResp            `json:"uploaded_files,omitempty"`
	Package          *DriverPackageInstallResult `json:"package,omitempty"`
	Steps            []DriverInstallStep         `json:"steps"`
	CleanupHint      string                      `json:"cleanup_hint,omitempty"`
}

type DriverInstallFailure struct {
	Code    string               `json:"code"`
	Message string               `json:"message"`
	Result  *DriverInstallResult `json:"result,omitempty"`
	cause   error
}

func (e *DriverInstallFailure) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *DriverInstallFailure) Unwrap() error { return e.cause }

func (o *Orchestrator) InstallDebuggeeDriver(ctx context.Context, req DriverInstallRequest) (*DriverInstallResult, error) {
	req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
	if err := o.requireDebuggeeRunning(ctx); err != nil {
		return nil, err
	}
	switch req.Mode {
	case DriverInstallPnPExisting:
		return o.installExistingPnPDriver(ctx, req)
	case DriverInstallPnPRoot:
		return o.installRootPnPDriver(ctx, req)
	case DriverInstallLegacy:
		return o.installLegacyDriver(ctx, req)
	default:
		return nil, &DriverInstallFailure{
			Code:    "DRIVER_MODE_INVALID",
			Message: "mode must be one of pnp_existing, pnp_root, or legacy_service",
		}
	}
}

func (o *Orchestrator) installExistingPnPDriver(ctx context.Context, req DriverInstallRequest) (*DriverInstallResult, error) {
	if strings.TrimSpace(req.INFPath) == "" {
		return nil, &DriverInstallFailure{Code: "DRIVER_ARGUMENT_INVALID", Message: "inf_path is required for pnp_existing"}
	}
	pkg, err := o.PnpInstallDriver(ctx, req.INFPath, req.RemoteDir, true)
	result := &DriverInstallResult{Mode: req.Mode, Package: pkg, CleanupHint: "remove the device or rebind it first, then remove the published package with pnputil /delete-driver <oemN.inf> /uninstall"}
	if pkg != nil {
		result.RemoteDir = pkg.RemoteDir
		result.RemoteINFPath = pkg.RemoteINFPath
		result.UploadedFiles = pkg.UploadedFiles
		result.PublishedINF = publishedINFName(pkg.Stdout)
		result.Steps = append(result.Steps, driverStep("stage-and-install-package", pkg.Stdout, pkg.Stderr, nil, err))
	}
	if err != nil {
		return result, driverInstallError("DRIVER_PNP_INSTALL_FAILED", "failed to stage or install the PnP package", result, err)
	}
	return result, nil
}

func (o *Orchestrator) installRootPnPDriver(ctx context.Context, req DriverInstallRequest) (*DriverInstallResult, error) {
	if strings.TrimSpace(req.INFPath) == "" || strings.TrimSpace(req.HardwareID) == "" {
		return nil, &DriverInstallFailure{Code: "DRIVER_ARGUMENT_INVALID", Message: "inf_path and hardware_id are required for pnp_root"}
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.HardwareID)), `root\`) {
		return nil, &DriverInstallFailure{Code: "DRIVER_ARGUMENT_INVALID", Message: `pnp_root hardware_id must begin with root\`}
	}
	pkg, err := o.PnpInstallDriver(ctx, req.INFPath, req.RemoteDir, false)
	result := &DriverInstallResult{
		Mode:        req.Mode,
		HardwareID:  req.HardwareID,
		Package:     pkg,
		CleanupHint: "remove the root devnode before deleting its service or published OEM INF; a loaded image may require a reboot",
	}
	if pkg != nil {
		result.RemoteDir = pkg.RemoteDir
		result.RemoteINFPath = pkg.RemoteINFPath
		result.UploadedFiles = pkg.UploadedFiles
		result.PublishedINF = publishedINFName(pkg.Stdout)
		result.Steps = append(result.Steps, driverStep("stage-package", pkg.Stdout, pkg.Stderr, nil, err))
	}
	if err != nil {
		return result, driverInstallError("DRIVER_PNP_STAGE_FAILED", "failed to stage the root-PnP package", result, err)
	}

	scriptPath := result.RemoteDir + `\ntpilot-root-driver.ps1`
	uploaded, err := o.DebuggeeUploadData(ctx, scriptPath, []byte(rootPnPInstallPowerShell), true)
	if err != nil {
		return result, driverInstallError("DRIVER_HELPER_UPLOAD_FAILED", "failed to upload the SetupAPI root-devnode helper", result, err)
	}
	result.UploadedFiles = append(result.UploadedFiles, *uploaded)
	result.Steps = append(result.Steps, DriverInstallStep{Name: "upload-setupapi-helper", Outcome: "ok"})

	execResult, execErr := o.runSyncOnClient(ctx, o.Debuggee, []string{
		"powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-File", scriptPath, "-InfPath", result.RemoteINFPath, "-HardwareId", req.HardwareID,
	}, 120000)
	result.Steps = append(result.Steps, driverStepFromExec("create-root-devnode-and-update-driver", execResult, execErr))
	if execResult != nil && strings.Contains(strings.ToLower(execResult.Stdout), `"reboot_required":true`) {
		result.RebootRequired = true
	}
	if execErr != nil {
		return result, driverInstallError("DRIVER_ROOT_INSTALL_FAILED", "SetupAPI failed to create or bind the root devnode", result, execErr)
	}

	devices, enumErr := o.pnpEnumDevices(ctx, false, "", "", true, true)
	if enumErr == nil {
		for _, device := range devices {
			if containsFold(device.HardwareIDs, req.HardwareID) {
				result.DeviceInstanceID = device.InstanceID
				result.DeviceState = device.Status
				break
			}
		}
	}
	result.Steps = append(result.Steps, driverStep("verify-devnode", "", "", nil, enumErr))
	if enumErr != nil || result.DeviceInstanceID == "" {
		return result, driverInstallError("DRIVER_VERIFY_FAILED", "the root devnode was not found after installation", result, enumErr)
	}
	return result, nil
}

var safeServiceName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func (o *Orchestrator) installLegacyDriver(ctx context.Context, req DriverInstallRequest) (*DriverInstallResult, error) {
	if strings.TrimSpace(req.SysPath) == "" || !safeServiceName.MatchString(req.ServiceName) {
		return nil, &DriverInstallFailure{Code: "DRIVER_ARGUMENT_INVALID", Message: "sys_path and a service_name containing only letters, digits, dot, dash, or underscore are required for legacy_service"}
	}
	absPath, err := filepath.Abs(req.SysPath)
	if err != nil {
		return nil, driverInstallError("LOCAL_READ_FAILED", "cannot resolve sys_path", nil, err)
	}
	if !strings.EqualFold(filepath.Ext(absPath), ".sys") {
		return nil, &DriverInstallFailure{Code: "DRIVER_ARGUMENT_INVALID", Message: "sys_path must point to a .sys file; use a PnP mode for INF packages"}
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, driverInstallError("LOCAL_READ_FAILED", "cannot read sys_path", nil, err)
	}
	remoteDir := req.RemoteDir
	if remoteDir == "" {
		remoteDir = `C:\lab\drivers\` + sanitizeRemoteName(req.ServiceName)
	}
	remotePath := remoteDir + `\` + filepath.Base(absPath)
	result := &DriverInstallResult{
		Mode:        req.Mode,
		RemoteDir:   remoteDir,
		RemotePath:  remotePath,
		ServiceName: req.ServiceName,
		Warning:     "legacy_service loads the image and runs DriverEntry only; it does not create a PnP devnode or invoke AddDevice",
		CleanupHint: "stop the service before sc delete; if it is marked for deletion or the image remains loaded, reboot before recreating it",
	}
	upload, err := o.DebuggeeUploadData(ctx, remotePath, data, true)
	if err != nil {
		return result, driverInstallError("DRIVER_UPLOAD_FAILED", "failed to upload the driver image", result, err)
	}
	result.UploadedFiles = append(result.UploadedFiles, *upload)
	result.Steps = append(result.Steps, DriverInstallStep{Name: "upload-driver-image", Outcome: "ok"})

	query, queryErr := o.runSyncOnClient(ctx, o.Debuggee, []string{"sc.exe", "query", req.ServiceName}, 30000)
	queryText := execText(query, queryErr)
	queryStep := driverStepFromExec("query-service", query, queryErr)
	if queryErr != nil && isServiceMissing(queryText) {
		queryStep.Outcome = "not_found"
	}
	result.Steps = append(result.Steps, queryStep)
	if isServicePendingDelete(queryText) {
		result.RebootRequired = true
		return result, driverInstallError("DRIVER_REBOOT_REQUIRED", "the service is marked for deletion; reboot before reinstalling it", result, queryErr)
	}

	var configure []string
	if queryErr != nil && isServiceMissing(queryText) {
		configure = []string{"sc.exe", "create", req.ServiceName, "type=", "kernel", "start=", "demand", "binPath=", remotePath}
		if req.DisplayName != "" {
			configure = append(configure, "DisplayName=", req.DisplayName)
		}
	} else if queryErr == nil {
		configure = []string{"sc.exe", "config", req.ServiceName, "type=", "kernel", "start=", "demand", "binPath=", remotePath}
	} else {
		return result, driverInstallError("DRIVER_SERVICE_QUERY_FAILED", "failed to query the kernel-driver service", result, queryErr)
	}
	configured, configureErr := o.runSyncOnClient(ctx, o.Debuggee, configure, 30000)
	result.Steps = append(result.Steps, driverStepFromExec("configure-kernel-service", configured, configureErr))
	if configureErr != nil {
		if isServicePendingDelete(execText(configured, configureErr)) {
			result.RebootRequired = true
			return result, driverInstallError("DRIVER_REBOOT_REQUIRED", "the service is marked for deletion; reboot before reinstalling it", result, configureErr)
		}
		return result, driverInstallError("DRIVER_SERVICE_CONFIG_FAILED", "failed to create or update the kernel-driver service", result, configureErr)
	}

	if req.Start {
		started, startErr := o.runSyncOnClient(ctx, o.Debuggee, []string{"sc.exe", "start", req.ServiceName}, 60000)
		if startErr != nil && !strings.Contains(execText(started, startErr), "1056") {
			result.Steps = append(result.Steps, driverStepFromExec("start-kernel-service", started, startErr))
			return result, driverInstallError("DRIVER_SERVICE_START_FAILED", "the legacy driver service did not start; this mode does not create a PnP devnode or invoke AddDevice", result, startErr)
		}
		result.Steps = append(result.Steps, driverStepFromExec("start-kernel-service", started, nil))
	}

	verified, verifyErr := o.runSyncOnClient(ctx, o.Debuggee, []string{"sc.exe", "query", req.ServiceName}, 30000)
	result.Steps = append(result.Steps, driverStepFromExec("verify-kernel-service", verified, verifyErr))
	if verified != nil {
		result.ServiceState = parseServiceState(verified.Stdout)
	}
	result.LoadedModule = strings.EqualFold(result.ServiceState, "RUNNING")
	if verifyErr != nil {
		return result, driverInstallError("DRIVER_VERIFY_FAILED", "failed to verify the kernel-driver service", result, verifyErr)
	}
	return result, nil
}

func driverInstallError(code, message string, result *DriverInstallResult, cause error) error {
	if cause != nil {
		message += ": " + cause.Error()
	}
	return &DriverInstallFailure{Code: code, Message: message, Result: result, cause: cause}
}

func driverStep(name, stdout, stderr string, exitCode *int, err error) DriverInstallStep {
	outcome := "ok"
	if err != nil {
		outcome = "failed"
	}
	return DriverInstallStep{Name: name, Outcome: outcome, ExitCode: exitCode, Stdout: stdout, Stderr: stderr}
}

func driverStepFromExec(name string, result *ExecResult, err error) DriverInstallStep {
	if result == nil {
		return driverStep(name, "", "", nil, err)
	}
	return driverStep(name, result.Stdout, result.Stderr, result.ExitCode, err)
}

func publishedINFName(output string) string {
	re := regexp.MustCompile(`(?i)(oem[0-9]+\.inf)`)
	match := re.FindString(output)
	return strings.ToLower(match)
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(want)) {
			return true
		}
	}
	return false
}

func execText(result *ExecResult, err error) string {
	var parts []string
	if result != nil {
		parts = append(parts, result.Stdout, result.Stderr)
	}
	if err != nil {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "\n")
}

func isServiceMissing(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "1060") || strings.Contains(output, "does not exist as an installed service")
}

func isServicePendingDelete(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "1072") || strings.Contains(output, "marked for deletion")
}

func parseServiceState(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(strings.ToUpper(line), "STATE") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			return strings.ToUpper(fields[len(fields)-1])
		}
	}
	return "UNKNOWN"
}

const rootPnPInstallPowerShell = `param(
    [Parameter(Mandatory=$true)][string]$InfPath,
    [Parameter(Mandatory=$true)][string]$HardwareId
)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;

public static class NTPilotRootDevice {
    [StructLayout(LayoutKind.Sequential)]
    struct SP_DEVINFO_DATA {
        public int cbSize;
        public Guid ClassGuid;
        public int DevInst;
        public IntPtr Reserved;
    }

    [DllImport("setupapi.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool SetupDiGetINFClass(string inf, out Guid guid, StringBuilder name, int size, out int required);
    [DllImport("setupapi.dll", SetLastError=true)]
    static extern IntPtr SetupDiCreateDeviceInfoList(ref Guid guid, IntPtr hwnd);
    [DllImport("setupapi.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool SetupDiCreateDeviceInfo(IntPtr set, string name, ref Guid guid, string description, IntPtr hwnd, int flags, ref SP_DEVINFO_DATA data);
    [DllImport("setupapi.dll", SetLastError=true)]
    static extern bool SetupDiSetDeviceRegistryProperty(IntPtr set, ref SP_DEVINFO_DATA data, int property, byte[] value, int size);
    [DllImport("setupapi.dll", SetLastError=true)]
    static extern bool SetupDiCallClassInstaller(int installFunction, IntPtr set, ref SP_DEVINFO_DATA data);
    [DllImport("setupapi.dll", SetLastError=true)]
    static extern bool SetupDiDestroyDeviceInfoList(IntPtr set);
    [DllImport("newdev.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool UpdateDriverForPlugAndPlayDevices(IntPtr hwnd, string hardwareId, string inf, int flags, out bool reboot);

    static void Check(bool ok, string operation) {
        if (!ok) throw new Win32Exception(Marshal.GetLastWin32Error(), operation);
    }

    public static bool Install(string inf, string hardwareId) {
        Guid classGuid;
        int required;
        var className = new StringBuilder(256);
        Check(SetupDiGetINFClass(inf, out classGuid, className, className.Capacity, out required), "SetupDiGetINFClass");
        IntPtr set = SetupDiCreateDeviceInfoList(ref classGuid, IntPtr.Zero);
        if (set == new IntPtr(-1)) throw new Win32Exception(Marshal.GetLastWin32Error(), "SetupDiCreateDeviceInfoList");
        bool registered = false;
        var data = new SP_DEVINFO_DATA();
        try {
            data.cbSize = Marshal.SizeOf(typeof(SP_DEVINFO_DATA));
            Check(SetupDiCreateDeviceInfo(set, className.ToString(), ref classGuid, null, IntPtr.Zero, 1, ref data), "SetupDiCreateDeviceInfo");
            byte[] ids = Encoding.Unicode.GetBytes(hardwareId + "\0\0");
            Check(SetupDiSetDeviceRegistryProperty(set, ref data, 1, ids, ids.Length), "SetupDiSetDeviceRegistryProperty");
            Check(SetupDiCallClassInstaller(0x19, set, ref data), "DIF_REGISTERDEVICE");
            registered = true;
            bool reboot;
            Check(UpdateDriverForPlugAndPlayDevices(IntPtr.Zero, hardwareId, inf, 1, out reboot), "UpdateDriverForPlugAndPlayDevices");
            return reboot;
        } catch {
            if (registered) SetupDiCallClassInstaller(0x5, set, ref data);
            throw;
        } finally {
            SetupDiDestroyDeviceInfoList(set);
        }
    }
}
'@
$reboot = [NTPilotRootDevice]::Install($InfPath, $HardwareId)
Write-Output ('{"reboot_required":' + $reboot.ToString().ToLowerInvariant() + '}')
`
