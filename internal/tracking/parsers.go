// Defensive parsers for carrier API responses and rendered tracking pages.
// API shapes shift between versions, so these pull status text out of
// whatever fields exist and map keywords.
package tracking

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/rajkumaar23/takuhai/internal/db"
)

// --- USPS (v3r2 batch) -----------------------------------------------------

// ParseUSPS parses a USPS v3r2 tracking response -> results keyed by number.
func ParseUSPS(resp map[string]any) map[string]TrackingResult {
	out := map[string]TrackingResult{}
	var results []any
	if r, ok := resp["trackingResults"].([]any); ok {
		results = r
	} else if r, ok := resp["results"]; ok {
		if lst, ok := r.([]any); ok {
			results = lst
		} else if m, ok := r.(map[string]any); ok {
			results = []any{m}
		}
	}
	for _, item := range results {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tn := mStr(m, "trackingNumber", "tracking_number")
		if tn == "" {
			continue
		}
		var texts []string
		for _, k := range []string{"statusSummary", "status", "statusCategory", "statusDescription"} {
			if v, ok := m[k]; ok && v != nil && fmt.Sprint(v) != "" {
				texts = append(texts, fmt.Sprint(v))
			}
		}
		for _, ev := range mSlice(m, "events", "trackingEvents") {
			em, ok := ev.(map[string]any)
			if !ok {
				continue
			}
			for _, k := range []string{"eventDescription", "description", "status", "eventText", "eventCode"} {
				if v, ok := em[k]; ok && v != nil && fmt.Sprint(v) != "" {
					texts = append(texts, fmt.Sprint(v))
				}
			}
		}
		detail := mStr(m, "statusSummary")
		if detail == "" && len(texts) > 0 {
			detail = texts[0]
		}
		out[tn] = TrackingResult{Status: MapStatusText(texts...), Detail: detail}
	}
	return out
}

// --- FedEx (track/v1 batch) ------------------------------------------------

// ParseFedex parses a FedEx track/v1 response -> results keyed by number.
func ParseFedex(resp map[string]any) map[string]TrackingResult {
	out := map[string]TrackingResult{}
	output, _ := resp["output"].(map[string]any)
	if output == nil {
		return out
	}
	for _, ctr := range toSlice(output["completeTrackResults"]) {
		cm, ok := ctr.(map[string]any)
		if !ok {
			continue
		}
		for _, tr := range toSlice(cm["trackResults"]) {
			tm, ok := tr.(map[string]any)
			if !ok {
				continue
			}
			tn := mStr(tm, "trackingNumber")
			if tn == "" {
				continue
			}
			var details []map[string]any
			for _, d := range toSlice(tm["statusDetails"]) {
				if dm, ok := d.(map[string]any); ok {
					details = append(details, dm)
				}
			}
			sort.SliceStable(details, func(i, j int) bool {
				return fmt.Sprint(details[i]["date"], " ", details[i]["time"]) <
					fmt.Sprint(details[j]["date"], " ", details[j]["time"])
			})
			var latest map[string]any
			if len(details) > 0 {
				latest = details[len(details)-1]
			}
			var texts []string
			if latest != nil {
				for _, k := range []string{"statusDescription", "eventDescription", "statusCode"} {
					if v, ok := latest[k]; ok && v != nil && fmt.Sprint(v) != "" {
						texts = append(texts, fmt.Sprint(v))
					}
				}
			}
			detail := ""
			if latest != nil {
				detail = mStr(latest, "statusDescription")
			}
			out[tn] = TrackingResult{Status: MapStatusText(texts...), Detail: detail}
		}
	}
	return out
}

func toSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

// --- UPS (track/v1 details, single number) --------------------------------

// ParseUPS parses a UPS track/v1 details response (one tracking number).
func ParseUPS(resp map[string]any) TrackingResult {
	var texts []string
	detail := ""
	tr, _ := resp["trackResponse"].(map[string]any)
	if tr == nil {
		return TrackingResult{}
	}
	for _, ship := range toSlice(tr["shipment"]) {
		sm, ok := ship.(map[string]any)
		if !ok {
			continue
		}
		for _, pkg := range toSlice(sm["package"]) {
			pm, ok := pkg.(map[string]any)
			if !ok {
				continue
			}
			cs, _ := pm["currentStatus"].(map[string]any)
			if cs == nil {
				continue
			}
			if d := mStr(cs, "description", "simplifiedTextDescription"); d != "" {
				detail = d
			}
			for _, k := range []string{"description", "simplifiedTextDescription", "statusDescription", "code"} {
				if v, ok := cs[k]; ok && v != nil && fmt.Sprint(v) != "" {
					texts = append(texts, fmt.Sprint(v))
				}
			}
			for _, act := range toSlice(pm["activity"]) {
				am, ok := act.(map[string]any)
				if !ok {
					continue
				}
				if sd := mStr(am, "statusDescription"); sd != "" {
					texts = append(texts, sd)
				}
			}
		}
	}
	return TrackingResult{Status: MapStatusText(texts...), Detail: detail}
}

// --- UPS via camofox (accessibility snapshot) ------------------------------

var upsStatusWords = []string{
	"Exception Delivered", "Out for Delivery", "Available for Pickup",
	"In Transit", "Processing", "Label Created", "Delivered", "Exception",
}

var upsStatusRes = func() []struct {
	word string
	re   *regexp.Regexp
} {
	var out []struct {
		word string
		re   *regexp.Regexp
	}
	for _, w := range upsStatusWords {
		out = append(out, struct {
			word string
			re   *regexp.Regexp
		}{w, regexp.MustCompile(regexp.QuoteMeta(strings.ToLower(w)) + `\b`)})
	}
	return out
}()

var dayDateRe = regexp.MustCompile(`^[A-Z][a-z]+day,\s+[A-Z][a-z]+\s+\d{1,2}`)

// ParseUPSSnapshot parses a UPS tracking page accessibility snapshot.
func ParseUPSSnapshot(snap string) TrackingResult {
	if snap == "" {
		return TrackingResult{}
	}
	lines := strings.Split(snap, "\n")
	var status, event, location string
	for i, line := range lines {
		low := strings.ToLower(line)
		if status == "" && strings.Contains(low, "delivery notice") {
			for _, sw := range upsStatusRes {
				if sw.re.MatchString(low) {
					status = sw.word
					break
				}
			}
		}
		if event == "" && strings.Contains(line, "- text:") {
			tail := strings.TrimSpace(line[strings.LastIndex(line, "- text:")+len("- text:"):])
			if dayDateRe.MatchString(tail) {
				event = tail
			}
		}
		if location == "" && strings.Contains(low, "delivered to:") {
			for j := i + 1; j < i+3 && j < len(lines); j++ {
				nxt := lines[j]
				if strings.Contains(nxt, "paragraph:") {
					v := nxt[strings.LastIndex(nxt, "paragraph:")+len("paragraph:"):]
					location = strings.TrimSpace(strings.Trim(strings.TrimSpace(v), `"`))
					break
				}
			}
		}
	}
	var parts []string
	if event != "" {
		parts = append(parts, event)
	}
	if location != "" {
		parts = append(parts, location)
	}
	detail := ""
	if len(parts) > 0 {
		detail = strings.Join(parts, " — ")
	}
	return TrackingResult{Status: MapStatusText(status, event, location), Detail: detail}
}

var (
	upsDateRe      = regexp.MustCompile(`^\d{1,2}/\d{1,2}/\d{4}$`)
	upsTimeRe      = regexp.MustCompile(`(?i)^\d{1,2}:\d{2}\s*[AP]\.?[Mm]\.?$`)
	upsDatePartsRe = regexp.MustCompile(`^(\d{1,2})/(\d{1,2})/(\d{4})$`)
	upsTimePartsRe = regexp.MustCompile(`(?i)^(\d{1,2}):(\d{2})\s*([AP])`)
)

// upsDateToISO converts '12/02/2026' + '8:49 P.M.' -> '2026-12-02T20:49'.
func upsDateToISO(dateStr, timeStr string) string {
	m := upsDatePartsRe.FindStringSubmatch(dateStr)
	if m == nil {
		return dateStr
	}
	mo, _ := strconv.Atoi(m[1])
	d, _ := strconv.Atoi(m[2])
	y := m[3]
	hh, mm := 0, "00"
	if timeStr != "" {
		if tm := upsTimePartsRe.FindStringSubmatch(strings.TrimSpace(timeStr)); tm != nil {
			h, _ := strconv.Atoi(tm[1])
			if strings.EqualFold(tm[3], "P") {
				h = (h % 12) + 12
			} else {
				h = h % 12
			}
			hh, mm = h, tm[2]
		}
	}
	return fmt.Sprintf("%s-%02d-%02dT%02d:%s", y, mo, d, hh, mm)
}

// ParseUPSHistory parses the UPS 'Package History' section (revealed by
// Show Details) into scan events.
func ParseUPSHistory(snap string) []db.TrackingEventIn {
	if snap == "" {
		return nil
	}
	idx := strings.Index(snap, "Package History")
	if idx < 0 {
		return nil
	}
	section := snap[idx:]
	minStop := -1
	for _, w := range []string{"contentinfo", "Stay Safe", "File a Claim", "Shipment Details"} {
		if rel := strings.Index(section[10:], w); rel >= 0 {
			if abs := rel + 10; minStop < 0 || abs < minStop {
				minStop = abs
			}
		}
	}
	if minStop > 0 {
		section = section[:minStop]
	}

	type rawEvent struct {
		atRawDate, timeRaw               string
		at, stage, description, location string
	}
	var events []rawEvent
	var cur rawEvent
	flush := func() {
		if cur.at != "" || cur.description != "" {
			events = append(events, cur)
		}
		cur = rawEvent{}
	}
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "- paragraph:"):
			val := strings.TrimSpace(line[len("- paragraph:"):])
			switch {
			case upsDateRe.MatchString(val):
				flush()
				cur = rawEvent{atRawDate: val}
			case upsTimeRe.MatchString(val):
				if cur.atRawDate != "" {
					cur.at = upsDateToISO(cur.atRawDate, val)
					cur.timeRaw = val
				}
			case val != "":
				if cur.atRawDate != "" && cur.description == "" {
					cur.description = val
				} else if cur.stage == "" {
					cur.stage = val
				}
			}
		case strings.Contains(line, "strong:"):
			v := line[strings.LastIndex(line, "strong:")+len("strong:"):]
			val := strings.TrimSpace(strings.Trim(strings.TrimSpace(v), `"`))
			if val != "" && cur.stage == "" {
				cur.stage = val
			}
		case strings.HasPrefix(line, "- text:"):
			v := line[len("- text:"):]
			val := strings.TrimSpace(strings.Trim(strings.TrimSpace(v), `"`))
			if val != "" && cur.location == "" {
				cur.location = val
			}
		}
	}
	flush()

	var out []db.TrackingEventIn
	for _, ev := range events {
		raw := ""
		if ev.atRawDate != "" {
			raw = strings.TrimSpace(ev.atRawDate + " " + ev.timeRaw)
		}
		out = append(out, db.TrackingEventIn{
			At: ev.at, Stage: ev.stage, Description: ev.description,
			Location: ev.location, Source: "ups", Raw: raw,
		})
	}
	return out
}

// --- FedEx via the user's trusted browser (rendered text) -----------------

var fedexStatuses = []string{
	"Shipment information sent to FedEx",
	"Arrived at FedEx location",
	"Left FedEx origin facility",
	"Departed FedEx location",
	"On FedEx vehicle for delivery",
	"At local FedEx facility",
	"Out for Delivery",
	"On the way",
	"Processing at",
	"Accepted at",
	"Delivered",
}

var (
	fxAnchorRe   = regexp.MustCompile(`((?:(?:Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day, )?\d{1,2}/\d{1,2}/\d{2} )?\d{1,2}:\d{2}\s*[AP]\.?[Mm]\.?`)
	fxDateRe     = regexp.MustCompile(`(\d{1,2})/(\d{1,2})/(\d{2})`)
	fxAMPMRe     = regexp.MustCompile(`(?i)(\d{1,2}):(\d{2})\s*([AP])`)
	fxLocationRe = regexp.MustCompile(`\s*([A-Za-z]+,\s*[A-Z]{2})\s*$`)
)

// ParseFedExHistory parses rendered FedEx 'Travel History' text into events.
func ParseFedExHistory(text string) []db.TrackingEventIn {
	i := strings.Index(text, "Travel History Date Time, Status and Location")
	if i < 0 {
		return nil
	}
	section := text[i:]
	if j := strings.Index(text[i:], "Shipment facts"); j > 0 {
		section = text[i : i+j]
	}
	anchors := fxAnchorRe.FindAllStringSubmatchIndex(section, -1)
	var events []db.TrackingEventIn
	curDate := ""
	for k, a := range anchors {
		group1 := ""
		if a[2] >= 0 {
			group1 = section[a[2]:a[3]]
		}
		if dm := fxDateRe.FindStringSubmatch(group1); dm != nil {
			mo, _ := strconv.Atoi(dm[1])
			d, _ := strconv.Atoi(dm[2])
			yy := 2000 + atoiSafe(dm[3])
			curDate = fmt.Sprintf("%04d-%02d-%02d", yy, mo, d)
		}
		tm := fxAMPMRe.FindStringSubmatch(section[a[0]:a[1]])
		if tm == nil || curDate == "" {
			continue
		}
		hh, _ := strconv.Atoi(tm[1])
		mm := tm[2]
		ap := strings.ToUpper(tm[3])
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
		status, rest := "", content
		for _, s := range fedexStatuses {
			if strings.HasPrefix(strings.ToLower(content), strings.ToLower(s)) {
				status = s
				rest = strings.TrimSpace(content[len(s):])
				break
			}
		}
		if status == "" {
			status, rest = content, ""
		}
		loc := ""
		if lm := fxLocationRe.FindStringSubmatchIndex(rest); lm != nil {
			loc = strings.TrimSpace(rest[lm[2]:lm[3]])
			rest = strings.TrimSpace(rest[:lm[0]])
		}
		events = append(events, db.TrackingEventIn{
			At:    fmt.Sprintf("%sT%02d:%s", curDate, hh, mm),
			Stage: status, Description: rest, Location: loc,
		})
	}
	return events
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// FedExSummary is the parsed FedEx summary page.
type FedExSummary struct {
	StatusText string
	Detail     string
	ETA        string // YYYY-MM-DD estimated delivery, "" when not stated
}

var (
	fxSummaryRe  = regexp.MustCompile(`(?i)(.+?)\s+((?:(?:Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day),\s*\d{1,2}/\d{1,2}/\d{4}(?:\s+at\s+\d{1,2}:\d{2}\s*[ap]\.?\s*m\.?)?)\s+(?:View more details|From\s)`)
	fxSummaryRe2 = regexp.MustCompile(`(.+?)\s+(?:View more details|From\s)`)
)

// ParseFedExSummary parses the rendered FedEx summary page. ok=false when
// the page says "can't find" or has no parsable status line.
func ParseFedExSummary(text string) (FedExSummary, bool) {
	low := strings.ToLower(text)
	if strings.Contains(low, "can't find") || strings.Contains(low, "cannot find") {
		return FedExSummary{}, false
	}
	i := strings.Index(text, "Local Scan Time")
	if i < 0 {
		return FedExSummary{}, false
	}
	rest := strings.TrimSpace(text[i+len("Local Scan Time"):])
	if m := fxSummaryRe.FindStringSubmatch(rest); m != nil {
		st := strings.TrimSpace(m[1])
		delivery := strings.TrimSpace(m[2])
		return FedExSummary{StatusText: st, Detail: st + " " + delivery,
			ETA: etaDateToISO(delivery)}, true
	}
	if m := fxSummaryRe2.FindStringSubmatch(rest); m != nil {
		st := strings.TrimSpace(m[1])
		return FedExSummary{StatusText: st, Detail: st}, true
	}
	return FedExSummary{}, false
}
