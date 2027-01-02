// AliExpress order sweep: Amazon-style marketplace tracking, but order-keyed.
//
// AliExpress ship mails carry NO tracking number (only the order id), so the
// shipment pipeline never sees them — the orders module captures the order
// and this sweep closes the loop: for every active AliExpress order, walk the
// login-only tracking page (keyed by tradeOrderId) over the user's browser,
// read the Cainiao tracking number + status timeline + delivery window + item
// title, and upsert/apply the shipment. One order = one walk, regardless of
// how many TBAs the batch holds.
package tracking

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/cdp"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/llm"
)

const aliExpressTrackBase = "https://www.aliexpress.com/p/tracking/index.html?_login=yes&tradeOrderId="

// AliExpressStats counts one sweep.
type AliExpressStats struct {
	Checked int
	Created int
	Updated int
	Errors  int
}

type aliExpressSweeper struct {
	cfg *config.Config
	d   *db.DB
	tab *cdpProvider // persistent tab + CDP session helpers (focus-safe)
	lm  *llm.Client  // first-opinion status classifier (nil when AI off)
}

func NewAliExpressSweeper(cfg *config.Config, d *db.DB) *aliExpressSweeper {
	s := &aliExpressSweeper{
		cfg: cfg,
		d:   d,
		// The tab profile exists only so the shared CDP tab machinery (tab id
		// persistence, adoption by URL) is reused; the generic single-URL flow
		// is never invoked — the sweeper drives its own order-keyed flow.
		tab: newCDPProvider(cfg, aliExpressTabProfile(), d),
	}
	if cfg.LLMConfigured() {
		s.lm = llm.New(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey, cfg.LLMDeadline)
	}
	return s
}

func aliExpressTabProfile() carrierProfile {
	return carrierProfile{
		name:         "aliexpress",
		tabURLBase:   "aliexpress.com",
		trackURL:     func(string) string { return "" },
		rendered:     func(string) bool { return false },
		failed:       func(string, string) bool { return false },
		summary:      func(string) (pageSummary, bool) { return pageSummary{}, false },
		detailsJS:    "",
		historyReady: func(string) bool { return false },
		history:      func(string) []db.TrackingEventIn { return nil },
	}
}

// Sweep walks every active AliExpress order's tracking page and upserts its
// parcel. Orders are matched by sender domain (retailer label comes from the
// LLM and may be absent on the regex path). Polite: 3s between orders.
func (s *aliExpressSweeper) Sweep(d *db.DB) AliExpressStats {
	var stats AliExpressStats
	// Household profiles may each point at their own CDP browser (their own
	// signed-in AliExpress session); mail-fed orders are walked from the
	// default browser, manually added rows from their owner's browser.
	browsers := map[int64]string{}
	if ps, err := d.ListProfiles(); err == nil {
		for _, p := range ps {
			if p.CDPURL != nil && *p.CDPURL != "" {
				browsers[p.ID] = *p.CDPURL
			}
		}
	}
	swept := map[string]bool{}
	orders, err := d.ListOrders()
	if err != nil {
		slog.Warn("aliexpress: list orders failed", "err", err)
	} else {
		for _, o := range orders {
			if !isAliExpressOrder(o) || o.OrderRef == "" || !aliExpressActive(o.Status) {
				continue
			}
			parcel, err := s.fetchOrder(o.OrderRef, "")
			if err != nil {
				slog.Warn("aliexpress track failed", "order", o.OrderRef, "err", err)
				stats.Errors++
				continue
			}
			if parcel.TrackingNumber == "" {
				slog.Warn("aliexpress: page carried no tracking number",
					"order", o.OrderRef)
				continue
			}
			stats.Checked++
			swept[o.OrderRef] = true
			s.applyParcel(o.OrderRef, parcel, 0, &stats)
			time.Sleep(3 * time.Second)
		}
	}
	// Manually added rows (a member's own account — the order never entered
	// the mail-fed orders table) walk the same page from that member's browser.
	manual, err := d.ManualAliExpressShipments()
	if err != nil {
		slog.Warn("aliexpress: manual rows query failed", "err", err)
		return stats
	}
	for _, m := range manual {
		if swept[m.OrderRef] {
			continue // the order sweep already answered this order
		}
		parcel, err := s.fetchOrder(m.OrderRef, browsers[m.ProfileID])
		if err != nil {
			slog.Warn("aliexpress track failed", "order", m.OrderRef,
				"profile", m.ProfileID, "err", err)
			stats.Errors++
			continue
		}
		if parcel.TrackingNumber == "" {
			slog.Warn("aliexpress: page carried no tracking number",
				"order", m.OrderRef)
			continue
		}
		stats.Checked++
		s.applyParcel(m.OrderRef, parcel, m.ProfileID, &stats)
		time.Sleep(3 * time.Second)
	}
	return stats
}

func isAliExpressOrder(o db.Order) bool {
	return strings.Contains(strings.ToLower(o.SenderDomain), "aliexpress") ||
		strings.EqualFold(o.Retailer, "AliExpress")
}

// aliExpressActive reports whether an order's lifecycle signal still expects a
// parcel in flight. Delivered/canceled/refunded orders are left to the archive
// sweep; "confirmed" (not yet shipped) has no tracking page content yet.
func aliExpressActive(status string) bool {
	switch status {
	case "shipped", "in_transit", "out_for_delivery":
		return true
	}
	return false
}

// fetchOrder walks one order's tracking page. The SPA renders the tracking
// block asynchronously, so poll until a tracking number shows up.
func (s *aliExpressSweeper) fetchOrder(orderID, browser string) (aliExpressParcel, error) {
	ctx := context.Background()
	u := s.tab.resolve(browser)
	if !s.tab.available(u) {
		return aliExpressParcel{}, fmt.Errorf(
			"cdp browser: none reachable at %s — aliexpress skipped", u)
	}
	tab, err := s.tab.getTab(ctx, u)
	if err != nil {
		return aliExpressParcel{}, err
	}
	sess, err := cdp.NewSession(ctx, mStr(tab, "webSocketDebuggerUrl"))
	if err != nil {
		return aliExpressParcel{}, fmt.Errorf("cdp session: %w", err)
	}
	defer sess.Close() // the tab stays open for the next order

	nctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := sess.Command(nctx, "Page.navigate",
		map[string]any{"url": aliExpressTrackBase + orderID}); err != nil {
		return aliExpressParcel{}, err
	}
	var parcel aliExpressParcel
	var ok bool
	for i := 0; i < 8; i++ { // up to ~24s for the SPA to render
		time.Sleep(3 * time.Second)
		ectx, ecancel := context.WithTimeout(ctx, 10*time.Second)
		txt := fmt.Sprint(mustEval(sess, ectx, `(document.body.innerText || '')`))
		href := fmt.Sprint(mustEval(sess, ectx, `location.href`))
		ecancel()
		// Session expiry surfaces as a redirect to the login page — say so
		// loudly, it is NOT a parser failure and needs one human sign-in.
		low := strings.ToLower(href)
		if strings.Contains(low, "login.html") || strings.Contains(low, "ug-login-page") {
			return aliExpressParcel{}, fmt.Errorf(
				"aliexpress: browser session expired — sign in to AliExpress once in the Brave tracker tab (order %s)", orderID)
		}
		if parcel, ok = parseAliExpressTracker(txt); ok {
			return parcel, nil
		}
	}
	return aliExpressParcel{}, fmt.Errorf(
		"aliexpress: tracking page did not render for order %s", orderID)
}

// applyAliExpressParcel upserts the shipment for one walked parcel and
// applies the result. The tracking page is the trusted
// source for the number, so no PlausibleTN gate here — unlike the LLM-fed
// mail path. Status goes through refineStatus (LLM first, latest scan as
// hard guard, keywords as fallback) — the same arbiter the carrier pass uses.
func (s *aliExpressSweeper) applyParcel(orderRef string,
	parcel aliExpressParcel, profileID int64, stats *AliExpressStats) {
	d := s.d
	existing, err := d.ShipmentByTracking("aliexpress", parcel.TrackingNumber)
	if err != nil {
		slog.Warn("aliexpress: lookup failed", "tn", parcel.TrackingNumber, "err", err)
		stats.Errors++
		return
	}
	if existing == nil {
		// The embedded domestic label may already own the card (fed by
		// USPS mails/site); keep one card per parcel, two feeds into it.
		existing, err = d.ShipmentByAlias(parcel.TrackingNumber)
		if err != nil {
			slog.Warn("aliexpress: alias lookup failed", "tn", parcel.TrackingNumber, "err", err)
		}
		if existing != nil {
			slog.Info("aliexpress: applying parcel to alias row",
				"tn", parcel.TrackingNumber, "row", existing.ID,
				"row_tn", existing.TrackingNumber)
			if existing.OrderRef == nil || *existing.OrderRef == "" {
				if err := d.SetOrderRef(existing.ID, orderRef); err != nil {
					slog.Warn("aliexpress: order link failed", "row", existing.ID, "err", err)
				}
			}
		}
	}
	res := refineStatus(TrackingResult{
		Status: MapStatusText(parcel.Status, parcel.Detail),
		Detail: parcel.Detail,
		ETA:    parcel.ETA,
		Events: parcel.Events,
	}, s.lm, db.TrackingCandidate{
		Carrier:        "aliexpress",
		TrackingNumber: parcel.TrackingNumber,
	}, s.cfg.LLMDeadline)
	var sid int64
	var curStatus string
	if existing != nil {
		sid, curStatus = existing.ID, existing.Status
	} else {
		newID, msg, err := d.AddShipmentDiscovered("aliexpress",
			parcel.TrackingNumber, orderRef, parcel.ETA, profileID)
		if err != nil {
			slog.Warn("aliexpress: create failed", "tn", parcel.TrackingNumber, "err", err)
			stats.Errors++
			return
		}
		if msg != "" { // duplicate guard tripped (race) — re-lookup
			ex2, err := d.ShipmentByTracking("aliexpress", parcel.TrackingNumber)
			if err != nil {
				slog.Warn("aliexpress: re-lookup failed",
					"tn", parcel.TrackingNumber, "err", err)
				stats.Errors++
				return
			}
			if ex2 == nil {
				// The guard matched a row the lookup hides: an archived
				// (completed) card. Do not resurrect it. When the page
				// itself reads delivered, close the order too so the
				// sweep stops walking a finished parcel every cycle.
				slog.Info("aliexpress: parcel card archived — skipping",
					"tn", parcel.TrackingNumber, "order", orderRef,
					"status", res.Status)
				if res.Status == "delivered" {
					if err := d.MarkOrderDelivered(orderRef); err != nil {
						slog.Warn("aliexpress: order close failed",
							"order", orderRef, "err", err)
					}
				}
				return
			}
			sid, curStatus = ex2.ID, ex2.Status
		} else {
			sid, curStatus = newID, "shipped"
			stats.Created++
			if parcel.Item != "" {
				_ = d.UpdateItemSummary(sid, parcel.Item)
			}
			slog.Info("aliexpress: tracking new parcel", "tn", parcel.TrackingNumber,
				"order", orderRef, "status", res.Status, "detail", res.Detail)
		}
	}
	changed, err := d.ApplyTracking(sid, res, curStatus)
	if err != nil {
		slog.Warn("aliexpress: apply failed", "tn", parcel.TrackingNumber, "err", err)
		stats.Errors++
		return
	}
	if changed {
		stats.Updated++
	}
	// A re-issued tracking number leaves the order's older rows unreachable
	// by any sweep; retire them here so the board never shows stale aliases.
	if n, err := d.ArchiveSuperseded(orderRef, parcel.TrackingNumber); err != nil {
		slog.Warn("aliexpress: supersede sweep failed", "order", orderRef, "err", err)
	} else if n > 0 {
		slog.Info("aliexpress: archived superseded rows", "order", orderRef,
			"kept", parcel.TrackingNumber, "archived", n)
	}
}

// --- page parser -----------------------------------------------------------

// aliExpressParcel is one order's tracking page, parsed.
type aliExpressParcel struct {
	TrackingNumber string // Cainiao number printed on the page
	Status         string // current stage text ("Order shipped")
	Detail         string // status · description
	ETA            string // YYYY-MM-DD, delivery-window END; "" when unknown
	Item           string // product title; "" when unknown
	Events         []db.TrackingEventIn
}

var (
	aeTNRe        = regexp.MustCompile(`(?i)tracking number:\s*([A-Za-z0-9]+)`)
	aeDeliveryRe  = regexp.MustCompile(`(?i)delivery:\s*([^\n]+)`)
	aeMonthDayRe  = regexp.MustCompile(`([A-Za-z]{3})[a-z]*\.?\s+(\d{1,2})`)
	aeTimestampRe = regexp.MustCompile(`([A-Za-z]{3})\s*\|\s*([A-Za-z]{3})[a-z]*\.?\s+(\d{1,2})\s+(\d{1,2}):(\d{2})`)
	// Retailer templates sprinkle NBSP / zero-width chars around labels; Go's
	// \s does not match U+00A0, so normalize before any regex extraction.
	aeSpaceRe     = regexp.MustCompile(`[\x{00a0}\x{2007}\x{202f}]`)
	aeZeroWidthRe = regexp.MustCompile(`[\x{200b}\x{200c}\x{200d}\x{feff}]`)
)

// parseAliExpressTracker reads the tracking page's innerText. ok=false when
// the page carries no tracking number and no status (still rendering, a
// redirect, or a not-found). Scans are recorded newest-first as the page
// lists them; RecordTrackingEvents dedupes on re-walks.
func parseAliExpressTracker(txt string) (aliExpressParcel, bool) {
	txt = aeSpaceRe.ReplaceAllString(txt, " ")
	txt = aeZeroWidthRe.ReplaceAllString(txt, "")
	lines := strings.Split(txt, "\n")
	var p aliExpressParcel
	for _, ln := range lines {
		if m := aeTNRe.FindStringSubmatch(ln); m != nil {
			p.TrackingNumber = m[1]
			break
		}
	}
	for _, ln := range lines {
		if m := aeDeliveryRe.FindStringSubmatch(ln); m != nil {
			p.ETA = parseAeDeliveryEnd(m[1])
			break
		}
	}
	// Timeline blocks: <stage> [/ <description>] / "Www | Mon. DD HH:MM".
	for i, ln := range lines {
		m := aeTimestampRe.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		// Two lines above the timestamp — unless that line is the previous
		// block's timestamp — is the stage; the line just above is the
		// description (older blocks often carry none).
		stage, desc := "", ""
		if i >= 1 {
			prev := strings.TrimSpace(lines[i-1])
			if i >= 2 && strings.TrimSpace(lines[i-2]) != "" &&
				!aeTimestampRe.MatchString(lines[i-2]) {
				stage = strings.TrimSpace(lines[i-2])
				desc = prev
			} else {
				stage = prev
			}
		}
		p.Events = append(p.Events, db.TrackingEventIn{
			At:          aeTimestampISO(m[2], m[3], m[4], m[5]),
			Stage:       stage,
			Description: desc,
		})
	}
	if len(p.Events) > 0 {
		p.Status = p.Events[0].Stage
		p.Detail = p.Events[0].Stage
		if p.Events[0].Description != "" {
			p.Detail += " · " + p.Events[0].Description
		}
	}
	// Item title: the line under the "Order details" header.
	for i, ln := range lines {
		if !strings.EqualFold(strings.TrimSpace(ln), "Order details") {
			continue
		}
		if i+1 < len(lines) {
			if it := strings.TrimSpace(lines[i+1]); it != "" &&
				!aeTimestampRe.MatchString(it) && it != "x1" {
				p.Item = it
			}
		}
		break
	}
	if p.TrackingNumber == "" && p.Status == "" {
		return aliExpressParcel{}, false
	}
	return p, true
}

// parseAeDeliveryEnd converts "Dec. 27 - Jan. 03" to the window's END date.
func parseAeDeliveryEnd(window string) string {
	matches := aeMonthDayRe.FindAllStringSubmatch(window, -1)
	if len(matches) == 0 {
		return ""
	}
	last := matches[len(matches)-1]
	return aeInferDate(last[1], last[2], "", "")
}

var aeMonths = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

// aeInferDate builds an ISO date from a yearless month/day. Scan timestamps
// and delivery windows are yearless; a candidate landing >180 days in the
// past belongs to next year (the window's Jan. 03 seen in December).
func aeInferDate(monthStr, dayStr, hhStr, mmStr string) string {
	month, ok := aeMonths[strings.ToLower(monthStr[:3])]
	if !ok {
		return ""
	}
	day, err1 := strconv.Atoi(dayStr)
	if err1 != nil || day < 1 || day > 31 {
		return ""
	}
	hh, mm := 0, 0
	if hhStr != "" {
		hh, _ = strconv.Atoi(hhStr)
		mm, _ = strconv.Atoi(mmStr)
	}
	now := time.Now()
	cand := time.Date(now.Year(), time.Month(month), day, hh, mm, 0, 0, time.UTC)
	if now.Sub(cand) > 180*24*time.Hour {
		cand = time.Date(now.Year()+1, time.Month(month), day, hh, mm, 0, 0, time.UTC)
	}
	if hhStr == "" {
		return cand.Format("2006-01-02")
	}
	return cand.Format("2006-01-02T15:04")
}

func aeTimestampISO(monthStr, dayStr, hhStr, mmStr string) string {
	return aeInferDate(monthStr, dayStr, hhStr, mmStr)
}
