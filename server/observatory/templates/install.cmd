@echo off
rem Observatory agent installer -- double-click to install.
rem
rem No credential is needed: the server address list and version are already
rem substituted below, and registration is automatic (the agent derives its own
rem device id from this machine's MachineGuid).
rem
rem Rendered per request by the server:
rem   * the version and several server addresses are embedded and tried in order
rem   * this file elevates itself once, then runs install.ps1 in the same window
rem
rem This file is intentionally plain ASCII: cmd.exe parses batch files using
rem the console code page, and non-ASCII text there breaks on some machines.
rem
rem Uninstall: "C:\Program Files\Observatory\observatory-agent.exe" --uninstall
rem or use the console; remote uninstall never prompts for UAC.

setlocal EnableExtensions
title Observatory agent installer

rem Elevate once, in this console: a non-admin launch re-starts this file
rem elevated and the current copy exits immediately (no -Wait). That gives the
rem operator exactly one window and one UAC prompt; install.ps1 then runs
rem already elevated, so its own re-launch fallback is never used.
set "ELEVATED="
if /i "%~1"=="ELEVATED" set "ELEVATED=1"
if not defined ELEVATED (
  net session >nul 2>&1
  if errorlevel 1 (
    echo   Requesting administrator permission...
    powershell -NoProfile -Command "Start-Process -FilePath '%~f0' -Verb RunAs -ArgumentList 'ELEVATED'"
    exit /b 0
  )
)

set "VERSION=@@VERSION@@"
@@URL_LINES@@
set "TARGET=%TEMP%\observatory-install-%RANDOM%%RANDOM%.ps1"
set "GOT="
set "PROBESIZE="

echo.
echo   ==================================================
echo      Observatory agent installer
echo      version : %VERSION%
echo      machine : %COMPUTERNAME%
echo   ==================================================
echo.
echo   Downloading the installer from the first reachable server...

if defined URL1 call :Fetch "%URL1%"
if not defined GOT if defined URL2 call :Fetch "%URL2%"
if not defined GOT if defined URL3 call :Fetch "%URL3%"

if not defined GOT (
  echo.
  echo   FAILED: none of the server addresses could be reached.
  echo   Check the network or proxy, then run this file again.
  echo.
  rem Keep the error readable, then close by itself (no "press any key").
  echo   This window closes in 10 seconds.
  timeout /t 10 >nul 2>&1 || ping -n 11 127.0.0.1 >nul
  exit /b 3
)

echo   Download OK. Installing now ^(one UAC prompt^)...
echo.
powershell -NoProfile -ExecutionPolicy Bypass -File "%TARGET%"
set "RC=%ERRORLEVEL%"
del "%TARGET%" >nul 2>&1

if not "%RC%"=="0" (
  echo.
  echo   Installation failed with exit code %RC%.
  echo   Log: %TEMP%\observatory-install.log
  echo.
  echo   This window closes in 10 seconds.
  timeout /t 10 >nul 2>&1 || ping -n 11 127.0.0.1 >nul
  exit /b %RC%
)

echo.
echo   Done. Future versions update themselves; this file is not needed again.
echo.
rem Success closes the window immediately: no key press, no stray console left
rem behind on a machine the operator may be installing unattended.
exit /b 0

:Fetch
rem Try curl.exe (Windows 10 1803+) first, then Windows PowerShell.
set "CAND=%~1"
set "PROBE=%TEMP%\observatory-probe-%RANDOM%.ps1"
del "%PROBE%" >nul 2>&1

curl.exe -fsSL --max-time 30 -o "%PROBE%" "%CAND%/api/v1/public/install.ps1?download=1" >nul 2>&1
if not exist "%PROBE%" (
  powershell -NoProfile -Command "try { Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri '%CAND%/api/v1/public/install.ps1?download=1' -OutFile '%PROBE%' } catch { exit 1 }" >nul 2>&1
)

if not exist "%PROBE%" exit /b 0

rem Do not trust the byte count alone: reverse proxies / WAFs / captive portals
rem return HTML error pages well over 2000 bytes, which would be executed as
rem install.ps1 and print a pile of PowerShell syntax errors. The first line of
rem install.ps1 always contains the ASCII marker "Observatory agent installer.";
rem check the file content directly with findstr (never echo the content: error
rem pages can contain & < > and break the command line).
for %%A in ("%PROBE%") do set "PROBESIZE=%%~zA"
if not defined PROBESIZE exit /b 0
findstr /m /c:"Observatory agent installer." "%PROBE%" >nul 2>&1
if not errorlevel 1 if %PROBESIZE% GEQ 2000 (
  move /y "%PROBE%" "%TARGET%" >nul 2>&1
  if exist "%TARGET%" set "GOT=1"
)
del "%PROBE%" >nul 2>&1
exit /b 0

