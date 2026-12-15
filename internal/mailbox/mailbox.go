// Package mailbox: IMAP polling — fetch recent messages, parse, upsert.
//
// Strategy per poll:
//   - SEARCH SINCE <checkpoint date> (first run: now - lookback_days)
//   - fetch each candidate with BODY.PEEK[] (never flips \Seen on the user's
//     mailbox), parse, and upsert by Message-ID / tracking number.
//   - checkpoint = today's date after a successful pass, so the same-day
//     re-sync is cheap and Message-ID dedupe makes replays harmless.
//
// All errors are caught and recorded in sync_state.last_poll_error; the
// worker never dies.
package mailbox

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"

	"github.com/rajkumaar23/takuhai/internal/carriers"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/llm"
	"github.com/rajkumaar23/takuhai/internal/orders"
	"github.com/rajkumaar23/takuhai/internal/parser"
)

// Stats counts one polling pass.
type Stats struct {
	EmailsScanned int
	NewShipments  int
	Updated       int
	Skipped       int
	OrderMails    int
	OrdersNew     int
	Err           string
}

// Poller runs IMAP polling passes against the database.
type Poller struct {
	cfg    *config.Config
	db     *db.DB
	llm    *llm.Client     // nil when AI parsing is off
	aiDone map[string]bool // message-IDs the model already parsed
}

// New builds a Poller.
func New(cfg *config.Config, d *db.DB) *Poller {
	p := &Poller{cfg: cfg, db: d, aiDone: map[string]bool{}}
	if cfg.LLMConfigured() {
		p.llm = llm.New(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey)
	}
	return p
}

// PollOnce runs one polling pass. Never panics; failures are recorded in
// the returned Stats and in sync_state.last_poll_error.
func (p *Poller) PollOnce() Stats {
	stats := Stats{}
	d := p.db

	state, err := d.GetSyncState("default")
	if err != nil {
		stats.Err = err.Error()
		slog.Error("poll: sync state read failed", "err", err)
		return stats
	}

	since := time.Now().UTC().AddDate(0, 0, -p.cfg.LookbackDays)
	if state.LastSyncDate != nil && *state.LastSyncDate != "" {
		if t, e := time.Parse("2006-01-02", *state.LastSyncDate); e == nil {
			since = t
		}
	}

	c, err := client.DialTLS(fmt.Sprintf("%s:%d", p.cfg.IMAPHost, p.cfg.IMAPPort),
		&tls.Config{ServerName: p.cfg.IMAPHost})
	if err != nil {
		stats.Err = fmt.Sprintf("dial: %v", err)
		p.recordError(stats.Err)
		return stats
	}
	defer func() { _ = c.Logout() }()

	if err := c.Login(p.cfg.IMAPUser, p.cfg.IMAPPass); err != nil {
		stats.Err = fmt.Sprintf("login: %v", err)
		p.recordError(stats.Err)
		return stats
	}
	if _, err := c.Select(p.cfg.IMAPMailbox, true); err != nil {
		stats.Err = fmt.Sprintf("select: %v", err)
		p.recordError(stats.Err)
		return stats
	}

	uids, err := c.UidSearch(&imap.SearchCriteria{Since: since})
	if err != nil {
		stats.Err = fmt.Sprintf("search: %v", err)
		p.recordError(stats.Err)
		return stats
	}
	slog.Info("poll: candidate uids", "count", len(uids), "since", since.Format("2006-01-02"))

	for _, uid := range uids {
		raw, err := p.fetchRaw(c, uid)
		if err != nil {
			slog.Warn("poll: fetch failed", "uid", uid, "err", err)
			continue
		}
		if len(raw) == 0 {
			continue
		}
		stats.EmailsScanned++
		parsed := parser.ParseMessage(raw)
		// Order mail first: retailer confirmations usually carry no tracking
		// number, so the shipment gate below would drop them — they are the
		// only source of "what is this package / which order is it".
		if o := orders.Extract(parsed); o != nil {
			stats.OrderMails++
			_, created, err := d.UpsertOrder(toOrderFact(o))
			if err != nil {
				slog.Warn("poll: order upsert failed", "uid", uid, "err", err)
			} else if created {
				stats.OrdersNew++
			}
		}
		facts := parser.ExtractFacts(parsed)
		// AI fallback: let the model read the email when the regex found no
		// tracking number OR no item name. It fills the tracking number only
		// when absent (never overwriting the regex's), and the item title
		// whenever the email states one.
		if p.llm != nil && (facts.TrackingNumber == "" || facts.ItemSummary == "") &&
			shippingLikely(parsed) && !p.aiDone[parsed.MessageID] {
			// Give the model every visible text: the plain part can omit
			// content the HTML part carries (tracking numbers included).
			aiBody := parsed.BodyText
			if parsed.BodyHTML != "" && parsed.BodyHTML != parsed.BodyText {
				aiBody = parsed.BodyText + "\n" + parsed.BodyHTML
			}
			if r := p.llm.ExtractShipment(context.Background(),
				parsed.Subject, aiBody, parsed.Links); r != nil {
				p.aiDone[parsed.MessageID] = true
				slog.Info("poll: AI result", "subject", parsed.Subject,
					"carrier", r.Carrier, "tn", r.TrackingNumber, "title", r.Title)
				if r.TrackingNumber != "" && facts.TrackingNumber == "" {
					facts.TrackingNumber = r.TrackingNumber
					if r.Carrier != "" && r.Carrier != "unknown" {
						facts.Carrier = r.Carrier
						facts.CarrierLabel = carriers.LabelFor(r.Carrier)
					}
				}
				if r.Title != "" && facts.ItemSummary == "" {
					facts.ItemSummary = r.Title
				}
			}
		}
		if !parser.LooksLikeShipping(facts) {
			stats.Skipped++
			// Surface why mail is dropped so near-misses stay visible.
			slog.Info("poll: skipped",
				"from", facts.Sender, "subject", facts.Subject,
				"carrier", facts.Carrier, "tn", facts.TrackingNumber,
				"status", facts.Status)
			continue
		}
		_, created, err := d.RecordEmail(toDBFact(facts))
		if err != nil {
			slog.Warn("poll: record failed", "uid", uid, "err", err)
			continue
		}
		if created {
			stats.NewShipments++
		} else {
			stats.Updated++
		}
	}

	// Successful pass: checkpoint + bump counters.
	if err := d.SetSyncState("default", map[string]any{
		"last_sync_date":  time.Now().UTC().Format("2006-01-02"),
		"last_poll_at":    db.UTCNowISO(),
		"last_poll_error": nil,
	}); err != nil {
		slog.Warn("poll: sync state update failed", "err", err)
	}
	if err := d.BumpScanCounts("default", stats.EmailsScanned, stats.NewShipments); err != nil {
		slog.Warn("poll: scan count bump failed", "err", err)
	}
	return stats
}

// shippingLikely is a permissive pre-filter: does this email look even
// remotely shipping-related? The model does the real extraction; this only
// keeps it away from obvious newsletters and verification codes.
func shippingLikely(p parser.Parsed) bool {
	text := strings.ToLower(p.Subject + " " + p.BodyText)
	for _, kw := range []string{"shipped", "shipping", "delivery", "delivering",
		"tracking", "package", "parcel", "order", "shipment", "carrier",
		"ups", "fedex", "usps", "dhl"} {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

// fetchRaw retrieves one message's full RFC822 bytes via BODY.PEEK[]
// (read-only — the \Seen flag is never set).
func (p *Poller) fetchRaw(c *client.Client, uid uint32) ([]byte, error) {
	set := new(imap.SeqSet)
	set.AddNum(uid)
	ch := make(chan *imap.Message, 1)
	if err := c.UidFetch(set, []imap.FetchItem{imap.FetchItem("BODY.PEEK[]")}, ch); err != nil {
		return nil, err
	}
	var out []byte
	for msg := range ch {
		for _, literal := range msg.Body {
			b, err := io.ReadAll(literal)
			if err != nil {
				return nil, err
			}
			if len(b) > len(out) {
				out = b
			}
		}
	}
	return out, nil
}

func (p *Poller) recordError(msg string) {
	slog.Error("poll failed", "err", msg)
	_ = p.db.SetSyncState("default", map[string]any{
		"last_poll_at":    db.UTCNowISO(),
		"last_poll_error": msg,
	})
}

func toDBFact(f parser.Fact) db.Fact {
	return db.Fact{
		MessageID:      f.MessageID,
		Sender:         f.Sender,
		Subject:        f.Subject,
		Carrier:        f.Carrier,
		CarrierLabel:   f.CarrierLabel,
		TrackingNumber: f.TrackingNumber,
		Status:         f.Status,
		OrderRef:       f.OrderRef,
		ItemSummary:    f.ItemSummary,
		ETA:            f.ETA,
		EmailDate:      f.EmailDate,
	}
}

func toOrderFact(o *orders.Order) db.OrderFact {
	return db.OrderFact{
		Retailer:        o.Retailer,
		OrderRef:        o.OrderRef,
		Items:           o.Items,
		Status:          o.Status,
		Subject:         o.Subject,
		MessageID:       o.MessageID,
		EmailDate:       o.EmailDate,
		SenderDomain:    o.SenderDomain,
		TrackingNumbers: o.TrackingNumbers,
	}
}

// BackfillOrders re-scans the mailbox from the given date and extracts
// ORDERS ONLY (no shipment recording, no sync-state writes). Used to seed
// the orders table once — the regular poll's checkpoint means later passes
// only see same-day mail. Read-only: BODY.PEEK[] never flips \Seen.
func (p *Poller) BackfillOrders(since time.Time) Stats {
	stats := Stats{}
	d := p.db

	c, err := client.DialTLS(fmt.Sprintf("%s:%d", p.cfg.IMAPHost, p.cfg.IMAPPort),
		&tls.Config{ServerName: p.cfg.IMAPHost})
	if err != nil {
		stats.Err = fmt.Sprintf("dial: %v", err)
		return stats
	}
	defer func() { _ = c.Logout() }()

	if err := c.Login(p.cfg.IMAPUser, p.cfg.IMAPPass); err != nil {
		stats.Err = fmt.Sprintf("login: %v", err)
		return stats
	}
	if _, err := c.Select(p.cfg.IMAPMailbox, true); err != nil {
		stats.Err = fmt.Sprintf("select: %v", err)
		return stats
	}
	uids, err := c.UidSearch(&imap.SearchCriteria{Since: since})
	if err != nil {
		stats.Err = fmt.Sprintf("search: %v", err)
		return stats
	}
	slog.Info("backfill-orders: candidate uids", "count", len(uids),
		"since", since.Format("2006-01-02"))

	for _, uid := range uids {
		raw, err := p.fetchRaw(c, uid)
		if err != nil || len(raw) == 0 {
			continue
		}
		stats.EmailsScanned++
		parsed := parser.ParseMessage(raw)
		o := orders.Extract(parsed)
		if o == nil {
			continue
		}
		stats.OrderMails++
		_, created, err := d.UpsertOrder(toOrderFact(o))
		if err != nil {
			slog.Warn("backfill-orders: upsert failed", "uid", uid, "err", err)
			continue
		}
		if created {
			stats.OrdersNew++
		} else {
			stats.Updated++
		}
	}
	return stats
}
