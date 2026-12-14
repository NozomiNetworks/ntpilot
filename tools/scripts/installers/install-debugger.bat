@echo off
:: =============================================================================
:: NTPilot - Debugger Installation Script
:: Run as Administrator on the debugger machine.
::
:: Runs fully unattended (no interactive prompts) so it is safe to invoke from
:: an autounattend FirstLogon command via: cmd.exe /c "install-debugger.bat".
::
:: Prerequisites (same directory as this script):
::   - winexecutor.exe            (required)
::   - windbgremote.exe           (required)
::   - dbgeng-rest.exe            (required)
::   - watchdog.exe               (required)
::   - mcp-orchestrator.exe       (optional; copied if present)
::   - mcp-config.yaml            (optional; copied if present)
::   - slabvcp.exe                (optional simulator; copied if present)
::   - Windows Debugging Tools installed (dbgeng.dll)
::   - Debuggee already configured for kernel debugging
::
:: Usage:
::   install-debugger.bat [WE_PASSWORD] [WINDBG_PASSWORD] [KERNEL_CONNECTION] [SYMBOL_PATH]
::
::   Defaults:
::     WE_PASSWORD:        nozomi
::     WINDBG_PASSWORD:    nozomi
::     KERNEL_CONNECTION:  net:port=50000,key=1.2.3.4
::     SYMBOL_PATH:        SRV*c:\Symbols*https://msdl.microsoft.com/download/symbols
:: =============================================================================

setlocal enabledelayedexpansion

set "INSTALL_DIR=C:\lab"
set "BIN_DIR=%INSTALL_DIR%\bin"
set "CONFIG_DIR=%INSTALL_DIR%\config"
set "LOG_DIR=%INSTALL_DIR%\logs"
set "SIM_DIR=%INSTALL_DIR%\simulator"
set "TASK_NAME=NTPilot-Watchdog"
set "LAUNCHER=%BIN_DIR%\run-watchdog.cmd"

set "WE_PASSWORD=%~1"
if "%WE_PASSWORD%"=="" set "WE_PASSWORD=nozomi"

set "WINDBG_PASSWORD=%~2"
if "%WINDBG_PASSWORD%"=="" set "WINDBG_PASSWORD=nozomi"

set "KERNEL_CONN=%~3"
if "%KERNEL_CONN%"=="" set "KERNEL_CONN=net:port=50000,key=1.2.3.4"

set "SYMBOL_PATH=%~4"
if "%SYMBOL_PATH%"=="" set "SYMBOL_PATH=SRV*c:\Symbols*https://msdl.microsoft.com/download/symbols"

echo ===========================================
echo  NTPilot - Debugger Installation
echo ===========================================
echo.
echo Install directory:      %INSTALL_DIR%
echo WinExecutor password:   %WE_PASSWORD%
echo WinDBGRemote password:  %WINDBG_PASSWORD%
echo Kernel connection:      %KERNEL_CONN%
echo Symbol path:            %SYMBOL_PATH%
echo.

:: --- Preconditions --------------------------------------------------------
net session >nul 2>&1
if %errorlevel% neq 0 (
    echo ERROR: This script must be run as Administrator.
    exit /b 1
)

for %%F in (winexecutor.exe windbgremote.exe dbgeng-rest.exe watchdog.exe) do (
    if not exist "%~dp0%%F" (
        echo ERROR: %%F not found in %~dp0
        echo        Copy all binaries next to this script.
        exit /b 1
    )
)

:: Optional MCP orchestrator
set "HAS_MCP=0"
if exist "%~dp0mcp-orchestrator.exe" set "HAS_MCP=1"

:: --- Layout ---------------------------------------------------------------
echo [1/8] Creating directories...
mkdir "%BIN_DIR%"    2>nul
mkdir "%CONFIG_DIR%" 2>nul
mkdir "%LOG_DIR%"    2>nul
mkdir "%SIM_DIR%"    2>nul

echo [2/8] Copying binaries...
copy /y "%~dp0winexecutor.exe"  "%BIN_DIR%\winexecutor.exe"  >nul
copy /y "%~dp0windbgremote.exe" "%BIN_DIR%\windbgremote.exe" >nul
copy /y "%~dp0dbgeng-rest.exe"  "%BIN_DIR%\dbgeng-rest.exe"  >nul
copy /y "%~dp0watchdog.exe"     "%BIN_DIR%\watchdog.exe"     >nul

if "%HAS_MCP%"=="1" (
    echo        Copying MCP orchestrator binary...
    copy /y "%~dp0mcp-orchestrator.exe" "%BIN_DIR%\mcp-orchestrator.exe" >nul
)
if exist "%~dp0mcp-config.yaml" (
    echo        Copying MCP config...
    copy /y "%~dp0mcp-config.yaml" "%CONFIG_DIR%\mcp-config.yaml" >nul
)
if exist "%~dp0slabvcp.exe" (
    echo        Copying simulator binary...
    copy /y "%~dp0slabvcp.exe" "%SIM_DIR%\slabvcp.exe" >nul
)

:: --- Watchdog config ------------------------------------------------------
echo [3/8] Creating watchdog config...
(
echo check_interval_sec: 15
echo api:
echo   listen: "0.0.0.0:8444"
echo   basic_user: "nozomi"
echo   basic_pass: "%WE_PASSWORD%"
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
echo       - "%WE_PASSWORD%"
echo       - "-job-output-limit-bytes"
echo       - "1048576"
echo     cwd: "%INSTALL_DIR:\=\\%"
echo     max_restarts: 0
echo.
echo   - name: windbgremote
echo     command:
echo       - "%BIN_DIR:\=\\%\\windbgremote.exe"
echo       - "-listen"
echo       - "0.0.0.0:5500"
echo       - "-kernel-connection"
echo       - "%KERNEL_CONN%"
echo       - "-basic-user"
echo       - "nozomi"
echo       - "-basic-pass"
echo       - "%WINDBG_PASSWORD%"
echo       - "-helper-listen"
echo       - "127.0.0.1:5007"
echo       - "-helper-log"
echo       - "%LOG_DIR:\=\\%\\dbgeng-rest.log"
echo     cwd: "%INSTALL_DIR:\=\\%"
echo     env:
echo       _NT_SYMBOL_PATH: "%SYMBOL_PATH:\=\\%"
echo     max_restarts: 0
) > "%CONFIG_DIR%\watchdog.yaml"

:: Launcher script avoids Task Scheduler quoting issues and records a bootstrap
:: log even if watchdog.exe exits immediately.
echo [4/8] Creating watchdog launcher...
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
echo [5/8] Registering scheduled task...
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
echo [6/8] Configuring firewall...
netsh advfirewall firewall delete rule name="NTPilot-WinExecutor" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-WinExecutor" dir=in action=allow protocol=tcp localport=8443 >nul
netsh advfirewall firewall delete rule name="NTPilot-Watchdog" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-Watchdog" dir=in action=allow protocol=tcp localport=8444 >nul

netsh advfirewall firewall delete rule name="NTPilot-WinDBGRemote" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-WinDBGRemote" dir=in action=allow protocol=tcp localport=5500 >nul

netsh advfirewall firewall delete rule name="NTPilot-USBIP" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-USBIP" dir=in action=allow protocol=tcp localport=3240 >nul

echo [7/8] Allowing kernel debug port...
netsh advfirewall firewall delete rule name="NTPilot-KernelDebug" >nul 2>&1
netsh advfirewall firewall add rule name="NTPilot-KernelDebug" dir=in action=allow protocol=udp localport=50000 >nul

:: --- Start watchdog now ---------------------------------------------------
echo [8/8] Starting watchdog...
schtasks /run /tn "%TASK_NAME%" >nul

echo.
echo ===========================================
echo  Installation complete!
echo ===========================================
echo.
echo WinExecutor:
echo   https://localhost:8443
echo   Username: nozomi / Password: %WE_PASSWORD%
echo.
echo WinDBGRemote:
echo   https://localhost:5500
echo   Username: nozomi / Password: %WINDBG_PASSWORD%
echo   Kernel connection: %KERNEL_CONN%
echo.
echo Scheduled task "%TASK_NAME%" will start the watchdog on every boot.
echo Logs:         %LOG_DIR%\watchdog.log
echo Launcher log: %LOG_DIR%\watchdog-launcher.log
echo.
echo Verify with:
echo   curl -sk -u nozomi:%WE_PASSWORD% https://localhost:8443/health
echo   curl -sk -u nozomi:%WINDBG_PASSWORD% https://localhost:5500/health
echo.
if "%HAS_MCP%"=="1" (
    echo MCP Orchestrator:
    echo   Binary: %BIN_DIR%\mcp-orchestrator.exe
    echo   Config: %CONFIG_DIR%\mcp-config.yaml
    echo   To start: %BIN_DIR%\mcp-orchestrator.exe -config %CONFIG_DIR%\mcp-config.yaml
    echo.
)

endlocal
exit /b 0
