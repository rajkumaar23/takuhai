// Command takuhai: self-hosted delivery tracker.
//
// Subcommands: serve (default — server + IMAP/tracking worker), ingest
// (backfill from .eml files), status (print db + sync state).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/mailbox"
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
	case "status":
		status(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (serve|ingest|status)\n", cmd)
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

	if !cfg.IMAPConfigured() {
		slog.Warn("IMAP not configured (IMAP_HOST/IMAP_USER/IMAP_PASS unset) — " +
			"UI will serve but no ingestion will happen")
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
	hasProviders := len(tracking.ProvidersFor(cfg)) > 0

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
			if cfg.IMAPConfigured() &&
				(triggered || now.Sub(lastPoll) >= time.Duration(cfg.PollMinutes)*time.Minute) {
				stats := poller.PollOnce()
				lastPoll = time.Now()
				if stats.Err != "" {
					slog.Warn("poll error", "err", stats.Err)
				} else {
					slog.Info("poll", "scanned", stats.EmailsScanned, "new", stats.NewShipments,
						"updated", stats.Updated, "skipped", stats.Skipped)
				}
			}
			if hasProviders && cfg.TrackEnabled &&
				now.Sub(lastTrack) >= time.Duration(cfg.TrackPollMinutes)*time.Minute {
				tstats := tracking.PollTracking(d, cfg)
				lastTrack = time.Now()
				if tstats.Checked > 0 {
					slog.Info("tracking", "checked", tstats.Checked,
						"updated", tstats.Updated, "errors", tstats.Errors)
				}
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
	var totalNew, totalUpd int
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Printf("ERR   %s: %v\n", path, err)
			continue
		}
		facts := parser.ExtractFacts(parser.ParseMessage(raw))
		if !parser.LooksLikeShipping(facts) {
			fmt.Printf("SKIP  %s  (not a shipping email)\n", path)
			continue
		}
		if dryRun {
			fmt.Printf("DRY   %s  %s %s status=%s eta=%s\n", path,
				facts.Carrier, facts.TrackingNumber, facts.Status, facts.ETA)
			continue
		}
		sid, created, err := d.RecordEmail(toDBFact(facts))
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
		fmt.Printf("done: %d new, %d updated\n", totalNew, totalUpd)
	}
}

// status prints the config, sync state, and shipment counts.
func status(cfg *config.Config) {
	d := openDB(cfg)
	defer d.Close()
	state, _ := d.GetSyncState("default")
	fmt.Printf("config: %+v\n", cfg.SafeDict())
	if state.LastSyncDate == nil {
		fmt.Println("sync: (never polled)")
	} else {
		fmt.Printf("sync: last_sync=%s last_poll=%s err=%v scanned=%d found=%d\n",
			deref(state.LastSyncDate), deref(state.LastPollAt), deref(state.LastPollError),
			state.EmailsScanned, state.ShipmentsFound)
	}
	shipments, _ := d.ListShipments()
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
		Carrier:        f.Carrier,
		CarrierLabel:   f.CarrierLabel,
		TrackingNumber: f.TrackingNumber,
		Status:         f.Status,
		OrderRef:       f.OrderRef,
		ItemSummary:    f.ItemSummary,
		ETA:            f.ETA,
		EmailDate:      f.EmailDate,
		Subject:        f.Subject,
	}
}
