#!/bin/sh
# Linux/CI test run (NOT a device test). The Android layer is its own Go module
# (platforms/android-termux/go.mod) with its dependency vendored: no network needed.
# Needs Go >= 1.26.4, proot, busybox-static; node + dockerode for the API compat test.
set -e
cd "$(dirname "$0")/.."
go vet ./...
go test -race -count=1 ./...
