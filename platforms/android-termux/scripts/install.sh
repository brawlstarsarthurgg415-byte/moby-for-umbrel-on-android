#!/bin/sh
# Run inside Termux, from the unpacked ZIP:  sh platforms/android-termux/scripts/install.sh
set -e
BIN="${PREFIX:-/usr/local}/bin"
pkg install -y proot curl >/dev/null 2>&1 || echo "note: install proot manually (pkg install proot)"
D="$(dirname "$0")/../../../dist/android-arm64"
for f in termux-compose termux-dockerd termux-engine compat-probe termux-vm; do install -m 755 "$D/$f" "$BIN/$f"; done
install -m 755 "$D/oci-pull" "$BIN/tme-oci-pull"
install -m 755 "$(dirname "$0")/docker" "$BIN/docker"
echo "ok. API do Docker:  termux-dockerd &   e   export DOCKER_HOST=unix://\$HOME/.termux-engine/docker.sock"
echo "demo:  sh platforms/android-termux/scripts/demo.sh"
