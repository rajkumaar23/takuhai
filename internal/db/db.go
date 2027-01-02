// Package db: SQLite storage — shipments, per-shipment events (audit
// trail), scan-history tracking events, and mailbox sync state.
//
// Pure-Go SQLite driver (modernc.org/sqlite, no cgo). One writer at a
// time: the app runs a single Deployment with a Recreate strategy.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/rajkumaar23/takuhai/internal/carriers"
	"github.com/rajkumaar23/takuhai/internal/secret"
)

// statusOrder ranks the delivery stages.
var statusOrder = map[string]int{
	"shipped": 1, "in_transit": 2, "out_for_delivery": 3, "delivered": 4,
}

// StatusRank returns the ladder rank of a status (0 = unknown).
func StatusRank(status string) int { return statusOrder[status] }

const archived = "archived"

var wsRe = regexp.MustCompile(`\s+`)

// Order is one retailer order, merged across its emails (see internal/orders).
type Order struct {
	ID              int64   `json:"id"`
	Retailer        string  `json:"retailer"`
	OrderRef        string  `json:"order_ref"`
	Items           string  `json:"items"` // "; "-joined titles
	Status          string  `json:"status"`
	LastSubject     string  `json:"last_subject"`
	LastEmailAt     *string `json:"last_email_at"`
	TrackingNumbers string  `json:"tracking_numbers"` // "; "-joined
	MessageID       string  `json:"message_id"`
	SenderDomain    string  `json:"sender_domain"`
	FirstSeenAt     string  `json:"first_seen_at"`
	UpdatedAt       string  `json:"updated_at"`
}

// OrderFact is an order extracted from one email, awaiting upsert.
type OrderFact struct {
	Retailer        string
	OrderRef        string
	Items           []string
	Status          string
	Subject         string
	MessageID       string
	EmailDate       string // ISO or ""
	SenderDomain    string
	TrackingNumbers []string
}

// Shipment is one tracked delivery (column-exact with the API contract).
type Shipment struct {
	ID               int64   `json:"id"`
	Carrier          string  `json:"carrier"`
	CarrierLabel     string  `json:"carrier_label"`
	TrackingNumber   *string `json:"tracking_number"`
	Status           string  `json:"status"`
	OrderRef         *string `json:"order_ref"`
	ItemSummary      *string `json:"item_summary"`
	ETA              *string `json:"eta"`
	ShippedAt        *string `json:"shipped_at"`
	DeliveredAt      *string `json:"delivered_at"`
	ArchivedAt       *string `json:"archived_at"`
	PreArchiveStatus *string `json:"pre_archive_status"`
	FirstSeenAt      string  `json:"first_seen_at"`
	LastEmailAt      *string `json:"last_email_at"`
	LastMessageID    *string `json:"last_message_id"`
	EmailCount       int     `json:"email_count"`
	Manual           int     `json:"manual"`
	LastCheckedAt    *string `json:"last_checked_at"`
	TrackingDetail   *string `json:"tracking_detail"`
	OrderID          *int64  `json:"order_id,omitempty"`
	ProfileID        int64   `json:"profile_id"`
}

// Profile is a named board partition (multi-member households). Rows
// belong to exactly one profile; a profile is a display name only —
// there is no authentication.
type Profile struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	// CDPURL, when set, routes this profile's browser-tracked shipments
	// (amazon/aliexpress and any CDP carrier) through that Chromium's CDP
	// endpoint instead of the global BRAVE_CDP_URL — so each household
	// member's parcels are tracked from their own signed-in browser.
	CDPURL *string `json:"cdp_url"`
	// IMAPHost/IMAPUser, when set, add this profile's own mailbox to the
	// polling fan-out; parcels discovered there are attributed to this
	// profile. The password is encrypted at rest (internal/secret),
	// write-only: never returned by any endpoint. IMAPSet is true only
	// when the sealed password decrypts with the running key.
	IMAPHost    *string `json:"imap_host"`
	IMAPPort    *int    `json:"imap_port"`
	IMAPUser    *string `json:"imap_user"`
	IMAPMailbox *string `json:"imap_mailbox"`
	IMAPSet     bool    `json:"imap_configured"`
	Active      int     `json:"active"` // non-archived shipments
}

// TrackingEvent is one scan-history row.
type TrackingEvent struct {
	At          *string `json:"at"`
	Stage       *string `json:"stage"`
	Description *string `json:"description"`
	Location    *string `json:"location"`
	Source      *string `json:"source"`
}

// TrackingEventIn is an event offered for insertion (parser output).
type TrackingEventIn struct {
	At          string
	Stage       string
	Description string
	Location    string
	Source      string
	Raw         string
}

// Fact is a parsed shipping email awaiting upsert.
type Fact struct {
	MessageID      string
	Sender         string
	Carrier        string
	CarrierLabel   string
	TrackingNumber string
	Status         string // "" when unknown
	OrderRef       string
	ItemSummary    string
	ETA            string
	EmailDate      string // ISO or ""
	Subject        string
}

// TrackResult is one provider's answer for a shipment.
type TrackResult struct {
	Status string
	Detail string
	Events []TrackingEventIn
	ETA    string // optional estimated delivery date; set only when known
}

// DB wraps the SQLite handle. mailKey seals profile mailbox passwords at
// rest (internal/secret); it is installed once at startup via SetMailKey,
// and mailbox features stay off while it is absent.
type DB struct {
	sql     *sql.DB
	mailKey []byte
}

// SetMailKey installs the at-rest encryption key for mailbox credentials.
func (d *DB) SetMailKey(key []byte) { d.mailKey = key }

// MailKeyReady reports whether mailbox credentials can be sealed/opened.
func (d *DB) MailKeyReady() bool { return len(d.mailKey) == secret.KeySize }

// UTCNowISO returns the current UTC time as ...Z ISO-8601.
func UTCNowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

// Open connects (creating the schema if needed) and primes pragmas.
func Open(path string) (*DB, error) {
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	sqlDB.SetMaxOpenConns(1) // single writer; SQLite serializes anyway
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
	} {
		if _, err := sqlDB.Exec(pragma); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	d := &DB{sql: sqlDB}
	if err := d.init(); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the handle.
func (d *DB) Close() error { return d.sql.Close() }

const schema = `
CREATE TABLE IF NOT EXISTS shipments (
    id INTEGER PRIMARY KEY,
    carrier TEXT NOT NULL,
    carrier_label TEXT NOT NULL DEFAULT '',
    tracking_number TEXT,
    status TEXT NOT NULL DEFAULT 'shipped',
    order_ref TEXT,
    item_summary TEXT,
    eta TEXT,
    shipped_at TEXT,
    delivered_at TEXT,
    archived_at TEXT,
    pre_archive_status TEXT,
    first_seen_at TEXT NOT NULL,
    last_email_at TEXT,
    last_message_id TEXT,
    email_count INTEGER NOT NULL DEFAULT 1,
    manual INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_shipments_tn
    ON shipments(carrier, tracking_number) WHERE tracking_number IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_shipments_status ON shipments(status);

CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY,
    shipment_id INTEGER NOT NULL REFERENCES shipments(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    detail TEXT,
    at TEXT NOT NULL,
    message_id TEXT
);

CREATE TABLE IF NOT EXISTS tracking_events (
    id INTEGER PRIMARY KEY,
    shipment_id INTEGER NOT NULL REFERENCES shipments(id) ON DELETE CASCADE,
    at TEXT,
    stage TEXT,
    description TEXT,
    location TEXT,
    source TEXT,
    raw TEXT,
    UNIQUE(shipment_id, at, description)
);
CREATE INDEX IF NOT EXISTS idx_tracking_events_shipment
    ON tracking_events(shipment_id, at DESC);

CREATE TABLE IF NOT EXISTS sync_state (
    account TEXT PRIMARY KEY,
    last_sync_date TEXT,
    last_poll_at TEXT,
    last_poll_error TEXT,
    emails_scanned INTEGER NOT NULL DEFAULT 0,
    shipments_found INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS orders (
    id INTEGER PRIMARY KEY,
    retailer TEXT NOT NULL DEFAULT '',
    order_ref TEXT NOT NULL DEFAULT '',
    items TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT '',
    last_subject TEXT NOT NULL DEFAULT '',
    last_email_at TEXT,
    tracking_numbers TEXT NOT NULL DEFAULT '',
    message_id TEXT NOT NULL DEFAULT '',
    sender_domain TEXT NOT NULL DEFAULT '',
    first_seen_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_ref
    ON orders(order_ref) WHERE order_ref <> '';
CREATE INDEX IF NOT EXISTS idx_orders_status ON orders(status);
CREATE TABLE IF NOT EXISTS tracking_tabs (
    carrier TEXT PRIMARY KEY,
    tab_id TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS scanned_messages (
    message_id TEXT PRIMARY KEY,
    first_seen_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS profiles (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    created_at TEXT NOT NULL,
    cdp_url TEXT,
    imap_host TEXT,
    imap_port INTEGER,
    imap_user TEXT,
    imap_pass TEXT,
    imap_mailbox TEXT
);
`

func (d *DB) init() error {
	// One-time migration (v0.13.8): the scan counter used to count every
	// re-fetch — the poll window is same-day and every pass re-scanned the
	// same mail, inflating "emails scanned" ~260x/day. From here on each
	// Message-ID is counted once (scanned_messages). Detect a legacy DB
	// (table absent) BEFORE the schema creates it, then reset the counter.
	var probe int
	hasDedupeTable := d.sql.QueryRow(`SELECT 1 FROM sqlite_master
	    WHERE type='table' AND name='scanned_messages'`).Scan(&probe) == nil
	if _, err := d.sql.Exec(schema); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if !hasDedupeTable {
		res, err := d.sql.Exec(`UPDATE sync_state SET emails_scanned = 0`)
		if err != nil {
			return fmt.Errorf("scan-counter reset: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			slog.Info("db: reset legacy emails_scanned counter (dedupe by Message-ID)",
				"accounts", n)
		}
	}
	// Idempotent migrations for columns added after the first release.
	// order_id links a shipment to its retailer order (see internal/orders).
	// profile_id partitions the board per household member (profiles
	// table); 1 is the seeded default every legacy row belongs to. SQLite
	// forbids REFERENCES with a NOT NULL default in ADD COLUMN, so the
	// link is enforced in the app layer (profile CRUD validates ids).
	_, _ = d.sql.Exec(`INSERT INTO profiles (id, name, created_at)
	    SELECT 1, 'Default', ? WHERE NOT EXISTS (SELECT 1 FROM profiles)`,
		UTCNowISO())
	for _, col := range []string{"last_checked_at TEXT", "tracking_detail TEXT",
		"order_id INTEGER REFERENCES orders(id)",
		"profile_id INTEGER NOT NULL DEFAULT 1"} {
		_, _ = d.sql.Exec("ALTER TABLE shipments ADD COLUMN " + col) // ignore if present
	}
	// profiles.cdp_url arrived after v0.15.0 (per-profile browser routing).
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN cdp_url TEXT") // ignore if present
	// Per-profile mailboxes arrived after v0.15.1 (multi-mailbox ingestion).
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN imap_host TEXT") // ignore if present
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN imap_port INTEGER")
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN imap_user TEXT") // ignore if present
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN imap_pass TEXT") // ignore if present
	_, _ = d.sql.Exec("ALTER TABLE profiles ADD COLUMN imap_mailbox TEXT")
	// Belt-and-braces: the ALTER loop swallows errors, so confirm the new
	// column actually landed (a silently missing column once broke the
	// profile_id rollout).
	if _, err := d.sql.Exec("SELECT imap_mailbox FROM profiles"); err != nil {
		return fmt.Errorf("profiles.imap_mailbox migration incomplete: %w", err)
	}
	// At-rest encryption landed: mailbox passwords are now AES-256-GCM
	// sealed (internal/secret) with TAKUHAI_SECRET_KEY. Rows written by
	// older builds carried plaintext, which cannot be sealed without the
	// cleartext — retire those mailboxes wholesale so no plaintext
	// credential survives in the file or its WAL. The member re-enters
	// the mailbox in the UI (which is also the rotation step).
	res, err := d.sql.Exec(`UPDATE profiles SET imap_host = NULL, imap_port = NULL,
	    imap_user = NULL, imap_pass = NULL, imap_mailbox = NULL
	    WHERE imap_pass IS NOT NULL AND imap_pass != '' AND imap_pass NOT LIKE 'gcm1:%'`)
	if err != nil {
		return fmt.Errorf("retire plaintext mailboxes: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Warn("db: retired plaintext mailbox credentials from an older build — "+
			"re-enter the mailbox on those profiles", "profiles", n)
	}
	_, _ = d.sql.Exec("CREATE INDEX IF NOT EXISTS idx_shipments_order ON shipments(order_id)")
	// One-time cleanup: older builds re-inserted scan history every poll
	// because the UNIQUE(shipment_id, at, description) index treats NULL
	// descriptions as distinct. Drop the dupes, keeping the oldest row.
	if n, err := d.DedupTrackingEvents(); err != nil {
		slog.Warn("tracking: dedupe failed", "err", err)
	} else if n > 0 {
		slog.Info("tracking: removed duplicate events", "count", n)
	}
	// Earlier parser builds bled page chrome and summary prose into carrier
	// scan fields. Remove those rows; the next tracking pass re-fetches
	// clean history. Idempotent.
	if n, err := d.cleanupCorruptEvents(); err != nil {
		slog.Warn("cleanup: corrupt-event sweep failed", "err", err)
	} else if n > 0 {
		slog.Info("cleanup: removed corrupt tracking events", "count", n)
	}
	return nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// DedupTrackingEvents deletes duplicate tracking events, keeping the
// oldest (lowest id) per event signature. NULL-safe.
func (d *DB) DedupTrackingEvents() (int, error) {
	res, err := d.sql.Exec(`DELETE FROM tracking_events
	    WHERE id NOT IN (
	        SELECT MIN(id) FROM tracking_events
	        GROUP BY shipment_id, COALESCE(at,''), COALESCE(stage,''),
	                 COALESCE(location,''), COALESCE(description,'')
	    )`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// RecordTrackingEvents inserts carrier/email history events (deduped by
// shipment+at+description). Returns the insert count.
func (d *DB) RecordTrackingEvents(shipmentID int64, events []TrackingEventIn, source string) int {
	inserted := 0
	for _, ev := range events {
		at := strings.TrimSpace(ev.At)
		desc := strings.TrimSpace(ev.Description)
		if at == "" && desc == "" {
			continue
		}
		src := ev.Source
		if src == "" {
			src = source
		}
		// NULL-safe dedupe: check the full event signature before inserting
		// (the UNIQUE index ignores NULL descriptions, which USPS scans have).
		var dup int
		if err := d.sql.QueryRow(`SELECT 1 FROM tracking_events
		    WHERE shipment_id = ? AND at IS ? AND stage IS ?
		      AND location IS ? AND description IS ? LIMIT 1`,
			shipmentID, nullIfEmpty(at), nullIfEmpty(ev.Stage),
			nullIfEmpty(ev.Location), nullIfEmpty(desc)).Scan(&dup); err == nil {
			continue
		}
		res, err := d.sql.Exec(`INSERT OR IGNORE INTO tracking_events
		   (shipment_id, at, stage, description, location, source, raw)
		   VALUES (?,?,?,?,?,?,?)`,
			shipmentID, nullIfEmpty(at), nullIfEmpty(ev.Stage), nullIfEmpty(desc),
			nullIfEmpty(ev.Location), nullIfEmpty(src), nullIfEmpty(ev.Raw))
		if err != nil {
			continue // dedupe/constraint noise — skip the row
		}
		if n, _ := res.RowsAffected(); n > 0 {
			inserted += int(n)
		}
	}
	if inserted > 0 {
		_ = d.commit()
	}
	return inserted
}

// ListTrackingEvents returns a shipment's scan history, newest first.
func (d *DB) ListTrackingEvents(shipmentID int64) ([]TrackingEvent, error) {
	rows, err := d.sql.Query(`SELECT at, stage, description, location, source
	   FROM tracking_events WHERE shipment_id = ? ORDER BY at DESC, id DESC`, shipmentID)
	if err != nil {
		return nil, fmt.Errorf("list tracking events: %w", err)
	}
	defer rows.Close()
	var out []TrackingEvent
	for rows.Next() {
		var e TrackingEvent
		if err := rows.Scan(&e.At, &e.Stage, &e.Description, &e.Location, &e.Source); err != nil {
			return nil, fmt.Errorf("scan tracking event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestCarrierEvents returns each shipment's newest carrier-sourced event
// (the "latest" line on a card — structured scan data, not scraped prose).
// Shipments without carrier events are absent from the map.
func (d *DB) LatestCarrierEvents() (map[int64]TrackingEvent, error) {
	rows, err := d.sql.Query(`SELECT shipment_id, at, stage, description, location, source
	   FROM tracking_events WHERE source = 'carrier'
	   ORDER BY shipment_id, at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("latest carrier events: %w", err)
	}
	defer rows.Close()
	out := map[int64]TrackingEvent{}
	for rows.Next() {
		var sid int64
		var e TrackingEvent
		if err := rows.Scan(&sid, &e.At, &e.Stage, &e.Description, &e.Location, &e.Source); err != nil {
			return nil, fmt.Errorf("scan tracking event: %w", err)
		}
		if _, seen := out[sid]; !seen {
			out[sid] = e // newest first per shipment
		}
	}
	return out, rows.Err()
}

// ApplyTracking applies one provider result. Always stamps last_checked_at;
// updates status in either direction — a postponed delivery genuinely returns
// a parcel to transit. A delivered row is terminal for automatic updates
// (manual repair handles a wrong delivered stamp). A delivered result sets
// delivered_at (starting the archive countdown). Returns true when the status
// changed.
func (d *DB) ApplyTracking(shipmentID int64, result TrackResult, currentStatus string) (bool, error) {
	now := UTCNowISO()
	// Carry a provider-known estimated delivery date in when the shipment
	// doesn't have one yet (email-sourced ETAs win; never overwrite).
	if result.ETA != "" {
		if _, err := d.sql.Exec(`UPDATE shipments SET eta = ?
		    WHERE id = ? AND (eta IS NULL OR eta = '')`, result.ETA, shipmentID); err != nil {
			return false, fmt.Errorf("set eta: %w", err)
		}
	}
	detail := nullIfEmpty(strings.TrimSpace(result.Detail))
	status := result.Status
	changed := false
	rank, known := statusOrder[status]
	// The delivered guard runs in SQL, not just on the caller's snapshot:
	// a manual mark-delivered can land while this pass's carrier fetch is
	// in flight, so the passed status may already be stale.
	if known && rank != statusOrder[currentStatus] && currentStatus != "delivered" {
		wrote := false
		if status == "delivered" {
			_, err := d.sql.Exec(`UPDATE shipments
			   SET status = ?, delivered_at = COALESCE(delivered_at, ?),
			       archived_at = NULL, tracking_detail = COALESCE(?, tracking_detail),
			       last_checked_at = ?
			   WHERE id = ?`, status, now, detail, now, shipmentID)
			if err != nil {
				return false, fmt.Errorf("apply delivered: %w", err)
			}
			wrote = true
		} else {
			res, err := d.sql.Exec(`UPDATE shipments
			   SET status = ?, tracking_detail = COALESCE(?, tracking_detail),
			       last_checked_at = ?
			   WHERE id = ? AND status != 'delivered'`, status, detail, now, shipmentID)
			if err != nil {
				return false, fmt.Errorf("apply status: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, fmt.Errorf("apply status rows: %w", err)
			}
			wrote = n > 0
		}
		if wrote {
			detailTxt := fmt.Sprintf("%s->%s", currentStatus, status)
			if detail != nil {
				detailTxt += fmt.Sprintf(" (%s)", *detail)
			}
			if _, err := d.sql.Exec(`INSERT INTO events (shipment_id, kind, detail, at)
			   VALUES (?,?,?,?)`, shipmentID, "tracking", detailTxt, now); err != nil {
				return false, fmt.Errorf("event insert: %w", err)
			}
			changed = true
		}
	}
	if !changed {
		_, err := d.sql.Exec(`UPDATE shipments
		   SET tracking_detail = COALESCE(?, tracking_detail), last_checked_at = ?
		   WHERE id = ?`, detail, now, shipmentID)
		if err != nil {
			return false, fmt.Errorf("touch detail: %w", err)
		}
	}
	if err := d.commit(); err != nil {
		return changed, err
	}
	if len(result.Events) > 0 {
		d.RecordTrackingEvents(shipmentID, result.Events, "carrier")
	}
	return changed, nil
}

func (d *DB) commit() error {
	// database/sql autocommits single statements; kept for call-site parity.
	return nil
}

func (d *DB) recordEmailEvent(shipmentID int64, f Fact) {
	desc := f.Subject
	if desc == "" {
		desc = f.Status
	}
	if desc == "" {
		desc = "shipping update"
	}
	d.RecordTrackingEvents(shipmentID, []TrackingEventIn{{
		At: f.EmailDate, Description: truncate("Email: "+desc, 200), Source: "email",
	}}, "email")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ShipmentByAlias resolves a tracking number to a live row whose number is
// the same label seen through a different carrier's eyes: cross-border
// parcels carry a concatenated final-mile label (e.g. "420"+ZIP+USPS TN on
// SetOrderRef links a row to its retailer order once known (e.g. when the
// origin-page sweep first recognises a parcel that a domestic-feed email
// had already created). Never overwrites an existing link.
func (d *DB) SetOrderRef(shipmentID int64, orderRef string) error {
	if orderRef == "" {
		return nil
	}
	_, err := d.sql.Exec(
		`UPDATE shipments SET order_ref = ? WHERE id = ? AND (order_ref IS NULL OR order_ref = '')`,
		orderRef, shipmentID)
	return err
}

// ShipmentByAlias resolves a tracking number to a live row whose number is
// the same label seen through a different carrier's eyes: cross-border
// parcels carry a concatenated final-mile label (e.g. "420"+ZIP+USPS TN on
// the AliExpress page) while the domestic feed uses the embedded number.
// Either containment direction counts; both sides must be substantial (16+
// chars) so short numbers never collide.
func (d *DB) ShipmentByAlias(trackingNumber string) (*Shipment, error) {
	if len(trackingNumber) < 16 {
		return nil, nil
	}
	return d.findShipment(`SELECT * FROM shipments
	   WHERE archived_at IS NULL AND status != ?
	     AND length(tracking_number) >= 16
	     AND (? LIKE '%'||tracking_number||'%' OR tracking_number LIKE '%'||?||'%')
	   ORDER BY length(tracking_number) DESC LIMIT 1`,
		archived, trackingNumber, trackingNumber)
}

// RecordEmail upserts a parsed shipping email. Matching: same Message-ID
// (re-delivered identical email), else same tracking number. Status moves
// up the ladder only. Returns (shipmentID, created).
func (d *DB) RecordEmail(f Fact, profileID int64) (int64, bool, error) {
	if profileID <= 0 {
		profileID = 1
	}
	now := UTCNowISO()
	msgID := nullIfEmpty(strings.TrimSpace(f.MessageID))
	carrier := f.Carrier
	if carrier == "" {
		carrier = "unknown"
	}
	label := f.CarrierLabel
	if label == "" {
		label = titleCase(carrier)
	}
	tn := nullIfEmpty(strings.TrimSpace(f.TrackingNumber))
	status := f.Status
	emailDate := nullIfEmpty(f.EmailDate)

	// Match existing row: message-id first, then tracking number.
	var existing *Shipment
	if msgID != nil {
		var err error
		existing, err = d.findShipment(`SELECT * FROM shipments WHERE last_message_id = ?`, *msgID)
		if err != nil {
			return 0, false, err
		}
	}
	if existing == nil && tn != nil {
		var err error
		existing, err = d.findShipment(`SELECT * FROM shipments WHERE tracking_number = ?`, *tn)
		if err != nil {
			return 0, false, err
		}
		if existing == nil {
			// Same parcel, other label (concatenated final-mile barcode).
			existing, err = d.ShipmentByAlias(*tn)
			if err != nil {
				return 0, false, err
			}
		}
	}

	if existing == nil {
		st := status
		if _, ok := statusOrder[st]; !ok {
			st = "shipped"
		}
		var shippedAt, deliveredAt *string
		if st == "delivered" {
			deliveredAt = emailDate
		} else {
			shippedAt = emailDate
		}
		res, err := d.sql.Exec(`INSERT INTO shipments
		   (carrier, carrier_label, tracking_number, status, order_ref,
		    item_summary, eta, shipped_at, delivered_at, first_seen_at,
		    last_email_at, last_message_id, email_count, profile_id)
		   VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			carrier, label, tn, st, nullIfEmpty(f.OrderRef), nullIfEmpty(f.ItemSummary),
			nullIfEmpty(f.ETA), shippedAt, deliveredAt, now, emailDate, msgID, 1, profileID)
		if err != nil {
			return 0, false, fmt.Errorf("insert shipment: %w", err)
		}
		sid, _ := res.LastInsertId()
		if _, err := d.sql.Exec(`INSERT INTO events (shipment_id, kind, detail, at, message_id)
		   VALUES (?,?,?,?,?)`, sid, "created", st, now, msgID); err != nil {
			return 0, false, fmt.Errorf("created event: %w", err)
		}
		d.recordEmailEvent(sid, f)
		return sid, true, nil
	}

	sid := existing.ID
	var updates []string
	var params []any
	// Upgrade a placeholder carrier once the email reveals the real one.
	if (existing.Carrier == "" || existing.Carrier == "unknown") &&
		carrier != "" && carrier != "unknown" {
		updates = append(updates, "carrier = ?", "carrier_label = ?")
		params = append(params, carrier, label)
	}
	// Forward-only status progression.
	if _, ok := statusOrder[status]; ok {
		curRank := statusOrder[existing.Status]
		if statusOrder[status] > curRank {
			updates = append(updates, "status = ?")
			params = append(params, status)
			if status == "delivered" {
				updates = append(updates, "delivered_at = ?", "archived_at = ?")
				params = append(params, emailDateOr(emailDate, now), nil)
			}
			if status == "shipped" || status == "in_transit" || status == "out_for_delivery" {
				updates = append(updates, "shipped_at = COALESCE(shipped_at, ?)")
				params = append(params, emailDate)
			}
		}
	}
	// Fill fields learned later but never blank known values.
	for _, col := range []string{"order_ref", "item_summary", "eta"} {
		val := map[string]string{"order_ref": f.OrderRef, "item_summary": f.ItemSummary, "eta": f.ETA}[col]
		cur := map[string]*string{"order_ref": existing.OrderRef, "item_summary": existing.ItemSummary, "eta": existing.ETA}[col]
		if val != "" && (cur == nil || *cur == "") {
			updates = append(updates, col+" = ?")
			params = append(params, val)
		}
	}
	if emailDate != nil && (existing.LastEmailAt == nil || *emailDate > *existing.LastEmailAt) {
		updates = append(updates, "last_email_at = ?")
		params = append(params, emailDate)
	}
	updates = append(updates, "email_count = email_count + 1")
	if msgID != nil {
		updates = append(updates, "last_message_id = ?")
		params = append(params, msgID)
	}
	params = append(params, sid)
	if _, err := d.sql.Exec("UPDATE shipments SET "+strings.Join(updates, ", ")+
		" WHERE id = ?", params...); err != nil {
		return 0, false, fmt.Errorf("update shipment: %w", err)
	}
	kind, detail := "seen", "seen"
	if _, ok := statusOrder[status]; ok {
		kind = "status"
		detail = fmt.Sprintf("%s->%s", existing.Status, status)
	}
	if _, err := d.sql.Exec(`INSERT INTO events (shipment_id, kind, detail, at, message_id)
	   VALUES (?,?,?,?,?)`, sid, kind, detail, now, msgID); err != nil {
		return 0, false, fmt.Errorf("seen event: %w", err)
	}
	d.recordEmailEvent(sid, f)
	return sid, false, nil
}

func emailDateOr(emailDate *string, fallback string) any {
	if emailDate != nil {
		return *emailDate
	}
	return fallback
}

func (d *DB) findShipment(query string, args ...any) (*Shipment, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("find shipment: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var s Shipment
	err = rows.Scan(&s.ID, &s.Carrier, &s.CarrierLabel, &s.TrackingNumber, &s.Status,
		&s.OrderRef, &s.ItemSummary, &s.ETA, &s.ShippedAt, &s.DeliveredAt,
		&s.ArchivedAt, &s.PreArchiveStatus, &s.FirstSeenAt, &s.LastEmailAt,
		&s.LastMessageID, &s.EmailCount, &s.Manual, &s.LastCheckedAt, &s.TrackingDetail,
		&s.OrderID, &s.ProfileID)
	if err != nil {
		return nil, fmt.Errorf("scan shipment: %w", err)
	}
	return &s, nil
}

// DeleteShipment hard-deletes a shipment (events cascade via FK).
func (d *DB) DeleteShipment(shipmentID int64) (bool, error) {
	res, err := d.sql.Exec("DELETE FROM shipments WHERE id = ?", shipmentID)
	if err != nil {
		return false, fmt.Errorf("delete shipment: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AddShipmentManual adds a tracking number by hand. Returns (id, nil) or
// (0, errorMessage). Duplicate guard: the same tracking number is rejected
// regardless of carrier (the email pipeline upgrades the label later).
// profile 0 assigns the seeded default profile.
func (d *DB) AddShipmentManual(carrier, trackingNumber string,
	orderRef, itemSummary, eta string, profile int64) (int64, string, error) {
	return d.addShipmentRow(carrier, trackingNumber, orderRef, itemSummary, eta,
		"manual", "added manually", profile)
}

// AddShipmentDiscovered adds a parcel that a carrier's own tracker revealed.
// Amazon splits orders across shipments and the ship mails often carry no
// extractable tracking number, so the order's tracker pages (walked over CDP)
// are the reliable discovery source. Same duplicate guard as AddShipmentManual.
// profileID 0 puts the row on the default profile; discovered parcels join the
// profile of the browser whose order revealed them.
func (d *DB) AddShipmentDiscovered(carrier, trackingNumber, orderRef, eta string, profileID int64) (int64, string, error) {
	return d.addShipmentRow(carrier, trackingNumber, orderRef, "", eta,
		"discovered", "auto-discovered from the carrier's parcel tracker", profileID)
}

// AEManualShipment is an active AliExpress shipment that carries its own
// order_ref — the manual-add path for parcels whose orders never entered the
// mail-fed orders table (e.g. a household member's own account).
type AEManualShipment struct {
	ID        int64
	OrderRef  string
	ProfileID int64
}

// ManualAliExpressShipments lists active AliExpress rows with an order_ref,
// so the sweep can walk their tracking pages from the owner's browser.
func (d *DB) ManualAliExpressShipments() ([]AEManualShipment, error) {
	rows, err := d.sql.Query(`SELECT id, order_ref, profile_id FROM shipments
	    WHERE carrier = 'aliexpress' AND order_ref IS NOT NULL AND order_ref != ''
	      AND status IN ('shipped','in_transit','out_for_delivery')`)
	if err != nil {
		return nil, fmt.Errorf("manual aliexpress rows: %w", err)
	}
	defer rows.Close()
	var out []AEManualShipment
	for rows.Next() {
		var m AEManualShipment
		if err := rows.Scan(&m.ID, &m.OrderRef, &m.ProfileID); err != nil {
			return nil, fmt.Errorf("scan manual aliexpress: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (d *DB) addShipmentRow(carrier, trackingNumber, orderRef, itemSummary,
	eta, eventKind, eventDetail string, profile int64) (int64, string, error) {
	tn := wsRe.ReplaceAllString(strings.TrimSpace(trackingNumber), "")
	if tn == "" {
		return 0, "Tracking number is required.", nil
	}
	if len(tn) > 64 {
		return 0, "Tracking number looks too long.", nil
	}
	carrier = strings.ToLower(strings.TrimSpace(carrier))
	if carrier == "" {
		carrier = "unknown"
	}
	label := titleCase(carrier)
	for _, c := range carriers.All {
		if c.Name == carrier {
			label = c.Label
			break
		}
	}
	var dupID int64
	var dupCarrier, dupStatus string
	err := d.sql.QueryRow("SELECT id, carrier, status FROM shipments WHERE tracking_number = ?", tn).
		Scan(&dupID, &dupCarrier, &dupStatus)
	if err == nil {
		return 0, fmt.Sprintf("Already tracking %s %s (#%d, %s).", dupCarrier, tn, dupID, dupStatus), nil
	}
	if err != sql.ErrNoRows {
		return 0, "", fmt.Errorf("dup check: %w", err)
	}
	if profile == 0 {
		profile = d.defaultProfileID()
	} else {
		var one int
		if err := d.sql.QueryRow("SELECT 1 FROM profiles WHERE id = ?", profile).
			Scan(&one); err != nil {
			return 0, "Unknown profile.", nil
		}
	}
	now := UTCNowISO()
	res, err := d.sql.Exec(`INSERT INTO shipments
	   (carrier, carrier_label, tracking_number, status, order_ref,
	    item_summary, eta, shipped_at, first_seen_at, profile_id)
	   VALUES (?,?,?,?,?,?,?,?,?,?)`,
		carrier, label, tn, "shipped", nullIfEmpty(orderRef), nullIfEmpty(itemSummary),
		nullIfEmpty(eta), now, now, profile)
	if err != nil {
		return 0, "", fmt.Errorf("shipment insert: %w", err)
	}
	sid, _ := res.LastInsertId()
	if _, err := d.sql.Exec(`INSERT INTO events (shipment_id, kind, detail, at)
	   VALUES (?,?,?,?)`, sid, eventKind, eventDetail, now); err != nil {
		return 0, "", fmt.Errorf("shipment event: %w", err)
	}
	return sid, "", nil
}

// ArchiveDue soft-archives (deletes) deliveries older than hours. Returns
// the archived count.
func (d *DB) ArchiveDue(hours int) (int, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).
		Format("2006-01-02T15:04:05Z")
	res, err := d.sql.Exec(`UPDATE shipments
	   SET status = ?, archived_at = ?, pre_archive_status = status
	   WHERE status = 'delivered'
	     AND delivered_at IS NOT NULL AND delivered_at < ?`,
		archived, UTCNowISO(), cutoff)
	if err != nil {
		return 0, fmt.Errorf("archive sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ArchiveSuperseded soft-archives non-archived rows of one order whose
// tracking number is no longer the live one (carriers re-issue numbers,
// e.g. Cainiao AP/CNG numbers replaced by a domestic label). Rows checked
// within the last 48h are left alone so sibling parcels of a multi-parcel
// order survive while their own page is unvisited.
func (d *DB) ArchiveSuperseded(orderRef, keepTN string) (int, error) {
	if orderRef == "" || keepTN == "" {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-48 * time.Hour).Format("2006-01-02T15:04:05Z")
	res, err := d.sql.Exec(`UPDATE shipments
	   SET status = ?, archived_at = ?, pre_archive_status = status
	   WHERE order_ref = ? AND tracking_number != ?
	     AND archived_at IS NULL AND status != ?
	     AND (last_checked_at IS NULL OR last_checked_at < ?)`,
		archived, UTCNowISO(), orderRef, keepTN, archived, cutoff)
	if err != nil {
		return 0, fmt.Errorf("archive superseded: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Restore un-archives a shipment: back to its pre-archive status
// (default "delivered").
func (d *DB) Restore(shipmentID int64) (bool, error) {
	var status string
	var preArchive *string
	err := d.sql.QueryRow(`SELECT status, pre_archive_status FROM shipments WHERE id = ?`,
		shipmentID).Scan(&status, &preArchive)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("restore lookup: %w", err)
	}
	if status != archived {
		return false, nil
	}
	target := "delivered"
	if preArchive != nil && *preArchive != "" {
		if _, ok := statusOrder[*preArchive]; ok {
			target = *preArchive
		}
	}
	if _, err := d.sql.Exec(`UPDATE shipments
	   SET status = ?, archived_at = NULL, pre_archive_status = NULL
	   WHERE id = ?`, target, shipmentID); err != nil {
		return false, fmt.Errorf("restore update: %w", err)
	}
	if _, err := d.sql.Exec(`INSERT INTO events (shipment_id, kind, detail, at)
	   VALUES (?,?,?,?)`, shipmentID, "manual", "restored to "+target, UTCNowISO()); err != nil {
		return false, fmt.Errorf("restore event: %w", err)
	}
	return true, nil
}

// ListShipments returns active (soonest ETA first), then delivered and
// archived (newest first) — each shipment exactly once. profile > 0
// restricts to one board partition; 0 returns every profile.
func (d *DB) ListShipments(profile int64) ([]Shipment, error) {
	query := "SELECT * FROM shipments"
	var args []any
	if profile > 0 {
		query += " WHERE profile_id = ?"
		args = append(args, profile)
	}
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list shipments: %w", err)
	}
	defer rows.Close()
	var all []Shipment
	for rows.Next() {
		var s Shipment
		if err := rows.Scan(&s.ID, &s.Carrier, &s.CarrierLabel, &s.TrackingNumber, &s.Status,
			&s.OrderRef, &s.ItemSummary, &s.ETA, &s.ShippedAt, &s.DeliveredAt,
			&s.ArchivedAt, &s.PreArchiveStatus, &s.FirstSeenAt, &s.LastEmailAt,
			&s.LastMessageID, &s.EmailCount, &s.Manual, &s.LastCheckedAt, &s.TrackingDetail,
			&s.OrderID, &s.ProfileID); err != nil {
			return nil, fmt.Errorf("scan shipment: %w", err)
		}
		all = append(all, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	active := make([]Shipment, 0)
	delivered := make([]Shipment, 0)
	arch := make([]Shipment, 0)
	for _, s := range all {
		switch s.Status {
		case "shipped", "in_transit", "out_for_delivery":
			active = append(active, s)
		case "delivered":
			delivered = append(delivered, s)
		case archived:
			arch = append(arch, s)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		return firstNonEmpty(active[i].ETA, active[i].ShippedAt, active[i].FirstSeenAt) <
			firstNonEmpty(active[j].ETA, active[j].ShippedAt, active[j].FirstSeenAt)
	})
	sort.Slice(delivered, func(i, j int) bool {
		return strPtr(delivered[i].DeliveredAt) > strPtr(delivered[j].DeliveredAt)
	})
	sort.Slice(arch, func(i, j int) bool {
		return strPtr(arch[i].ArchivedAt) > strPtr(arch[j].ArchivedAt)
	})
	return append(append(active, delivered...), arch...), nil
}

func firstNonEmpty(a, b *string, c string) string {
	if a != nil && *a != "" {
		return *a
	}
	if b != nil && *b != "" {
		return *b
	}
	if c != "" {
		return c
	}
	return "9999"
}

// SyncState is the mailbox sync bookkeeping row.
type SyncState struct {
	Account        string  `json:"account"`
	LastSyncDate   *string `json:"last_sync_date"`
	LastPollAt     *string `json:"last_poll_at"`
	LastPollError  *string `json:"last_poll_error"`
	EmailsScanned  int     `json:"emails_scanned"`
	ShipmentsFound int     `json:"shipments_found"`
}

// GetSyncState returns the sync row (zero value when absent).
func (d *DB) GetSyncState(account string) (SyncState, error) {
	var s SyncState
	s.Account = account
	err := d.sql.QueryRow("SELECT * FROM sync_state WHERE account = ?", account).
		Scan(&s.Account, &s.LastSyncDate, &s.LastPollAt, &s.LastPollError,
			&s.EmailsScanned, &s.ShipmentsFound)
	if err == sql.ErrNoRows {
		return s, nil
	}
	return s, err
}

// MailSyncSummary merges the per-mailbox sync rows (account keys
// "profile:<id>", written by the poller) into the single block the UI
// shows: newest date and poll time, the latest poll's error, cumulative
// counters. Legacy rows under other keys (e.g. the pre-profiles "default")
// are excluded so stale pre-upgrade values never surface.
func (d *DB) MailSyncSummary() (SyncState, error) {
	rows, err := d.sql.Query(
		"SELECT account, last_sync_date, last_poll_at, last_poll_error, emails_scanned, shipments_found " +
			"FROM sync_state WHERE account LIKE 'profile:%' ORDER BY account")
	if err != nil {
		return SyncState{}, err
	}
	defer rows.Close()
	sum := SyncState{Account: "mail"}
	latestPoll := ""
	for rows.Next() {
		var s SyncState
		if err := rows.Scan(&s.Account, &s.LastSyncDate, &s.LastPollAt, &s.LastPollError,
			&s.EmailsScanned, &s.ShipmentsFound); err != nil {
			return SyncState{}, err
		}
		if s.LastSyncDate != nil && (sum.LastSyncDate == nil || *s.LastSyncDate > *sum.LastSyncDate) {
			v := *s.LastSyncDate
			sum.LastSyncDate = &v
		}
		if s.LastPollAt != nil && *s.LastPollAt > latestPoll {
			latestPoll = *s.LastPollAt
			pa := *s.LastPollAt
			sum.LastPollAt, sum.LastPollError = &pa, s.LastPollError
		}
		sum.EmailsScanned += s.EmailsScanned
		sum.ShipmentsFound += s.ShipmentsFound
	}
	return sum, rows.Err()
}

var syncColumns = map[string]bool{
	"last_sync_date": true, "last_poll_at": true, "last_poll_error": true,
	"emails_scanned": true, "shipments_found": true,
}

// SetSyncState upserts the given fields for an account.
func (d *DB) SetSyncState(account string, fields map[string]any) error {
	var keys []string
	for k := range fields {
		if !syncColumns[k] {
			return fmt.Errorf("unknown sync field %q", k)
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys) // stable SQL
	var exists bool
	_ = d.sql.QueryRow("SELECT 1 FROM sync_state WHERE account = ?", account).Scan(&exists)
	if exists {
		sets := make([]string, len(keys))
		for i, k := range keys {
			sets[i] = k + " = ?"
		}
		args := make([]any, 0, len(keys)+1)
		for _, k := range keys {
			args = append(args, fields[k])
		}
		args = append(args, account)
		_, err := d.sql.Exec("UPDATE sync_state SET "+strings.Join(sets, ", ")+
			" WHERE account = ?", args...)
		return err
	}
	cols := append([]string{"account"}, keys...)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	args := []any{account}
	for _, k := range keys {
		args = append(args, fields[k])
	}
	_, err := d.sql.Exec("INSERT INTO sync_state ("+strings.Join(cols, ", ")+
		") VALUES ("+placeholders+")", args...)
	return err
}

// MarkScanned records a Message-ID as seen and reports whether this is the
// first time (true = new mail, count it). Idempotent per Message-ID, so a
// re-delivered or re-fetched email never inflates the scan counter.
func (d *DB) MarkScanned(messageID string) (bool, error) {
	if messageID == "" {
		return false, nil // unattributable mail: don't count, don't store
	}
	res, err := d.sql.Exec(`INSERT INTO scanned_messages (message_id, first_seen_at)
	    VALUES (?,?) ON CONFLICT(message_id) DO NOTHING`, messageID, UTCNowISO())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// BumpScanCounts atomically adds to the per-account scan counters.
func (d *DB) BumpScanCounts(account string, scanned, found int) error {
	_, err := d.sql.Exec(`INSERT INTO sync_state (account, emails_scanned, shipments_found)
	   VALUES (?,?,?)
	   ON CONFLICT(account) DO UPDATE SET
	     emails_scanned = emails_scanned + excluded.emails_scanned,
	     shipments_found = shipments_found + excluded.shipments_found`,
		account, scanned, found)
	return err
}

func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// TrackingCandidate is a shipment eligible for a tracking pass.
type TrackingCandidate struct {
	ID             int64
	Carrier        string
	TrackingNumber string
	Status         string
	ProfileID      int64 // whose browser tracks it (profiles.cdp_url)
}

// ErrNotFound is returned when a referenced shipment does not exist.
var ErrNotFound = errors.New("shipment not found")

// EventCounts returns per-shipment tracking-event counts.
func (d *DB) EventCounts() (map[int64]int, error) {
	rows, err := d.sql.Query(`SELECT shipment_id, COUNT(*) FROM tracking_events
	   GROUP BY shipment_id`)
	if err != nil {
		return nil, fmt.Errorf("event counts: %w", err)
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan event count: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ArchiveShipment soft-archives one delivery (records its prior status).
func (d *DB) ArchiveShipment(shipmentID int64) (bool, error) {
	res, err := d.sql.Exec(`UPDATE shipments
	   SET status = 'archived', archived_at = ?, pre_archive_status = status
	   WHERE id = ? AND status != 'archived'`, UTCNowISO(), shipmentID)
	if err != nil {
		return false, fmt.Errorf("archive: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// InjectEvents records manual/corrective history events and optionally
// updates the shipment status. 'delivered' stamps delivered_at if unset.
// Returns the insert count and whether the shipment existed.
func (d *DB) InjectEvents(shipmentID int64, events []TrackingEventIn,
	source, status, detail string) (int, bool, error) {
	var one int
	err := d.sql.QueryRow("SELECT 1 FROM shipments WHERE id = ?", shipmentID).Scan(&one)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("shipment lookup: %w", err)
	}
	recorded := d.RecordTrackingEvents(shipmentID, events, source)
	if status != "" {
		if detail != "" {
			if _, err := d.sql.Exec("UPDATE shipments SET status = ?, tracking_detail = ? WHERE id = ?", status, detail, shipmentID); err != nil {
				return recorded, true, fmt.Errorf("status update: %w", err)
			}
		} else {
			if _, err := d.sql.Exec("UPDATE shipments SET status = ? WHERE id = ?",
				status, shipmentID); err != nil {
				return recorded, true, fmt.Errorf("status update: %w", err)
			}
		}
		if status == "delivered" {
			if _, err := d.sql.Exec("UPDATE shipments SET delivered_at = ? WHERE id = ? AND delivered_at IS NULL", UTCNowISO(), shipmentID); err != nil {
				return recorded, true, fmt.Errorf("delivered stamp: %w", err)
			}
		} else {
			// Manual repair may demote a wrongly-delivered row; a stale
			// delivered_at would archive it early and mis-stamp the real
			// delivery (ApplyTracking COALESCEs the existing value).
			if _, err := d.sql.Exec(
				"UPDATE shipments SET delivered_at = NULL WHERE id = ?", shipmentID); err != nil {
				return recorded, true, fmt.Errorf("clear delivered stamp: %w", err)
			}
		}
	}
	return recorded, true, nil
}

// TrackingCandidates returns shipments eligible for a tracking pass: the
// active ones, PLUS recently-delivered ones that have no history yet — a
// one-time backfill while they're still visible before the archive (a
// delivered shipment's scan log is static, so fetch it once and stop).
func (d *DB) TrackingCandidates(archiveHours int) ([]TrackingCandidate, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(archiveHours) * time.Hour).
		Format("2006-01-02T15:04:05Z")
	rows, err := d.sql.Query(`SELECT id, carrier, tracking_number, status, profile_id FROM shipments
	   WHERE tracking_number IS NOT NULL
	     AND (status IN ('shipped','in_transit','out_for_delivery')
	          OR (status = 'delivered' AND delivered_at IS NOT NULL
	              AND delivered_at > ?
	              AND id NOT IN (SELECT DISTINCT shipment_id FROM tracking_events)))`,
		cutoff)
	if err != nil {
		return nil, fmt.Errorf("tracking candidates: %w", err)
	}
	defer rows.Close()
	var out []TrackingCandidate
	for rows.Next() {
		var c TrackingCandidate
		if err := rows.Scan(&c.ID, &c.Carrier, &c.TrackingNumber, &c.Status, &c.ProfileID); err != nil {
			return nil, fmt.Errorf("scan candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// cleanupCorruptEvents deletes carrier tracking events corrupted by earlier
// parser builds: summary prose and page chrome bled into scan fields (e.g.
// locations starting with ", ", descriptions containing icon-font names).
// The next tracking pass re-fetches clean history. Idempotent.
func (d *DB) cleanupCorruptEvents() (int, error) {
	rows, err := d.sql.Query(`SELECT id, description, location FROM tracking_events
	    WHERE source = 'carrier'`)
	if err != nil {
		return 0, fmt.Errorf("query carrier events: %w", err)
	}
	defer rows.Close()
	var bad []int64
	for rows.Next() {
		var id int64
		var desc, loc *string
		if err := rows.Scan(&id, &desc, &loc); err != nil {
			continue
		}
		if corruptCarrierEvent(strPtr(desc), strPtr(loc)) {
			bad = append(bad, id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("scan carrier events: %w", err)
	}
	for _, id := range bad {
		if _, err := d.sql.Exec("DELETE FROM tracking_events WHERE id = ?", id); err != nil {
			return len(bad), fmt.Errorf("delete event %d: %w", id, err)
		}
	}
	return len(bad), nil
}

// corruptCarrierEvent reports whether a carrier scan row was corrupted by an
// old parser build.
func corruptCarrierEvent(desc, loc string) bool {
	if strings.HasPrefix(loc, ", ") || loc == "on" || loc == "by" || loc == "at" {
		return true
	}
	if strings.HasPrefix(desc, ", ") {
		return true
	}
	low := strings.ToLower(loc)
	for _, s := range corruptStagePhrases {
		if strings.HasPrefix(low, strings.ToLower(s)+" ") {
			return true
		}
	}
	for _, m := range corruptDescMarkers {
		if strings.Contains(desc, m) {
			return true
		}
	}
	return false
}

var corruptStagePhrases = []string{
	"arrived at facility", "departed from facility", "processing at ups facility",
	"we have your package", "label created", "out for delivery", "on the way",
	"arrived at hub", "preparing for delivery", "arrived at usps facility",
	"departed usps facility", "accepted at usps facility",
	"processing at usps facility", "arrived at usps regional facility",
	"departed usps regional facility", "pre-shipment info sent to usps",
	"pre-shipment info sent to ups", "exception delivered",
}

var corruptDescMarkers = []string{
	"chevron_right", "keyboard_arrow", "Stay Safe", "Avoid Fraud",
	"Received a text", "Notify Me", "Change My Delivery", "File a Claim",
	"Tips to Avoid", "Tracking number copied",
}

// UpdateItemSummary sets a shipment's user-supplied "what is it" label.
// An empty string clears it. Returns an error only on a write failure.
func (d *DB) UpdateItemSummary(shipmentID int64, itemSummary string) error {
	_, err := d.sql.Exec("UPDATE shipments SET item_summary = ? WHERE id = ?",
		nullIfEmpty(strings.TrimSpace(itemSummary)), shipmentID)
	return err
}

// --- profiles ---------------------------------------------------------------

// defaultProfileID returns the lowest profile id (the seeded default).
// init() guarantees at least one profile exists.
func (d *DB) defaultProfileID() int64 {
	var id int64
	if err := d.sql.QueryRow("SELECT id FROM profiles ORDER BY id LIMIT 1").
		Scan(&id); err != nil {
		return 1
	}
	return id
}

// ProfileExists reports whether a profile id is present.
func (d *DB) ProfileExists(id int64) bool {
	var one int
	return d.sql.QueryRow("SELECT 1 FROM profiles WHERE id = ?", id).Scan(&one) == nil
}

// ListProfiles returns every profile with its non-archived shipment count.
func (d *DB) ListProfiles() ([]Profile, error) {
	rows, err := d.sql.Query(`SELECT p.id, p.name, p.created_at, p.cdp_url,
	        p.imap_host, p.imap_port, p.imap_user, p.imap_mailbox, p.imap_pass,
	        (SELECT COUNT(*) FROM shipments s
	            WHERE s.profile_id = p.id AND s.status != ?)
	    FROM profiles p ORDER BY p.id`, archived)
	if err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	defer rows.Close()
	var out []Profile
	for rows.Next() {
		var p Profile
		var pass *string
		if err := rows.Scan(&p.ID, &p.Name, &p.CreatedAt, &p.CDPURL,
			&p.IMAPHost, &p.IMAPPort, &p.IMAPUser, &p.IMAPMailbox, &pass, &p.Active); err != nil {
			return nil, fmt.Errorf("scan profile: %w", err)
		}
		// "Configured" means usable: a sealed password that opens with
		// the running key. A legacy or wrong-key row reads as needing
		// re-entry instead of silently never polling.
		if pass != nil && *pass != "" && d.MailKeyReady() {
			if _, oErr := secret.Open(d.mailKey, *pass); oErr == nil {
				p.IMAPSet = true
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MailAccount is one profile's mailbox, ready to poll. Pass holds the
// decrypted credential — callers outside this package must never log it.
type MailAccount struct {
	ProfileID int64
	Host      string
	Port      int
	User      string
	Pass      string
	Mailbox   string
}

// ProfileMailAccounts returns the household profiles whose mailbox
// credentials seal-open with the running key. Rows that fail to open
// (wrong key) are skipped with a warn — the board surfaces them via the
// imap_configured flag for re-entry. Returns nil while no key is set:
// mailbox features stay off rather than touching unsealed rows.
func (d *DB) ProfileMailAccounts() ([]MailAccount, error) {
	if !d.MailKeyReady() {
		return nil, nil
	}
	rows, err := d.sql.Query(`SELECT id, imap_host, imap_port, imap_user, imap_pass, imap_mailbox
	    FROM profiles
	    WHERE imap_host IS NOT NULL AND imap_host != ''
	      AND imap_user IS NOT NULL AND imap_user != ''
	      AND imap_pass IS NOT NULL AND imap_pass != '' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("profile mail accounts: %w", err)
	}
	defer rows.Close()
	var out []MailAccount
	for rows.Next() {
		var a MailAccount
		var port *int
		var mailbox *string
		if err := rows.Scan(&a.ProfileID, &a.Host, &port, &a.User, &a.Pass, &mailbox); err != nil {
			return nil, fmt.Errorf("scan mail account: %w", err)
		}
		opened, oErr := secret.Open(d.mailKey, a.Pass)
		if oErr != nil {
			slog.Warn("mailbox: credential unreadable (wrong key or legacy row) — re-enter it in the UI",
				"profile", a.ProfileID, "user", a.User, "err", oErr)
			continue
		}
		a.Pass = opened
		a.Port = 993
		if port != nil && *port > 0 {
			a.Port = *port
		}
		a.Mailbox = "INBOX"
		if mailbox != nil && strings.TrimSpace(*mailbox) != "" {
			a.Mailbox = strings.TrimSpace(*mailbox)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// HasProfileMailAccounts reports whether any profile mailbox is usable.
func (d *DB) HasProfileMailAccounts() bool {
	list, err := d.ProfileMailAccounts()
	return err == nil && len(list) > 0
}

// SetProfileIMAP stores (or clears, when host is blank) a profile's own
// mailbox credentials. The password is sealed with the DB mail key before
// it reaches disk, so the DB file alone never carries a credential; an
// empty mailbox name defaults to INBOX.
func (d *DB) SetProfileIMAP(id int64, host string, port int, user, pass, mailbox string) (bool, error) {
	host = strings.TrimSpace(host)
	user = strings.TrimSpace(user)
	pass = strings.TrimSpace(pass)
	mailbox = strings.TrimSpace(mailbox)
	if err := d.sql.QueryRow("SELECT 1 FROM profiles WHERE id = ?", id).Scan(new(int)); err != nil {
		return false, nil // profile not found
	}
	if host == "" && user == "" && pass == "" {
		_, err := d.sql.Exec(`UPDATE profiles SET imap_host = NULL, imap_port = NULL,
		    imap_user = NULL, imap_pass = NULL, imap_mailbox = NULL WHERE id = ?`, id)
		return true, err
	}
	if !d.MailKeyReady() {
		return false, errors.New("mailbox storage needs TAKUHAI_SECRET_KEY")
	}
	sealed, err := secret.Seal(d.mailKey, pass)
	if err != nil {
		return false, err
	}
	if mailbox == "" {
		mailbox = "INBOX"
	}
	if port <= 0 || port > 65535 {
		port = 993
	}
	_, err = d.sql.Exec(`UPDATE profiles SET imap_host = ?, imap_port = ?,
	    imap_user = ?, imap_pass = ?, imap_mailbox = ? WHERE id = ?`,
		host, port, user, sealed, mailbox, id)
	return true, err
}

// validProfileName normalises and validates a profile display name.
func validProfileName(name string) (string, string) {
	name = wsRe.ReplaceAllString(strings.TrimSpace(name), " ")
	if name == "" {
		return "", "Profile name is required."
	}
	if len(name) > 40 {
		return "", "Profile name looks too long."
	}
	return name, ""
}

// CreateProfile adds a new board partition. Returns (id, nil) or
// (0, errorMessage). Names are unique case-insensitively.
func (d *DB) CreateProfile(name string) (int64, string, error) {
	name, errMsg := validProfileName(name)
	if errMsg != "" {
		return 0, errMsg, nil
	}
	var dup int
	if err := d.sql.QueryRow("SELECT 1 FROM profiles WHERE name = ?", name).
		Scan(&dup); err == nil {
		return 0, "A profile with that name already exists.", nil
	}
	res, err := d.sql.Exec("INSERT INTO profiles (name, created_at) VALUES (?,?)",
		name, UTCNowISO())
	if err != nil {
		return 0, "", fmt.Errorf("insert profile: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, "", nil
}

// RenameProfile changes a profile's display name. Returns found + message.
func (d *DB) RenameProfile(id int64, name string) (bool, string, error) {
	name, errMsg := validProfileName(name)
	if errMsg != "" {
		return false, errMsg, nil
	}
	var dup int
	if err := d.sql.QueryRow("SELECT 1 FROM profiles WHERE name = ? AND id != ?",
		name, id).Scan(&dup); err == nil {
		return false, "A profile with that name already exists.", nil
	}
	res, err := d.sql.Exec("UPDATE profiles SET name = ? WHERE id = ?", name, id)
	if err != nil {
		return false, "", fmt.Errorf("rename profile: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, "Profile not found.", nil
	}
	return true, "", nil
}

// DeleteProfile removes an empty profile. Profiles still holding shipments
// must be emptied first (move or delete their rows) — no silent data loss.
func (d *DB) DeleteProfile(id int64) (bool, string, error) {
	var exists int
	if err := d.sql.QueryRow("SELECT 1 FROM profiles WHERE id = ?", id).
		Scan(&exists); err != nil {
		return false, "Profile not found.", nil
	}
	var total int
	if err := d.sql.QueryRow("SELECT COUNT(*) FROM profiles").Scan(&total); err == nil &&
		total <= 1 {
		return false, "Can't delete the last profile.", nil
	}
	var held int
	if err := d.sql.QueryRow("SELECT COUNT(*) FROM shipments WHERE profile_id = ?",
		id).Scan(&held); err == nil && held > 0 {
		return false, fmt.Sprintf("Profile still holds %d shipment(s) — move them first.", held), nil
	}
	if _, err := d.sql.Exec("DELETE FROM profiles WHERE id = ?", id); err != nil {
		return false, "", fmt.Errorf("delete profile: %w", err)
	}
	return true, "", nil
}

// SetProfileBrowser points a profile at its own CDP-enabled browser
// (http(s)://host:port). An empty url clears it back to the global
// BRAVE_CDP_URL. Returns found.
func (d *DB) SetProfileBrowser(id int64, url string) (bool, error) {
	var val any = strings.TrimSpace(url)
	if val == "" {
		val = nil
	}
	res, err := d.sql.Exec("UPDATE profiles SET cdp_url = ? WHERE id = ?", val, id)
	if err != nil {
		return false, fmt.Errorf("set profile browser: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MoveShipment reassigns a shipment to another profile. Returns found.
func (d *DB) MoveShipment(shipmentID, profileID int64) (bool, error) {
	if !d.ProfileExists(profileID) {
		return false, nil
	}
	res, err := d.sql.Exec("UPDATE shipments SET profile_id = ? WHERE id = ?",
		profileID, shipmentID)
	if err != nil {
		return false, fmt.Errorf("move shipment: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// --- orders ----------------------------------------------------------------

const orderColumns = `id, retailer, order_ref, items, status, last_subject,
    last_email_at, tracking_numbers, message_id, sender_domain,
    first_seen_at, updated_at`

func scanOrder(row interface{ Scan(...any) error }) (Order, error) {
	var o Order
	err := row.Scan(&o.ID, &o.Retailer, &o.OrderRef, &o.Items, &o.Status,
		&o.LastSubject, &o.LastEmailAt, &o.TrackingNumbers, &o.MessageID,
		&o.SenderDomain, &o.FirstSeenAt, &o.UpdatedAt)
	return o, err
}

// UpsertOrder merges one order email into the orders table. Matching:
// order number first, then Message-ID. Lifecycle fields (status, subject,
// last_email_at, message_id) follow the newest email; retailer/items fill
// once and never blank; tracking numbers accumulate. Returns (id, created).
func (d *DB) UpsertOrder(f OrderFact) (int64, bool, error) {
	now := UTCNowISO()
	items := strings.Join(f.Items, "; ")
	tns := joinUnique(nil, f.TrackingNumbers, 24)

	var existing *Order
	if f.OrderRef != "" {
		var err error
		existing, err = d.findOrder("SELECT "+orderColumns+" FROM orders WHERE order_ref = ?", f.OrderRef)
		if err != nil {
			return 0, false, err
		}
	}
	if existing == nil && f.MessageID != "" {
		var err error
		existing, err = d.findOrder("SELECT "+orderColumns+" FROM orders WHERE message_id = ?", f.MessageID)
		if err != nil {
			return 0, false, err
		}
	}
	if existing == nil && f.OrderRef == "" && f.SenderDomain != "" {
		// A ref-less mail (a ship notice, say) belongs to a recent order
		// from the same retailer when one exists — merge into it instead
		// of splitting the order across two rows.
		cutoff := time.Now().UTC().AddDate(0, 0, -21).Format("2006-01-02T15:04:05Z")
		var err error
		existing, err = d.findOrder(`SELECT `+orderColumns+` FROM orders
		    WHERE sender_domain = ? AND order_ref <> ''
		      AND COALESCE(last_email_at, first_seen_at) >= ?
		    ORDER BY COALESCE(last_email_at, first_seen_at) DESC LIMIT 1`,
			f.SenderDomain, cutoff)
		if err != nil {
			return 0, false, err
		}
	}

	if existing == nil {
		res, err := d.sql.Exec(`INSERT INTO orders
		   (retailer, order_ref, items, status, last_subject, last_email_at,
		    tracking_numbers, message_id, sender_domain, first_seen_at, updated_at)
		   VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			f.Retailer, f.OrderRef, items, f.Status, f.Subject, nullIfEmpty(f.EmailDate),
			strings.Join(tns, "; "), f.MessageID, f.SenderDomain, now, now)
		if err != nil {
			return 0, false, fmt.Errorf("insert order: %w", err)
		}
		id, _ := res.LastInsertId()
		return id, true, nil
	}

	// Merge: newest email wins on lifecycle fields; never blank known values.
	newer := f.EmailDate != "" &&
		(existing.LastEmailAt == nil || *existing.LastEmailAt == "" || f.EmailDate >= *existing.LastEmailAt)
	mergedTns := joinUnique(splitSemi(existing.TrackingNumbers), tns, 24)
	mergedItems := existing.Items
	if mergedItems == "" {
		mergedItems = items
	}
	retailer := existing.Retailer
	if retailer == "" {
		retailer = f.Retailer
	}
	status, subject := existing.Status, existing.LastSubject
	emailAt, msgID := existing.LastEmailAt, existing.MessageID
	if newer {
		if f.Status != "" {
			status = f.Status
		}
		if f.Subject != "" {
			subject = f.Subject
		}
		if f.EmailDate != "" {
			emailAt = nullIfEmpty(f.EmailDate)
		}
		if f.MessageID != "" {
			msgID = f.MessageID
		}
	}
	if _, err := d.sql.Exec(`UPDATE orders SET
	    retailer = ?, items = ?, status = ?, last_subject = ?, last_email_at = ?,
	    tracking_numbers = ?, message_id = ?, sender_domain = ?, updated_at = ?
	    WHERE id = ?`,
		retailer, mergedItems, status, subject, emailAt,
		strings.Join(mergedTns, "; "), msgID,
		firstNonEmptyStr(f.SenderDomain, existing.SenderDomain), now, existing.ID); err != nil {
		return 0, false, fmt.Errorf("update order: %w", err)
	}
	return existing.ID, false, nil
}

// MarkOrderDelivered closes an order from a trusted tracking page when its
// parcel is confirmed delivered but no delivery mail ever moved the order.
// Forward-only: terminal/canceled orders are never rewritten.
func (d *DB) MarkOrderDelivered(orderRef string) error {
	if orderRef == "" {
		return nil
	}
	_, err := d.sql.Exec(`UPDATE orders SET status = 'delivered'
	    WHERE order_ref = ? AND status NOT IN
	      ('delivered','cancelled','canceled','refunded','returned')`, orderRef)
	if err != nil {
		return fmt.Errorf("mark order delivered: %w", err)
	}
	return nil
}

// CountOrders returns the number of stored orders.
func (d *DB) CountOrders() (int, error) {
	var n int
	if err := d.sql.QueryRow("SELECT COUNT(*) FROM orders").Scan(&n); err != nil {
		return 0, fmt.Errorf("count orders: %w", err)
	}
	return n, nil
}

// GetOrder returns one order by id.
func (d *DB) GetOrder(id int64) (*Order, error) {
	return d.findOrder("SELECT "+orderColumns+" FROM orders WHERE id = ?", id)
}

// ListOrders returns all orders, most recent email first.
func (d *DB) ListOrders() ([]Order, error) {
	rows, err := d.sql.Query("SELECT " + orderColumns +
		" FROM orders ORDER BY COALESCE(last_email_at, first_seen_at) DESC, id DESC")
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("scan order: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (d *DB) findOrder(query string, args ...any) (*Order, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("find order: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // not found
	}
	o, err := scanOrder(rows)
	if err != nil {
		return nil, fmt.Errorf("scan order: %w", err)
	}
	return &o, nil
}

// SetShipmentOrder links a shipment to an order (idempotent).
func (d *DB) SetShipmentOrder(shipmentID, orderID int64) error {
	_, err := d.sql.Exec("UPDATE shipments SET order_id = ? WHERE id = ?", orderID, shipmentID)
	if err != nil {
		return fmt.Errorf("set shipment order: %w", err)
	}
	return nil
}

// ShipmentsForOrder returns the shipments linked to one order.
func (d *DB) ShipmentsForOrder(orderID int64) ([]Shipment, error) {
	rows, err := d.sql.Query("SELECT * FROM shipments WHERE order_id = ? ORDER BY id", orderID)
	if err != nil {
		return nil, fmt.Errorf("shipments for order: %w", err)
	}
	defer rows.Close()
	var out []Shipment
	for rows.Next() {
		var s Shipment
		if err := rows.Scan(&s.ID, &s.Carrier, &s.CarrierLabel, &s.TrackingNumber, &s.Status,
			&s.OrderRef, &s.ItemSummary, &s.ETA, &s.ShippedAt, &s.DeliveredAt,
			&s.ArchivedAt, &s.PreArchiveStatus, &s.FirstSeenAt, &s.LastEmailAt,
			&s.LastMessageID, &s.EmailCount, &s.Manual, &s.LastCheckedAt, &s.TrackingDetail,
			&s.OrderID, &s.ProfileID); err != nil {
			return nil, fmt.Errorf("scan shipment: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func splitSemi(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "; ")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// joinUnique appends src values not already in dst, capped at max.
func joinUnique(dst, src []string, max int) []string {
	seen := map[string]bool{}
	for _, v := range dst {
		seen[v] = true
	}
	for _, v := range src {
		if v != "" && !seen[v] {
			seen[v] = true
			dst = append(dst, v)
		}
	}
	if len(dst) > max {
		dst = dst[:max]
	}
	return dst
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// --- CDP tracker-tab persistence -------------------------------------------
// The tracking browser tab id is remembered per carrier so an app restart
// reuses the existing tab instead of opening (and focus-stealing) a new one.

// GetTrackingTabID returns the stored CDP tab id for a carrier, or "" if none.
func (d *DB) GetTrackingTabID(carrier string) (string, error) {
	var id string
	err := d.sql.QueryRow("SELECT tab_id FROM tracking_tabs WHERE carrier = ?", carrier).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get tracking tab: %w", err)
	}
	return id, nil
}

// SetTrackingTabID stores the CDP tab id for a carrier (upsert).
func (d *DB) SetTrackingTabID(carrier, tabID string) error {
	_, err := d.sql.Exec(`INSERT INTO tracking_tabs (carrier, tab_id, updated_at)
	    VALUES (?,?,?)
	    ON CONFLICT(carrier) DO UPDATE SET tab_id = excluded.tab_id, updated_at = excluded.updated_at`,
		carrier, tabID, UTCNowISO())
	if err != nil {
		return fmt.Errorf("set tracking tab: %w", err)
	}
	return nil
}

// ShipmentByTracking returns the shipment for a (carrier, tracking number)
// pair, or nil when there is none. The unique index on
// (carrier, tracking_number) makes this the dedupe key for provider-side
// parcel creation (Amazon discovery, the AliExpress sweep).
func (d *DB) ShipmentByTracking(carrier, trackingNumber string) (*Shipment, error) {
	// Archived rows must not resurface: an exact match on a retired twin
	// would let the sweep resurrect and re-update it forever.
	s, err := d.findShipment(
		"SELECT * FROM shipments WHERE carrier = ? AND tracking_number = ? AND archived_at IS NULL",
		carrier, trackingNumber)
	if err != nil {
		return nil, err
	}
	return s, nil // (nil, nil) when no row matches
}

// ShipmentOrderRef returns the order_ref stored on the newest shipment that
// carries the given tracking number (" " when there is none). Browser
// providers keyed off a tracking number (Amazon Logistics) use it to reach
// order-level pages that a bare tracking number cannot open.
func (d *DB) ShipmentOrderRef(trackingNumber string) (string, error) {
	var ref string
	err := d.sql.QueryRow(
		"SELECT COALESCE(order_ref, '') FROM shipments WHERE tracking_number = ? ORDER BY id DESC LIMIT 1",
		trackingNumber).Scan(&ref)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("shipment order ref: %w", err)
	}
	return ref, nil
}
