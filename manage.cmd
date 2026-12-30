@echo off
setlocal DisableDelayedExpansion
chcp 65001 >nul
if not exist "%~dp0wecom-agent-dock.exe" (
    echo 未找到程序，请完整解压 Windows 发行包。
    pause
    exit /b 1
)
"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -ExecutionPolicy Bypass -File "%~dp0scripts\manage.ps1" -Action Menu
exit /b %errorlevel%
