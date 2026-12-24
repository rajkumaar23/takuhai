# macOS CDP host setup (Brave + relay + firewall)

Takuhai tracks FedEx/UPS/USPS/Amazon/AliExpress through a real browser over
CDP. On recent Chromium the debug port binds to 127.0.0.1 ONLY
(`--remote-debugging-address=0.0.0.0` is ignored), so reaching it from another
machine needs a relay — and that relay has no auth, so it needs a firewall.
Three steps, all idempotent, all survive reboots.

## 0. Prerequisites
- Brave installed.
- `brew install socat` (the relay).
- Takuhai configured with `BRAVE_CDP_URL=http://<this-mac>:9224`.

## 1. Browser + relay
```sh
./install-brave-cdp-service.sh            # or PORT=... CDP_PORT=... PROFILE_DIR=...
```
Installs two LaunchAgents: `dev.takuhai.brave-cdp` (Brave headed on loopback
port 9225, your real profile so carrier sites keep trusting the browser) and
`dev.takuhai.brave-cdp-relay` (socat `*:9224 -> 127.0.0.1:9225`, KeepAlive).
It must be the ONLY Brave launcher (one profile = one instance). To stop for
real: `./install-brave-cdp-service.sh --uninstall` (KeepAlive otherwise reopens
Brave when you quit it).

## 2. Firewall the relay port
```sh
sudo FIREWALL_IPS="192.0.2.10,192.0.2.11" ./install-brave-cdp-firewall.sh
```
Installs a pf **main ruleset** (macOS never executes custom `pfctl -a`
anchors — that is the classic silent-failure trap) allowing tcp/9224 from only
the listed source IPs + loopback, dropping all other sources, `pass in all`
otherwise. A cluster reaching the Mac via SNAT appears as its **node IPs** —
allow-list those. A system LaunchDaemon reloads it at boot. Remove with
`sudo ./install-brave-cdp-firewall.sh --uninstall`.

## 3. Verify (both directions — never trust the allow side alone)
```sh
# from an allowed source:
curl -s --max-time 8 http://<this-mac>:9224/json/version   # -> "Browser": "Chrome/..."
# from any OTHER LAN machine:
curl -s --max-time 8 http://<this-mac>:9224/json/version   # -> must time out (HTTP:000)
```

## Troubleshooting
| Symptom | Cause | Fix |
|---|---|---|
| `none reachable` in Takuhai logs | relay down / Mac asleep | `launchctl print gui/$(id -u)/dev.takuhai.brave-cdp-relay`; `brew install socat` |
| loopback works, LAN refused | no relay (Chromium loopback-only) or pf blocking | check both LaunchAgents + `lsof -nP -iTCP:9224 -sTCP:LISTEN` |
| allowed host blocked | node IP changed (DHCP) | re-run the firewall script with `FIREWALL_IPS=...` |
| firewall "installed" but everything connects | custom-anchor trap | rules must be the MAIN ruleset: `sudo pfctl -sr \| grep 9224` |
| tracking works only when Brave was hand-launched | LaunchAgent never ran | let the service own Brave; quit hand-launched copies first |
