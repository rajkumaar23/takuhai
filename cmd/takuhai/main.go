// Command takuhai: self-hosted delivery tracker.
//
// Subcommands: serve (default — server + IMAP/tracking worker), ingest
// (backfill from .eml files), backfill-orders (seed the orders table from
// a mailbox window), status (print db + sync state).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/llm"
	"github.com/rajkumaar23/takuhai/internal/mailbox"
	"github.com/rajkumaar23/takuhai/internal/orders"
	"github.com/rajkumaar23/takuhai/internal/parser"
	"github.com/rajkumaar23/takuhai/internal/server"
	"github.com/rajkumaar23/takuhai/internal/tracking"
)

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}
	cfg := config.Load()

	switch cmd {
	case "serve":
		serve(cfg)
	case "ingest":
		ingest(cfg, args)
	case "backfill-orders":
		backfillOrders(cfg, args)
	case "status":
		status(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (serve|ingest|backfill-orders|status)\n", cmd)
		os.Exit(2)
	}
}

func openDB(cfg *config.Config) *db.DB {
	_ = os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755)
	d, err := db.Open(cfg.DBPath)
	if err != nil {
		slog.Error("open database", "err", err)
		os.Exit(1)
	}
	d.SetMailKey(cfg.MailKey)
	return d
}

func webDir() string {
	if v := os.Getenv("TAKUHAI_WEB_DIR"); v != "" {
		return v
	}
	return "web" // staged at /app/web in the image; repo-root web/ locally
}

// serve runs the HTTP server plus the background worker (IMAP polling,
// carrier tracking, archive sweep) with graceful shutdown.
func serve(cfg *config.Config) {
	// Fail fast on an ambiguous LLM setup: when the model is unset, the
	// endpoint must expose exactly one model (auto-selected); zero, many,
	// or an unreachable endpoint is a loud boot failure, not a silently
	// regex-only tracker. Explicit model => no check at all.
	m, err := llm.ResolveIfNeeded(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey)
	if err != nil {
		slog.Error("takuhai: LLM startup check failed", "err", err)
		os.Exit(1)
	}
	if m != "" && m != cfg.LLMModel {
		slog.Info("llm: auto-selected the endpoint's only model", "model", m)
	}
	cfg.LLMModel = m

	// Mail-key gate (LLM-gate style): a malformed key is a fatal boot
	// error; an absent key disables mailbox features loudly rather than
	// ever storing a credential in the clear.
	if cfg.MailKeyError != "" {
		slog.Error("takuhai: mail key check failed", "err", cfg.MailKeyError)
		os.Exit(1)
	}
	if !cfg.MailKeyConfigured() {
		slog.Warn("TAKUHAI_SECRET_KEY unset — mailbox ingestion and mailbox setup are " +
			"disabled; set it (32 random bytes, hex or base64) in the takuhai-secrets Secret")
	}

	d := openDB(cfg)
	defer d.Close()

	pollTrigger := make(chan struct{}, 1)
	srv := server.New(cfg, d, webDir(), pollTrigger)

	httpSrv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	workerStop := make(chan struct{})
	go worker(cfg, d, mailbox.New(cfg, d), pollTrigger, workerStop)

	// One-shot orders seed: the orders feature is new, and the regular
	// poll only sees same-day mail (its checkpoint). When the orders table
	// is empty, re-scan the whole lookback window in the background so the
	// first reconcile has history to work with. Idempotent — skipped once
	// any order exists.
	if d.HasProfileMailAccounts() {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("orders seed error", "panic", r)
				}
			}()
			n, err := d.CountOrders()
			if err != nil || n > 0 {
				return
			}
			slog.Info("orders: table empty — seeding from mailbox window",
				"days", cfg.LookbackDays)
			since := time.Now().UTC().AddDate(0, 0, -cfg.LookbackDays)
			stats := mailbox.New(cfg, d).BackfillOrders(since)
			if stats.Err != "" {
				slog.Warn("orders: seed failed", "err", stats.Err)
				return
			}
			slog.Info("orders: seed done", "scanned", stats.EmailsScanned,
				"order_mails", stats.OrderMails, "orders", stats.OrdersNew)
		}()
	}

	if !d.HasProfileMailAccounts() {
		slog.Warn("no usable mailboxes (none configured, or TAKUHAI_SECRET_KEY " +
			"missing) — UI will serve but no ingestion will happen")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		slog.Info("shutting down")
		close(workerStop)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	slog.Info("takuhai serving", "addr", httpSrv.Addr, "db", cfg.DBPath)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}

// worker is the background loop: IMAP polling on its cadence (or when
// triggered), carrier tracking on its own cadence, and an archive sweep
// every tick. It never dies — panics are recovered per iteration.
func worker(cfg *config.Config, d *db.DB, poller *mailbox.Poller,
	pollTrigger <-chan struct{}, stop <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var lastPoll, lastTrack time.Time
	// Build providers ONCE and reuse them across passes so the CDP providers
	// keep their cached tracker tab (rebuilding per pass reopens a tab each
	// time — the focus-steal this avoids).
	providers := tracking.ProvidersFor(cfg, d)
	hasProviders := len(providers) > 0
	// AliExpress is order-keyed — its tracking number only exists on the
	// login-only tracking page — so it gets its own sweep instead of a
	// shipment-keyed provider. Built once to keep its persistent CDP tab.
	aeSweeper := tracking.NewAliExpressSweeper(cfg, d)

	for {
		triggered := false
		select {
		case <-stop:
			return
		case <-ticker.C:
		case <-pollTrigger:
			triggered = true
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("worker loop error", "panic", r)
				}
			}()
			now := time.Now()
			if d.HasProfileMailAccounts() &&
				(triggered || now.Sub(lastPoll) >= time.Duration(cfg.PollMinutes)*time.Minute) {
				stats := poller.PollOnce()
				lastPoll = time.Now()
				if stats.Err != "" {
					slog.Warn("poll error", "err", stats.Err)
				} else {
					slog.Info("poll", "scanned", stats.EmailsScanned,
						"analyzed", stats.Analyzed, "new", stats.NewShipments,
						"updated", stats.Updated, "skipped", stats.Skipped,
						"order_mails", stats.OrderMails, "orders_new", stats.OrdersNew)
					// Keep shipment→order links fresh; the UI no longer
					// triggers reconcile itself. Findings are computed but
					// no longer surfaced — links are the useful output.
					if _, rErr := orders.Reconcile(d); rErr != nil {
						slog.Warn("reconcile failed", "err", rErr)
					}
				}
			}
			trackDue := cfg.TrackEnabled &&
				now.Sub(lastTrack) >= time.Duration(cfg.TrackPollMinutes)*time.Minute
			if trackDue {
				if hasProviders {
					tstats := tracking.PollTracking(d, cfg, providers)
					if tstats.Checked > 0 {
						slog.Info("tracking", "checked", tstats.Checked,
							"updated", tstats.Updated, "errors", tstats.Errors)
					}
				}
				if cfg.BraveCDPURL != "" {
					astats := aeSweeper.Sweep(d)
					if astats.Checked > 0 || astats.Created > 0 || astats.Errors > 0 {
						slog.Info("aliexpress sweep", "checked", astats.Checked,
							"created", astats.Created, "updated", astats.Updated,
							"errors", astats.Errors)
					}
				}
				lastTrack = time.Now()
			}
			if n, err := d.ArchiveDue(cfg.ArchiveHours); err == nil && n > 0 {
				slog.Info("archived deliveries", "count", n, "hours", cfg.ArchiveHours)
			}
		}()
	}
}

// ingest backfills shipments from .eml files (dry-run optional).
func ingest(cfg *config.Config, args []string) {
	dryRun := false
	var paths []string
	for _, a := range args {
		if a == "--dry-run" {
			dryRun = true
		} else {
			paths = append(paths, a)
		}
	}
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "ingest: no .eml paths given")
		os.Exit(2)
	}
	d := openDB(cfg)
	defer d.Close()
	var totalNew, totalUpd, ordersNew, ordersMerged int
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Printf("ERR   %s: %v\n", path, err)
			continue
		}
		parsed := parser.ParseMessage(raw)
		// Orders ride along: .eml backfill seeds the orders table too.
		if o := orders.Extract(parsed); o != nil {
			if _, created, err := d.UpsertOrder(toOrderFact(o)); err == nil {
				if created {
					ordersNew++
				} else {
					ordersMerged++
				}
			}
		}
		facts := parser.ExtractFacts(parsed)
		if !parser.LooksLikeShipping(facts) {
			fmt.Printf("SKIP  %s  (not a shipping email)\n", path)
			continue
		}
		if dryRun {
			fmt.Printf("DRY   %s  %s %s status=%s eta=%s\n", path,
				facts.Carrier, facts.TrackingNumber, facts.Status, facts.ETA)
			continue
		}
		sid, created, err := d.RecordEmail(toDBFact(facts), 0)
		if err != nil {
			fmt.Printf("ERR   %s: %v\n", path, err)
			continue
		}
		if created {
			totalNew++
		} else {
			totalUpd++
		}
		verb := "UPD"
		if created {
			verb = "NEW"
		}
		fmt.Printf("%s  %s  -> shipment #%d  %s %s status=%s\n", verb, path, sid,
			facts.Carrier, facts.TrackingNumber, facts.Status)
	}
	if !dryRun {
		fmt.Printf("done: %d new, %d updated; orders: %d new, %d merged\n",
			totalNew, totalUpd, ordersNew, ordersMerged)
	}
}

// backfillOrders seeds the orders table from a mailbox window
// (read-only IMAP scan; orders only, no shipments, no sync-state writes).
// Usage: takuhai backfill-orders [--days N]
func backfillOrders(cfg *config.Config, args []string) {
	days := cfg.LookbackDays
	for i := 0; i < len(args); i++ {
		if args[i] == "--days" && i+1 < len(args) {
			if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 {
				days = n
				i++
			}
		}
	}
	d := openDB(cfg)
	defer d.Close()
	if !d.HasProfileMailAccounts() {
		fmt.Fprintln(os.Stderr, "backfill-orders: no usable mailbox (check profile mailboxes + TAKUHAI_SECRET_KEY)")
		os.Exit(2)
	}
	since := time.Now().UTC().AddDate(0, 0, -days)
	stats := mailbox.New(cfg, d).BackfillOrders(since)
	if stats.Err != "" {
		fmt.Fprintf(os.Stderr, "backfill-orders: %v\n", stats.Err)
		os.Exit(1)
	}
	fmt.Printf("scanned %d emails — %d order mails, %d new orders, %d merged\n",
		stats.EmailsScanned, stats.OrderMails, stats.OrdersNew, stats.Updated)
}

// status prints the config, sync state, and shipment counts.
func status(cfg *config.Config) {
	d := openDB(cfg)
	defer d.Close()
	fmt.Printf("config: %+v\n", cfg.SafeDict())
	accounts, err := d.ProfileMailAccounts()
	if err != nil {
		fmt.Printf("mailboxes: %v\n", err)
	}
	if len(accounts) == 0 {
		fmt.Println("sync: (no usable mailboxes)")
	}
	for _, a := range accounts {
		state, _ := d.GetSyncState(fmt.Sprintf("profile:%d", a.ProfileID))
		if state.LastSyncDate == nil {
			fmt.Printf("sync profile:%d (%s): (never polled)\n", a.ProfileID, a.User)
			continue
		}
		fmt.Printf("sync profile:%d (%s): last_sync=%s last_poll=%s err=%v scanned=%d found=%d\n",
			a.ProfileID, a.User, deref(state.LastSyncDate), deref(state.LastPollAt),
			deref(state.LastPollError), state.EmailsScanned, state.ShipmentsFound)
	}
	shipments, _ := d.ListShipments(0)
	counts := map[string]int{}
	for _, s := range shipments {
		counts[s.Status]++
	}
	fmt.Printf("shipments: %v\n", counts)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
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
