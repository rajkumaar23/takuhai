// Amazon Logistics provider: tracks Amazon's own-courier parcels (TBA…
// numbers) through the user's signed-in browser over CDP.
//
// Amazon's per-package tracker (progress-tracker) is login-only and keyed by
// an internal shipmentId Takuhai does not store, so the reliable path is the
// detour through the order-details page: it is reachable from the order number
// the shipment already carries (order_ref) and lists a "Track package" link
// for every parcel in the order. Each link opens that parcel's tracker, where
// status, ETA and the TBA id are read off the page.
//
// One walk covers the whole order: every parcel tracker found answers for the
// batch's TBAs, and parcels Takuhai does not track yet are discovered and
// added on the spot — Amazon splits orders across shipments and the ship mails
// often carry no extractable TBA, so the order's own tracker pages are the
// reliable discovery source.
package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/carriers"
	"github.com/rajkumaar23/takuhai/internal/cdp"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/llm"
)

type amazonProvider struct {
	cfg    *config.Config
	cdpURL string
	d      *db.DB
	tab    *cdpProvider // persistent tab + CDP session helpers (focus-safe)
	lm     *llm.Client  // first-opinion status classifier (nil when AI off)
}

func newAmazonProvider(cfg *config.Config, d *db.DB) *amazonProvider {
	p := &amazonProvider{
		cfg:    cfg,
		cdpURL: strings.TrimRight(cfg.BraveCDPURL, "/"),
		d:      d,
		tab:    newCDPProvider(cfg, amazonTabProfile(), d),
	}
	if cfg.LLMConfigured() {
		p.lm = llm.New(cfg.LLMBaseURL, cfg.LLMModel, cfg.LLMKey, cfg.LLMDeadline)
	}
	return p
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
	return p.FetchInBrowser(numbers, "", 0)
}

// FetchInBrowser walks this profile's Amazon orders through its own browser
// (browser "" = the global BRAVE_CDP_URL); parcels discovered during a walk
// are attributed to profileID — the member whose account revealed them.
func (p *amazonProvider) FetchInBrowser(numbers []string, browser string, profileID int64) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	u := p.tab.resolve(browser)
	if !p.tab.available(u) {
		slog.Info("cdp browser: none reachable — amazon skipped this cycle",
			"url", u)
		return out, nil
	}
	// Group the batch by order number: one walk of an order's tracker pages
	// answers for every TBA of that order — and reveals parcels Takuhai does
	// not track yet, which are added on the spot (see discover).
	var orderIDs []string
	byOrder := map[string][]string{}
	for _, tba := range filterNums(numbers, 0) {
		orderID := ""
		if p.d != nil {
			var err error
			if orderID, err = p.d.ShipmentOrderRef(tba); err != nil {
				slog.Warn("amazon order ref lookup failed", "tn", tba, "err", err)
				continue
			}
		}
		if orderID == "" {
			slog.Warn("amazon track failed", "tn", tba, "err", "no order number stored")
			continue
		}
		if _, seen := byOrder[orderID]; !seen {
			orderIDs = append(orderIDs, orderID)
		}
		byOrder[orderID] = append(byOrder[orderID], tba)
	}
	for _, orderID := range orderIDs {
		wanted := byOrder[orderID]
		walk, err := p.walkOrder(orderID, wanted, u)
		if err != nil {
			slog.Warn("amazon track failed", "order", orderID, "err", err)
			continue
		}
		for _, tba := range wanted {
			if res, ok := walk.byTBA[tba]; ok {
				out[tba] = res
				continue
			}
			if res, ok := walk.mentioned[tba]; ok {
				out[tba] = res
				continue
			}
			if walk.fallback != nil {
				out[tba] = *walk.fallback
			}
		}
		p.discover(orderID, walk, profileID)
		time.Sleep(3 * time.Second) // be polite between orders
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
	// Structured read of the progress-tracker page. innerText EXCLUDES the
	// hidden "See all updates" modal, so the scan history (date / time /
	// message / location leaves, newest first) is only reachable through the
	// DOM. The promise slot carries "Arriving <eta>" while a parcel is on the
	// road and the delivered heading ("Delivered <date>") once it lands —
	// the h1 main-status heading exists only on the in-transit shape.
	amazonTrackerDOMJS = `JSON.stringify({
		promise: ((document.querySelector('.pt-promise-main-slot')||{}).textContent||'').trim(),
		heading: ((document.querySelector('h1.pt-status-main-status')||{}).textContent||'').trim(),
		updates: [...document.querySelectorAll('.tracking-events-modal-inner span')]
			.filter(e => /tracking-event-(date|time|message|location)(\s|$)/.test(e.className||''))
			.map(e => ({c: e.className, t: (e.textContent||'').trim()}))
			.filter(x => x.t)
	})`
)

// amazonDOM is the structured read of a tracker page; amazonLeaf is one
// modal span (class suffix decides date / time / message / location).
type amazonDOM struct {
	Promise string       `json:"promise"`
	Heading string       `json:"heading"`
	Updates []amazonLeaf `json:"updates"`
}

type amazonLeaf struct {
	Class string `json:"c"`
	Text  string `json:"t"`
}

// parcelWalk is one order's tracker sweep. byTBA keys each parsed parcel
// tracker by the TBA the page prints ("Tracking ID:" line); mentioned keys a
// batch TBA whose text the tracker's page carried (the pre-TBA-line
// matching); fallback is the first tracker that parsed, for a known TBA no
// tracker printed.
type parcelWalk struct {
	byTBA     map[string]TrackingResult
	mentioned map[string]TrackingResult
	fallback  *TrackingResult
}

// walkOrder opens the order's order-details page, lists its parcel trackers
// and reads every one of them. The order's trackers answer for the whole
// batch — anything they reveal beyond it is for discover to add.
func (p *amazonProvider) walkOrder(orderID string, wanted []string, u string) (parcelWalk, error) {
	walk := parcelWalk{
		byTBA:     map[string]TrackingResult{},
		mentioned: map[string]TrackingResult{},
	}
	ctx := context.Background()
	tab, err := p.tab.getTab(ctx, u)
	if err != nil {
		return walk, err
	}
	sess, err := cdp.NewSession(ctx, mStr(tab, "webSocketDebuggerUrl"))
	if err != nil {
		return walk, fmt.Errorf("cdp session: %w", err)
	}
	defer sess.Close() // the tab stays open for the next fetch

	// Step 1 — order-details: list this order's parcel trackers. The page is
	// an SPA that renders the Track-package links asynchronously, so poll
	// until they appear instead of reading the DOM the instant we navigate.
	if err := p.navigate(sess, amazonOrderDetailsBase+orderID); err != nil {
		return walk, err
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
		return walk, fmt.Errorf("amazon: no parcel trackers for order %s", orderID)
	}

	// Step 2 — open every parcel tracker and read it. A single-parcel order
	// has exactly one; a multi-parcel order is covered in one sweep, so no
	// per-TBA navigation round-trips.
	for _, u := range trackURLs {
		if err := p.navigate(sess, u); err != nil {
			continue
		}
		var txt string
		var res TrackingResult
		var tba string
		var ok bool
		for i := 0; i < 8; i++ { // up to ~24s for the tracker to render
			time.Sleep(3 * time.Second)
			txt = p.evalText(sess)
			res, tba, ok = parseAmazonPage(txt, p.evalDOM(sess))
			if ok {
				break
			}
		}
		if !ok {
			continue
		}
		if tba != "" {
			if _, seen := walk.byTBA[tba]; !seen {
				walk.byTBA[tba] = res
			}
		}
		for _, w := range wanted {
			if _, seen := walk.mentioned[w]; !seen && strings.Contains(txt, w) {
				walk.mentioned[w] = res
			}
		}
		if walk.fallback == nil {
			r := res
			walk.fallback = &r
		}
	}
	if len(walk.byTBA) == 0 && walk.fallback == nil {
		return walk, fmt.Errorf("amazon: no tracker rendered for order %s", orderID)
	}
	return walk, nil
}

// discover adds the order's parcels that Takuhai does not track yet: a tracker
// page printed a TBA with no shipment row behind it. The row carries the
// order_ref (so the next pass can walk it) and the parsed result is applied
// immediately. The PlausibleTN check is the same hallucination guard the mail
// pipeline uses — the page text is the source, but the shape must still fit.
func (p *amazonProvider) discover(orderID string, walk parcelWalk, profileID int64) {
	if p.d == nil {
		return
	}
	tbas := make([]string, 0, len(walk.byTBA))
	for tba := range walk.byTBA {
		tbas = append(tbas, tba)
	}
	sort.Strings(tbas) // deterministic log/row order
	for _, tba := range tbas {
		if !carriers.PlausibleTN("amazon", tba) {
			slog.Warn("amazon: implausible discovered tracking number skipped", "tn", tba)
			continue
		}
		res := refineStatus(walk.byTBA[tba], p.lm, db.TrackingCandidate{
			Carrier:        "amazon",
			TrackingNumber: tba,
		}, p.cfg.LLMDeadline)
		sid, msg, err := p.d.AddShipmentDiscovered("amazon", tba, orderID, res.ETA, profileID)
		if err != nil {
			slog.Warn("amazon: discovered parcel insert failed", "tn", tba, "err", err)
			continue
		}
		if msg != "" { // duplicate guard: already tracked
			continue
		}
		if _, err := p.d.ApplyTracking(sid, res, "shipped"); err != nil {
			slog.Warn("amazon: discovered parcel apply failed", "tn", tba, "err", err)
			continue
		}
		slog.Info("amazon: discovered new parcel", "tn", tba, "order", orderID,
			"status", res.Status, "detail", res.Detail)
	}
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

// evalDOM reads the structured fields (promise slot, main-status heading and
// the hidden updates-modal leaves). nil when the read or its JSON fails —
// callers fall back to the innerText parse.
func (p *amazonProvider) evalDOM(sess *cdp.Session) *amazonDOM {
	ectx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw := fmt.Sprint(mustEval(sess, ectx, amazonTrackerDOMJS))
	var dom amazonDOM
	if json.Unmarshal([]byte(raw), &dom) != nil {
		return nil
	}
	return &dom
}

// amznHeadingRe matches the tracker's status heading lines. The delivered
// page has no "Arriving …" line at all, so the heading scan is the only way
// to its status ("Delivered December 17"); the in-transit heading always
// precedes the stage timeline, so first-match is the heading, not a stage.
var amznHeadingRe = regexp.MustCompile(`(?i)^(delivered|out for delivery|shipped|delayed|cancelled|returned)\b`)

// parseAmazonTracker reads a progress-tracker page. It leads with the ETA
// ("Arriving …"), then the current status, then the stage timeline, and prints
// the carrier and the TBA tracking id. Returns ok=false when the page carries
// none of those (still rendering, or a redirect); the tracking id is "" when
// the page prints no "Tracking ID:" line (e.g. item-level trackers).
func parseAmazonTracker(txt string) (TrackingResult, string, bool) {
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
	if statusText == "" && etaText == "" {
		// No ETA line: the delivered shape carries the status as a bare
		// heading ("Delivered December 17") with no "Arriving …" above it.
		for _, ln := range lines {
			if t := strings.TrimSpace(ln); t != "" && amznHeadingRe.MatchString(t) {
				statusText = t
				break
			}
		}
	}
	if etaText == "" && statusText == "" && trackingID == "" {
		return TrackingResult{}, "", false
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
	}, trackingID, true
}

// parseAmazonPage merges the DOM read with the innerText read. The DOM is
// authoritative when it carries any signal — the hidden "See all updates"
// modal (the scan history) exists only there — and innerText keeps the page
// parseable when Amazon reshapes the DOM. The tracking id always comes from
// innerText (the visible "Tracking ID:" line).
func parseAmazonPage(txt string, dom *amazonDOM) (TrackingResult, string, bool) {
	res, tba, ok := parseAmazonTracker(txt)
	if dom == nil {
		return res, tba, ok
	}
	promise := strings.TrimSpace(dom.Promise)
	statusText := strings.TrimSpace(dom.Heading)
	etaText := ""
	if low := strings.ToLower(promise); strings.HasPrefix(low, "arriving ") {
		etaText = strings.TrimSpace(promise[len("arriving "):])
	} else if promise != "" && statusText == "" {
		// Delivered shape: no h1 heading — the promise slot carries it.
		statusText = promise
	}
	events := amazonEventsFromLeaves(dom.Updates)
	if statusText == "" && etaText == "" && len(events) == 0 {
		return res, tba, ok // DOM shape unknown — the innerText verdict stands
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
		Events: events,
		ETA:    amazonETAToISO(etaText),
	}, tba, true
}

// amazonEventsFromLeaves groups the updates modal's leaf spans (DOM order,
// newest first) into scan events. The page prints one date leaf per DAY and
// every scan of that day beneath it: a date leaf switches the current day,
// a time leaf arms the next scan's clock, a message leaf completes it, and a
// location leaf attaches to the event just completed. Events without a
// message are chrome, not scans. At follows the UPS convention: local wall
// time as YYYY-MM-DDTHH:MM, T00:00 when the page prints no time.
func amazonEventsFromLeaves(leaves []amazonLeaf) []db.TrackingEventIn {
	var out []db.TrackingEventIn
	curDate := ""
	var pendDesc, pendHH, pendMM string
	havePend := false
	flush := func() {
		if !havePend || strings.TrimSpace(pendDesc) == "" {
			return // nothing complete, or a date/time pair without a scan
		}
		hh, mm := pendHH, pendMM
		if hh == "" {
			hh, mm = "00", "00" // date-only scan
		}
		at := ""
		if day := amazonDayToISO(curDate); day != "" {
			at = day + "T" + hh + ":" + mm
		}
		out = append(out, db.TrackingEventIn{
			At:          at,
			Description: strings.TrimSpace(pendDesc),
		})
		havePend = false
		pendDesc, pendHH, pendMM = "", "", ""
	}
	for _, l := range leaves {
		t := strings.TrimSpace(l.Text)
		if t == "" {
			continue
		}
		cls := l.Class
		switch {
		case strings.HasSuffix(cls, "tracking-event-date"):
			flush()
			curDate = t
		case strings.HasSuffix(cls, "tracking-event-time"):
			flush()
			pendHH, pendMM = amazonClock(t)
			havePend = true
		case strings.HasSuffix(cls, "tracking-event-message"):
			flush()
			pendDesc = t
			havePend = true
		case strings.HasSuffix(cls, "tracking-event-location"):
			flush()
			if len(out) > 0 {
				out[len(out)-1].Location = t
			}
		}
	}
	flush()
	return out
}

// amazonDayToISO extracts "Month D" from a modal date line ("Thursday,
// December 17") and converts it like an ETA phrase — the page prints no
// year, so the current year is assumed (same convention as amazonETAToISO).
var amznMonthDayRe = regexp.MustCompile(`([A-Za-z]{3,9})\.?\s+(\d{1,2})\b`)

func amazonDayToISO(s string) string {
	m := amznMonthDayRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return ""
	}
	return amazonETAToISO(m[1] + " " + m[2])
}

// amazonClock converts a modal time line ("8:10 PM") to a 24-hour HH:MM
// pair; anything unrecognizable lands on 00:00 (the UPS convention).
var amznClockRe = regexp.MustCompile(`(\d{1,2}):(\d{2})\s*([AaPp]\.?[Mm])?`)

func amazonClock(s string) (string, string) {
	m := amznClockRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "00", "00"
	}
	h := 0
	fmt.Sscanf(m[1], "%d", &h)
	ampm := strings.ToUpper(m[3]) // "" | "PM" | "P.M" | "AM" | …
	if strings.HasPrefix(ampm, "P") && h != 12 {
		h += 12
	} else if strings.HasPrefix(ampm, "A") && h == 12 {
		h = 0
	}
	return fmt.Sprintf("%02d", h), m[2]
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
