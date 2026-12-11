@echo off
setlocal
net session >nul 2>&1
if errorlevel 1 (
    echo Run this file as Administrator.
    pause
    exit /b 1
)
set "DIR=%~dp0"
schtasks /Create /TN "Karabas Mirror" /TR "\"%DIR%karabas-mirror.exe\" -data-dir \"%DIR%dl\" -log-file \"%DIR%mirror.log\"" /SC ONSTART /RU SYSTEM /RL HIGHEST /F
if errorlevel 1 (
    echo Failed to create the task.
    pause
    exit /b 1
)
echo Task "Karabas Mirror" created: starts at boot as SYSTEM.
