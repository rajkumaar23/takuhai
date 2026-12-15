// Package orders extracts retailer ORDER records from mailbox mail and
// reconciles them against tracked shipments.
//
// The shipment pipeline only stores mail that carries a tracking number, so
// order confirmations (which usually don't) never reach the database —
// packages end up as anonymous tracking numbers. This package closes the
// loop: it recognises order emails (retailer + order number + lifecycle
// signals), stores them, and links shipments to the order they belong to.
// Reconcile then reports the mismatches: active shipments with no order,
// orders nobody is tracking, and duplicate tracking of one package.
//
// Extraction is deliberately deterministic (regex + sender-domain table).
// When a field can't be found it stays empty — the shipment's own
// item_summary (carrier mail / AI extractor) still labels the card.
package orders

import (
	"regexp"
	"strings"

	"github.com/rajkumaar23/takuhai/internal/carriers"
	"github.com/rajkumaar23/takuhai/internal/parser"
)

// Order is one retailer order, merged across all its emails.
type Order struct {
	Retailer        string   // "Target", "eBay", … ("" when unknown)
	OrderRef        string   // retailer order number ("" when not found)
	Items           []string // best-effort item titles
	Status          string   // lifecycle signal of the newest email
	Subject         string   // subject of the newest email
	MessageID       string   // Message-ID of the newest email
	EmailDate       string   // date of the newest email (ISO or "")
	SenderDomain    string
	TrackingNumbers []string // TNs seen in this order's emails (for linking)
}

// Lifecycle signals, newest-email wins. Ordered by specificity where it
// matters (a "refund" email must not be overridden by a stale "shipped").
var statusSignals = []struct {
	status string
	pats   []*regexp.Regexp
}{
	{"refunded", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\brefund(?:ed|ing)?\b`),
	}},
	{"canceled", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bcancel(?:ed|lation|ing)?\b`),
	}},
	{"delivered", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:has |have |were |was )?delivered\b`),
		regexp.MustCompile(`(?i)\bitems? (?:have |has )?arrived\b`),
		regexp.MustCompile(`(?i)\barrived (?:today|on [A-Za-z]+ \d{1,2})\b`),
		regexp.MustCompile(`(?im)\byour (?:package|item|order) (?:has |have |was )?arrived\b`),
	}},
	{"out_for_delivery", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bout for delivery\b`),
	}},
	{"in_transit", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bon its way\b`),
		regexp.MustCompile(`(?i)\bin transit\b`),
	}},
	{"shipped", []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bshipped\b`),
		regexp.MustCompile(`(?i)\bis on the way\b`),
	}},
	{"confirmed", []*regexp.Regexp{
		regexp.MustCompile(`(?i)thanks for shopping`),
		regexp.MustCompile(`(?i)order (?:confirmation|confirmed|received)`),
		regexp.MustCompile(`(?i)\breceived (?:your )?order\b`),
		regexp.MustCompile(`(?i)\breceipt\b`),
	}},
}

// orderMarkers gate recognition: the mail must talk about an order.
var orderMarkers = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\border\s*#`),
	regexp.MustCompile(`(?i)\border\s+(?:number|no\.?)\b`),
	regexp.MustCompile(`(?i)\byour order\b`),
	regexp.MustCompile(`(?i)thanks for shopping`),
	regexp.MustCompile(`(?i)\border (?:confirmation|confirmed|received|has shipped|is on the way)`),
	regexp.MustCompile(`(?i)\bitems? from order\b`),
	regexp.MustCompile(`(?i)\bshipment from order\b`),
	regexp.MustCompile(`(?i)\border summary\b`),
}

// orderRefPats pull the retailer's order number out of subject+body.
var orderRefPats = []*regexp.Regexp{
	// "order #123456789012345", "order number: LV000000", "Order #112-…"
	regexp.MustCompile(`(?i)(?:order|confirmation|reference|reservation)\s*(?:#|number|no\.?)\s*[:#]?\s*([0-9A-Za-z][0-9A-Za-z\-]{4,24})`),
	// "#LV000000", "#123456789012345", "#112-0000000-0000000"
	regexp.MustCompile(`#([0-9A-Za-z][0-9A-Za-z\-]{5,24})\b`),
	// "Your order 1234567890 has shipped" — bare number after "order".
	regexp.MustCompile(`(?i)\border\s+(\d{7,20})\b`),
}

// itemPats pull item titles from "Item: …" / "Product: …" lines.
var itemPats = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:item|product|description)(?:s)?\s*[:]\s*([^\n]{3,120})`),
}

// retailerDomains maps sender domains to retailer names (suffix-matched).
var retailerDomains = map[string]string{
	"target.com":        "Target",
	"ebay.com":          "eBay",
	"ebay.co.uk":        "eBay",
	"ebay.de":           "eBay",
	"amazon.com":        "Amazon",
	"amazon.in":         "Amazon",
	"amazonpay.in":      "Amazon",
	"abercrombie.com":   "Abercrombie",
	"nordstrom.com":     "Nordstrom",
	"nordstromrack.com": "Nordstrom",
	"bestbuy.com":       "Best Buy",
	"costco.com":        "Costco",
	"walmart.com":       "Walmart",
	"chewy.com":         "Chewy",
	"calvinklein.com":   "Calvin Klein",
	"hollisterco.com":   "Hollister",
	"ae.com":            "American Eagle",
	"oldnavy.com":       "Old Navy",
	"gap.com":           "Gap",
	"zappos.com":        "Zappos",
	"newegg.com":        "Newegg",
	"homedepot.com":     "Home Depot",
	"lowes.com":         "Lowe's",
	"target.ca":         "Target",
	"ebay.ca":           "eBay",
	"amazon.ca":         "Amazon",
	"amazon.co.uk":      "Amazon",
	"amazon.de":         "Amazon",
}

// nonOrderDomains are senders that say "order" but aren't retail orders we
// want to track (food delivery, lockers, banks, cinemas, …).
var nonOrderDomains = []string{
	"doordash.com", "uber.com", "lyftmail.com", "luxerone.com",
	"grubhub.com", "deliveroo.com", "instacart.com",
	"ubereats.com", "shakeshackapp.com", "dominos.com",
	"cinemark.com", "capitalone.com", "citi.com", "schwab.com",
	"fidelity.com", "americanexpress.com",
}

// carrierSenderRe excludes carrier mails: those are shipment mail and the
// shipment pipeline already owns them.
func isCarrierSender(domain string) bool {
	for _, c := range carriers.All {
		for _, d := range c.Domains {
			if domain == d || strings.HasSuffix(domain, "."+d) {
				return true
			}
		}
	}
	return false
}

// IsOrderEmail reports whether a parsed email looks like a retailer order
// mail (as opposed to carrier shipment mail or unrelated noise).
func IsOrderEmail(p parser.Parsed) bool {
	domain := senderDomain(p.SenderEmail)
	if domain == "" || isCarrierSender(domain) {
		return false
	}
	for _, d := range nonOrderDomains {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return false
		}
	}
	text := p.Subject + "\n" + p.BodyText + "\n" + p.BodyHTML
	for _, rx := range orderMarkers {
		if rx.MatchString(text) {
			return true
		}
	}
	return false
}

// unicodeSpaces matches the exotic spaces retailer templates sprinkle
// around labels ("Order number:\u00a0123"). Go's \s does not match them.
var unicodeSpaces = regexp.MustCompile(`[\x{00a0}\x{2007}\x{202f}]`)

// Extract parses an order mail into an Order. Returns nil when the mail is
// not an order mail. Never panics.
func Extract(p parser.Parsed) *Order {
	if !IsOrderEmail(p) {
		return nil
	}
	domain := senderDomain(p.SenderEmail)
	text := p.Subject + "\n" + p.BodyText
	if p.BodyHTML != "" && p.BodyHTML != p.BodyText {
		text += "\n" + p.BodyHTML
	}
	// Normalize exotic spaces so ref/item patterns see through them.
	text = unicodeSpaces.ReplaceAllString(text, " ")

	o := &Order{
		Retailer:     retailerFor(domain),
		MessageID:    p.MessageID,
		EmailDate:    p.DateISO,
		SenderDomain: domain,
		Subject:      truncate(p.Subject, 200),
	}

	// Order reference: first pattern that yields a plausible number.
	for _, rx := range orderRefPats {
		if m := rx.FindStringSubmatch(text); m != nil {
			ref := normalizeRef(m[1])
			if ref != "" {
				o.OrderRef = ref
				break
			}
		}
	}

	// Items: best-effort "Item: …" lines. Sanitized (zero-width chars,
	// soft hyphens, leftover HTML entities) so template junk neither
	// pollutes the label nor defeats dedupe.
	seen := map[string]bool{}
	for _, rx := range itemPats {
		for _, m := range rx.FindAllStringSubmatch(text, -1) {
			item := sanitizeItem(m[1])
			key := strings.ToLower(item)
			if item == "" || seen[key] || len(item) < 3 {
				continue
			}
			seen[key] = true
			o.Items = append(o.Items, truncate(item, 120))
			if len(o.Items) >= 6 {
				break
			}
		}
	}

	// Lifecycle signal from the subject first, then the body.
	for _, src := range []string{p.Subject, p.BodyText} {
		if src == "" {
			continue
		}
		for _, sig := range statusSignals {
			for _, rx := range sig.pats {
				if rx.MatchString(src) {
					o.Status = sig.status
					break
				}
			}
			if o.Status != "" {
				break
			}
		}
		if o.Status != "" {
			break
		}
	}

	// Tracking numbers this order's mail mentions — used to link shipments.
	o.TrackingNumbers = findOrderTNs(text, p.Links)
	return o
}

// findOrderTNs collects high-confidence tracking numbers from an order
// mail: numbers riding on carrier URLs (precise) plus unambiguous shapes
// in the text (UPS 1Z…, USPS 9…, OnTrac 1L…). Bare digit runs are only
// accepted next to a carrier brand word, so order IDs stay out.
func findOrderTNs(text string, links []string) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(tn string) {
		if tn != "" && !seen[tn] {
			seen[tn] = true
			out = append(out, tn)
		}
	}
	if tn, _ := carriers.FindInURLs(links); tn != "" {
		add(tn)
	}
	low := strings.ToLower(text)
	upsRe := regexp.MustCompile(`\b(1Z[0-9A-Z]{16})\b`)
	for _, m := range upsRe.FindAllString(text, -1) {
		add(m)
	}
	uspsRe := regexp.MustCompile(`\b(9[0-9]{19,25})\b`)
	for _, m := range uspsRe.FindAllString(text, -1) {
		add(m)
	}
	ontracRe := regexp.MustCompile(`\b(1L[A-Z0-9]{10,16})\b`)
	for _, m := range ontracRe.FindAllString(text, -1) {
		add(m)
	}
	if strings.Contains(low, "fedex") || strings.Contains(low, "fdx") {
		fedexRe := regexp.MustCompile(`\b(\d{12})\b`)
		for _, m := range fedexRe.FindAllString(text, -1) {
			add(m)
		}
	}
	return out
}

func retailerFor(domain string) string {
	if domain == "" {
		return ""
	}
	if name, ok := retailerDomains[domain]; ok {
		return name
	}
	for d, name := range retailerDomains {
		if strings.HasSuffix(domain, "."+d) {
			return name
		}
	}
	// Unknown domain: title-case the base label ("candidatelabs.com" →
	// "Candidatelabs"). Generic mail infra domains stay unknown.
	base := strings.Split(domain, ".")[0]
	switch base {
	case "mail", "email", "notify", "notification", "notifications",
		"shopify", "sendgrid", "em", "e", "e-confirmation", "offers",
		"e-offers", "info", "news", "marketing", "updates", "deals",
		"orders", "t", "tm":
		return ""
	}
	return strings.ToUpper(base[:1]) + base[1:]
}

func senderDomain(senderEmail string) string {
	addr := strings.ToLower(strings.TrimSpace(senderEmail))
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return ""
	}
	return strings.TrimRight(addr[at+1:], "> ")
}

// normalizeRef cleans a candidate order number: strip leading punctuation,
// reject anything without at least one digit (pure-word captures are page
// chrome, not order IDs).
func normalizeRef(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#: ")
	if s == "" || len(s) < 5 || len(s) > 25 {
		return ""
	}
	hasDigit := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return ""
	}
	return s
}

// zwRe matches zero-width / soft-hyphen characters and leftover HTML
// entity text that template markup leaves behind in extracted items.
var zwRe = regexp.MustCompile(`[\x{200b}\x{200c}\x{200d}\x{2060}\x{feff}\x{00ad}]|&[a-zA-Z]+;`)

// sanitizeItem cleans a captured item title: zero-width characters,
// soft hyphens, and leftover entities go; whitespace collapses.
func sanitizeItem(s string) string {
	s = zwRe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
