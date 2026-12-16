#!/bin/bash
# Install the Takuhai CDP browser as a macOS background service (LaunchAgent).
#
# Runs Brave HEADED (real window + your real profile, so carrier sites keep
# trusting it) with CDP on port 9224, kept up across reboots/crashes by launchd.
#
# The focus-steal during tracking is fixed SERVER-SIDE (Takuhai now reuses one
# background tab instead of opening a new window-activating tab per sync), so a
# headed browser no longer jumps to the front. This service is mainly about
# keeping Brave reliably running — optional if your Brave already stays up.
#
# Usage:
#   ./install-brave-cdp-service.sh              # install / update
#   ./install-brave-cdp-service.sh --uninstall  # remove the service
#
# Overrides (env):
#   PORT         CDP port (default 9224 — matches Takuhai's BRAVE_CDP_URL)
#   PROFILE_DIR browser profile (default: your main Brave profile)
#   BRAVE_BIN    Brave executable (default /Applications/Brave Browser.app/…)
set -euo pipefail

LABEL="dev.takuhai.brave-cdp"
PORT="${PORT:-9224}"
PROFILE_DIR="${PROFILE_DIR:-$HOME/Library/Application Support/BraveSoftware/Brave-Browser}"
BRAVE_BIN="${BRAVE_BIN:-/Applications/Brave Browser.app/Contents/MacOS/Brave Browser}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PLIST_SRC="$SCRIPT_DIR/$LABEL.plist"
PLIST_DST="$HOME/Library/LaunchAgents/$LABEL.plist"
UID_NUM="$(id -u)"
DOMAIN="gui/$UID_NUM"

uninstall() {
  echo "==> Unloading $LABEL"
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  rm -f "$PLIST_DST"
  echo "==> Service removed. Profile kept at $PROFILE_DIR (delete it manually if you want)."
}

if [[ "${1:-}" == "--uninstall" ]]; then
  uninstall
  exit 0
fi

# --- pre-flight -------------------------------------------------------------
if [[ ! -x "$BRAVE_BIN" ]]; then
  echo "Brave not found at: $BRAVE_BIN" >&2
  echo "Set BRAVE_BIN=/path/to/Brave and re-run." >&2
  exit 1
fi
if ! command -v launchctl >/dev/null 2>&1; then
  echo "launchctl not found — this script is for macOS." >&2
  exit 1
fi
if [[ ! -f "$PLIST_SRC" ]]; then
  echo "Missing template: $PLIST_SRC" >&2
  exit 1
fi

# Refuse to install on top of a browser that already holds the CDP port —
# otherwise the verify step would false-positive on the old instance.
if lsof -nP -iTCP:"$PORT" -sTCP:LISTEN >/dev/null 2>&1; then
  echo "Port $PORT is already in use by another process:" >&2
  lsof -nP -iTCP:"$PORT" -sTCP:LISTEN >&2 || true
  echo >&2
  echo "Quit the Brave instance that is running with --remote-debugging-port=$PORT" >&2
  echo "(the one Takuhai uses today), then re-run this script." >&2
  exit 1
fi

# --- generate + load --------------------------------------------------------
mkdir -p "$HOME/Library/LaunchAgents"
sed -e "s#__PROFILE_DIR__#$PROFILE_DIR#" -e "s#__PORT__#$PORT#" \
  "$PLIST_SRC" > "$PLIST_DST"

echo "==> Loading $LABEL (port $PORT, profile $PROFILE_DIR)"
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
launchctl bootstrap "$DOMAIN" "$PLIST_DST"
launchctl enable "$DOMAIN/$LABEL"
launchctl kickstart -k "$DOMAIN/$LABEL"

# --- verify ----------------------------------------------------------------
echo "==> Waiting for the CDP endpoint on 127.0.0.1:$PORT …"
for _ in $(seq 1 15); do
  sleep 1
  if curl -s --max-time 2 "http://127.0.0.1:$PORT/json/version" >/dev/null 2>&1; then
    echo "==> CDP is up:"
    curl -s "http://127.0.0.1:$PORT/json/version" | tr ',' '\n' | grep -i '"browser"' || true
    cat <<EOF

Installed. Takuhai reaches it at http://<this-mac's-LAN-IP>:$PORT — if that IP
is unchanged, BRAVE_CDP_URL in the Takuhai manifest already points here.

Notes:
  * HEADED + your main Brave profile => carrier "browser trust" is preserved.
    Focus-steal during syncs is fixed server-side (tab reuse), not here.
  * This service should be the ONE thing launching Brave (same profile = one
    instance). Let it start Brave at login; if you launch Brave yourself first
    WITHOUT the debug port, Takuhai won't be able to reach it.
  * KeepAlive: quitting Brave makes the service reopen it. To stop for real,
    run this script with --uninstall.
  * The CDP port binds 0.0.0.0 with NO auth so the k3s node can reach it.
    Preferably firewall $PORT to only your k3s node's IP.
  * Want it separate from your personal Brave? PROFILE_DIR=~/.takuhai-brave-profile
    — but a fresh profile lacks the trust carrier sites expect; tracking can
    stall until it ages.
  * Log: /tmp/takuhai-brave-cdp.log
EOF
    exit 0
  fi
done

echo "CDP endpoint did not come up — check /tmp/takuhai-brave-cdp.log" >&2
exit 1