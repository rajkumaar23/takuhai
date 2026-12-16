// Package parser turns a raw email into shipment facts.
//
// Two stages: ParseMessage extracts headers/body (net/mail + a small MIME
// walker), ExtractFacts applies the carrier playbooks (detection, status
// keywords, ETA, order refs). Everything is best-effort: missing pieces
// stay empty strings and the UI fills them from the tracking link.
package parser

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rajkumaar23/takuhai/internal/carriers"
)

// Parsed is the header/body extraction result.
type Parsed struct {
	MessageID   string
	Sender      string
	SenderEmail string
	Subject     string
	DateISO     string // "" when unparseable
	BodyText    string
	BodyHTML    string   // HTML-stripped visible text (the plain part can omit it)
	Links       []string // href/src URLs from HTML parts (tracking links)
}

// Fact is the shipment fact set extracted from a parsed email.
type Fact struct {
	MessageID      string
	Sender         string
	SenderEmail    string
	Subject        string
	Carrier        string // "unknown" when not detected
	CarrierLabel   string
	TrackingNumber string
	Status         string // "" when unknown
	OrderRef       string
	ItemSummary    string
	ETA            string
	EmailDate      string
}

// --- status keywords (checked on subject first, then body) -----------------
// Order matters: most specific / most advanced first.
var statusPatterns = []struct {
	status   string
	patterns []*regexp.Regexp
}{
	{"delivered", []*regexp.Regexp{
		regexp.MustCompile(`\bwas delivered\b`),
		regexp.MustCompile(`\bhas been delivered\b`),
		regexp.MustCompile(`\bdelivered on\b`),
		regexp.MustCompile(`\bdelivery (?:confirmation|complete|completed|successful)\b`),
		regexp.MustCompile(`\byour (?:package|order|item|delivery|shipment) (?:was |has been )?delivered\b`),
		regexp.MustCompile(`\bpackage delivered\b`),
		regexp.MustCompile(`\b(?:item|package) delivered\b`),
	}},
	{"out_for_delivery", []*regexp.Regexp{
		regexp.MustCompile(`\bout for delivery\b`),
	}},
	{"in_transit", []*regexp.Regexp{
		regexp.MustCompile(`\bin transit\b`),
		regexp.MustCompile(`\barrived at (?:a |the )?(?:facility|hub|sorting center|regional) `),
		regexp.MustCompile(`\bdeparted (?:the )?(?:facility|hub|sorting center)\b`),
	}},
	{"shipped", []*regexp.Regexp{
		regexp.MustCompile(`\bhas shipped\b`),
		regexp.MustCompile(`\bhave shipped\b`),
		regexp.MustCompile(`\bshipped\b`),
		regexp.MustCompile(`\bon its way\b`),
		regexp.MustCompile(`\bis on the way\b`),
		regexp.MustCompile(`\bleft the (?:facility|warehouse|fulfillment center)\b`),
		regexp.MustCompile(`\byour (?:package|order|shipment) (?:has )?(?:shipped|is on the way)\b`),
	}},
}

// negationRe invalidates a status match right before it.
var negationRe = regexp.MustCompile(`(?i)(?:not|n't|hasn't|haven't|wasn't|weren't|never|delayed)\s*$`)

// --- ETA extraction ---------------------------------------------------------
const dateCap = `((?:[A-Za-z]+,?\s*(?:[A-Za-z]+)?\s*\d{1,2}(?:,?\s*\d{4})?` +
	`|\d{1,2}/\d{1,2}/\d{4}|\d{4}-\d{2}-\d{2}))`

var etaPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)expected(?:ed)?\s+(?:delivery|arrival)\s+(?:by|on)\s+` + dateCap),
	regexp.MustCompile(`(?i)expected(?:ed)?\s+(?:delivery|arrival)\s*(?:date)?\s*[:\s]+` + dateCap),
	regexp.MustCompile(`(?i)delivery\s+(?:date|is|scheduled)\s*(?:for)?[:\s]+` + dateCap),
	regexp.MustCompile(`(?i)(?:arrive|delivered|deliver)\s+(?:by|on)\s+` + dateCap),
	regexp.MustCompile(`(?i)est(?:imated)?\s+(?:delivery|arrival)\s*[:\s]+` + dateCap),
}

var dateFormats = []struct {
	layout  string
	hasYear bool
}{
	{"Monday, January 2", false},
	{"Monday, January 2, 2006", true},
	{"January 2", false},
	{"January 2, 2006", true},
	{"Jan 2", false},
	{"Jan 2, 2006", true},
	{"2 January", false},
	{"2 January 2006", true},
	{"01/02/2006", true},
	{"2006-01-02", true},
}

var (
	monthDayRe = regexp.MustCompile(`[A-Z][a-z]+\s+\d{1,2}(?:,\s*\d{4})?`)
	slashRe    = regexp.MustCompile(`\d{1,2}/\d{1,2}/\d{4}`)
	isoRe      = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
)

var orderRefRe = regexp.MustCompile(
	`(?i)(?:order|confirmation|reference|reservation)\s*(?:#|number|no\.?|#)\s*[:#]?\s*([0-9A-Za-z][0-9A-Za-z\-]{4,24})`)

var itemRe = regexp.MustCompile(`(?:item|product|description)(?:s)?\s*[:]\s*([^\n]{3,120})`)

var wsRe = regexp.MustCompile(`\s+`)

// --- header decoding --------------------------------------------------------

var encodedWordRe = regexp.MustCompile(`(?i)=\?([^?]+)\?([bq])\?([^?]*)\?=`)

// softBreakRe matches the whitespace BETWEEN two adjacent encoded-words:
// the first word ends "?=" and the next starts "=?". RFC 2047 §6.2: that
// whitespace is a soft encoding boundary and must be dropped — keeping it
// splits tokens (tracking numbers!) that were folded across encoded-words,
// e.g. a subject line-wrapped mid-number.
var softBreakRe = regexp.MustCompile(`(?i)(\?=)[ \t\r\n]+(=\?[^?]*\?[bq]\?)`)

// decodeHeaderWord decodes RFC 2047 encoded-words (=?utf-8?B?...?=) in place,
// returning a trimmed plain string.
func decodeHeaderWord(value string) string {
	if value == "" {
		return ""
	}
	if !strings.Contains(value, "=?") {
		return strings.TrimSpace(value)
	}
	// Drop soft-break whitespace repeatedly so chains of three or more
	// encoded-words converge.
	for {
		replaced := softBreakRe.ReplaceAllString(value, "$1$2")
		if replaced == value {
			break
		}
		value = replaced
	}
	return strings.TrimSpace(encodedWordRe.ReplaceAllStringFunc(value, func(m string) string {
		g := encodedWordRe.FindStringSubmatch(m)
		if g == nil {
			return m
		}
		charset, enc, payload := g[1], strings.ToLower(g[2]), g[3]
		var decoded []byte
		if enc == "b" {
			decoded = lenientB64(payload)
		} else {
			decoded = qDecode(payload)
		}
		return string(charsetToUTF8(charset, decoded))
	}))
}

func qDecode(payload string) []byte {
	payload = strings.ReplaceAll(payload, "_", " ")
	var out []byte
	for i := 0; i < len(payload); i++ {
		if payload[i] == '=' && i+2 < len(payload) {
			if b, err := strconv.ParseUint(payload[i+1:i+3], 16, 8); err == nil {
				out = append(out, byte(b))
				i += 2
				continue
			}
		}
		out = append(out, payload[i])
	}
	return out
}

func lenientB64(s string) []byte {
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if dec, err := base64.StdEncoding.DecodeString(clean); err == nil {
		return dec
	}
	if dec, err := base64.RawStdEncoding.DecodeString(clean); err == nil {
		return dec
	}
	return nil
}

// charsetToUTF8 converts decoded bytes to a UTF-8 string. Declared UTF-8
// (or valid UTF-8 under an unknown charset) passes through; single-byte
// charsets (and invalid UTF-8) fall back to a Latin-1 mapping, which covers
// iso-8859-1 and is close enough for windows-1252.
func charsetToUTF8(charset string, b []byte) []byte {
	cs := strings.ToLower(strings.TrimSpace(charset))
	singleByte := strings.Contains(cs, "8859") || strings.Contains(cs, "latin") ||
		strings.Contains(cs, "1252")
	if !singleByte && utf8.Valid(b) {
		return b
	}
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		if c < 0x80 {
			out = append(out, c)
		} else {
			out = appendRune(out, rune(c))
		}
	}
	return out
}

func appendRune(out []byte, r rune) []byte {
	var buf [4]byte
	n := utf8.EncodeRune(buf[:], r)
	return append(out, buf[:n]...)
}

// --- HTML stripping ---------------------------------------------------------

var (
	brRe     = regexp.MustCompile(`(?i)<(?:br|/p|/div|/tr|/li|/h[1-6])\s*/?>`)
	scriptRe = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	styleRe  = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	tagRe    = regexp.MustCompile(`(?s)<[^>]+>`)
	spaceRe  = regexp.MustCompile(`[ \t]+`)
	nlRe     = regexp.MustCompile(`\n\s*\n+`)
)

func stripHTML(raw string) string {
	txt := brRe.ReplaceAllString(raw, "\n")
	txt = scriptRe.ReplaceAllString(txt, " ")
	txt = styleRe.ReplaceAllString(txt, " ")
	txt = tagRe.ReplaceAllString(txt, " ")
	txt = htmlUnescape(txt)
	txt = spaceRe.ReplaceAllString(txt, " ")
	return strings.TrimSpace(nlRe.ReplaceAllString(txt, "\n"))
}

var entityRe = regexp.MustCompile(`&(#\d+|#[xX][0-9a-fA-F]+|[a-zA-Z]+);`)

func htmlUnescape(s string) string {
	return entityRe.ReplaceAllStringFunc(s, func(m string) string {
		body := m[1 : len(m)-1]
		switch {
		case strings.HasPrefix(body, "#x"), strings.HasPrefix(body, "#X"):
			if n, err := strconv.ParseUint(body[2:], 16, 32); err == nil {
				return string(rune(n))
			}
		case strings.HasPrefix(body, "#"):
			if n, err := strconv.ParseUint(body[1:], 10, 32); err == nil {
				return string(rune(n))
			}
		case strings.EqualFold(body, "amp"):
			return "&"
		case strings.EqualFold(body, "lt"):
			return "<"
		case strings.EqualFold(body, "gt"):
			return ">"
		case strings.EqualFold(body, "quot"):
			return `"`
		case strings.EqualFold(body, "apos"):
			return "'"
		case strings.EqualFold(body, "nbsp"):
			return " "
		case strings.EqualFold(body, "zwnj"):
			return "\u200c"
		case strings.EqualFold(body, "zwj"):
			return "\u200d"
		case strings.EqualFold(body, "shy"):
			return "\u00ad"
		}
		return m
	})
}

// --- MIME walking ----------------------------------------------------------

func dispositionOf(get func(string) string) string {
	v, _, _ := mime.ParseMediaType(get("Content-Disposition"))
	return strings.ToLower(v)
}

func walkPart(r io.Reader, get func(string) string, texts, htmls *[]string) {
	ct := get("Content-Type")
	mediatype, params, _ := mime.ParseMediaType(ct)
	if mediatype == "" {
		mediatype = "text/plain" // missing Content-Type defaults to plain text
	}
	if strings.HasPrefix(mediatype, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		mr := multipart.NewReader(r, boundary)
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			if dispositionOf(p.Header.Get) == "attachment" {
				_ = p.Close()
				continue
			}
			walkPart(p, p.Header.Get, texts, htmls)
		}
		return
	}
	if dispositionOf(get) == "attachment" {
		return
	}
	switch mediatype {
	case "text/plain":
		*texts = append(*texts, decodeBody(r, params["charset"], get("Content-Transfer-Encoding")))
	case "text/html":
		*htmls = append(*htmls, decodeBody(r, params["charset"], get("Content-Transfer-Encoding")))
	}
}

func decodeBody(r io.Reader, charset, cteHeader string) string {
	raw, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		return ""
	}
	cte := strings.ToLower(strings.TrimSpace(cteHeader))
	switch cte {
	case "quoted-printable":
		if dec, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw))); err == nil {
			raw = dec
		}
	case "base64":
		if dec := lenientB64(string(raw)); dec != nil {
			raw = dec
		}
	}
	return string(charsetToUTF8(charset, raw))
}

// ParseMessage extracts headers and body text from raw email bytes. Never
// panics; malformed pieces degrade to empty strings.
func ParseMessage(raw []byte) Parsed {
	out := Parsed{}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return out
	}
	h := msg.Header

	messageID := strings.TrimSpace(h.Get("Message-ID"))
	if messageID == "" {
		// Synthesize a stable id so re-deliveries still dedupe.
		basis := fmt.Sprintf("%s|%s|%s|%s",
			h.Get("From"), h.Get("To"), h.Get("Subject"), h.Get("Date"))
		sum := sha1.Sum([]byte(basis))
		messageID = "<synthetic-" + fmt.Sprintf("%x", sum)[:16] + "@takuhai>"
	}
	out.MessageID = messageID

	out.Sender = decodeHeaderWord(h.Get("From"))
	if from := h.Get("From"); from != "" {
		if addr, err := mail.ParseAddress(from); err == nil {
			out.SenderEmail = strings.ToLower(addr.Address)
		}
	}
	out.Subject = decodeHeaderWord(h.Get("Subject"))

	if dateHeader := h.Get("Date"); dateHeader != "" {
		if dt, err := mail.ParseDate(dateHeader); err == nil {
			out.DateISO = dt.UTC().Format("2006-01-02T15:04:05Z")
		}
	}

	var texts, htmls []string
	walkPart(msg.Body, h.Get, &texts, &htmls)

	body := ""
	if len(texts) > 0 {
		body = strings.Join(texts, "\n")
	} else if len(htmls) > 0 {
		body = stripHTML(strings.Join(htmls, "\n"))
	}
	if runeLen(body) > 200_000 {
		body = string([]rune(body)[:200_000])
	}
	out.BodyText = body
	if len(htmls) > 0 {
		joined := strings.Join(htmls, "\n")
		out.Links = extractLinks(joined)
		out.BodyHTML = stripHTML(joined)
	}
	return out
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

var linkRe = regexp.MustCompile(`(?i)(?:href|src)\s*=\s*["']?([^"'\s>]+)`)

// extractLinks pulls href/src attribute values out of HTML so tracking
// numbers embedded in URLs stay available (stripHTML would drop them).
func extractLinks(html string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range linkRe.FindAllStringSubmatch(html, -1) {
		if u := m[1]; u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// --- fact extraction --------------------------------------------------------

func detectStatus(subject, body string) string {
	for _, source := range []string{subject, body} {
		if source == "" {
			continue
		}
		low := strings.ToLower(source)
		for _, sp := range statusPatterns {
			for _, pat := range sp.patterns {
				for _, m := range pat.FindAllStringIndex(low, -1) {
					start := m[0]
					preStart := start - 12
					if preStart < 0 {
						preStart = 0
					}
					if negationRe.MatchString(low[preStart:start]) {
						continue
					}
					return sp.status
				}
			}
		}
	}
	return ""
}

func dateCandidates(text string) []string {
	var out []string
	for _, m := range monthDayRe.FindAllString(text, -1) {
		out = append(out, m)
	}
	for _, m := range slashRe.FindAllString(text, -1) {
		out = append(out, m)
	}
	for _, m := range isoRe.FindAllString(text, -1) {
		out = append(out, m)
	}
	return out
}

// parseDateText parses "Tuesday, December 15" style text into YYYY-MM-DD.
func parseDateText(text, emailDateISO string) string {
	for _, candidate := range dateCandidates(text) {
		for _, f := range dateFormats {
			t, err := time.Parse(f.layout, candidate)
			if err != nil {
				continue
			}
			// No year in the text? Use the email's year; if that lands the
			// date >180 days in the past, roll to next year (Dec -> Jan).
			if !f.hasYear && len(emailDateISO) >= 10 {
				year, yErr := strconv.Atoi(emailDateISO[:4])
				if yErr != nil {
					continue
				}
				t = time.Date(year, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
				if ref, rErr := time.Parse("2006-01-02", emailDateISO[:10]); rErr == nil {
					days := int(ref.Sub(t).Hours() / 24)
					if days > 180 {
						t = time.Date(year+1, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
					}
				}
			}
			return t.Format("2006-01-02")
		}
	}
	return ""
}

// urlRe finds http(s) URLs in plain-text bodies.
var urlRe = regexp.MustCompile(`https?://[^\s<>"']+`)

// allURLs collects the email's URLs: the HTML href/src links plus any
// http(s) URLs appearing in the plain-text body.
func allURLs(p Parsed) []string {
	urls := append([]string{}, p.Links...)
	urls = append(urls, urlRe.FindAllString(p.BodyText, -1)...)
	return urls
}

// ExtractFacts applies the carrier playbooks to a parsed email.
func ExtractFacts(p Parsed) Fact {
	f := Fact{
		MessageID:   p.MessageID,
		Sender:      p.Sender,
		SenderEmail: p.SenderEmail,
		Subject:     p.Subject,
		EmailDate:   p.DateISO,
	}
	text := p.Subject + "\n" + p.BodyText

	// A tracking number only counts when the email is carrier-associated:
	// either it rides in a URL on a carrier's own domain (highest
	// confidence — the carrier comes from that domain), or the sender is a
	// carrier, whose prose numbers are legitimate. Everything else —
	// marketplaces, invoices, stray digits — extracts no number here and
	// falls through to the AI extractor in the mailbox layer, which reads
	// the whole email. That keeps order IDs out with no retailer
	// blocklists.
	carrier := carriers.ByDomain(p.SenderEmail)
	tn, urlCarrier := carriers.FindInURLs(allURLs(p))
	if tn != "" {
		carrier = urlCarrier
	} else if carrier != nil {
		tn, _ = carriers.FindTrackingNumber(text, carrier)
	}
	// Amazon Logistics: TBA numbers are unambiguous, and amazon.com can't be
	// a carrier sender domain (it is the order retailer's domain — see
	// carriers.All), so scan for the TBA shape directly instead of relying on
	// sender- or URL-based detection. Only the amazon patterns are tried, so
	// no other carrier's shapes can leak in here.
	if tn == "" {
		if amz := carriers.ByName("amazon"); amz != nil {
			for _, pat := range amz.TNPATTERNS {
				if m := pat.FindStringSubmatch(text); m != nil {
					tn, carrier = m[1], amz
					break
				}
			}
		}
	}

	f.Carrier = "unknown"
	f.CarrierLabel = ""
	if carrier != nil {
		f.Carrier = carrier.Name
		f.CarrierLabel = carrier.Label
	}
	f.TrackingNumber = tn
	f.Status = detectStatus(p.Subject, p.BodyText)

	// ETA scan also sees HTML-stripped text: HTML-only mails (most retailer
	// notices) carry the delivery date there and the plain part is empty.
	etaText := text
	if p.BodyHTML != "" && p.BodyHTML != p.BodyText {
		etaText += "\n" + p.BodyHTML
	}
	for _, pat := range etaPatterns {
		if m := pat.FindStringSubmatch(etaText); m != nil {
			f.ETA = parseDateText(m[1], p.DateISO)
			if f.ETA != "" {
				break
			}
		}
	}

	if m := orderRefRe.FindStringSubmatch(text); m != nil {
		f.OrderRef = strings.TrimSpace(m[1])
	}

	if m := itemRe.FindStringSubmatch(text); m != nil {
		f.ItemSummary = strings.TrimSpace(wsRe.ReplaceAllString(m[1], " "))
		if runeLen(f.ItemSummary) > 120 {
			f.ItemSummary = string([]rune(f.ItemSummary)[:120])
		}
	}
	// No subject fallback: the subject is "Expected Delivery by ..." noise,
	// not the item. ItemSummary stays empty unless a real item is found
	// (item:/product: line, the AI title, or a manual annotation).
	return f
}

// LooksLikeShipping gates persistence: a shipment must carry a tracking
// number. Blank-TN mail (USPS "your mail was delivered" notices, marketing)
// cannot be tracked and only clutters the board, so it is not stored.
func LooksLikeShipping(f Fact) bool {
	return f.TrackingNumber != ""
}
