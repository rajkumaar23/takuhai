#!/bin/bash
# Install the Takuhai CDP browser + LAN relay as macOS background services.
#
# Two LaunchAgents are installed:
#   dev.takuhai.brave-cdp        — runs Brave HEADED (real window + your real
#                                  profile, so carrier sites keep trusting it)
#                                  with CDP on an INTERNAL loopback port, kept
#                                  up across reboots/crashes by launchd.
#   dev.takuhai.brave-cdp-relay  — a socat relay listening on all interfaces on
#                                  the PUBLIC port, forwarding to the internal
#                                  one. Recent Chromium binds
#                                  --remote-debugging-port to 127.0.0.1 only
#                                  (--remote-debugging-address is ignored), so
#                                  this relay is what makes CDP LAN-reachable.
#
# The focus-steal during tracking is fixed SERVER-SIDE (Takuhai now reuses one
# background tab instead of opening a new window-activating tab per sync), so a
# headed browser no longer jumps to the front. These services are mainly about
# keeping Brave reliably running + reachable — optional if your Brave already
# stays up AND your Chromium still honours --remote-debugging-address.
#
# Usage:
#   ./install-brave-cdp-service.sh              # install / update
#   ./install-brave-cdp-service.sh --uninstall  # remove both services
#
# Requires: socat (brew install socat)
#
# Overrides (env):
#   PORT         public CDP port Takuhai dials (default 9224 — matches
#                Takuhai's BRAVE_CDP_URL)
#   CDP_PORT     Brave's loopback-only CDP port (default 9225; must != PORT)
#   PROFILE_DIR browser profile (default: your main Brave profile)
#   BRAVE_BIN    Brave executable (default /Applications/Brave Browser.app/…)
#   SOCAT_BIN    socat executable (default: 'command -v socat')
set -euo pipefail

LABEL="dev.takuhai.brave-cdp"
RELAY_LABEL="dev.takuhai.brave-cdp-relay"
PORT="${PORT:-9224}"
CDP_PORT="${CDP_PORT:-9225}"
PROFILE_DIR="${PROFILE_DIR:-$HOME/Library/Application Support/BraveSoftware/Brave-Browser}"
BRAVE_BIN="${BRAVE_BIN:-/Applications/Brave Browser.app/Contents/MacOS/Brave Browser}"
SOCAT_BIN="${SOCAT_BIN:-$(command -v socat || true)}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PLIST_SRC="$SCRIPT_DIR/$LABEL.plist"
RELAY_PLIST_SRC="$SCRIPT_DIR/$RELAY_LABEL.plist"
PLIST_DST="$HOME/Library/LaunchAgents/$LABEL.plist"
RELAY_PLIST_DST="$HOME/Library/LaunchAgents/$RELAY_LABEL.plist"
UID_NUM="$(id -u)"
DOMAIN="gui/$UID_NUM"

if [[ "$PORT" == "$CDP_PORT" ]]; then
  echo "PORT and CDP_PORT must differ (public vs Brave's loopback port)." >&2
  exit 1
fi

bootout_all() {
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  launchctl bootout "$DOMAIN/$RELAY_LABEL" 2>/dev/null || true
}

uninstall() {
  echo "==> Unloading $LABEL and $RELAY_LABEL"
  bootout_all
  rm -f "$PLIST_DST" "$RELAY_PLIST_DST"
  echo "==> Services removed. Profile kept at $PROFILE_DIR (delete it manually if you want)."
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
if [[ -z "$SOCAT_BIN" || ! -x "$SOCAT_BIN" ]]; then
  echo "socat not found — install it first:  brew install socat" >&2
  echo "(or set SOCAT_BIN=/path/to/socat)" >&2
  exit 1
fi
if [[ ! -f "$PLIST_SRC" ]]; then
  echo "Missing template: $PLIST_SRC" >&2
  exit 1
fi
if [[ ! -f "$RELAY_PLIST_SRC" ]]; then
  echo "Missing template: $RELAY_PLIST_SRC" >&2
  exit 1
fi

# Take our own old instances down first (re-install), then refuse to proceed if
# anything ELSE still holds either port — otherwise the verify step would
# false-positive on a stale browser or a hand-rolled forwarder.
bootout_all
sleep 2
for P in "$PORT" "$CDP_PORT"; do
  if lsof -nP -iTCP:"$P" -sTCP:LISTEN >/dev/null 2>&1; then
    echo "Port $P is still in use by another process:" >&2
    lsof -nP -iTCP:"$P" -sTCP:LISTEN >&2 || true
    echo >&2
    echo "Quit whatever holds it (e.g. a Brave you launched yourself with" >&2
    echo "--remote-debugging-port), then re-run this script." >&2
    exit 1
  fi
done

# --- generate + load --------------------------------------------------------
mkdir -p "$HOME/Library/LaunchAgents"
sed -e "s#__PROFILE_DIR__#$PROFILE_DIR#" -e "s#__CDP_PORT__#$CDP_PORT#" \
  "$PLIST_SRC" > "$PLIST_DST"
sed -e "s#__SOCAT_BIN__#$SOCAT_BIN#" -e "s#__PORT__#$PORT#" -e "s#__INTERNAL_PORT__#$CDP_PORT#" \
  "$RELAY_PLIST_SRC" > "$RELAY_PLIST_DST"

echo "==> Loading $LABEL (loopback CDP $CDP_PORT, profile $PROFILE_DIR)"
launchctl bootstrap "$DOMAIN" "$PLIST_DST"
launchctl enable "$DOMAIN/$LABEL"
launchctl kickstart -k "$DOMAIN/$LABEL"

echo "==> Loading $RELAY_LABEL ($PORT -> 127.0.0.1:$CDP_PORT via $SOCAT_BIN)"
launchctl bootstrap "$DOMAIN" "$RELAY_PLIST_DST"
launchctl enable "$DOMAIN/$RELAY_LABEL"
launchctl kickstart -k "$DOMAIN/$RELAY_LABEL"

# --- verify ----------------------------------------------------------------
echo "==> Waiting for the relayed CDP endpoint on 0.0.0.0:$PORT …"
for _ in $(seq 1 15); do
  sleep 1
  if curl -s --max-time 2 "http://127.0.0.1:$PORT/json/version" >/dev/null 2>&1; then
    echo "==> CDP is up through the relay:"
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
  * The relay exposes CDP on ALL interfaces with NO auth. Firewall $PORT to
    only your k3s node IPs (pf anchor rule — see your ops notes).
  * Want it separate from your personal Brave? PROFILE_DIR=~/.takuhai-brave-profile
    — but a fresh profile lacks the trust carrier sites expect; tracking can
    stall until it ages.
  * Logs: /tmp/takuhai-brave-cdp.log, /tmp/takuhai-brave-cdp-relay.log
EOF
    exit 0
  fi
done

echo "CDP endpoint did not come up — check /tmp/takuhai-brave-cdp.log and /tmp/takuhai-brave-cdp-relay.log" >&2
exit 1