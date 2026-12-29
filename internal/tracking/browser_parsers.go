// Parsers for the browser-rendered UPS and USPS tracking pages. The
// history parsers work on the RAW innerText (line-structured): scans are
// clean "<stage> / <location> / <date>" line blocks, and that structure is
// what keeps the summary prose and page chrome out of scan fields. The
// summary parsers work on the whitespace-collapsed text. Structures
// verified against live captures (2026-12).
package tracking

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/db"
)

// --- shared line helpers ---------------------------------------------------

// textLines splits raw innerText into trimmed, non-empty lines.
func textLines(text string) []string {
	out := make([]string, 0, 64)
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// indexOfLine returns the index of the first line equal to s, or -1.
func indexOfLine(lines []string, s string) int {
	for i, l := range lines {
		if l == s {
			return i
		}
	}
	return -1
}

// matchStageExact returns the known stage that exactly matches the line
// (case-insensitive), or "".
func matchStageExact(line string, stages []string) string {
	low := strings.ToLower(line)
	for _, s := range stages {
		if low == strings.ToLower(s) {
			return s
		}
	}
	return ""
}

// --- UPS (browser-rendered) ------------------------------------------------

// Known UPS scan stages (exact, case-insensitive matches inside history
// blocks; sub-scans like "Arrived at Facility" double as description text).
var upsStages = []string{
	"Exception Delivered",
	"Processing at UPS Facility",
	"Pre-Shipment Info Sent to UPS",
	"Departed from Facility",
	"Arrived at Facility",
	"We Have Your Package",
	"Out for Delivery",
	"On the Way",
	"Label Created",
	"Delivered",
}

// UPS history date line: "MM/DD/YYYY" (the time follows on its own line).
var upsDateLineRe = regexp.MustCompile(`^\d{1,2}/\d{1,2}/\d{4}$`)

// UPS history time line: "12:03 P.M."
var upsTimeLineRe = regexp.MustCompile(`^(\d{1,2}):(\d{2})\s*([AP])\.?\s*\.?\s*M\.?$`)

// UPS summary regexes (collapsed text).
var (
	upsStatusRe  = regexp.MustCompile(`(?i)Delivery Notice\s+(.+?)\s+(?:check_circle|content_copy|\d)`)
	upsActiveRe  = regexp.MustCompile(`(Exception Delivered|Label Created|We Have Your Package|On the Way|Out for Delivery|Delivered|Processing at UPS Facility|Pre-Shipment Info Sent to UPS)\s+active`)
	upsEventRe   = regexp.MustCompile(`((?:Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day,\s+[A-Z][a-z]+ \d{1,2}[^.]*?\d{1,2}:\d{2}\s*[AP]\.?\s*M\.?)`)
	upsDelivToRe = regexp.MustCompile(`(?i)Delivered To:\s*([A-Z][A-Za-z .,]+)`)
	// upsEstRe captures the "Estimated delivery <window>" sentence, hopping
	// over the "help" link label UPS renders between the label and the date
	// (which used to bleed into the detail text). Window: "Saturday,
	// December 19, 2:00 P.M." optionally "- 6:00 P.M.".
	upsEstRe = regexp.MustCompile(`(?i)Estimated delivery\s*(?:help\s*)?((?:Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day,\s+[A-Z][a-z]+ \d{1,2}(?:,\s*\d{4})?(?:\s*,\s*\d{1,2}:\d{2}\s*[AP]\s*\.\s*M\s*\.?(?:\s*-\s*\d{1,2}:\d{2}\s*[AP]\s*\.\s*M\s*\.?)?)?)`)
)

// tidyDetail normalizes scraped detail text: fixes " ," spacing artifacts
// and collapses whitespace runs.
func tidyDetail(s string) string {
	s = strings.ReplaceAll(s, " ,", ",")
	return strings.Join(strings.Fields(s), " ")
}

// --- delivery-date (ETA) extraction ----------------------------------------

var (
	// "December 19", "December 19, 2026", or "December 19 2026"
	etaMonthRe = regexp.MustCompile(`(?i)\b(January|February|March|April|May|June|July|August|September|October|November|December)\s+(\d{1,2})(?:,?\s*(\d{4}))?`)
	// "12/19/2026" — US month/day/year, the form FedEx uses
	etaSlashRe = regexp.MustCompile(`\b(\d{1,2})/(\d{1,2})/(\d{4})\b`)
)

var etaMonths = map[string]int{
	"january": 1, "february": 2, "march": 3, "april": 4, "may": 5, "june": 6,
	"july": 7, "august": 8, "september": 9, "october": 10, "november": 11, "december": 12,
}

// etaDateToISO pulls a delivery date out of carrier page text and returns it
// as YYYY-MM-DD ("" when no date is present). Handles the forms the summary
// pages use: "M/D/YYYY" (FedEx) and "Month D[, ]YYYY" (UPS/USPS). A fragment
// with no year assumes the current year.
func etaDateToISO(s string) string {
	if s == "" {
		return ""
	}
	if m := etaSlashRe.FindStringSubmatch(s); m != nil {
		mo, _ := strconv.Atoi(m[1])
		d, _ := strconv.Atoi(m[2])
		yr, _ := strconv.Atoi(m[3])
		if mo >= 1 && mo <= 12 && d >= 1 && d <= 31 && yr >= 2000 && yr <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", yr, mo, d)
		}
	}
	// Day-first ("28 December 2026") MUST be tried before etaMonthRe: the
	// month-first regex would otherwise read "December 2026" as month=Dec,
	// day=20 (year assumed = current).
	if m := uspsEtaDayFirstRe.FindStringSubmatch(s); m != nil {
		mo := etaMonths[strings.ToLower(m[2])]
		d, _ := strconv.Atoi(m[1])
		yr, _ := strconv.Atoi(m[3])
		if mo >= 1 && mo <= 12 && d >= 1 && d <= 31 && yr >= 2000 && yr <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", yr, mo, d)
		}
	}
	if m := etaMonthRe.FindStringSubmatch(s); m != nil {
		mo := etaMonths[strings.ToLower(m[1])]
		d, _ := strconv.Atoi(m[2])
		yr := time.Now().UTC().Year()
		if m[3] != "" {
			yr, _ = strconv.Atoi(m[3])
		}
		if mo >= 1 && mo <= 12 && d >= 1 && d <= 31 && yr >= 2000 && yr <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", yr, mo, d)
		}
	}
	return ""
}

// ParseUPSSummary parses the rendered UPS summary page.
func ParseUPSSummary(text string) (pageSummary, bool) {
	low := strings.ToLower(text)
	if strings.Contains(low, "we're sorry") || strings.Contains(low, "no results") ||
		strings.Contains(low, "not found") {
		return pageSummary{}, false
	}
	status := ""
	if m := upsStatusRe.FindStringSubmatch(text); m != nil {
		status = strings.TrimSpace(m[1])
	}
	if status == "" {
		if m := upsActiveRe.FindStringSubmatch(text); m != nil {
			status = m[1]
		}
	}
	if status == "" {
		return pageSummary{}, false
	}
	detail := status
	eta := ""
	if m := upsEstRe.FindStringSubmatch(text); m != nil {
		detail = "Estimated delivery " + tidyDetail(m[1])
		eta = etaDateToISO(m[1])
	} else if m := upsEventRe.FindStringSubmatch(text); m != nil {
		detail = tidyDetail(m[1])
	} else if m := upsDelivToRe.FindStringSubmatch(text); m != nil {
		detail = status + " " + strings.TrimSpace(m[1])
	}
	// UPS phrases the estimate several ways ("Estimated delivery …",
	// "expected to arrive …"); whatever branch produced the detail, it
	// carries the date — pull the ETA from it when the estimate sentence
	// did not.
	if eta == "" {
		eta = etaDateToISO(detail)
	}
	return pageSummary{StatusText: status, Detail: detail, ETA: eta}, true
}

// ParseUPSHistoryText parses the expanded UPS "Package History" scan list
// from the RAW (line-structured) page text. A scan is a date line, an
// optional time line, a stage line, then description/location lines until
// the next scan or a section stop. Page chrome (icon-font names, fraud-
// warning links) is filtered; unknown stages are skipped rather than guessed.
func ParseUPSHistoryText(text string) []db.TrackingEventIn {
	lines := textLines(text)
	start := indexOfLine(lines, "Package History")
	if start < 0 {
		return nil
	}
	var events []db.TrackingEventIn
	i := start + 1
	for i < len(lines) {
		l := lines[i]
		if isUPSStopLine(l) {
			break
		}
		if !upsDateLineRe.MatchString(l) {
			i++
			continue
		}
		hh, mm := 0, "00"
		j := i + 1
		if j < len(lines) && upsTimeLineRe.MatchString(lines[j]) {
			m := upsTimeLineRe.FindStringSubmatch(lines[j])
			h, _ := strconv.Atoi(m[1])
			if strings.ToUpper(m[3]) == "P" && h != 12 {
				h += 12
			} else if strings.ToUpper(m[3]) == "A" && h == 12 {
				h = 0
			}
			hh, mm = h, m[2]
			j++ // consume the time line
		}
		var body []string
		for j < len(lines) {
			n := lines[j]
			if upsDateLineRe.MatchString(n) || isUPSStopLine(n) {
				break
			}
			j++
			if isUPSChromeLine(n) {
				continue
			}
			body = append(body, n)
		}
		i = j
		if len(body) == 0 {
			continue
		}
		stage := matchStageExact(body[0], upsStages)
		if stage == "" {
			continue // unknown stage — skip rather than guess
		}
		desc, loc := "", ""
		for _, b := range body[1:] {
			if matchStageExact(b, upsStages) != "" {
				if desc == "" {
					desc = b // sub-scan ("Arrived at Facility") — description
				}
				continue
			}
			if loc == "" && upsLocationOK(b) {
				loc = b
				continue
			}
			if desc == "" {
				desc = b
			}
		}
		yr, mo, d := parseSlashDate(l)
		events = append(events, db.TrackingEventIn{
			At:          fmt.Sprintf("%04d-%02d-%02dT%02d:%s", yr, mo, d, hh, mm),
			Stage:       stage,
			Description: desc,
			Location:    loc,
		})
	}
	return events
}

// isUPSStopLine reports whether a line ends the history section.
func isUPSStopLine(s string) bool {
	switch s {
	case "Shipment Details", "Support", "Proof of Delivery":
		return true
	}
	return false
}

// isUPSChromeLine reports whether a line is page furniture rather than
// scan content (icon-font names, fraud-warning links, UI labels).
func isUPSChromeLine(s string) bool {
	if strings.Contains(s, "chevron_right") || strings.Contains(s, "keyboard_arrow") {
		return true
	}
	switch s {
	case "lock", "Select Time Zone", "Local Time", "Copy Tracking Number",
		"check", "close", "help", "arrow_circle_right", "content_copy":
		return true
	}
	for _, m := range []string{"Stay Safe", "Avoid Fraud", "Received a text",
		"Notify Me", "Change My Delivery", "File a Claim", "Tips to Avoid",
		"Tracking number copied", "Create a profile", "Personalized discounts",
		"Saved addresses", "Tracking notifications"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// upsLocationOK reports whether a line looks like a location ("Ft Wayne,
// IN, United States", "SEATTLE WA DISTRIBUTION CENTER", "United States")
// rather than a description sentence.
func upsLocationOK(s string) bool {
	if s == "" || len(s) > 48 || strings.ContainsAny(s, ".?!:;") {
		return false
	}
	if s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	if strings.Contains(s, ",") {
		return true // "City, ST, Country"
	}
	low := strings.ToLower(s)
	for _, w := range []string{"center", "facility", "station", "hub", "locker",
		"terminal", "plaza", "depot"} {
		if strings.Contains(low, w) {
			return true
		}
	}
	fields := strings.Fields(s)
	if len(fields) == 0 || len(fields) > 3 {
		return false
	}
	for _, f := range fields {
		if f[0] < 'A' || f[0] > 'Z' {
			return false // a lowercase-starting word — prose
		}
	}
	return true
}

// parseSlashDate splits "MM/DD/YYYY".
func parseSlashDate(s string) (yr, mo, d int) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return 0, 0, 0
	}
	yr, _ = strconv.Atoi(parts[2])
	mo, _ = strconv.Atoi(parts[0])
	d, _ = strconv.Atoi(parts[1])
	return
}

// --- USPS (browser-rendered) -----------------------------------------------

// Known USPS scan stages (exact, case-insensitive). "Arrived at Hub" and
// "Preparing for Delivery" are real USPS scans seen in the wild.
var uspsStages = []string{
	"Pre-Shipment Info Sent to USPS",
	"Arrived at USPS Facility",
	"Departed USPS Facility",
	"Accepted at USPS Facility",
	"Processing at USPS Facility",
	"Arrived at USPS Regional Facility",
	"Departed USPS Regional Facility",
	"Arrived at Hub",
	"Preparing for Delivery",
	"Out for Delivery",
	"Delivered",
}

// USPS history date line: "Month DD, YYYY" with optional " H:MM AM|PM".
var uspsDateLineRe = regexp.MustCompile(
	`^(January|February|March|April|May|June|July|August|September|October|November|December)\s+(\d{1,2}),\s*(\d{4})(?:\s+(\d{1,2}:\d{2})\s*([APap])\.?\s*[Mm]\.?)?$`)

// USPS city-state location: "SEATTLE, WA 98121" / "MCDONOUGH, GA 30253".
var uspsCityStateRe = regexp.MustCompile(`^[A-Z][A-Za-z .]*,\s*[A-Z]{2}\b`)

var uspsMonths = map[string]int{
	"January": 1, "February": 2, "March": 3, "April": 4, "May": 5, "June": 6,
	"July": 7, "August": 8, "September": 9, "October": 10, "November": 11,
	"December": 12,
}

var (
	uspsExpectRe = regexp.MustCompile(`(?i)Expected Delivery on\s+([A-Za-z]+ \d{1,2} [A-Za-z]+ \d{4}(?:\s+by \d{1,2}:\d{2}\s*[ap]m)?)`)
	uspsDescRe   = regexp.MustCompile(`(?i)Expected Delivery on\s+[A-Za-z]+ \d{1,2} [A-Za-z]+ \d{4}(?:\s+by \d{1,2}:\d{2}\s*[ap]m)?\s*(.+?)\s*(?:Get More|Out of USPS Tracking|USPS Tracking Plus)`)
	// Day-first form ("28 December 2026") and the time glued after the ETA
	// date ("by 9:00pm") — new (Dec 2026) USPS ETA widget.
	uspsEtaDayFirstRe = regexp.MustCompile(`(?i)\b(\d{1,2})\s+(January|February|March|April|May|June|July|August|September|October|November|December)\s+(\d{4})\b`)
	uspsEtaTimeRe     = regexp.MustCompile(`(?i)^\s*(?:by|at)\s+\d{1,2}:\d{2}\s*[ap]\.?\s*m\.?`)
	// Terminal-delivered pages carry no "Expected Delivery" text at all,
	// only the summary sentence: "Your item was delivered to a parcel
	// locker at 11:14 am on December 1, 2026 in SEATTLE, WA 98121."
	uspsDeliveredRe = regexp.MustCompile(`(?i)Your item was delivered\b[^.]{0,200}`)
)

// ParseUSPSSummary parses the rendered USPS summary page.
func ParseUSPSSummary(text string) (pageSummary, bool) {
	low := strings.ToLower(text)
	if strings.Contains(low, "not found") || strings.Contains(low, "no results") ||
		strings.Contains(low, "we're sorry") {
		return pageSummary{}, false
	}
	desc := ""
	if m := uspsDescRe.FindStringSubmatch(text); m != nil {
		desc = strings.TrimSpace(m[1])
	}
	if desc != "" {
		detail := desc
		eta := ""
		if m := uspsExpectRe.FindStringSubmatch(text); m != nil {
			detail = strings.TrimSpace(m[1]) + " — " + desc
			eta = etaDateToISO(m[1])
		}
		return pageSummary{StatusText: desc, Detail: detail, ETA: eta}, true
	}
	// New USPS widget (Dec 2026): "Expected Delivery by MONDAY 28 December
	// 2026 by 9:00pm" — every token on its own innerText line, so the
	// single-line regexes above can never match. Collapse whitespace and
	// slice the block out positionally instead.
	flat := strings.Join(strings.Fields(text), " ")
	// Terminal-delivered shape (no "Expected Delivery" anywhere): accept
	// the summary sentence itself so delivered cards converge instead of
	// failing every pass.
	if m := uspsDeliveredRe.FindString(flat); m != "" {
		return pageSummary{StatusText: "Delivered", Detail: strings.TrimSpace(m)}, true
	}
	i := strings.Index(strings.ToLower(flat), "expected delivery ")
	if i < 0 {
		return pageSummary{}, false
	}
	rest := flat[i:]
	lrest := strings.ToLower(rest)
	for _, stop := range []string{"get more", "out of usps tracking", "usps tracking plus"} {
		if j := strings.Index(lrest, stop); j > 0 {
			rest = rest[:j]
			lrest = lrest[:j]
		}
	}
	loc := uspsEtaDayFirstRe.FindStringIndex(rest)
	if loc == nil {
		loc = etaMonthRe.FindStringIndex(rest)
	}
	if loc == nil {
		return pageSummary{}, false
	}
	dateRaw := rest[loc[0]:loc[1]]
	after := rest[loc[1]:]
	// A time glued right after the date ("by 9:00pm") belongs to the ETA.
	if m := uspsEtaTimeRe.FindStringIndex(after); m != nil && m[0] == 0 {
		after = after[m[1]:]
	}
	desc = strings.TrimSpace(after)
	if desc == "" {
		return pageSummary{}, false
	}
	return pageSummary{StatusText: desc, Detail: dateRaw + " — " + desc, ETA: etaDateToISO(dateRaw)}, true
}

// ParseUSPSHistoryText parses the expanded USPS scan history from the RAW
// (line-structured) page text. A scan is a "<stage>" line (the latest scan
// may carry ", Expected Delivery ..." prose, which is dropped) optionally
// preceded by a "<location>" line, terminated by a full-line date. The
// summary sentence and stepper labels never form date-terminated blocks,
// so they are excluded by construction.
func ParseUSPSHistoryText(text string) []db.TrackingEventIn {
	lines := textLines(text)
	var events []db.TrackingEventIn
	for i, l := range lines {
		m := uspsDateLineRe.FindStringSubmatch(l)
		if m == nil || i == 0 {
			continue
		}
		mon := uspsMonths[m[1]]
		day, _ := strconv.Atoi(m[2])
		yr, _ := strconv.Atoi(m[3])
		hh, mm := 0, "00"
		if m[4] != "" {
			tp := strings.Split(m[4], ":")
			h, _ := strconv.Atoi(tp[0])
			if strings.ToUpper(m[5]) == "P" && h != 12 {
				h += 12
			} else if strings.ToUpper(m[5]) == "A" && h == 12 {
				h = 0
			}
			hh, mm = h, tp[1]
		}
		// Scan block: the line before the date is the location, or the
		// stage itself when the scan has no location line.
		stage, loc := "", ""
		if s := uspsMatchStageLine(lines[i-1]); s != "" {
			stage = s
		} else if i >= 2 {
			if s := uspsMatchStageLine(lines[i-2]); s != "" {
				stage = s
				if uspsLocationOK(lines[i-1]) {
					loc = lines[i-1]
				}
			}
		}
		if stage == "" {
			continue // prose / stepper / summary — not a scan
		}
		events = append(events, db.TrackingEventIn{
			At:       fmt.Sprintf("%04d-%02d-%02dT%02d:%s", yr, mon, day, hh, mm),
			Stage:    stage,
			Location: loc,
		})
	}
	return events
}

// uspsMatchStageLine matches a known stage at the start of a line. The
// latest scan renders as "Stage, Expected Delivery ..." — the prose after
// the comma is dropped (the ETA lives on the card, not the scan).
func uspsMatchStageLine(line string) string {
	low := strings.ToLower(line)
	for _, s := range uspsStages {
		sl := strings.ToLower(s)
		if low == sl || strings.HasPrefix(low, sl+",") {
			return s
		}
	}
	return ""
}

// uspsLocationOK reports whether a line is a scan location ("SEATTLE, WA
// 98121", "SEATTLE WA DISTRIBUTION CENTER") and not prose, a date, or a
// page-furniture line.
func uspsLocationOK(s string) bool {
	if s == "" || len(s) > 52 || strings.ContainsAny(s, ".?!:;®") {
		return false
	}
	if uspsDateLineRe.MatchString(s) {
		return false
	}
	if uspsCityStateRe.MatchString(s) {
		return true
	}
	low := strings.ToLower(s)
	for _, w := range []string{"center", "facility", "station", "hub", "locker",
		"terminal", "plaza", "depot"} {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}
