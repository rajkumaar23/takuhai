// Generic CDP browser provider: drives the user's trusted Chromium-based
// browser over CDP to track carriers whose pages a human browser reaches
// but automated/API access cannot (FedEx, UPS, USPS). One shared flow; a
// per-carrier profile supplies the tracking URL, render/failure detection,
// summary parse, history-expansion trigger, and history parse.
package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/cdp"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
)

// pageSummary is a carrier page's parsed status/detail/eta.
type pageSummary struct {
	StatusText string
	Detail     string
	ETA        string // YYYY-MM-DD estimated delivery, "" when not stated
}

// carrierProfile defines per-carrier tracking-page behavior for cdpProvider.
type carrierProfile struct {
	name         string
	trackURL     func(tn string) string
	rendered     func(txt string) bool       // summary rendered?
	failed       func(txt, href string) bool // not-found / error page?
	summary      func(txt string) (pageSummary, bool)
	detailsJS    string                // expands the scan history (clicked once)
	historyReady func(txt string) bool // history loaded?
	history      func(txt string) []db.TrackingEventIn
	rawHistory   bool // parse history from RAW innerText (line structure matters)

	// tabURLBase identifies this carrier's tracking pages by URL substring.
	// Used to ADOPT an already-open tracking tab (e.g. left over from a
	// previous app version) instead of opening — and focus-stealing — a new
	// one when no tab id is stored yet.
	tabURLBase string
}

// cdpProvider tracks carriers through the user's trusted browser over CDP.
type cdpProvider struct {
	cfg     *config.Config
	cdpURL  string // the global default endpoint (BRAVE_CDP_URL)
	profile carrierProfile
	d       *db.DB // optional; persists the tracker tab id across restarts

	// tabIDs holds one persistent tracker tab per CDP endpoint, reused
	// across fetches. Creating a tab activates the browser window (steals
	// focus); navigating an existing background tab does not — so we create
	// at most one tab per browser lifetime instead of one per fetch. The ids
	// are also stored in the DB (keyed by tabKey) so a restart reuses the
	// same tabs rather than opening new ones. Household profiles may each
	// point at their own browser, hence the per-endpoint map.
	tabIDs map[string]string
}

// resolve maps a per-candidate browser selector to a concrete CDP endpoint:
// the profile's own URL when set, the global default otherwise.
func (p *cdpProvider) resolve(sel string) string {
	if u := strings.TrimRight(strings.TrimSpace(sel), "/"); u != "" {
		return u
	}
	return p.cdpURL
}

// tabKey is the tab-persistence key for one endpoint: the default endpoint
// keeps the bare carrier name (compatible with rows written before
// per-profile browsers existed); other endpoints get their own entry.
func (p *cdpProvider) tabKey(u string) string {
	if u == p.cdpURL {
		return p.profile.name
	}
	return p.profile.name + "|" + u
}

// newCDPProvider builds a browser provider for one carrier's profile. d may be
// nil (tab persistence disabled — e.g. tests).
func newCDPProvider(cfg *config.Config, profile carrierProfile, d *db.DB) *cdpProvider {
	return &cdpProvider{
		cfg:     cfg,
		cdpURL:  strings.TrimRight(cfg.BraveCDPURL, "/"),
		profile: profile,
		d:       d,
		tabIDs:  map[string]string{},
	}
}

func (p *cdpProvider) Name() string { return p.profile.name }

func (p *cdpProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	return p.FetchInBrowser(numbers, "", 0)
}

// FetchInBrowser tracks through a specific browser endpoint ("" = the global
// BRAVE_CDP_URL). profileID is unused here; the amazon provider uses it to
// attribute discovered parcels to the profile whose browser revealed them.
func (p *cdpProvider) FetchInBrowser(numbers []string, browser string, _ int64) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	u := p.resolve(browser)
	if !p.available(u) {
		slog.Info("cdp browser: none reachable — carrier skipped this cycle",
			"carrier", p.profile.name, "url", u)
		return out, nil
	}
	for _, n := range filterNums(numbers, 0) {
		res, err := p.fetchOne(n, u)
		if err != nil {
			slog.Warn("cdp track failed", "carrier", p.profile.name, "tn", n, "err", err)
			continue
		}
		out[n] = res
		time.Sleep(3 * time.Second) // be polite between shipments
	}
	return out, nil
}

func (p *cdpProvider) available(u string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	raw, err := cdp.HTTPJSON(ctx, u+"/json/version", "GET")
	if err != nil {
		return false
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	return mStr(m, "webSocketDebuggerUrl") != ""
}

// newTab creates our own tab (never touching the user's): PUT /json/new,
// falling back to Target.createTarget over the browser endpoint.
func (p *cdpProvider) newTab(u string) map[string]any {
	ctx := context.Background()
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if raw, err := cdp.HTTPJSON(cctx,
		u+"/json/new?url="+url.QueryEscape("about:blank"), "PUT"); err == nil {
		var tab map[string]any
		if json.Unmarshal(raw, &tab) == nil && mStr(tab, "webSocketDebuggerUrl") != "" {
			return tab
		}
	}
	verRaw, err := cdp.HTTPJSON(ctx, u+"/json/version", "GET")
	if err != nil {
		return nil
	}
	var ver map[string]any
	if json.Unmarshal(verRaw, &ver) != nil {
		return nil
	}
	browserWS := mStr(ver, "webSocketDebuggerUrl")
	if browserWS == "" {
		return nil
	}
	bctx, bcancel := context.WithTimeout(ctx, 10*time.Second)
	defer bcancel()
	sess, err := cdp.NewSession(bctx, browserWS)
	if err != nil {
		return nil
	}
	r, err := sess.Command(bctx, "Target.createTarget", map[string]any{"url": "about:blank"})
	sess.Close()
	if err != nil {
		return nil
	}
	tid := mStr(r, "targetId")
	if tid == "" {
		return nil
	}
	lctx, lcancel := context.WithTimeout(ctx, 8*time.Second)
	defer lcancel()
	listRaw, err := cdp.HTTPJSON(lctx, u+"/json/list", "GET")
	if err != nil {
		return nil
	}
	var tabs []map[string]any
	if json.Unmarshal(listRaw, &tabs) != nil {
		return nil
	}
	for _, t := range tabs {
		if mStr(t, "id") == tid {
			return t
		}
	}
	return nil
}

// getTab returns the provider's persistent tracker tab, creating it only when
// no usable one exists. Reusing one tab is what keeps tracking from stealing
// focus: a created tab activates the window, a navigated existing tab does not.
// Lookup order: in-memory id → id persisted in the DB (survives app restarts)
// → adopt an already-open tracking tab → create a new tab and persist its id.
func (p *cdpProvider) getTab(ctx context.Context, u string) (map[string]any, error) {
	key := p.tabKey(u)
	// 1. In-memory id from an earlier fetch in this process.
	if id := p.tabIDs[key]; id != "" {
		if tab := p.findTab(ctx, u, id); tab != nil {
			return tab, nil
		}
		delete(p.tabIDs, key) // stale id — fall through
	}
	// 2. Id persisted in the DB: an app restart reuses the same browser tab
	//    instead of opening (and focus-stealing) a fresh one.
	if p.d != nil {
		if stored, err := p.d.GetTrackingTabID(key); err == nil && stored != "" {
			if tab := p.findTab(ctx, u, stored); tab != nil {
				p.tabIDs[key] = stored
				return tab, nil
			}
		}
	}
	// 3. No stored id, but a tracking tab from a previous version may still be
	//    open — adopt it rather than opening (and focus-stealing) a new one.
	if tab := p.findTabByURL(ctx, u); tab != nil {
		id := mStr(tab, "id")
		p.tabIDs[key] = id
		if p.d != nil && id != "" {
			if err := p.d.SetTrackingTabID(key, id); err != nil {
				slog.Warn("cdp: could not persist tracker tab id",
					"carrier", p.profile.name, "err", err)
			}
		}
		return tab, nil
	}
	// 4. Nothing usable — create one and remember its id for next time.
	tab := p.newTab(u)
	if tab == nil || mStr(tab, "webSocketDebuggerUrl") == "" {
		return nil, errors.New("could not create a browser tab")
	}
	id := mStr(tab, "id")
	p.tabIDs[key] = id
	if p.d != nil && id != "" {
		if err := p.d.SetTrackingTabID(key, id); err != nil {
			slog.Warn("cdp: could not persist tracker tab id",
				"carrier", p.profile.name, "err", err)
		}
	}
	return tab, nil
}

// findTabByURL returns the first open page tab whose URL matches this carrier's
// tracking pages, so a leftover tracking tab can be adopted instead of opening
// a new (focus-stealing) one. nil when none matches.
func (p *cdpProvider) findTabByURL(ctx context.Context, u string) map[string]any {
	if p.profile.tabURLBase == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := cdp.HTTPJSON(cctx, u+"/json/list", "GET")
	if err != nil {
		return nil
	}
	var tabs []map[string]any
	if json.Unmarshal(raw, &tabs) != nil {
		return nil
	}
	return matchTabByURL(tabs, "page", p.profile.tabURLBase)
}

// matchTabByURL returns the first tab of the given type whose URL contains
// base and that exposes a debugger websocket. Pure helper so the adoption
// matching is unit-testable without a live browser.
func matchTabByURL(tabs []map[string]any, tabType, base string) map[string]any {
	if base == "" {
		return nil
	}
	for _, t := range tabs {
		if mStr(t, "type") != tabType {
			continue
		}
		if mStr(t, "webSocketDebuggerUrl") == "" {
			continue
		}
		if strings.Contains(mStr(t, "url"), base) {
			return t
		}
	}
	return nil
}

// findTab looks a target up in the browser's current target list.
func (p *cdpProvider) findTab(ctx context.Context, u, id string) map[string]any {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := cdp.HTTPJSON(cctx, u+"/json/list", "GET")
	if err != nil {
		return nil
	}
	var tabs []map[string]any
	if json.Unmarshal(raw, &tabs) != nil {
		return nil
	}
	for _, t := range tabs {
		if mStr(t, "id") == id && mStr(t, "webSocketDebuggerUrl") != "" {
			return t
		}
	}
	return nil
}

func (p *cdpProvider) fetchOne(tn, u string) (TrackingResult, error) {
	trackURL := p.profile.trackURL(tn)
	ctx := context.Background()

	// Reuse the persistent tab (see getTab): it is created once per browser
	// lifetime and never closed here, so repeated tracking passes don't keep
	// activating (focus-stealing) the browser window.
	tab, err := p.getTab(ctx, u)
	if err != nil {
		return TrackingResult{}, err
	}
	sess, err := cdp.NewSession(ctx, mStr(tab, "webSocketDebuggerUrl"))
	if err != nil {
		return TrackingResult{}, fmt.Errorf("cdp session: %w", err)
	}
	defer sess.Close() // the tab stays open for the next fetch

	// Blank the shared persistent tab before navigating: until the new
	// navigation commits, innerText still reports the PREVIOUS fetch's
	// document, and its text (for example a leftover "can't find" state
	// from an earlier tracking number) must never decide this fetch's
	// outcome — trusting it aborted fetches whose real page rendered fine.
	bctx, bc := context.WithTimeout(ctx, 15*time.Second)
	_, _ = sess.Command(bctx, "Page.navigate", map[string]any{"url": "about:blank"})
	bc()

	nctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, _ = sess.Command(nctx, "Page.navigate", map[string]any{"url": trackURL})
	cancel()

	var summary pageSummary
	var summaryOK bool
	sawRendered := false
	committed := false // the new document has replaced the blanked page
	for i := 0; i < 12; i++ { // up to ~36s for the SPA to render
		time.Sleep(3 * time.Second)
		ectx, ec := context.WithTimeout(ctx, 10*time.Second)
		txt := fmt.Sprint(mustEval(sess, ectx, innerTextJS))
		href := fmt.Sprint(mustEval(sess, ectx, "location.href"))
		ec()
		if !committed {
			// Still on the blank page (no text yet, or its URL): the new
			// document has not started rendering.
			if href == "about:blank" || strings.TrimSpace(txt) == "" {
				continue
			}
			committed = true
		}
		if p.profile.failed(txt, href) {
			return TrackingResult{}, fmt.Errorf("%s: page reports not-found/error", p.profile.name)
		}
		if p.profile.rendered(txt) {
			sawRendered = true
			summary, summaryOK = p.profile.summary(txt)
			if summaryOK {
				break
			}
		}
	}
	if !summaryOK {
		if sawRendered {
			return TrackingResult{}, fmt.Errorf("%s: page rendered but summary unparseable", p.profile.name)
		}
		return TrackingResult{}, fmt.Errorf("%s: summary did not render", p.profile.name)
	}

	// Expand the full scan history when offered.
	if p.profile.detailsJS != "" {
		ectx, ec := context.WithTimeout(ctx, 10*time.Second)
		_, _ = sess.Evaluate(ectx, p.profile.detailsJS)
		ec()
	}
	var events []db.TrackingEventIn
	histJS := innerTextJS
	if p.profile.rawHistory {
		histJS = rawTextJS // UPS/USPS history parsers need the line structure
	}
	for i := 0; i < 8; i++ {
		time.Sleep(3 * time.Second)
		ectx, ec := context.WithTimeout(ctx, 10*time.Second)
		txt2 := fmt.Sprint(mustEval(sess, ectx, histJS))
		ec()
		if p.profile.historyReady(txt2) {
			events = p.profile.history(txt2)
			break
		}
	}
	return TrackingResult{
		Detail: summary.Detail,
		Events: events,
		ETA:    summary.ETA,
	}, nil
}

// fedexProfile is the proven FedEx tracking page behavior.
func fedexProfile() carrierProfile {
	return carrierProfile{
		name:       "fedex",
		tabURLBase: "fedex.com/fedextrack",
		trackURL: func(tn string) string {
			return "https://www.fedex.com/fedextrack/?trknbr=" + url.QueryEscape(tn)
		},
		rendered: func(txt string) bool {
			return strings.Contains(txt, "Local Scan Time")
		},
		failed: func(txt, href string) bool {
			low := strings.ToLower(txt)
			return strings.Contains(low, "can't find") ||
				strings.Contains(low, "cannot find") ||
				strings.Contains(href, "system-error")
		},
		summary: func(txt string) (pageSummary, bool) {
			s, ok := ParseFedExSummary(txt)
			return pageSummary{StatusText: s.StatusText, Detail: s.Detail, ETA: s.ETA}, ok
		},
		detailsJS:    fedexShowDetailsJS,
		historyReady: func(txt string) bool { return strings.Contains(txt, "Travel History") },
		history:      ParseFedExHistory,
	}
}

// Details-trigger JS for UPS ("Show Details") and USPS ("See All Tracking
// History") — UI expansions, not security-sensitive forms.
const (
	upsShowDetailsJS = `(() => { const b=[...document.querySelectorAll('button,a')]
		.find(x=>/show details/i.test(x.textContent||''));
		if(b){b.click(); return 1} return 0; })()`
	uspsShowHistoryJS = `(() => { const b=[...document.querySelectorAll('button,a')]
		.find(x=>/see all tracking history/i.test(x.textContent||''));
		if(b){b.click(); return 1} return 0; })()`
)

// upsProfile is the UPS tracking page behavior (browser-rendered).
func upsProfile() carrierProfile {
	return carrierProfile{
		name:       "ups",
		tabURLBase: "ups.com/track",
		trackURL: func(tn string) string {
			return "https://www.ups.com/track?tracknum=" + url.QueryEscape(tn)
		},
		rendered: func(txt string) bool {
			return strings.Contains(txt, "Delivery Notice") || strings.Contains(txt, "Tracking No.")
		},
		failed: func(txt, href string) bool {
			low := strings.ToLower(txt)
			return strings.Contains(low, "we're sorry") || strings.Contains(low, "no results") ||
				strings.Contains(low, "not found")
		},
		summary:   ParseUPSSummary,
		detailsJS: upsShowDetailsJS,
		historyReady: func(txt string) bool {
			return strings.Contains(txt, "Package History")
		},
		history:    ParseUPSHistoryText,
		rawHistory: true,
	}
}

// uspsProfile is the USPS tracking page behavior (browser-rendered). The
// modern tools.usps.com/tracking/<TN> URL is what TrackConfirmAction redirects
// to, so we go straight there.
func uspsProfile() carrierProfile {
	return carrierProfile{
		name:       "usps",
		tabURLBase: "tools.usps.com/tracking",
		trackURL: func(tn string) string {
			return "https://tools.usps.com/tracking/" + url.QueryEscape(tn)
		},
		rendered: func(txt string) bool {
			return strings.Contains(txt, "Tracking Number:") || strings.Contains(txt, "Expected Delivery")
		},
		failed: func(txt, href string) bool {
			low := strings.ToLower(txt)
			return strings.Contains(low, "not found") || strings.Contains(low, "no results") ||
				strings.Contains(low, "we're sorry")
		},
		summary:   ParseUSPSSummary,
		detailsJS: uspsShowHistoryJS,
		historyReady: func(txt string) bool {
			return strings.Contains(txt, "Tracking History")
		},
		history:    ParseUSPSHistoryText,
		rawHistory: true,
	}
}
