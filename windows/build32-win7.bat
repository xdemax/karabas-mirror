@echo off
rem Build the 32-bit Windows 7 compatible exe.
rem Requires Go 1.20.x (the last Go with Windows 7 support).
setlocal
cd /d "%~dp0"
set CGO_ENABLED=0
set GOOS=windows
set GOARCH=386
go build -trimpath -ldflags "-s -w" -o karabas-mirror.exe .
if errorlevel 1 (
    echo Build failed.
    exit /b 1
)
echo karabas-mirror.exe (x86, Windows 7+) built.
