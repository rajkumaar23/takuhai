// Package mailbox: IMAP polling — fetch recent messages, analyze, upsert.
//
// Strategy per poll:
//   - SEARCH SINCE <checkpoint date> (first run: now - lookback_days)
//   - fetch each candidate with BODY.PEEK[] (never flips \Seen on the user's
//     mailbox) and analyze it: AI-first when a model endpoint is configured
//     (one verdict per email, memoized by Message-ID), with the deterministic
//     regex path as fallback when the endpoint is unreachable.
//   - upsert by Message-ID / tracking number; checkpoint = today's date
//     after a successful pass, so same-day re-syncs are cheap and replays
//     are harmless.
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
	Analyzed      int // emails the model gave a verdict on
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

// Account is one mailbox to poll. ProfileID 0 means the instance-wide
// env config (IMAP_HOST/...); rows discovered from a profile's mailbox
// are attributed to that profile.
type Account struct {
	Host      string
	Port      int
	User      string
	Pass      string
	ProfileID int64
	Key       string // sync_state row ("default" or "profile:<id>")
}

// accounts lists the env mailbox plus every profile mailbox, in order.
func (p *Poller) accounts() []Account {
	var accs []Account
	if p.cfg.IMAPConfigured() {
		accs = append(accs, Account{
			Host: p.cfg.IMAPHost, Port: p.cfg.IMAPPort,
			User: p.cfg.IMAPUser, Pass: p.cfg.IMAPPass,
			ProfileID: 0, Key: "default",
		})
	}
	if list, err := p.db.ProfileMailAccounts(); err == nil {
		for _, a := range list {
			accs = append(accs, Account{
				Host: a.Host, Port: a.Port, User: a.User, Pass: a.Pass,
				ProfileID: a.ProfileID, Key: fmt.Sprintf("profile:%d", a.ProfileID),
			})
		}
	} else {
		slog.Warn("poll: profile mail accounts read failed", "err", err)
	}
	return accs
}

// PollOnce runs one polling pass over every configured mailbox. Never
// panics; failures are recorded in the returned Stats and in the
// account's sync_state.last_poll_error.
func (p *Poller) PollOnce() Stats {
	var total Stats
	for _, acc := range p.accounts() {
		st := p.pollAccount(acc)
		total.EmailsScanned += st.EmailsScanned
		total.Analyzed += st.Analyzed
		total.NewShipments += st.NewShipments
		total.Updated += st.Updated
		total.Skipped += st.Skipped
		total.OrderMails += st.OrderMails
		total.OrdersNew += st.OrdersNew
		if st.Err != "" && total.Err == "" {
			total.Err = fmt.Sprintf("%s (%s): %s", acc.User, acc.Host, st.Err)
		}
	}
	return total
}

func (p *Poller) pollAccount(acc Account) Stats {
	stats := Stats{}
	d := p.db

	state, err := d.GetSyncState(acc.Key)
	if err != nil {
		stats.Err = err.Error()
		slog.Error("poll: sync state read failed", "account", acc.Key, "err", err)
		return stats
	}

	since := time.Now().UTC().AddDate(0, 0, -p.cfg.LookbackDays)
	if state.LastSyncDate != nil && *state.LastSyncDate != "" {
		if t, e := time.Parse("2006-01-02", *state.LastSyncDate); e == nil {
			since = t
		}
	}

	c, err := client.DialTLS(fmt.Sprintf("%s:%d", acc.Host, acc.Port),
		&tls.Config{ServerName: acc.Host})
	if err != nil {
		stats.Err = fmt.Sprintf("dial: %v", err)
		p.recordError(acc.Key, stats.Err)
		return stats
	}
	defer func() { _ = c.Logout() }()

	if err := c.Login(acc.User, acc.Pass); err != nil {
		stats.Err = fmt.Sprintf("login: %v", err)
		p.recordError(acc.Key, stats.Err)
		return stats
	}
	if _, err := c.Select(p.cfg.IMAPMailbox, true); err != nil {
		stats.Err = fmt.Sprintf("select: %v", err)
		p.recordError(acc.Key, stats.Err)
		return stats
	}

	uids, err := c.UidSearch(&imap.SearchCriteria{Since: since})
	if err != nil {
		stats.Err = fmt.Sprintf("search: %v", err)
		p.recordError(acc.Key, stats.Err)
		return stats
	}
	slog.Info("poll: candidate uids", "account", acc.Key, "count", len(uids),
		"since", since.Format("2006-01-02"))

	for _, uid := range uids {
		raw, err := p.fetchRaw(c, uid)
		if err != nil {
			slog.Warn("poll: fetch failed", "uid", uid, "err", err)
			continue
		}
		if len(raw) == 0 {
			continue
		}
		parsed := parser.ParseMessage(raw)
		// Count each email once, ever: the same-day window is re-fetched on
		// every pass, so counting fetches would inflate the counter ~260x/day.
		if isNew, err := d.MarkScanned(parsed.MessageID); err != nil {
			slog.Warn("poll: scan dedupe failed", "uid", uid, "err", err)
		} else if isNew {
			stats.EmailsScanned++
		}

		// AI-first: the model is the first and only opinion on what this
		// email contains — one call per email, memoized per Message-ID for
		// the process lifetime so re-deliveries never re-analyze. The regex
		// path survives only as the fallback for when the model endpoint is
		// unreachable (or unconfigured).
		var analysis *llm.EmailAnalysis
		if p.llm != nil && !p.aiDone[parsed.MessageID] {
			aiBody := parsed.BodyText
			if parsed.BodyHTML != "" && parsed.BodyHTML != parsed.BodyText {
				aiBody = parsed.BodyText + "\n" + parsed.BodyHTML
			}
			analysis = p.llm.AnalyzeEmail(context.Background(),
				parsed.Subject, aiBody, parsed.Links)
			if analysis != nil {
				p.aiDone[parsed.MessageID] = true
				stats.Analyzed++
				slog.Info("poll: ai", "subject", parsed.Subject,
					"shipping", analysis.Shipping, "order", analysis.Order,
					"carrier", analysis.Carrier, "tn", analysis.TrackingNumber,
					"title", analysis.Title, "status", analysis.Status)
			}
		}

		if analysis != nil {
			// The model verdict decides everything below.
			if analysis.Order {
				stats.OrderMails++
				_, created, err := d.UpsertOrder(analysisToOrderFact(parsed, analysis))
				if err != nil {
					slog.Warn("poll: order upsert failed", "uid", uid, "err", err)
				} else if created {
					stats.OrdersNew++
				}
			}
			if !analysis.Shipping {
				stats.Skipped++
				continue
			}
			// Thin hallucination guard: the number must fit the claimed
			// carrier's shapes before it can create a tracking row.
			if !carriers.PlausibleTN(analysis.Carrier, analysis.TrackingNumber) {
				stats.Skipped++
				slog.Warn("poll: implausible tracking number rejected",
					"subject", parsed.Subject, "carrier", analysis.Carrier,
					"tn", analysis.TrackingNumber)
				continue
			}
			facts := analysisToFact(parsed, analysis)
			_, created, err := d.RecordEmail(toDBFact(facts), acc.ProfileID)
			if err != nil {
				slog.Warn("poll: record failed", "uid", uid, "err", err)
				continue
			}
			if created {
				stats.NewShipments++
			} else {
				stats.Updated++
			}
			continue
		}

		// Fallback: model unreachable/unconfigured — deterministic path.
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
		if !parser.LooksLikeShipping(facts) {
			stats.Skipped++
			// Surface why mail is dropped so near-misses stay visible.
			slog.Info("poll: skipped",
				"from", facts.Sender, "subject", facts.Subject,
				"carrier", facts.Carrier, "tn", facts.TrackingNumber,
				"status", facts.Status)
			continue
		}
		_, created, err := d.RecordEmail(toDBFact(facts), acc.ProfileID)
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
	if err := d.SetSyncState(acc.Key, map[string]any{
		"last_sync_date":  time.Now().UTC().Format("2006-01-02"),
		"last_poll_at":    db.UTCNowISO(),
		"last_poll_error": nil,
	}); err != nil {
		slog.Warn("poll: sync state update failed", "account", acc.Key, "err", err)
	}
	if err := d.BumpScanCounts(acc.Key, stats.EmailsScanned, stats.NewShipments); err != nil {
		slog.Warn("poll: scan count bump failed", "account", acc.Key, "err", err)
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

func (p *Poller) recordError(key, msg string) {
	slog.Error("poll failed", "account", key, "err", msg)
	_ = p.db.SetSyncState(key, map[string]any{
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

// analysisToFact maps a model verdict onto the shipment fact shape the
// storage layer already speaks.
func analysisToFact(p parser.Parsed, a *llm.EmailAnalysis) parser.Fact {
	f := parser.Fact{
		MessageID:      p.MessageID,
		Sender:         p.Sender,
		SenderEmail:    p.SenderEmail,
		Subject:        p.Subject,
		EmailDate:      p.DateISO,
		Carrier:        a.Carrier,
		CarrierLabel:   carriers.LabelFor(a.Carrier),
		TrackingNumber: a.TrackingNumber,
		Status:         a.Status,
		OrderRef:       a.OrderRef,
		ItemSummary:    a.Title,
		ETA:            a.ETA,
	}
	if f.Carrier == "" {
		f.Carrier = "unknown"
	}
	return f
}

// analysisToOrderFact maps a model verdict onto the order fact shape.
func analysisToOrderFact(p parser.Parsed, a *llm.EmailAnalysis) db.OrderFact {
	of := db.OrderFact{
		Retailer:     a.Retailer,
		OrderRef:     a.OrderRef,
		Status:       a.Status,
		MessageID:    p.MessageID,
		EmailDate:    p.DateISO,
		SenderDomain: senderDomainOf(p.SenderEmail),
	}
	if a.Title != "" {
		of.Items = []string{a.Title}
	}
	if a.TrackingNumber != "" {
		of.TrackingNumbers = []string{a.TrackingNumber}
	}
	return of
}

func senderDomainOf(senderEmail string) string {
	addr := strings.ToLower(strings.TrimSpace(senderEmail))
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return ""
	}
	return strings.TrimRight(addr[at+1:], "> ")
}

// BackfillOrders re-scans every configured mailbox from the given date
// and extracts ORDERS ONLY (no shipment recording, no sync-state writes).
// Used to seed the orders table once — the regular poll's checkpoint means
// later passes only see same-day mail. Read-only: BODY.PEEK[] never flips
// \Seen.
func (p *Poller) BackfillOrders(since time.Time) Stats {
	var total Stats
	for _, acc := range p.accounts() {
		st := p.backfillAccount(acc, since)
		total.EmailsScanned += st.EmailsScanned
		total.OrderMails += st.OrderMails
		total.OrdersNew += st.OrdersNew
		total.Updated += st.Updated
		if st.Err != "" && total.Err == "" {
			total.Err = fmt.Sprintf("%s (%s): %s", acc.User, acc.Host, st.Err)
		}
	}
	return total
}

func (p *Poller) backfillAccount(acc Account, since time.Time) Stats {
	stats := Stats{}
	d := p.db

	c, err := client.DialTLS(fmt.Sprintf("%s:%d", acc.Host, acc.Port),
		&tls.Config{ServerName: acc.Host})
	if err != nil {
		stats.Err = fmt.Sprintf("dial: %v", err)
		return stats
	}
	defer func() { _ = c.Logout() }()

	if err := c.Login(acc.User, acc.Pass); err != nil {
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
	slog.Info("backfill-orders: candidate uids", "account", acc.Key, "count", len(uids),
		"since", since.Format("2006-01-02"))

	for _, uid := range uids {
		raw, err := p.fetchRaw(c, uid)
		if err != nil || len(raw) == 0 {
			continue
		}
		parsed := parser.ParseMessage(raw)
		if isNew, err := d.MarkScanned(parsed.MessageID); err != nil {
			slog.Warn("backfill-orders: scan dedupe failed", "err", err)
		} else if isNew {
			stats.EmailsScanned++
		}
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
