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

// pageSummary is a carrier page's parsed status/detail.
type pageSummary struct {
	StatusText string
	Detail     string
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
}

// cdpProvider tracks carriers through the user's trusted browser over CDP.
type cdpProvider struct {
	cfg     *config.Config
	cdpURL  string
	profile carrierProfile

	// trackerTabID is our persistent tab, reused across fetches. Creating a
	// tab activates the browser window (steals focus); navigating an existing
	// background tab does not — so we create at most one tab per browser
	// lifetime instead of one per fetch.
	trackerTabID string
}

// newCDPProvider builds a browser provider for one carrier's profile.
func newCDPProvider(cfg *config.Config, profile carrierProfile) *cdpProvider {
	return &cdpProvider{
		cfg:     cfg,
		cdpURL:  strings.TrimRight(cfg.BraveCDPURL, "/"),
		profile: profile,
	}
}

func (p *cdpProvider) Name() string { return p.profile.name }

func (p *cdpProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	if !p.available() {
		slog.Info("cdp browser: none reachable — carrier skipped this cycle",
			"carrier", p.profile.name, "url", p.cdpURL)
		return out, nil
	}
	for _, n := range filterNums(numbers, 0) {
		res, err := p.fetchOne(n)
		if err != nil {
			slog.Warn("cdp track failed", "carrier", p.profile.name, "tn", n, "err", err)
			continue
		}
		out[n] = res
		time.Sleep(3 * time.Second) // be polite between shipments
	}
	return out, nil
}

func (p *cdpProvider) available() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	raw, err := cdp.HTTPJSON(ctx, p.cdpURL+"/json/version", "GET")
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
func (p *cdpProvider) newTab() map[string]any {
	ctx := context.Background()
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if raw, err := cdp.HTTPJSON(cctx,
		p.cdpURL+"/json/new?url="+url.QueryEscape("about:blank"), "PUT"); err == nil {
		var tab map[string]any
		if json.Unmarshal(raw, &tab) == nil && mStr(tab, "webSocketDebuggerUrl") != "" {
			return tab
		}
	}
	verRaw, err := cdp.HTTPJSON(ctx, p.cdpURL+"/json/version", "GET")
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
	listRaw, err := cdp.HTTPJSON(lctx, p.cdpURL+"/json/list", "GET")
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

// getTab returns the provider's persistent tracker tab, creating it on first
// use (or after the browser restarted / the tab was closed). Reusing one tab
// is what keeps tracking from stealing focus: a created tab activates the
// window, a navigated existing tab does not.
func (p *cdpProvider) getTab(ctx context.Context) (map[string]any, error) {
	if p.trackerTabID != "" {
		if tab := p.findTab(ctx, p.trackerTabID); tab != nil {
			return tab, nil
		}
		p.trackerTabID = "" // stale id — fall through to create
	}
	tab := p.newTab()
	if tab == nil || mStr(tab, "webSocketDebuggerUrl") == "" {
		return nil, errors.New("could not create a browser tab")
	}
	p.trackerTabID = mStr(tab, "id")
	return tab, nil
}

// findTab looks a target up in the browser's current target list.
func (p *cdpProvider) findTab(ctx context.Context, id string) map[string]any {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := cdp.HTTPJSON(cctx, p.cdpURL+"/json/list", "GET")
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

func (p *cdpProvider) fetchOne(tn string) (TrackingResult, error) {
	trackURL := p.profile.trackURL(tn)
	ctx := context.Background()

	// Reuse the persistent tab (see getTab): it is created once per browser
	// lifetime and never closed here, so repeated tracking passes don't keep
	// activating (focus-stealing) the browser window.
	tab, err := p.getTab(ctx)
	if err != nil {
		return TrackingResult{}, err
	}
	sess, err := cdp.NewSession(ctx, mStr(tab, "webSocketDebuggerUrl"))
	if err != nil {
		return TrackingResult{}, fmt.Errorf("cdp session: %w", err)
	}
	defer sess.Close() // the tab stays open for the next fetch

	nctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, _ = sess.Command(nctx, "Page.navigate", map[string]any{"url": trackURL})
	cancel()

	var summary pageSummary
	var summaryOK bool
	for i := 0; i < 12; i++ { // up to ~36s for the SPA to render
		time.Sleep(3 * time.Second)
		ectx, ec := context.WithTimeout(ctx, 10*time.Second)
		txt := fmt.Sprint(mustEval(sess, ectx, innerTextJS))
		href := fmt.Sprint(mustEval(sess, ectx, "location.href"))
		ec()
		if p.profile.failed(txt, href) {
			return TrackingResult{}, fmt.Errorf("%s: page reports not-found/error", p.profile.name)
		}
		if p.profile.rendered(txt) {
			summary, summaryOK = p.profile.summary(txt)
			if summaryOK {
				break
			}
		}
	}
	if !summaryOK {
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
		Status: MapStatusText(summary.StatusText, summary.Detail),
		Detail: summary.Detail,
		Events: events,
	}, nil
}

// fedexProfile is the proven FedEx tracking page behavior.
func fedexProfile() carrierProfile {
	return carrierProfile{
		name: "fedex",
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
			return pageSummary{StatusText: s.StatusText, Detail: s.Detail}, ok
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
		name: "ups",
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
		name: "usps",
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
