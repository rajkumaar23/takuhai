//go:build smoke

// Live smoke test: runs the real CDP providers end-to-end through the user's
// trusted browser. Gated behind the "smoke" build tag + BRAVE_CDP_URL; the
// tracking numbers come from env so nothing sensitive is hardcoded.
//
//	BRAVE_CDP_URL=http://<your-mac-ip>:9224 \
//	SMOKE_UPS_TN=... SMOKE_USPS_TN=... \
//	go test -tags smoke ./internal/tracking/ -run TestLiveSmoke -v
package tracking

import (
	"os"
	"testing"

	"github.com/rajkumaar23/takuhai/internal/config"
)

func TestLiveSmoke(t *testing.T) {
	if os.Getenv("BRAVE_CDP_URL") == "" {
		t.Skip("set BRAVE_CDP_URL to run the live smoke test")
	}
	cfg := config.Load()
	provs := ProvidersFor(cfg)
	cases := []struct{ carrier, tnEnv string }{
		{"ups", "SMOKE_UPS_TN"},
		{"usps", "SMOKE_USPS_TN"},
		{"fedex", "SMOKE_FEDEX_TN"},
	}
	for _, c := range cases {
		tn := os.Getenv(c.tnEnv)
		if tn == "" {
			continue
		}
		p, ok := provs[c.carrier]
		if !ok {
			t.Errorf("%s: no provider built", c.carrier)
			continue
		}
		res, err := p.Fetch([]string{tn})
		r := res[tn]
		t.Logf("%s %s: err=%v status=%q detail=%q events=%d",
			c.carrier, tn, err, r.Status, r.Detail, len(r.Events))
		for _, e := range r.Events {
			t.Logf("    %s | %s | %s | %s", e.At, e.Stage, e.Description, e.Location)
		}
		if err != nil {
			t.Errorf("%s: fetch error: %v", c.carrier, err)
		}
	}
}