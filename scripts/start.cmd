@echo off
chcp 65001 >nul
cd /d "%~dp0.."
echo 正在启动 wecom-agent-dock（自动同步用户级环境变量，按 Ctrl+C 优雅停止）...
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0run.ps1" -ConfigPath ".\config.yaml"
if errorlevel 1 pause
