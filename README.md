# Takuhai 宅配

![Takuhai](docs/social-preview.png)

[![Live site](https://img.shields.io/badge/Live%20site-takuhai.rajkumaar.co.in-8B5CF6)](https://takuhai.rajkumaar.co.in/)
![Self-hosted](https://img.shields.io/badge/Deployment-one%20Go%20binary%20%C2%B7%20SQLite-1E88E5)
![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
[![License MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

**All your upcoming deliveries on one page.** A self-hosted delivery tracker written in Go — one static binary, SQLite storage, no external services required.

Takuhai (宅配 — Japanese for "home delivery") watches your shipments and keeps a live list of everything on its way: tracking number, carrier, ETA, one-tap tracking link, and the full scan-by-scan travel history. When a package is delivered it **soft-archives itself 48 hours later** — gone from the main view, recoverable from the archive, never silently destroyed.

## Screenshots

**The board** — active deliveries sorted by ETA, each card with its carrier, order chip, ETA, and stage tracker:

![Takuhai board](docs/assets/board.png)

**History sheet** — the scan-level carrier travel history behind every card:

![Takuhai history sheet](docs/assets/history.png)

## Features

- **One page, all orders** — active shipments sorted by ETA, a delivered section with the auto-archive countdown, and a collapsible archive.
- **Manual add is first-class** — paste any tracking number (duplicate-guarded across carriers); the carrier label upgrades itself automatically when the carrier's shipping email is ingested.
- **Live carrier tracking through your own browser** — a single generic CDP (Chrome DevTools Protocol) provider drives a real, trusted browser to pull **FedEx, UPS, USPS, and Amazon Logistics** tracking, including the full scan-level travel history. Point `BRAVE_CDP_URL` at any Chromium-family browser started with `--remote-debugging-port`.
- **Why a browser, not APIs** — every major carrier's tracking API is shipper/business-gated, and FedEx's consumer tracking data is further gated by Akamai *profile trust* (only an established, human-like browser session passes). Driving your own real browser sidesteps both walls — no aggregators, no stored credentials, no bot-evasion.
- **AI-first email ingestion** — every new email gets exactly one verdict from a local LLM (any OpenAI-compatible endpoint — vLLM, Ollama, llama.cpp; bodies never leave your network): is it a shipment, is it a retailer order, and which carrier / tracking number / item / order number / status it carries. One call per email, deduped by Message-ID, so cost scales with *new* mail (~30/day for a typical inbox), not mailbox size. A thin shape guard rejects tracking numbers that can't belong to the claimed carrier (a hallucination check, not a second opinion), and the deterministic regex path remains as a fallback whenever the endpoint is unreachable. The "emails scanned" figure counts each email exactly once — deduped by Message-ID in the database — so it reflects *newly ingested* mail, not fetches: re-fetching the same-day window on every poll never inflates it (older builds counted fetches and drifted hundreds per day).
- **Order reconciliation** — the mailbox poll also reads retailer order emails (confirmations, shipping notices, refund alerts — the mails that usually carry *no* tracking number) into an `orders` table, then links every shipment to the order it belongs to: by order number first, then by any tracking number the order's mail mentions. Linked cards show an order chip (retailer · order number · item). `GET /api/orders`, `GET|POST /api/reconcile`; `takuhai backfill-orders` seeds the table from a mailbox window. Reconcile runs after every poll so links stay fresh.
- **Household profiles** — the board partitions into named profiles so housemates each see only their own parcels. A header dropdown switches boards per browser (choice lives in `localStorage`, so two laptops can sit on the same instance and show different boards); a second profile makes the add form ask who the parcel is for, and every card carries a one-tap hand-off button to the next profile. Each profile can also route its live browser tracking through that member's own CDP browser, using their own signed-in retailer sessions, and ingest its own IMAP mailbox so that member's shipping emails land on their board. It is a display partition, not an access boundary — there is no authentication; anyone reaching the instance can switch boards.
- **Automatic soft-archive** — deliveries move to the archive 48h later; one tap to restore. There is no human-driven "mark as delivered" — status is derived from the scan timeline (the most advanced recognized scan wins, with an LLM fallback for text no keyword recognizes) and only ever moves forward.
- **Apple-inspired UI** — dark/light, mobile-first, tap-to-copy tracking numbers, carrier tracking links, and a per-shipment scan timeline. Each card's LATEST line is the newest structured carrier scan (stage · location · time), consistent across carriers, falling back to the page summary only when a shipment has no scan history. Properly PWA-installable: web app manifest with maskable icons, standalone display mode, and `safe-area-inset` handling so the header stays clear of the notch / Dynamic Island when added to a phone's home screen.
- **Go, minimal deps** — one static binary (`CGO_ENABLED=0`); only three maintained libraries: `modernc.org/sqlite` (pure-Go SQLite), `emersion/go-imap`, and `coder/websocket`.

## Tracking model

| Carrier | Live tracking | Notes |
|---|---|---|
| FedEx | ✅ via browser (CDP) | data API is Akamai profile-trust gated — needs a real browser session |
| UPS    | ✅ via browser (CDP) | scan history revealed via "Show Details" |
| USPS   | ✅ via browser (CDP) | scan history revealed via "See All Tracking History"; terminal-delivered pages (incl. parcel locker) parsed directly |
| Amazon | ✅ via signed-in browser | per-package progress-tracker is login-only — the provider walks order-details → "Track package" links; there is no public TN page. Scan history reads the hidden "See all updates" modal (DOM-only — innerText excludes it) |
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
| `BRAVE_CDP_URL` | CDP endpoint of your trusted browser — enables live tracking. Takuhai reuses a single background tab per carrier instead of opening a new one per sync (creating a tab is what activates a window), so a **headed** browser stays in the background and never steals focus. On macOS, `scripts/macos/install-brave-cdp-service.sh` optionally installs Brave as a headed launchd service (your real profile, survives reboots) **plus** a companion `socat` LaunchAgent relaying the LAN-facing port to Brave's loopback-only CDP port — recent Chromium binds `--remote-debugging-port` to 127.0.0.1 only, so the relay is what makes it reachable (`brew install socat` first). The CDP port has no auth — firewall it: `sudo FIREWALL_IPS="<node-ips>" scripts/macos/install-brave-cdp-firewall.sh` (pf main ruleset + boot-persisting LaunchDaemon). Full setup, verification and troubleshooting: [`scripts/macos/README.md`](scripts/macos/README.md). |
| `TAKUHAI_POLL_MINUTES` | IMAP poll cadence (default 5) |
| `TRACK_POLL_MINUTES` | carrier-tracking cadence (default 30) |
| `TAKUHAI_LLM_BASE_URL` | OpenAI-compatible endpoint (e.g. a local vLLM) for AI email parsing + status fallback — optional |
| `TAKUHAI_LLM_MODEL` | model name at that endpoint |
| `TAKUHAI_LLM_DEADLINE` | per-request timeout in seconds for each LLM call (default 900) — local inference on a shared or slow GPU queues thinking-model runs for minutes; raise this rather than lowering quality, calls simply wait |
| `LOOKBACK_DAYS` | mail lookback used until an account completes its first successful poll (default 30); afterwards each pass resumes from the account watermark |
| `TAKUHAI_ARCHIVE_HOURS` | hours after delivery to soft-archive (default 48) |
| `TAKUHAI_SECRET_KEY` | 32 random bytes (hex or base64, e.g. `openssl rand -hex 32`) — AES-256-GCM key that seals mailbox passwords at rest. Unset = mail ingestion and mailbox setup are disabled while everything else keeps serving; malformed = the boot fails loudly. Mailbox *accounts* are runtime data — set per profile in the UI, never via env or git. |

## CLI

```sh
takuhai serve          # HTTP server + IMAP / tracking / archive workers
takuhai ingest a.eml b.eml   # backfill shipments from saved emails (--dry-run to preview)
takuhai backfill-orders --days 30   # seed the orders table from a mailbox window (read-only)
takuhai status         # print config, sync state, and shipment counts
```

## Order reconciliation

Shipping emails carry tracking numbers; retailer order emails carry the
*meaning* (which store, which order, what items) but usually no tracking
number. Takuhai reads both:

1. Every polled email is also tested for order-likeness (retailer sender or
   order markers in subject/body; carrier and food-delivery senders are
   excluded). Order mails are merged into an `orders` table keyed by order
   number — lifecycle fields follow the newest email, items/tracking numbers
   accumulate.
2. `Reconcile` links each shipment to its order: by order number first,
   then by tracking numbers the order's mail mentions. Links persist on the
   shipment (`order_id`).
3. Findings (recomputed on demand, `GET|POST /api/reconcile`):
   - `shipment_without_order` — an active package with no matching order mail;
   - `untracked_order` — a recent order (not delivered/refunded/canceled)
     with no shipment linked to it;
   - `duplicate` — two rows whose tracking numbers are prefix-related on the
     same carrier (a truncated re-ingest of one package).

`GET /api/orders` returns the orders with their parsed items, tracking
numbers, and linked shipments; shipment cards render a linked-order chip.

## Household profiles

`shipments.profile_id` partitions the board; a `profiles` table holds the
display names (seeded with `Default`). The UI's header dropdown switches the
active profile per browser — `GET /api/shipments?profile=<id>` filters
server-side, and each card exposes a hand-off control that posts
`/api/shipments/<id>/move` with `{"profile_id": <id>}`. Profile CRUD:
`GET /api/profiles` (with per-profile active counts),
`POST /api/profiles {"name": "..."}` (unique, case-insensitive, ≤40 chars),
`POST /api/profiles/<id>/rename {"name": "..."}`, and
`POST /api/profiles/<id>/delete` (only when the profile holds no shipments —
move them first; the last profile can't be deleted). Manual adds honour an
optional `profile_id` and an `order_ref` (the add form's "Order #" field —
Amazon/AliExpress tracking walks order pages, so those carriers need it).
Email ingestion and every pre-existing row belong to the default (lowest-id)
profile.

### Per-member browsers

A profile may point at its member's own CDP browser (`profiles.cdp_url`, set
via the globe action on a profile-menu row or
`POST /api/profiles/<id>/browser {"cdp_url": "http://host:port"}`; blank =
the global `BRAVE_CDP_URL`). The tracking pass routes each shipment through
its profile's browser, so every member's Amazon/AliExpress parcels are
tracked from *their* signed-in session — and parcels discovered during a
walk are attributed to that profile. The AliExpress sweep walks mail-fed
orders from the default browser and manually-added AliExpress rows (parcels
from a member's own account, whose orders never reach the tracked mailbox)
from that owner's browser. A parcel whose card is archived (delivered and
retired) is skipped, and the page's own delivered reading closes the order so
finished parcels drop out of the sweep. Persistent tracker tabs are keyed per
(carrier, endpoint), so the focus-steal protection holds for every browser
in the household independently. Browser endpoints are runtime data (SQLite)
and never enter git.

There is no auth: profiles organize the board, they do not gate access — run
the instance on a trusted network.

### Per-member mailboxes

Mailboxes are runtime data, not deployment config: every account — including
the instance owner's — lives on its profile row
(`profiles.imap_host/port/user/password/mailbox`), set via the envelope
action on a profile-menu row or
`POST /api/profiles/<id>/imap {"host": "...", "port": 993, "user": "...", "pass": "...", "mailbox": "INBOX"}`
(blank all = removed; `mailbox` is optional and defaults to `INBOX`). Each
polling pass fans out over every profile mailbox with its own `sync_state`
checkpoint — shipping emails found in a member's mailbox create rows on **that
member's** board.

Passwords are **sealed at rest** with AES-256-GCM using
`TAKUHAI_SECRET_KEY` (stored as `gcm1:<base64>`; the key lives in your
deployment Secret, never in the DB or git), so a copied database file carries
no credential. The password is also write-only on the API: never returned by
any endpoint. Without the key the server boots and serves everything except
mail — polling stays off and the mailbox form refuses saves rather than
storing plaintext. Changing the key makes existing mailboxes read as "needs
re-entry"; the member simply types the app password again.

Use a mailbox-provider *app password* with read-only IMAP access — it is
revocable per member, which bounds the blast radius of the shared key. Like
everything else here this assumes a trusted network, since the instance itself
is unauthenticated.

> **v0.15.8 migration note:** the old `IMAP_HOST/...` environment variables
> are gone. On upgrade, set `TAKUHAI_SECRET_KEY` in your Secret; any mailbox
> saved by an older build is retired at first boot (plaintext cannot be
> re-sealed without the cleartext) and simply needs re-entering in the UI —
> rotate the app password at the same moment.

## License

MIT — see [LICENSE](LICENSE).