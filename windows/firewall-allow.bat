@echo off
setlocal
net session >nul 2>&1
if errorlevel 1 (
    echo Run this file as Administrator.
    pause
    exit /b 1
)
netsh advfirewall firewall add rule name="Karabas Mirror 8095" dir=in action=allow protocol=TCP localport=8095
if errorlevel 1 (
    echo Failed to add the firewall rule.
    pause
    exit /b 1
)
echo Firewall rule added for TCP 8095.
