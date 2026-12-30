@echo off
setlocal DisableDelayedExpansion
chcp 65001 >nul
if not exist "%~dp0wecom-agent-dock.exe" (
    echo 未找到程序，请完整解压 Windows 发行包。
    pause
    exit /b 1
)
"%~dp0wecom-agent-dock.exe" manage
if errorlevel 1 (
    pause
    exit /b 1
)
