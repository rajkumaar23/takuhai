// Amazon Logistics provider: tracks Amazon's own-courier parcels (TBA…
// numbers) through the user's signed-in browser over CDP.
//
// Amazon's per-package tracker (progress-tracker) is login-only and keyed by
// an internal shipmentId Takuhai does not store, so the reliable path is the
// detour through the order-details page: it is reachable from the order number
// the shipment already carries (order_ref) and lists a "Track package" link
// for every parcel in the order. Each link opens that parcel's tracker, where
// status, ETA and the TBA id are read off the page.
package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/cdp"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
)

type amazonProvider struct {
	cfg    *config.Config
	cdpURL string
	d      *db.DB
	tab    *cdpProvider // persistent tab + CDP session helpers (focus-safe)
}

func newAmazonProvider(cfg *config.Config, d *db.DB) *amazonProvider {
	return &amazonProvider{
		cfg:    cfg,
		cdpURL: strings.TrimRight(cfg.BraveCDPURL, "/"),
		d:      d,
		tab:    newCDPProvider(cfg, amazonTabProfile(), d),
	}
}

// amazonTabProfile exists only so the shared CDP tab machinery (persistent tab
// id, adoption by URL) can be reused; the generic single-URL flow it describes
// is never invoked because amazonProvider drives its own two-step flow.
func amazonTabProfile() carrierProfile {
	return carrierProfile{
		name:         "amazon",
		tabURLBase:   "amazon.com",
		trackURL:     func(string) string { return "" },
		rendered:     func(string) bool { return false },
		failed:       func(string, string) bool { return false },
		summary:      func(string) (pageSummary, bool) { return pageSummary{}, false },
		detailsJS:    "",
		historyReady: func(string) bool { return false },
		history:      func(string) []db.TrackingEventIn { return nil },
	}
}

func (p *amazonProvider) Name() string { return "amazon" }

func (p *amazonProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	if !p.tab.available() {
		slog.Info("cdp browser: none reachable — amazon skipped this cycle")
		return out, nil
	}
	for _, tba := range filterNums(numbers, 0) {
		res, err := p.fetchParcel(tba)
		if err != nil {
			slog.Warn("amazon track failed", "tn", tba, "err", err)
			continue
		}
		out[tba] = res
		time.Sleep(3 * time.Second) // be polite between parcels
	}
	return out, nil
}

const (
	amazonOrderDetailsBase = "https://www.amazon.com/gp/your-account/order-details/?orderId="
	// Lists every "Track package" link (the parcel trackers) on order-details.
	amazonTrackLinksJS = `JSON.stringify([...document.querySelectorAll('a')]
		.filter(a => /track package/i.test(a.textContent || '') && /progress-tracker/i.test(a.href))
		.map(a => a.href))`
	amazonTrackerTextJS = `(document.body.innerText || '')`
)

// fetchParcel tracks one Amazon Logistics parcel (TBA number): look up the
// order it belongs to, walk the order's parcel trackers, and keep the one
// whose "Tracking ID" matches.
func (p *amazonProvider) fetchParcel(tba string) (TrackingResult, error) {
	orderID := ""
	if p.d != nil {
		var err error
		if orderID, err = p.d.ShipmentOrderRef(tba); err != nil {
			return TrackingResult{}, err
		}
	}
	if orderID == "" {
		return TrackingResult{}, fmt.Errorf("amazon: no order number stored for %s", tba)
	}

	ctx := context.Background()
	tab, err := p.tab.getTab(ctx)
	if err != nil {
		return TrackingResult{}, err
	}
	sess, err := cdp.NewSession(ctx, mStr(tab, "webSocketDebuggerUrl"))
	if err != nil {
		return TrackingResult{}, fmt.Errorf("cdp session: %w", err)
	}
	defer sess.Close() // the tab stays open for the next fetch

	// Step 1 — order-details: list this order's parcel trackers. The page is
	// an SPA that renders the Track-package links asynchronously, so poll
	// until they appear instead of reading the DOM the instant we navigate.
	if err := p.navigate(sess, amazonOrderDetailsBase+orderID); err != nil {
		return TrackingResult{}, err
	}
	var trackURLs []string
	for i := 0; i < 8; i++ { // up to ~24s for the SPA to render its links
		time.Sleep(3 * time.Second)
		trackURLs = p.evalTrackLinks(sess)
		if len(trackURLs) > 0 {
			break
		}
	}
	if len(trackURLs) == 0 {
		return TrackingResult{}, fmt.Errorf("amazon: no parcel trackers for order %s", orderID)
	}

	// Step 2 — open each parcel tracker and keep the one whose "Tracking ID"
	// matches. A single-parcel order has exactly one; a multi-parcel order is
	// disambiguated by the TBA printed on the tracker.
	var fallback TrackingResult
	var haveFallback bool
	for _, u := range trackURLs {
		if err := p.navigate(sess, u); err != nil {
			continue
		}
		var txt string
		var res TrackingResult
		var ok bool
		for i := 0; i < 8; i++ { // up to ~24s for the tracker to render
			time.Sleep(3 * time.Second)
			txt = p.evalText(sess)
			if res, ok = parseAmazonTracker(txt); ok {
				break
			}
		}
		if !ok {
			continue
		}
		if strings.Contains(txt, tba) {
			return res, nil
		}
		if !haveFallback {
			fallback, haveFallback = res, true
		}
	}
	if haveFallback {
		return fallback, nil
	}
	return TrackingResult{}, fmt.Errorf("amazon: tracker did not render for %s", tba)
}

func (p *amazonProvider) navigate(sess *cdp.Session, url string) error {
	nctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := sess.Command(nctx, "Page.navigate", map[string]any{"url": url})
	return err
}

func (p *amazonProvider) evalTrackLinks(sess *cdp.Session) []string {
	ectx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw := fmt.Sprint(mustEval(sess, ectx, amazonTrackLinksJS))
	var urls []string
	if json.Unmarshal([]byte(raw), &urls) != nil {
		return nil
	}
	return urls
}

func (p *amazonProvider) evalText(sess *cdp.Session) string {
	ectx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return fmt.Sprint(mustEval(sess, ectx, amazonTrackerTextJS))
}

// parseAmazonTracker reads a progress-tracker page. It leads with the ETA
// ("Arriving …"), then the current status, then the stage timeline, and prints
// the carrier and the TBA tracking id. Returns ok=false when the page carries
// none of those (still rendering, or a redirect).
func parseAmazonTracker(txt string) (TrackingResult, bool) {
	var etaText, statusText, trackingID string
	lines := strings.Split(txt, "\n")
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if etaText == "" && strings.HasPrefix(low, "arriving ") {
			etaText = strings.TrimSpace(t[len("arriving "):])
			for j := i + 1; j < len(lines); j++ { // the status heading follows the ETA
				if s := strings.TrimSpace(lines[j]); s != "" {
					statusText = s
					break
				}
			}
		}
		if trackingID == "" && strings.HasPrefix(low, "tracking id:") {
			trackingID = strings.TrimSpace(t[len("tracking id:"):])
		}
	}
	if etaText == "" && statusText == "" && trackingID == "" {
		return TrackingResult{}, false
	}
	detail := statusText
	if etaText != "" {
		detail = "Arriving " + etaText
		if statusText != "" {
			detail += " · " + statusText
		}
	}
	return TrackingResult{
		Status: MapStatusText(statusText, detail),
		Detail: detail,
		ETA:    amazonETAToISO(etaText),
	}, true
}

// amazonETAToISO converts the tracker's "Arriving …" phrasing to YYYY-MM-DD:
// "today", "tomorrow", a bare weekday, or an explicit date. "" when unclear.
func amazonETAToISO(s string) string {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "."))
	if s == "" {
		return ""
	}
	now := time.Now()
	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, "today"):
		return now.Format("2006-01-02")
	case strings.HasPrefix(low, "tomorrow"):
		return now.AddDate(0, 0, 1).Format("2006-01-02")
	}
	weekdays := map[string]time.Weekday{
		"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday,
		"wednesday": time.Wednesday, "thursday": time.Thursday,
		"friday": time.Friday, "saturday": time.Saturday,
	}
	for name, wd := range weekdays {
		if strings.HasPrefix(low, name) {
			for d := 0; d < 7; d++ {
				if cand := now.AddDate(0, 0, d); cand.Weekday() == wd {
					return cand.Format("2006-01-02")
				}
			}
		}
	}
	for _, layout := range []string{"January 2, 2006", "January 2", "Jan 2, 2006", "Jan 2"} {
		if t, err := time.Parse(layout, s); err == nil {
			if t.Year() == 0 { // no year in the text — assume the current year
				t = time.Date(now.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
			}
			return t.Format("2006-01-02")
		}
	}
	return ""
}
