@echo off
setlocal
cd /d "%~dp0"
set CGO_ENABLED=0
go build -trimpath -ldflags "-s -w" -o karabas-mirror.exe .
if errorlevel 1 (
    echo Build failed.
    exit /b 1
)
echo karabas-mirror.exe built.
