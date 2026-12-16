// The tracking pass: one round over every eligible shipment.
package tracking

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/llm"
)

// PollStats counts one tracking pass.
type PollStats struct {
	Checked int
	Updated int
	Errors  int
}

// PollTracking runs one tracking pass over every eligible shipment and
// applies forward-only status updates. One bad provider never kills the
// pass; per-number failures are logged and skipped.
//
// providers is supplied by the caller (not built here) so the SAME provider
// instances — and the CDP providers' cached tracker tab — survive across
// passes. Rebuilding them every pass would reset the cached tab id and open
// a fresh browser tab on every cycle.
func PollTracking(d *db.DB, cfg *config.Config, providers map[string]Provider) PollStats {
	stats := PollStats{}
	if len(providers) == 0 {
		return stats
	}
	var llmClient *llm.Client
	if cfg.LLMConfigured() {
		llmClient = llm.New(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey)
	}
	rows, err := d.TrackingCandidates(cfg.ArchiveHours)
	if err != nil {
		slog.Warn("tracking candidates query failed", "err", err)
		return stats
	}
	byCarrier := map[string][]db.TrackingCandidate{}
	for _, r := range rows {
		byCarrier[r.Carrier] = append(byCarrier[r.Carrier], r)
	}
	for carrier, prov := range providers {
		items := byCarrier[carrier]
		if len(items) == 0 {
			continue
		}
		tns := make([]string, 0, len(items))
		for _, it := range items {
			tns = append(tns, it.TrackingNumber)
		}
		results, err := prov.Fetch(tns)
		if err != nil {
			stats.Errors++
			slog.Warn("tracking provider failed", "carrier", carrier, "err", err)
			continue
		}
		for _, item := range items {
			res, ok := results[item.TrackingNumber]
			if !ok {
				continue
			}
			stats.Checked++
			res = refineStatus(res, llmClient, item)
			changed, err := d.ApplyTracking(item.ID, res, item.Status)
			if err != nil {
				slog.Warn("apply tracking failed", "tn", item.TrackingNumber, "err", err)
				continue
			}
			if changed {
				stats.Updated++
			}
		}
	}
	return stats
}

// refineStatus strengthens a provider result with the freshly parsed scan
// history before it is applied. The status ladder is forward-only, so the
// most advanced recognized scan wins; when no keyword recognizes anything,
// the LLM (when configured) classifies the tracking text. Deterministic
// keywords first — the ladder must stay predictable — with AI filling gaps.
func refineStatus(res TrackingResult, llmClient *llm.Client, item db.TrackingCandidate) TrackingResult {
	best, bestRank := res.Status, db.StatusRank(res.Status)
	for _, ev := range res.Events {
		if ev.Stage == "" && ev.Description == "" {
			continue
		}
		if s := MapStatusText(ev.Stage, ev.Description); s != "" {
			if r := db.StatusRank(s); r > bestRank {
				best, bestRank = s, r
			}
		}
	}
	if best == "" && llmClient != nil && (len(res.Events) > 0 || res.Detail != "") {
		lctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		scans := make([]string, 0, len(res.Events))
		for _, ev := range res.Events {
			parts := make([]string, 0, 3)
			for _, p := range []string{ev.Stage, ev.Description, ev.Location} {
				if t := strings.TrimSpace(p); t != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				scans = append(scans, strings.Join(parts, " · ")+" ("+ev.At+")")
			}
		}
		if s := llmClient.ClassifyStatus(lctx, item.Carrier, res.Detail, scans); s != "" {
			slog.Info("tracking: LLM classified status",
				"tn", item.TrackingNumber, "status", s)
			best = s
		}
	}
	res.Status = best
	return res
}
