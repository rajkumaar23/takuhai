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
		llmClient = llm.New(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey, cfg.LLMDeadline)
	}
	rows, err := d.TrackingCandidates(cfg.ArchiveHours)
	if err != nil {
		slog.Warn("tracking candidates query failed", "err", err)
		return stats
	}
	// Household profiles may each point at their own CDP browser (their own
	// signed-in Amazon/AliExpress session); map profile -> endpoint so the
	// pass can route each shipment through its owner's browser.
	browsers := map[int64]string{}
	if ps, err := d.ListProfiles(); err == nil {
		for _, p := range ps {
			if p.CDPURL != nil && *p.CDPURL != "" {
				browsers[p.ID] = *p.CDPURL
			}
		}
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
		results, failed := fetchByProfile(prov, items, browsers)
		if failed {
			stats.Errors++
			slog.Warn("tracking provider failed", "carrier", carrier)
			continue
		}
		for _, item := range items {
			res, ok := results[item.TrackingNumber]
			if !ok {
				continue
			}
			stats.Checked++
			res = refineStatus(res, llmClient, item, cfg.LLMDeadline)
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

// fetchByProfile runs one carrier's batch. API providers get one batch as
// before; browser providers are split per household profile so each member's
// shipments are tracked from their own signed-in browser (their profiles'
// cdp_url; "" falls back to the global endpoint). Returns the merged results
// and whether every batch errored (a partial success still applies).
func fetchByProfile(prov Provider, items []db.TrackingCandidate,
	browsers map[int64]string) (map[string]TrackingResult, bool) {
	results := map[string]TrackingResult{}
	bp, browserAware := prov.(BrowserProvider)
	if !browserAware {
		tns := make([]string, 0, len(items))
		for _, it := range items {
			tns = append(tns, it.TrackingNumber)
		}
		r, err := prov.Fetch(tns)
		if err != nil {
			slog.Warn("tracking provider batch failed", "provider", prov.Name(), "err", err)
			return nil, true
		}
		return r, false
	}
	var order []int64
	byProfile := map[int64][]string{}
	for _, it := range items {
		if _, seen := byProfile[it.ProfileID]; !seen {
			order = append(order, it.ProfileID)
		}
		byProfile[it.ProfileID] = append(byProfile[it.ProfileID], it.TrackingNumber)
	}
	okBatches := 0
	for _, pid := range order {
		r, err := bp.FetchInBrowser(byProfile[pid], browsers[pid], pid)
		if err != nil {
			slog.Warn("tracking browser batch failed", "provider", prov.Name(),
				"profile", pid, "err", err)
			continue
		}
		okBatches++
		for tn, res := range r {
			results[tn] = res
		}
	}
	return results, okBatches == 0
}

// refineStatus decides a shipment's current ladder status and ETA. The
// model is the only authority: it sees the newest-first scans and the page
// detail and answers the whole question. When the model is unavailable the
// status does not move — a stale correct status beats a keyword guess.
// The classification budget is the caller's configured per-request LLM
// deadline, the same one the HTTP client enforces — a shorter local
// timeout would only cut off calls the client still permits.
func refineStatus(res TrackingResult, llmClient *llm.Client, item db.TrackingCandidate, deadline time.Duration) TrackingResult {
	res.Status = ""
	if llmClient == nil || (len(res.Events) == 0 && res.Detail == "") {
		return res
	}
	lctx, cancel := context.WithTimeout(context.Background(), deadline)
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
