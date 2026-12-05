#!/usr/bin/env bash
# Boots the real ARM64 Debian VM Lab under QEMU TCG, then verifies the Docker API
# and runs a Compose project inside the guest. No host Docker daemon is used.
set -Eeuo pipefail

ENGINE="${1:?usage: vm-lab-docker-smoke.sh /path/to/termux-engine-linux-amd64}"
WORK="${RUNNER_TEMP:-/tmp}/vm-lab-docker-smoke"
export HOME="$WORK/home"
export PREFIX="${PREFIX:-/usr}"
export UMBREL_DATA_DIR="$HOME/umbrel-data"
ROOT="$HOME/.local/share/termux-engine"
LOG="$WORK/engine.log"
API="http://127.0.0.1:2375"
mkdir -p "$HOME" "$UMBREL_DATA_DIR"

"$ENGINE" --root "$ROOT" --listen 127.0.0.1:2375 --ram-mib 1024 --cpus 2 --disk-gib 8 >"$LOG" 2>&1 &
ENGINE_PID=$!
cleanup() {
  kill "$ENGINE_PID" 2>/dev/null || true
  wait "$ENGINE_PID" 2>/dev/null || true
}
trap cleanup EXIT

echo "Waiting for Debian ARM64 guest and Docker API readiness..."
READY=0
for attempt in $(seq 1 600); do
  # /_ping belongs to the host supervisor; /version is proxied to dockerd
  # inside Debian and is the actual guest-service readiness signal.
  if curl -fsS --max-time 2 "$API/version" -o "$WORK/docker-version.json" 2>/dev/null; then
    if grep -q '\"Version\"' "$WORK/docker-version.json"; then
      READY=1
      break
    fi
  fi
  if ! kill -0 "$ENGINE_PID" 2>/dev/null; then
    echo "VM Lab supervisor exited before guest Docker became ready."
    tail -200 "$LOG"
    if [[ -f "$ROOT/vm-lab/logs/guest-serial.log" ]]; then
      tail -200 "$ROOT/vm-lab/logs/guest-serial.log"
    fi
    exit 1
  fi
  if (( attempt % 30 == 0 )); then
    echo "Still waiting for Debian guest Docker (attempt $attempt/600). Supervisor log:"
    tail -n 30 "$LOG" || true
    if [[ -f "$ROOT/vm-lab/logs/guest-serial.log" ]]; then
      echo "Latest Debian guest serial output:"
      tail -n 35 "$ROOT/vm-lab/logs/guest-serial.log"
    fi
  fi
  sleep 2
done
if [[ "$READY" != 1 ]]; then
  echo "Timed out waiting for guest Docker API /version."
  tail -200 "$LOG"
  if [[ -f "$ROOT/vm-lab/logs/guest-serial.log" ]]; then
    tail -200 "$ROOT/vm-lab/logs/guest-serial.log"
  fi
  exit 1
fi

echo "Docker guest API /version: OK"
cat "$WORK/docker-version.json"

KEY="$ROOT/vm-lab/ssh/id_ed25519"
SSH=(ssh -i "$KEY" -p 2222 -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes)
echo "Waiting for SSH and guest Docker Compose..."
COMPOSE_READY=0
for attempt in $(seq 1 120); do
  if "${SSH[@]}" umbrel@127.0.0.1 'docker compose version' >/dev/null 2>&1; then
    COMPOSE_READY=1
    break
  fi
  sleep 2
done
if [[ "$COMPOSE_READY" != 1 ]]; then
  echo "Guest SSH or Docker Compose did not become ready."
  tail -200 "$LOG"
  exit 1
fi

PROJECT="$UMBREL_DATA_DIR/vm-lab-compose-smoke"
mkdir -p "$PROJECT"
cat >"$PROJECT/compose.yaml" <<'YAML'
services:
  smoke:
    image: busybox:1.36
    command: ["sh", "-c", "echo vm-lab-compose-ok && sleep 30"]
YAML
REMOTE_PROJECT="$PROJECT"
"${SSH[@]}" umbrel@127.0.0.1 "cd '$REMOTE_PROJECT' && docker compose up -d"
"${SSH[@]}" umbrel@127.0.0.1 "cd '$REMOTE_PROJECT' && docker compose ps --services --status running" | grep -qx smoke
"${SSH[@]}" umbrel@127.0.0.1 "cd '$REMOTE_PROJECT' && docker compose down -v"

echo "PASS: Debian ARM64 booted, Docker API answered, and guest Docker Compose started/stopped a container."
