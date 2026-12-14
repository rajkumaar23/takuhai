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
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/parser"
)

// Stats counts one polling pass.
type Stats struct {
	EmailsScanned int
	NewShipments  int
	Updated       int
	Skipped       int
	Err           string
}

// Poller runs IMAP polling passes against the database.
type Poller struct {
	cfg *config.Config
	db  *db.DB
}

// New builds a Poller.
func New(cfg *config.Config, d *db.DB) *Poller {
	return &Poller{cfg: cfg, db: d}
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
		facts := parser.ExtractFacts(parser.ParseMessage(raw))
		if !parser.LooksLikeShipping(facts) {
			stats.Skipped++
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
