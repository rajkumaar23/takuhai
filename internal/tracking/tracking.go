// Package tracking: live carrier tracking via the carriers' official APIs,
// a keyless camofox browser (UPS), and the user's trusted browser (FedEx).
//
// Free developer credentials, one set per carrier, ALL OPTIONAL — the app
// tracks whatever it has keys for and stays email-driven for the rest.
// API response shapes shift between versions, so every parser here is
// defensive: it pulls status text out of whatever fields exist and maps
// keywords. Unknown shapes degrade to "no update" plus a logged warning —
// never a crash, never a status regression (the db layer enforces the
// forward-only ladder).
package tracking

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
)

const (
	httpTimeout = 20 * time.Second
	userAgent   = "takuhai (self-hosted delivery tracker)"
)

const (
	uspsTokenURL  = "https://apis.usps.com/oauth2/v3/token"
	uspsTrackURL  = "https://apis.usps.com/tracking/v3r2/tracking"
	fedexTokenURL = "https://apis.fedex.com/oauth/token"
	fedexTrackURL = "https://apis.fedex.com/track/v1/tracks"
)

// TrackingResult is one carrier's answer for a shipment. It is an alias for
// the db layer's result type so providers and ApplyTracking share one shape.
type TrackingResult = db.TrackResult

// --- status keyword mapping ------------------------------------------------

// Negative and future-tense contexts ("not delivered", "will be
// delivered") do not count as a completed delivery; each alternative must
// fit the 12-rune window before the match.
var negRe = regexp.MustCompile(`(?i)(?:not|n't|hasn't|haven't|wasn't|weren't|never|unsuccessful|to be|will be|would be|should be|could be|might be|may be|expected|expecting|scheduled|due|ready|likely|pending)\s*$`)

var deliveredRe = regexp.MustCompile(`delivered|delivery (?:complete|completed|confirmed)`)

// MapStatusText maps carrier status text to the forward-only ladder.
// Most-advanced match wins: delivered > out_for_delivery > in_transit >
// shipped. Negations ("not delivered") do not count. "" when nothing
// recognizable is present.
func MapStatusText(texts ...string) string {
	var parts []string
	for _, t := range texts {
		if t != "" {
			parts = append(parts, t)
		}
	}
	blob := strings.ToLower(strings.Join(parts, " "))
	if strings.TrimSpace(blob) == "" {
		return ""
	}
	for _, m := range deliveredRe.FindAllStringIndex(blob, -1) {
		start := m[0]
		preStart := start - 12
		if preStart < 0 {
			preStart = 0
		}
		if !negRe.MatchString(blob[preStart:start]) {
			return "delivered"
		}
	}
	if strings.Contains(blob, "out for delivery") || strings.Contains(blob, "on the vehicle") {
		return "out_for_delivery"
	}
	for _, k := range []string{"in transit", "departed", "arrived", "dispatched",
		"processed", "sorted", "moving through", "en route",
		"we have your package", "preparing for delivery"} {
		if strings.Contains(blob, k) {
			return "in_transit"
		}
	}
	for _, k := range []string{"shipped", "tendered", "accepted", "picked up",
		"label created", "manifest", "pre-shipment", "awaiting"} {
		if strings.Contains(blob, k) {
			return "shipped"
		}
	}
	return ""
}

// --- tiny HTTP helpers -----------------------------------------------------

// req performs an HTTP request and decodes a JSON object response. Empty
// bodies decode to an empty map; HTTP >=400 becomes an error with a snippet.
func req(u string, headers map[string]string, data []byte, method string) (map[string]any, error) {
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	r, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", u, err)
	}
	r.Header.Set("User-Agent", userAgent)
	r.Header.Set("Accept", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	client := &http.Client{Timeout: httpTimeout}
	resp, err := client.Do(r)
	if err != nil {
		return nil, fmt.Errorf("do %s: %w", u, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode >= 400 {
		snippet := string(raw)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, fmt.Errorf("HTTP %d %s: %s", resp.StatusCode, u, snippet)
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("decode %s: %w", u, err)
		}
	}
	return out, nil
}

func postForm(u string, headers map[string]string, form map[string]string) (map[string]any, error) {
	vals := url.Values{}
	for k, v := range form {
		vals.Set(k, v)
	}
	h := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	for k, v := range headers {
		h[k] = v
	}
	return req(u, h, []byte(vals.Encode()), "POST")
}

func postJSON(u string, headers map[string]string, payload any) (map[string]any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode payload: %w", err)
	}
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	return req(u, h, data, "POST")
}

// --- token cache -----------------------------------------------------------

type tokenEntry struct {
	token   string
	expires float64 // unix seconds
}

// TokenCache is a per-provider OAuth token cache with an expiry margin.
type TokenCache struct {
	mu    sync.Mutex
	cache map[string]tokenEntry
}

// Get returns a cached token or fetches a new one. fetch returns
// (token, expiresIn seconds, error).
func (t *TokenCache) Get(name string, fetch func() (string, int, error)) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cache == nil {
		t.cache = map[string]tokenEntry{}
	}
	now := float64(time.Now().Unix())
	if e, ok := t.cache[name]; ok && e.expires > now+60 {
		return e.token, nil
	}
	token, expiresIn, err := fetch()
	if err != nil {
		return "", err
	}
	t.cache[name] = tokenEntry{
		token:   token,
		expires: now + math.Max(60, float64(expiresIn-300)),
	}
	return token, nil
}

// --- defensive map helpers (API shapes shift between versions) ------------

// mStr returns the first non-empty string among the given keys.
func mStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			s := fmt.Sprint(v)
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

// mSlice returns the first non-nil slice among the given keys.
func mSlice(m map[string]any, keys ...string) []any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.([]any); ok && len(s) > 0 {
				return s
			}
		}
	}
	return nil
}

// --- provider interface ---------------------------------------------------

// Provider fetches tracking results for a batch of tracking numbers,
// keyed by number.
type Provider interface {
	Name() string
	Fetch(numbers []string) (map[string]TrackingResult, error)
}

// BrowserProvider is a Provider that drives a user's browser and can be
// pointed at a specific browser endpoint per household profile ("" = the
// global BRAVE_CDP_URL). profileID attributes rows the browser discovers.
type BrowserProvider interface {
	Provider
	FetchInBrowser(numbers []string, browser string, profileID int64) (map[string]TrackingResult, error)
}

// ProvidersFor builds the carrier->provider map from config. Official API
// credentials take precedence; the user's browser (CDP)
// is the keyless fallback for every carrier. d (may be nil) lets the CDP
// providers persist their tracker tab id across restarts.
func ProvidersFor(cfg *config.Config, d *db.DB) map[string]Provider {
	if !cfg.TrackEnabled {
		return map[string]Provider{}
	}
	tokens := &TokenCache{}
	out := map[string]Provider{}
	if cfg.USPSClientID != "" && cfg.USPSClientSecret != "" {
		out["usps"] = &uspsProvider{cfg: cfg, tokens: tokens}
	} else if cfg.BraveCDPURL != "" {
		out["usps"] = newCDPProvider(cfg, uspsProfile(), d)
	}
	if cfg.FedexClientID != "" && cfg.FedexClientSecret != "" {
		out["fedex"] = &fedexProvider{cfg: cfg, tokens: tokens}
	} else if cfg.BraveCDPURL != "" {
		out["fedex"] = newCDPProvider(cfg, fedexProfile(), d)
	}
	if cfg.UpsClientID != "" && cfg.UpsClientSecret != "" {
		out["ups"] = &upsProvider{cfg: cfg, tokens: tokens}
	} else if cfg.BraveCDPURL != "" {
		out["ups"] = newCDPProvider(cfg, upsProfile(), d)
	}
	// OnTrac: keyless public JSON API — no credentials, always available.
	out["ontrac"] = &ontracProvider{}
	// Amazon Logistics: the per-package tracker is login-only, so it runs
	// through the user's signed-in browser (CDP) — never an API.
	if cfg.BraveCDPURL != "" {
		out["amazon"] = newAmazonProvider(cfg, d)
	}
	return out
}
