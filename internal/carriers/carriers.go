// Package carriers: sender domains, brand words, tracking-number patterns,
// and tracking-page URL templates for the supported carriers.
//
// Detection priority: sender domain > brand word in subject/body > tracking
// pattern. A shipment row is only created when a tracking number is found
// (or the sender is a known carrier domain with a clear shipping status) —
// this is what keeps ordinary mail out of the database.
package carriers

import (
	"net/url"
	"regexp"
	"strings"
)

// Carrier is one supported carrier's detection + tracking metadata.
type Carrier struct {
	Name       string
	Label      string
	Domains    []string
	Brands     []string
	TNPATTERNS []*regexp.Regexp
	TrackURL   string // template with {tn}
}

// All is the carrier registry (order = detection preference).
var All = []Carrier{
	{
		Name: "fedex", Label: "FedEx",
		Domains: []string{"fedex.com", "fedex.ca", "fedex.co.uk", "fedex.de",
			"fedex.fr", "fedex.com.au", "fedex.com.tr", "fedex.nl", "fedex.com.br"},
		Brands: []string{"fedex"},
		// 12 or 15 digit FedEx tracking numbers. Marketplace order numbers
		// that happen to match can't leak in: those mails aren'
		// carrier-associated, so no FedEx pattern is run over their text.
		TNPATTERNS: []*regexp.Regexp{
			regexp.MustCompile(`\b(\d{15})\b`),
			regexp.MustCompile(`\b(\d{12})\b`),
		},
		TrackURL: "https://www.fedex.com/fedextrack/?trknbr={tn}",
	},
	{
		Name: "ups", Label: "UPS",
		Domains: []string{"ups.com", "upsmail.com"},
		Brands:  []string{"ups", "united parcel service"},
		// 1Z################## (1Z + 16 alphanumerics) or 12-digit.
		TNPATTERNS: []*regexp.Regexp{
			regexp.MustCompile(`\b(1Z[A-Z0-9]{16})\b`),
			regexp.MustCompile(`\b(\d{12})\b`),
		},
		TrackURL: "https://www.ups.com/track?tracknum={tn}",
	},
	{
		Name: "usps", Label: "USPS",
		Domains: []string{"usps.com"},
		Brands:  []string{"usps", "united states postal"},
		// USPS tracking numbers start with 9 (9400…, 9300…, 9234…).
		// The old prefix list (9400|9200|93|94|95) missed 92xx numbers.
		// Length runs to 26 digits: parcel-locker / Informed Delivery
		// identifiers are longer than the classic 22-digit IMpb.
		TNPATTERNS: []*regexp.Regexp{
			regexp.MustCompile(`\b(9\d{19,25})\b`),
		},
		TrackURL: "https://tools.usps.com/go/TrackConfirmAction.action?tLabels={tn}",
	},
	{
		Name: "ontrac", Label: "OnTrac",
		Domains: []string{"ontrac.com"},
		Brands:  []string{"ontrac"},
		// OnTrac numbers are ~15 alphanumerics with no fixed prefix I can
		// trust yet, so email detection leans on the domain/brand above;
		// manual adds and the JSON provider need no pattern.
		TNPATTERNS: []*regexp.Regexp{},
		TrackURL:   "https://t.ontrac.com/Track/{tn}",
	},
	{
		Name: "amazon", Label: "Amazon",
		// amazon.com is deliberately NOT a sender domain: it is also the
		// order retailer's domain, and isCarrierSender would then make the
		// orders feature skip Amazon order mail. Amazon Logistics parcels
		// are detected by their unambiguous TBA number instead — the parser
		// scans for it directly (ExtractFacts), so no sender domain is needed.
		Domains: []string{},
		Brands:  []string{},
		// Amazon Logistics tracking numbers: TBA followed by 12 digits.
		TNPATTERNS: []*regexp.Regexp{
			regexp.MustCompile(`\b(TBA\d{12})\b`),
		},
		// No public {tn} tracking page — Amazon's tracker is per-package and
		// login-only; the amazon provider walks order-details → progress-tracker.
		TrackURL: "https://www.amazon.com/gp/your-account/order-history",
	},
	{
		Name: "aliexpress", Label: "AliExpress",
		// aliexpress.com is the order RETAILER's domain (like Amazon), never a
		// carrier sender domain, and the Cainiao tracking number only appears
		// on the login-only tracking page — so there is no email-side detection
		// or TN pattern here. The orders module owns AliExpress order mail; the
		// aliexpress sweeper walks each order's tracking page over CDP.
		Domains: []string{},
		Brands:  []string{},
		// Cainiao numbers vary (CNG…, LP…, last-mile carrier numbers), so no
		// single shape is trusted; the tracking page is the source of truth.
		TNPATTERNS: []*regexp.Regexp{},
		// The tracking page is keyed by ORDER id, not the tracking number; the
		// server builds the per-order URL from order_ref (see shipOut). This
		// base is the fallback when no order_ref is attached.
		TrackURL: "https://www.aliexpress.com/p/tracking/index.html",
	},
}

var byDomain = func() map[string]*Carrier {
	m := map[string]*Carrier{}
	for i := range All {
		for _, d := range All[i].Domains {
			m[d] = &All[i]
		}
	}
	return m
}()

// LabelFor returns the display label for a carrier name ("UPS" for "ups"),
// or "" when the name is unknown.
func LabelFor(name string) string {
	for _, c := range All {
		if c.Name == name {
			return c.Label
		}
	}
	return ""
}

// ByName returns the carrier with the given name, or nil.
func ByName(name string) *Carrier {
	for i := range All {
		if All[i].Name == name {
			return &All[i]
		}
	}
	return nil
}

// ByDomain returns the carrier for a sender address, or nil. Suffix-matches
// subdomains.
func ByDomain(senderEmail string) *Carrier {
	addr := strings.ToLower(strings.TrimSpace(senderEmail))
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return nil
	}
	domain := strings.TrimRight(addr[at+1:], "> ")
	if c, ok := byDomain[domain]; ok {
		return c
	}
	for d, c := range byDomain {
		if strings.HasSuffix(domain, "."+d) {
			return c
		}
	}
	return nil
}

// ByBrand returns the carrier whose brand word appears in the text
// (already lowercased).
func ByBrand(text string) *Carrier {
	for i := range All {
		for _, b := range All[i].Brands {
			if regexp.MustCompile(`\b` + regexp.QuoteMeta(b) + `\b`).MatchString(text) {
				return &All[i]
			}
		}
	}
	return nil
}

// FindTrackingNumber returns the first tracking-number-looking token. When
// carrier is given, only that carrier's patterns are tried first, then all
// carriers' patterns as fallback. Returns ("", nil) when nothing matches.
func FindTrackingNumber(text string, carrier *Carrier) (string, *Carrier) {
	if text == "" {
		return "", nil
	}
	order := make([]*Carrier, 0, len(All)+1)
	if carrier != nil {
		order = append(order, carrier)
	}
	for i := range All {
		if carrier == nil || &All[i] != carrier {
			order = append(order, &All[i])
		}
	}
	for _, c := range order {
		if c == nil {
			continue
		}
		for _, pat := range c.TNPATTERNS {
			if m := pat.FindStringSubmatch(text); m != nil {
				return m[1], c
			}
		}
	}
	return "", nil
}

// ByURLDomain returns the carrier whose domain hosts the URL, or nil.
// Tracking links live on the carrier's own domain (www.fedex.com,
// tools.usps.com, t.ontrac.com), so a URL's host identifies the carrier —
// and, crucially, a number only counts as a tracking number when it rides
// in one of these URLs.
func ByURLDomain(rawURL string) *Carrier {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil
	}
	for i := range All {
		for _, d := range All[i].Domains {
			if host == d || strings.HasSuffix(host, "."+d) {
				return &All[i]
			}
		}
	}
	return nil
}

// FindInURLs scans the email's URLs for tracking numbers riding on a
// carrier's own domain. This is the precision gate: order/item IDs from
// marketplaces and invoices never qualify, because their URLs aren't on a
// carrier domain. Returns the TN and the hosting carrier.
func FindInURLs(urls []string) (string, *Carrier) {
	for _, u := range urls {
		c := ByURLDomain(u)
		if c == nil {
			continue
		}
		for _, pat := range c.TNPATTERNS {
			if m := pat.FindStringSubmatch(u); m != nil {
				return m[1], c
			}
		}
	}
	return "", nil
}

// TrackURL renders the carrier's public tracking-page URL for a number.
func TrackURL(carrierName, trackingNumber string) string {
	for i := range All {
		if All[i].Name == carrierName {
			return strings.ReplaceAll(All[i].TrackURL, "{tn}", trackingNumber)
		}
	}
	return ""
}

// ontracShapeRe: OnTrac numbers have no registry pattern (domain/brand
// detection only), so plausibility falls back to a shape bound.
var ontracShapeRe = regexp.MustCompile(`^[A-Za-z0-9]{10,20}$`)

// PlausibleTN reports whether a tracking number fits the claimed carrier's
// number shapes. This is a hallucination guard, not a second opinion: the
// model decides WHAT the email says; this only rejects output that cannot
// be a real number for the claimed carrier (wrong length, wrong charset,
// digits invented from context). An unknown/empty carrier claim is accepted
// when ANY registry pattern matches the number.
func PlausibleTN(carrierName, tn string) bool {
	if tn == "" {
		return false
	}
	for i := range All {
		if All[i].Name != carrierName {
			continue
		}
		if len(All[i].TNPATTERNS) == 0 {
			return ontracShapeRe.MatchString(tn)
		}
		for _, pat := range All[i].TNPATTERNS {
			if pat.FindString(tn) == tn {
				return true
			}
		}
		return false // claimed a known carrier whose shapes don't fit
	}
	for i := range All {
		for _, pat := range All[i].TNPATTERNS {
			if pat.FindString(tn) == tn {
				return true
			}
		}
	}
	return false
}
