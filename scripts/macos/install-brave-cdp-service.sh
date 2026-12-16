#!/bin/bash
# Install the Takuhai CDP browser as a macOS background service (LaunchAgent).
#
# Why: Takuhai's carrier tracking drives a trusted browser over CDP. Run as a
# normal (headed) Brave, every tracking pass opens a new tab and Chromium
# activates it — the window jumps to the front and steals your focus. This
# installs Brave HEADLESS as a launchd service: no window, so it can never
# take focus, and it survives reboots/logins and crashes (KeepAlive).
#
# Usage:
#   ./install-brave-cdp-service.sh              # install / update
#   ./install-brave-cdp-service.sh --uninstall  # remove the service
#
# Overrides (env):
#   PORT         CDP port (default 9224 — matches Takuhai's BRAVE_CDP_URL)
#   PROFILE_DIR  dedicated browser profile (default ~/.takuhai-brave-profile)
#   BRAVE_BIN    Brave executable (default /Applications/Brave Browser.app/…)
set -euo pipefail

LABEL="dev.takuhai.brave-cdp"
PORT="${PORT:-9224}"
PROFILE_DIR="${PROFILE_DIR:-$HOME/.takuhai-brave-profile}"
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
  * Headless => the browser never opens a window, so it cannot steal focus.
  * The CDP port binds 0.0.0.0 with NO auth so the k3s node can reach it.
    Preferably firewall $PORT to only your k3s node's IP.
  * Carrier sites judge browser "trust". This service uses a DEDICATED profile
    ($PROFILE_DIR), separate from your personal Brave. If FedEx/UPS/USPS pages
    start failing after a while, that's the trust gap — tell me and we'll adjust.
  * Log: /tmp/takuhai-brave-cdp.log
EOF
    exit 0
  fi
done

echo "CDP endpoint did not come up — check /tmp/takuhai-brave-cdp.log" >&2
exit 1