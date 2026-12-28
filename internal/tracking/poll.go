// The tracking pass: one round over every eligible shipment.
package tracking

import (
	"context"
	"log/slog"
	"sort"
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
// applies the model's status classification in either direction. One bad
// provider never kills the pass; per-number failures are logged and skipped.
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

// refineStatus decides a shipment's current ladder status and ETA. The
// model is the only authority: it sees the newest-first scans and the page
// detail and answers the whole question. When the model is unavailable the
// status does not move — a stale correct status beats a keyword guess.
func refineStatus(res TrackingResult, llmClient *llm.Client, item db.TrackingCandidate) TrackingResult {
	res.Status = ""
	if llmClient == nil || (len(res.Events) == 0 && res.Detail == "") {
		return res
	}
	lctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	status, eta := llmClient.ClassifyTracking(lctx, item.Carrier, res.Detail, scanLines(res.Events))
	res.Status = status
	if eta != "" {
		res.ETA = eta
	}
	return res
}

// scanLines renders events newest-first as "Stage · Description · Location
// (At)" lines for the model, dropping rows with nothing to say.
func scanLines(events []db.TrackingEventIn) []string {
	sorted := make([]db.TrackingEventIn, len(events))
	copy(sorted, events)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At > sorted[j].At })
	var out []string
	for _, ev := range sorted {
		parts := make([]string, 0, 3)
		for _, p := range []string{ev.Stage, ev.Description, ev.Location} {
			if t := strings.TrimSpace(p); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			out = append(out, strings.Join(parts, " · ")+" ("+ev.At+")")
		}
		if len(out) >= 12 {
			break
		}
	}
	return out
}
