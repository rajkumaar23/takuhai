// Carrier providers: official APIs (USPS/FedEx/UPS), the keyless camofox
// browser service (UPS), and the user's trusted browser over CDP (FedEx).
package tracking

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/rajkumaar23/takuhai/internal/cdp"
	"github.com/rajkumaar23/takuhai/internal/config"
)

// filterNums drops empty numbers and caps the batch (limit <= 0 = no cap).
func filterNums(numbers []string, limit int) []string {
	var out []string
	for _, n := range numbers {
		if n == "" {
			continue
		}
		out = append(out, n)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func expiresIn(m map[string]any, def int) int {
	if v, ok := m["expires_in"].(float64); ok && v > 0 {
		return int(v)
	}
	return def
}

// --- USPS (official API) ---------------------------------------------------

type uspsProvider struct {
	cfg    *config.Config
	tokens *TokenCache
}

func (p *uspsProvider) Name() string { return "usps" }

func (p *uspsProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	nums := filterNums(numbers, 35)
	if len(nums) == 0 {
		return map[string]TrackingResult{}, nil
	}
	token, err := p.tokens.Get("usps", func() (string, int, error) {
		resp, err := postJSON(uspsTokenURL, map[string]string{}, map[string]any{
			"client_id":     p.cfg.USPSClientID,
			"client_secret": p.cfg.USPSClientSecret,
			"grant_type":    "client_credentials",
		})
		if err != nil {
			return "", 0, err
		}
		return mStr(resp, "access_token"), expiresIn(resp, 28800), nil
	})
	if err != nil {
		return nil, fmt.Errorf("usps token: %w", err)
	}
	resp, err := postJSON(uspsTrackURL,
		map[string]string{"Authorization": "Bearer " + token},
		map[string]any{"trackingNumbers": nums})
	if err != nil {
		return nil, fmt.Errorf("usps track: %w", err)
	}
	return ParseUSPS(resp), nil
}

// --- FedEx (official API) --------------------------------------------------

type fedexProvider struct {
	cfg    *config.Config
	tokens *TokenCache
}

func (p *fedexProvider) Name() string { return "fedex" }

func (p *fedexProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	nums := filterNums(numbers, 50)
	if len(nums) == 0 {
		return map[string]TrackingResult{}, nil
	}
	token, err := p.tokens.Get("fedex", func() (string, int, error) {
		resp, err := postForm(fedexTokenURL, map[string]string{}, map[string]string{
			"grant_type":    "client_credentials",
			"client_id":     p.cfg.FedexClientID,
			"client_secret": p.cfg.FedexClientSecret,
		})
		if err != nil {
			return "", 0, err
		}
		return mStr(resp, "access_token"), expiresIn(resp, 3600), nil
	})
	if err != nil {
		return nil, fmt.Errorf("fedex token: %w", err)
	}
	requestInfo := make([]any, 0, len(nums))
	for _, n := range nums {
		requestInfo = append(requestInfo, map[string]any{
			"trackNumberInfo": map[string]any{"trackingNumber": n},
		})
	}
	resp, err := postJSON(fedexTrackURL,
		map[string]string{"Authorization": "Bearer " + token},
		map[string]any{"includeDetailRecords": false, "trackRequestInfo": requestInfo})
	if err != nil {
		return nil, fmt.Errorf("fedex track: %w", err)
	}
	return ParseFedex(resp), nil
}

// --- UPS (official API) -----------------------------------------------------

type upsProvider struct {
	cfg    *config.Config
	tokens *TokenCache
}

func (p *upsProvider) Name() string { return "ups" }

func (p *upsProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	for _, n := range filterNums(numbers, 0) {
		token, err := p.tokens.Get("ups", func() (string, int, error) {
			basic := base64.StdEncoding.EncodeToString(
				[]byte(p.cfg.UpsClientID + ":" + p.cfg.UpsClientSecret))
			resp, err := postForm(p.cfg.UpsBaseURL+"/security/v1/oauth/token",
				map[string]string{"Authorization": "Basic " + basic},
				map[string]string{"grant_type": "client_credentials"})
			if err != nil {
				return "", 0, err
			}
			return mStr(resp, "access_token"), expiresIn(resp, 900), nil
		})
		if err != nil {
			slog.Warn("ups track skipped", "tn", n, "err", err)
			continue
		}
		resp, err := req(p.cfg.UpsBaseURL+"/api/track/v1/details/"+url.QueryEscape(n)+"?locale=en_US",
			map[string]string{
				"Authorization":  "Bearer " + token,
				"transId":        randomHex(16),
				"transactionSrc": "takuhai",
			}, nil, "GET")
		if err != nil {
			slog.Warn("ups track failed", "tn", n, "err", err)
			continue
		}
		out[n] = ParseUPS(resp)
		time.Sleep(200 * time.Millisecond) // be polite; one request per number
	}
	return out, nil
}

// --- UPS via camofox-browser (keyless) ------------------------------------

// --- FedEx via the user's trusted browser (CDP) ---------------------------

const (
	fedexShowDetailsJS = `(() => { const b=[...document.querySelectorAll('a,button')]
		.find(x=>/view more details/i.test(x.textContent||''));
		if(b){b.click(); return 1} return 0; })()`
	innerTextJS = `(document.body.innerText||'').replace(/\s+/g,' ')`
	rawTextJS   = `(document.body.innerText||'')`
)

func mustEval(sess *cdp.Session, ctx context.Context, expr string) any {
	v, err := sess.Evaluate(ctx, expr)
	if err != nil {
		return ""
	}
	return v
}
