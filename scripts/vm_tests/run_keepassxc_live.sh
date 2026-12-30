#!/usr/bin/env bash
set -euo pipefail

export DISPLAY=:0
export XAUTHORITY=/home/agy/.Xauthority
export XDG_RUNTIME_DIR="/run/user/$(id -u)"

WORK="/tmp/pac-kpxc-live"
rm -rf "$WORK"
mkdir -p "$WORK/cfg"

DB="$WORK/test.kdbx"
CFG="$WORK/cfg/keepassxc.ini"

cat > "$CFG" <<'EOF'
[General]
MinimizeAfterUnlock=false
HideWindowOnCopy=false

[Browser]
Enabled=true
AlwaysAllowAccess=true
AlwaysAllowUpdate=true
MatchUrlScheme=false
SearchInAllDatabases=true
ShowNotification=false

[GUI]
HidePreviewPanel=true
MinimizeOnClose=false
ShowTrayIcon=false
EOF

# 1. Create real .kdbx database and add ssh://127.0.0.1 entry
printf 'testpw123\ntestpw123\n' | keepassxc-cli db-create -p "$DB"
printf 'testpw123\nai2026\n' | keepassxc-cli add "$DB" "TestSSH" -u "agy" --url "ssh://127.0.0.1" -p

# 2. Launch real KeePassXC unlocked via --pw-stdin with Browser Integration enabled
pkill -f "$DB" 2>/dev/null || true
printf 'testpw123\n' | keepassxc --config "$CFG" --pw-stdin "$DB" >"$WORK/kpxc.log" 2>&1 &
KPXC_PID=$!

cleanup() {
  kill "$KPXC_PID" 2>/dev/null || true
  wait "$KPXC_PID" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# 3. Wait up to 12s for KeePassXC's real BrowserServer Unix socket
SOCK="$XDG_RUNTIME_DIR/org.keepassxc.KeePassXC.BrowserServer"
for i in $(seq 1 40); do
  if [[ -S "$SOCK" ]]; then
    echo "KeePassXC BrowserServer socket ready: $SOCK"
    break
  fi
  sleep 0.3
done

if [[ ! -S "$SOCK" ]]; then
  echo "ERROR: KeePassXC socket did not appear at $SOCK"
  cat "$WORK/kpxc.log" || true
  exit 1
fi

# Give KeePassXC a moment to finish unlocking the DB
sleep 1.5

# 4. Run live Go integration tests against real KeePassXC + real 6-key ssh-agent!
/tmp/pac-kpxc-vm.test -test.v -test.run TestVM_ -test.timeout 60s
