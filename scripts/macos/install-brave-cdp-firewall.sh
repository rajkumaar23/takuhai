#!/bin/sh
# Firewall the Takuhai CDP relay port to named source IPs only (macOS pf).
#
# The CDP relay (install-brave-cdp-service.sh) listens on ALL interfaces with
# NO auth - anything on your LAN could drive the browser. This installs a pf
# ruleset that allows only the machines you name (your tracking server's
# egress IPs), plus loopback, and drops everything else on that port.
# Everything else on the machine is untouched (default policy stays allow).
#
# Usage:
#   sudo FIREWALL_IPS="192.0.2.10,192.0.2.11" ./install-brave-cdp-firewall.sh
#   sudo ./install-brave-cdp-firewall.sh --uninstall
#
# Environment:
#   PORT          public relay port to protect (default 9224)
#   FIREWALL_IPS  comma-separated source IPs allowed in (required, install only)
#
# IMPORTANT macOS gotchas (learned the hard way, Dec 2026):
#   * Custom anchors (pfctl -a myanchor -f file) NEVER execute on macOS: the
#     system /etc/pf.conf only loads com.apple/* anchors. A silently-dead
#     anchor looks like a working firewall - ALWAYS verify from a host that is
#     NOT in the allow-list, not just from an allowed one.
#   * pfctl -E self-disables when its keep-alive token expires; plain
#     "pfctl -e" after loading a real ruleset does not.
set -eu

PORT="${PORT:-9224}"
RULES_FILE="/etc/pf.anchors/takuhai.pf"
DAEMON_ID="com.takuhai.cdp-pf"
DAEMON_PLIST="/Library/LaunchDaemons/${DAEMON_ID}.plist"

if [ "${1:-}" = "--uninstall" ]; then
  sudo launchctl bootout "system/${DAEMON_ID}" 2>/dev/null || true
  sudo rm -f "$DAEMON_PLIST" "$RULES_FILE"
  echo "Uninstalled. pf keeps the last-loaded ruleset until reboot;"
  echo "run 'sudo pfctl -d' now to disable filtering immediately."
  exit 0
fi

if [ -z "${FIREWALL_IPS:-}" ]; then
  echo 'Set FIREWALL_IPS="ip1,ip2" to the machines that must reach port '"$PORT"
  echo "(for a k3s/SNAT cluster that means the NODE IPs, not pod IPs)."
  exit 1
fi

# Build the ruleset: allow-list FIRST (pf evaluates in order, first quick
# match wins), then the port block, then default pass so nothing else changes.
TMP_RULES="$(mktemp)"
{
  echo "# Takuhai CDP relay lockdown (managed by install-brave-cdp-firewall.sh)"
  echo "set skip on lo0"
  OLDIFS=$IFS; IFS=','
  for ip in $FIREWALL_IPS; do
    ip="$(echo "$ip" | tr -d ' ')"
    [ -n "$ip" ] && echo "pass in quick proto tcp from $ip to any port $PORT"
  done
  IFS=$OLDIFS
  echo "block drop in quick proto tcp from any to any port $PORT"
  echo "pass in all"
} > "$TMP_RULES"

sudo mkdir -p /etc/pf.anchors
sudo cp "$TMP_RULES" "$RULES_FILE"
sudo chmod 644 "$RULES_FILE"
rm -f "$TMP_RULES"

sudo tee "$DAEMON_PLIST" >/dev/null <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>${DAEMON_ID}</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string>
    <string>-c</string>
    <string>/sbin/pfctl -f ${RULES_FILE} && /sbin/pfctl -e</string>
  </array>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
EOF
sudo chmod 644 "$DAEMON_PLIST"

# Reload now + persist across reboots. bootout first so re-runs are idempotent.
sudo launchctl bootout "system/${DAEMON_ID}" 2>/dev/null || true
sudo launchctl bootstrap system "$DAEMON_PLIST"

echo
echo "Installed. Verify BOTH directions:"
echo "  allowed host:   curl -s --max-time 8 http://<this-mac>:${PORT}/json/version  -> browser JSON"
echo "  other LAN host: curl -s --max-time 8 http://<this-mac>:${PORT}/json/version  -> must time out"
echo
echo "Caveats:"
echo "  * A pod reaching this Mac via SNAT appears as its NODE's IP - allow-list"
echo "    the nodes, not pod IPs."
echo "  * Uninstall: sudo $0 --uninstall"
