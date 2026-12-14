// The tracking pass: one round over every eligible shipment.
package tracking

import (
	"log/slog"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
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
func PollTracking(d *db.DB, cfg *config.Config) PollStats {
	stats := PollStats{}
	providers := ProvidersFor(cfg)
	if len(providers) == 0 {
		return stats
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
