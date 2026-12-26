@echo off
setlocal
chcp 65001 >nul
set "SCRIPT_DIR=%~dp0"
set "NO_PAUSE=0"
set "PS_ARGS="
:parse
if "%~1"=="" goto run
if /i "%~1"=="--no-pause" (
    set "NO_PAUSE=1"
    shift /1
    goto parse
)
if /i "%~1"=="-NoPause" (
    set "NO_PAUSE=1"
    shift /1
    goto parse
)
set "PS_ARGS=%PS_ARGS% %1"
shift /1
goto parse
:run
echo 正在检查并停止当前目录的 wecom-agent-dock 实例...
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%SCRIPT_DIR%stop.ps1"%PS_ARGS%
set "EXIT_CODE=%ERRORLEVEL%"
if "%NO_PAUSE%"=="0" pause
exit /b %EXIT_CODE%
