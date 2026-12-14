// Parsers for the browser-rendered UPS and USPS tracking pages (innerText).
// Complements the FedEx browser parsers; modelled on the same anchor +
// stage-match approach. Structures verified against live captures (2026-12).
package tracking

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rajkumaar23/takuhai/internal/db"
)

// --- UPS (browser-rendered) ------------------------------------------------

// Known UPS scan stages (longest/most-specific first for prefix matching).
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

// UPS history anchor: "MM/DD/YYYY H:MM P.M."
var upsAnchorRe = regexp.MustCompile(`(\d{1,2}/\d{1,2}/\d{4})\s+(\d{1,2}:\d{2})\s*([AP])\.?\s*[Mm]\.?`)

// Trailing location: "City, ST[, Country]" or a bare country ("United States").
var upsLocationRe = regexp.MustCompile(
	`([A-Za-z][A-Za-z .]*,\s*[A-Z]{2},?\s*[A-Za-z ]*|[A-Z][a-z]+ [A-Z][a-z]+)\s*$`)

// UPS summary: status line + latest-event line.
var (
	upsStatusRe   = regexp.MustCompile(`(?i)Delivery Notice\s+(.+?)\s+(?:check_circle|content_copy|\d)`)
	upsActiveRe   = regexp.MustCompile(`(Exception Delivered|Label Created|We Have Your Package|On the Way|Out for Delivery|Delivered|Processing at UPS Facility|Pre-Shipment Info Sent to UPS)\s+active`)
	upsEventRe    = regexp.MustCompile(`((?:Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day,\s+[A-Z][a-z]+ \d{1,2}[^.]*?\d{1,2}:\d{2}\s*[AP]\.?M\.?)`)
	upsDelivToRe  = regexp.MustCompile(`(?i)Delivered To:\s*([A-Z][A-Za-z .,]+)`)
)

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
	if m := upsEventRe.FindStringSubmatch(text); m != nil {
		detail = strings.TrimSpace(m[1])
	} else if m := upsDelivToRe.FindStringSubmatch(text); m != nil {
		detail = status + " " + strings.TrimSpace(m[1])
	}
	return pageSummary{StatusText: status, Detail: detail}, true
}

// ParseUPSHistoryText parses the expanded UPS "Package History" scan list.
func ParseUPSHistoryText(text string) []db.TrackingEventIn {
	i := strings.Index(text, "Package History")
	if i < 0 {
		return nil
	}
	section := text[i:]
	for _, stop := range []string{"Proof of Delivery", "Shipment Details", "Stay Safe"} {
		if j := strings.Index(section, stop); j > 0 {
			section = section[:j]
			break
		}
	}
	anchors := upsAnchorRe.FindAllStringSubmatchIndex(section, -1)
	var events []db.TrackingEventIn
	for k, a := range anchors {
		dm := strings.Split(section[a[2]:a[3]], "/")
		if len(dm) != 3 {
			continue
		}
		tparts := strings.Split(section[a[4]:a[5]], ":")
		if len(tparts) != 2 {
			continue
		}
		hh, _ := strconv.Atoi(tparts[0])
		mm := tparts[1]
		ap := strings.ToUpper(section[a[6]:a[7]])
		if ap == "P" && hh != 12 {
			hh += 12
		} else if ap == "A" && hh == 12 {
			hh = 0
		}
		end := len(section)
		if k+1 < len(anchors) {
			end = anchors[k+1][0]
		}
		content := strings.TrimSpace(section[a[1]:end])
		status, rest := matchStage(content, upsStages)
		loc := ""
		if lm := upsLocationRe.FindStringSubmatchIndex(rest); lm != nil {
			loc = strings.TrimSpace(rest[lm[2]:lm[3]])
			rest = strings.TrimSpace(rest[:lm[0]])
		}
		yr, _ := strconv.Atoi(dm[2])
		mo, _ := strconv.Atoi(dm[0])
		d, _ := strconv.Atoi(dm[1])
		events = append(events, db.TrackingEventIn{
			At:          fmt.Sprintf("%04d-%02d-%02dT%02d:%s", yr, mo, d, hh, mm),
			Stage:       status,
			Description: rest,
			Location:    loc,
		})
	}
	return events
}

// --- USPS (browser-rendered) -----------------------------------------------

// Known USPS scan stages (longest/most-specific first).
var uspsStages = []string{
	"Pre-Shipment Info Sent to USPS",
	"Arrived at USPS Facility",
	"Departed USPS Facility",
	"Accepted at USPS Facility",
	"Processing at USPS Facility",
	"Arrived at USPS Regional Facility",
	"Departed USPS Regional Facility",
	"Out for Delivery",
	"Delivered",
}

// USPS history date anchor: "Month DD, YYYY" with optional " H:MM PM".
var uspsDateRe = regexp.MustCompile(
	`(January|February|March|April|May|June|July|August|September|October|November|December)\s+(\d{1,2}),\s*(\d{4})(?:\s+(\d{1,2}:\d{2}\s*[AP]M))?`)

// Trailing USPS location: "CITY ST ..." facility name or "City, ST".
var uspsLocationRe = regexp.MustCompile(
	`([A-Z][A-Za-z .]*,\s*[A-Z]{2}|[A-Z][A-Z .]+(?:DISTRIBUTION CENTER|FACILITY|STATION)?)\s*$`)

var (
	uspsExpectRe  = regexp.MustCompile(`(?i)Expected Delivery on\s+([A-Za-z]+ \d{1,2} [A-Za-z]+ \d{4}(?:\s+by \d{1,2}:\d{2}\s*[ap]m)?)`)
	uspsDescRe    = regexp.MustCompile(`(?i)Expected Delivery on\s+[A-Za-z]+ \d{1,2} [A-Za-z]+ \d{4}(?:\s+by \d{1,2}:\d{2}\s*[ap]m)?\s*(.+?)\s*(?:Get More|Out of USPS Tracking|USPS Tracking Plus)`)
)

var uspsMonths = map[string]int{
	"January": 1, "February": 2, "March": 3, "April": 4, "May": 5, "June": 6,
	"July": 7, "August": 8, "September": 9, "October": 10, "November": 11,
	"December": 12,
}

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
	if desc == "" {
		return pageSummary{}, false
	}
	detail := desc
	if m := uspsExpectRe.FindStringSubmatch(text); m != nil {
		detail = strings.TrimSpace(m[1]) + " — " + desc
	}
	return pageSummary{StatusText: desc, Detail: detail}, true
}

// ParseUSPSHistoryText parses the expanded USPS tracking-history scan list.
// USPS events read "<stage> <location> <Month DD, YYYY> <time>"; date anchors
// whose preceding text matches a known stage become events (the prose summary
// date never matches a stage, so it is skipped).
func ParseUSPSHistoryText(text string) []db.TrackingEventIn {
	anchors := uspsDateRe.FindAllStringSubmatchIndex(text, -1)
	var events []db.TrackingEventIn
	prevEnd := 0
	for _, a := range anchors {
		// content before this date = candidate "<stage> <location>"
		content := strings.TrimSpace(text[prevEnd:a[0]])
		prevEnd = a[1]
		mon := uspsMonths[text[a[2]:a[3]]]
		day, _ := strconv.Atoi(text[a[4]:a[5]])
		yr, _ := strconv.Atoi(text[a[6]:a[7]])
		hh, mm := 0, "00"
		if a[8] >= 0 {
			if tm := regexp.MustCompile(`(\d{1,2}):(\d{2})\s*([AP])M`).
				FindStringSubmatch(text[a[8]:a[9]]); tm != nil {
				h, _ := strconv.Atoi(tm[1])
				if strings.EqualFold(tm[3], "P") && h != 12 {
					h += 12
				} else if strings.EqualFold(tm[3], "A") && h == 12 {
					h = 0
				}
				hh, mm = h, tm[2]
			}
		}
		status, loc := matchStageSpace(content, uspsStages)
		if status == "" {
			continue // not a scan event (prose / stepper) — skip
		}
		events = append(events, db.TrackingEventIn{
			At:          fmt.Sprintf("%04d-%02d-%02dT%02d:%s", yr, mon, day, hh, mm),
			Stage:       status,
			Description: "",
			Location:    loc,
		})
	}
	return events
}

// matchStage returns the known stage prefixing content and the remainder.
func matchStage(content string, stages []string) (string, string) {
	low := strings.ToLower(content)
	for _, s := range stages {
		if strings.HasPrefix(low, strings.ToLower(s)) {
			return s, strings.TrimSpace(content[len(s):])
		}
	}
	return "", content
}

// matchStageSpace finds the known stage closest to the end of content (USPS
// separates stage from location by spaces; the summary prose and stepper
// precede the first event, so the event's stage is the latest match). Returns
// the stage plus the text after it as the location.
func matchStageSpace(content string, stages []string) (string, string) {
	low := strings.ToLower(content)
	best, bestIdx := "", -1
	for _, s := range stages {
		if i := strings.LastIndex(low, strings.ToLower(s)); i > bestIdx {
			best, bestIdx = s, i
		}
	}
	if best == "" {
		return "", ""
	}
	return best, strings.TrimSpace(content[bestIdx+len(best):])
}