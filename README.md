# Takuhai 宅配

![Takuhai](docs/social-preview.png)

**All your upcoming deliveries on one page.** A self-hosted delivery tracker written in Go — one static binary, SQLite storage, no external services required.

Takuhai (宅配 — Japanese for "home delivery") watches your shipments and keeps a live list of everything on its way: tracking number, carrier, ETA, one-tap tracking link, and the full scan-by-scan travel history. When a package is delivered it **soft-archives itself 48 hours later** — gone from the main view, recoverable from the archive, never silently destroyed.

## Features

- **One page, all orders** — active shipments sorted by ETA, a delivered section with the auto-archive countdown, and a collapsible archive.
- **Manual add is first-class** — paste any tracking number (duplicate-guarded across carriers); the carrier label upgrades itself automatically when the carrier's shipping email is ingested.
- **Live carrier tracking through your own browser** — a single generic CDP (Chrome DevTools Protocol) provider drives a real, trusted browser to pull **FedEx, UPS, and USPS** tracking, including the full scan-level travel history. Point `BRAVE_CDP_URL` at any Chromium-family browser started with `--remote-debugging-port`.
- **Why a browser, not APIs** — every major carrier's tracking API is shipper/business-gated, and FedEx's consumer tracking data is further gated by Akamai *profile trust* (only an established, human-like browser session passes). Driving your own real browser sidesteps both walls — no aggregators, no stored credentials, no bot-evasion.
- **Optional email ingestion** — polls a mailbox read-only over IMAP (default 5 min), recognizes shipping emails (FedEx / UPS / USPS), extracts tracking number / carrier / ETA / order reference, and merges them into existing entries by tracking number. When the regex fast path comes up empty, an optional local LLM extracts the details instead — email bodies never leave your network.
- **Automatic soft-archive** — deliveries move to the archive 48h later; one tap to restore. There is no human-driven "mark as delivered" — status is derived from the scan timeline (the most advanced recognized scan wins, with an LLM fallback for text no keyword recognizes) and only ever moves forward.
- **Apple-inspired UI** — dark/light, mobile-first, PWA-installable, tap-to-copy tracking numbers, carrier tracking links, and a per-shipment scan timeline.
- **Go, minimal deps** — one static binary (`CGO_ENABLED=0`); only three maintained libraries: `modernc.org/sqlite` (pure-Go SQLite), `emersion/go-imap`, and `coder/websocket`.

## Tracking model

| Carrier | Live tracking | Notes |
|---|---|---|
| FedEx | ✅ via browser (CDP) | data API is Akamai profile-trust gated — needs a real browser session |
| UPS    | ✅ via browser (CDP) | scan history revealed via "Show Details" |
| USPS   | ✅ via browser (CDP) | scan history revealed via "See All Tracking History" |
| OnTrac | ✅ via public JSON API | keyless — a plain HTTP GET; no browser or credentials needed |

Official USPS/FedEx/UPS developer APIs are supported but dormant — they require shipper credentials, so the browser path is the consumer route. Email ingestion is the credential-free fallback that keeps entries current even when the browser is off.

## Build

The image is built with [crane](https://github.com/google/go-containerregistry) (no Docker daemon): the Go binary is cross-compiled for amd64+arm64 and appended, together with the `web/` assets, to an alpine base.

```sh
TAG=v0.1.0 ./scripts/build-image.sh
```

## Deploy

Runs as a single container (Kubernetes, or any container host). SQLite is single-writer, so back it with a **node-local** volume (`local-path`), never NFS. Key environment variables:

| Var | Purpose |
|---|---|
| `TAKUHAI_DB` | SQLite path (default `/data/takuhai.db`) |
| `BRAVE_CDP_URL` | CDP endpoint of your trusted browser — enables live tracking |
| `TAKUHAI_POLL_MINUTES` | IMAP poll cadence (default 5) |
| `TRACK_POLL_MINUTES` | carrier-tracking cadence (default 30) |
| `TAKUHAI_LLM_BASE_URL` | OpenAI-compatible endpoint (e.g. a local vLLM) for AI email parsing + status fallback — optional |
| `TAKUHAI_LLM_MODEL` | model name at that endpoint |
| `TAKUHAI_ARCHIVE_HOURS` | hours after delivery to soft-archive (default 48) |
| `IMAP_HOST` / `IMAP_PORT` / `IMAP_USER` / `IMAP_MAILBOX` / `IMAP_PASS` | mailbox for read-only email ingestion |

## CLI

```sh
takuhai serve          # HTTP server + IMAP / tracking / archive workers
takuhai ingest a.eml b.eml   # backfill shipments from saved emails (--dry-run to preview)
takuhai status         # print config, sync state, and shipment counts
```

## License

MIT — see [LICENSE](LICENSE).