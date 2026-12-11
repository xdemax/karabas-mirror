#!/bin/sh
# Cross-compile the Windows executable on Linux/macOS.
# Requires Go 1.21+ in PATH.
set -eu
cd "$(dirname "$0")"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o karabas-mirror.exe .
# 32-bit build, if needed:
# CGO_ENABLED=0 GOOS=windows GOARCH=386 go build -trimpath -ldflags "-s -w" -o karabas-mirror-x86.exe .
ls -lh karabas-mirror.exe
