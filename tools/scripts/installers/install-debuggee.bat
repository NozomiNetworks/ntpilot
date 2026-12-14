@echo off
:: =============================================================================
:: NTPilot - Debuggee Installation Script
:: Run as Administrator on the debuggee machine.
::
:: Runs fully unattended (no interactive prompts) so it is safe to invoke from
:: an autounattend FirstLogon command via: cmd.exe /c "install-debuggee.bat".
::
:: Prerequisites (same directory as this script):
::   - winexecutor.exe            (required)
::   - watchdog.exe               (required)
::   - notmyfaultc64.exe          (optional; copied to %BIN_DIR% for BSOD tests)
::   - USBip-0.9.7.7-x64.exe      (optional; installed silently if present)
::
:: Usage:
::   install-debuggee.bat [PASSWORD]
::   PASSWORD defaults to "nozomi" if not provided.
::
:: Kernel debugger target is taken from the environment when set, else defaults:
::   NTPILOT_HOSTIP  -> DBG_HOSTIP (default 192.168.1.108)
::   NTPILOT_PORT    -> DBG_PORT   (default 50000)
::   NTPILOT_KEY     -> DBG_KEY    (default 1.2.3.4)
:: =============================================================================

setlocal enabledelayedexpansion

set "INSTALL_DIR=C:\lab"
set "BIN_DIR=%INSTALL_DIR%\bin"
set "CONFIG_DIR=%INSTALL_DIR%\config"
set "LOG_DIR=%INSTALL_DIR%\logs"
set "POC_DIR=%INSTALL_DIR%\poc"
set "TASK_NAME=NTPilot-Watchdog"
set "LAUNCHER=%BIN_DIR%\run-watchdog.cmd"

set "DBG_HOSTIP=%NTPILOT_HOSTIP%"
set "DBG_PORT=%NTPILOT_PORT%"
set "DBG_KEY=%NTPILOT_KEY%"
if "%DBG_HOSTIP%"=="" set "DBG_HOSTIP=192.168.1.108"
if "%DBG_PORT%"==""   set "DBG_PORT=50000"
if "%DBG_KEY%"==""    set "DBG_KEY=1.2.3.4"

set "PASSWORD=%~1"
if "%PASSWORD%"=="" set "PASSWORD=nozomi"

echo ===========================================
echo  NTPilot - Debuggee Installation
echo ===========================================
echo.
echo Install directory:    %INSTALL_DIR%
echo WinExecutor password: %PASSWORD%
echo.

:: --- Preconditions --------------------------------------------------------
net session >nul 2>&1
if %errorlevel% neq 0 (
    echo ERROR: This script must be run as Administrator.
    exit /b 1
)

if not exist "%~dp0winexecutor.exe" (
    echo ERROR: winexecutor.exe not found in %~dp0
    echo        Copy winexecutor.exe and watchdog.exe next to this script.
    exit /b 1
)
if not exist "%~dp0watchdog.exe" (
    echo ERROR: watchdog.exe not found in %~dp0
    exit /b 1
)

:: --- Kernel debugging -----------------------------------------------------
echo [1/10] Enabling kernel debugging...
bcdedit /debug on
if %errorlevel% neq 0 (
    echo ERROR: Failed to enable kernel debugging with bcdedit.
    exit /b 1
)

echo [2/10] Configuring kernel debugger network settings...
bcdedit /dbgsettings net hostip:%DBG_HOSTIP% port:%DBG_PORT% key:%DBG_KEY%
if %errorlevel% neq 0 (
    echo ERROR: Failed to configure kernel debugger network settings.
    exit /b 1
)

:: With AutoReboot=0 a bugcheck leaves the machine parked forever at the
:: post-dump break (KiBugCheckDebugBreak second chance), where no debugger
:: resume can ever proceed and the VM must be power-cycled. Auto-reboot makes
:: crash -> /target/resume -> dump -> reboot -> reattach work unattended.
reg add "HKLM\SYSTEM\CurrentControlSet\Control\CrashControl" /v AutoReboot /t REG_DWORD /d 1 /f >nul
if %errorlevel% neq 0 (
    echo ERROR: Failed to enable automatic restart after bugcheck.
    exit /b 1
)

:: --- Layout ---------------------------------------------------------------
echo [3/10] Creating directories...
mkdir "%BIN_DIR%"    2>nul
mkdir "%CONFIG_DIR%" 2>nul
mkdir "%LOG_DIR%"    2>nul
mkdir "%POC_DIR%"    2>nul

echo [4/10] Copying binaries...
copy /y "%~dp0winexecutor.exe" "%BIN_DIR%\winexecutor.exe" >nul
copy /y "%~dp0watchdog.exe"    "%BIN_DIR%\watchdog.exe"    >nul
if exist "%~dp0notmyfaultc64.exe" (
    echo        Copying notmyfaultc64.exe for BSOD/recovery testing...
    copy /y "%~dp0notmyfaultc64.exe" "%BIN_DIR%\notmyfaultc64.exe" >nul
)

:: --- Watchdog config ------------------------------------------------------
echo [5/10] Creating watchdog config...
(
echo check_interval_sec: 15
echo api:
echo   listen: "0.0.0.0:8444"
echo   basic_user: "nozomi"
echo   basic_pass: "%PASSWORD%"
echo   install_dir: "%INSTALL_DIR:\=\\%"
echo   task_name: "%TASK_NAME%"
echo services:
echo   - name: winexecutor
echo     command:
echo       - "%BIN_DIR:\=\\%\\winexecutor.exe"
echo       - "-listen"
echo       - "0.0.0.0:8443"
echo       - "-basic-user"
echo       - "nozomi"
echo       - "-basic-pass"
echo       - "%PASSWORD%"
echo       - "-job-output-limit-bytes"
echo       - "1048576"
echo     cwd: "%INSTALL_DIR:\=\\%"
echo     max_restarts: 0
) > "%CONFIG_DIR%\watchdog.yaml"

:: Launcher script avoids Task Scheduler quoting issues and records a bootstrap
:: log even if watchdog.exe exits immediately.
echo [6/10] Creating watchdog launcher...
(
echo @echo off
echo setlocal
echo if not exist "%LOG_DIR%" mkdir "%LOG_DIR%" 2^>nul
echo echo [%%date%% %%time%%] launcher starting ^>^> "%LOG_DIR%\watchdog-launcher.log"
echo echo [%%date%% %%time%%] command: "%BIN_DIR%\watchdog.exe" -config "%CONFIG_DIR%\watchdog.yaml" ^>^> "%LOG_DIR%\watchdog-launcher.log"
echo "%BIN_DIR%\watchdog.exe" -config "%CONFIG_DIR%\watchdog.yaml" ^>^> "%LOG_DIR%\watchdog.log" 2^>^&1
echo set "EC=%%ERRORLEVEL%%"
echo echo [%%date%% %%time%%] launcher exit code %%EC%% ^>^> "%LOG_DIR%\watchdog-launcher.log"
echo exit /b %%EC%%
) > "%LAUNCHER%"

:: --- Scheduled task -------------------------------------------------------
echo [7/10] Registering scheduled task...
schtasks /delete /tn "%TASK_NAME%" /f >nul 2>&1
schtasks /create ^
  /tn "%TASK_NAME%" ^
  /tr "cmd.exe /d /c \"\"%LAUNCHER%\"\"" ^
  /sc onstart ^
  /ru SYSTEM ^
  /rl HIGHEST ^
  /f >nul
if %errorlevel% neq 0 (
    echo ERROR: Failed to create scheduled task.
    exit /b 1
)

:: --- Firewall -------------------------------------------------------------
echo [8/10] Configuring firewall...
netsh advfirewall firewall delete rule name="NTPilot-WinExecutor" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-WinExecutor" dir=in action=allow protocol=tcp localport=8443 >nul
netsh advfirewall firewall delete rule name="NTPilot-Watchdog" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-Watchdog" dir=in action=allow protocol=tcp localport=8444 >nul

:: --- Start watchdog now ---------------------------------------------------
echo [9/10] Starting watchdog...
schtasks /run /tn "%TASK_NAME%" >nul

:: --- USB/IP (optional) ----------------------------------------------------
:: Kept last because the installer may require or trigger a reboot. Runs fully
:: silent; no message boxes, no restart.
echo [10/10] Installing USB/IP client if present...
if exist "%~dp0USBip-0.9.7.7-x64.exe" (
    echo        Running USBip-0.9.7.7-x64.exe unattended...
    start /wait "" "%~dp0USBip-0.9.7.7-x64.exe" /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /SP- /LOG="%LOG_DIR%\usbip-install.log"
    if !errorlevel! neq 0 (
        echo ERROR: USB/IP installer exited with code !errorlevel!.
        echo        Installer log: %LOG_DIR%\usbip-install.log
        exit /b !errorlevel!
    )
) else (
    echo WARNING: USB/IP installer not found at %~dp0USBip-0.9.7.7-x64.exe
)

echo.
echo ===========================================
echo  Installation complete!
echo ===========================================
echo.
echo WinExecutor will be available at:
echo   https://localhost:8443
echo   Username: nozomi
echo   Password: %PASSWORD%
echo.
echo Kernel debugger target:
echo   hostip=%DBG_HOSTIP% port=%DBG_PORT% key=%DBG_KEY%
echo.
echo To change it later, run:
echo   bcdedit /dbgsettings net hostip:^<HOSTIP^> port:^<PORT^> key:^<KEY^>
echo.
echo Scheduled task "%TASK_NAME%" will start the watchdog on every boot.
echo Logs:         %LOG_DIR%\watchdog.log
echo Launcher log: %LOG_DIR%\watchdog-launcher.log
echo.
echo Verify with:
echo   curl -sk -u nozomi:%PASSWORD% https://localhost:8443/health
echo.

endlocal
exit /b 0
