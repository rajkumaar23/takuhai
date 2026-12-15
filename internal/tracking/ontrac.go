// OnTrac provider: the keyless public JSON tracking API (t.ontrac.com).
// No credentials and no browser — a plain GET returns structured JSON,
// which makes OnTrac the simplest carrier to integrate. OnTrac documents
// "strict limited rate limits", so requests are paced.
package tracking

import (
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/db"
)

const ontracBaseURL = "https://t.ontrac.com/Track/"

type ontracProvider struct{}

func (p *ontracProvider) Name() string { return "ontrac" }

// Fetch queries OnTrac's JSON API one number at a time, pacing requests.
func (p *ontracProvider) Fetch(numbers []string) (map[string]TrackingResult, error) {
	out := map[string]TrackingResult{}
	for i, n := range filterNums(numbers, 0) {
		if i > 0 {
			time.Sleep(2 * time.Second) // strict rate limits; be polite
		}
		resp, err := req(ontracBaseURL+url.QueryEscape(n)+"/json", nil, nil, "GET")
		if err != nil {
			// A 404 here means OnTrac does not know the number yet.
			slog.Warn("ontrac track failed", "tn", n, "err", err)
			continue
		}
		out[n] = ParseOnTrac(resp)
	}
	return out, nil
}

// ontracEvent is one scan row of the OnTrac JSON response.
type ontracEvent struct {
	DateTime   string
	EventLabel string
	EventShort string
	EventLong  string
	City       string
	State      string
	PostalCode string
}

// ParseOnTrac converts the OnTrac JSON payload into a TrackingResult.
// Events arrive newest-first; the newest scan drives the status.
func ParseOnTrac(resp map[string]any) TrackingResult {
	var res TrackingResult
	res.ETA = mStr(resp, "EstimatedDeliveryDate")
	var events []db.TrackingEventIn
	var latest ontracEvent
	for i, raw := range mSlice(resp, "Events") {
		em, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ev := ontracEvent{
			DateTime:   mStr(em, "DateTime"),
			EventLabel: mStr(em, "EventLabel"),
			EventShort: mStr(em, "EventShortText"),
			EventLong:  mStr(em, "EventLongText"),
			City:       mStr(em, "City"),
			State:      mStr(em, "State"),
			PostalCode: mStr(em, "PostalCode"),
		}
		if i == 0 {
			latest = ev
		}
		events = append(events, db.TrackingEventIn{
			At:          ontracTime(ev.DateTime),
			Stage:       ev.EventLabel,
			Description: ev.EventLong,
			Location:    ontracLocation(ev),
		})
	}
	res.Events = events
	res.Status = ontracStatus(latest)
	res.Detail = ontracDetail(latest)
	return res
}

// ontracTime normalizes "2006-01-02T15:04:05" to the app's minute precision.
func ontracTime(s string) string {
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.Format("2006-01-02T15:04")
	}
	return s
}

// ontracLocation renders "CITY, ST ZIP" from the separate JSON fields.
func ontracLocation(ev ontracEvent) string {
	loc := ev.City
	if ev.State != "" {
		loc += ", " + ev.State
	}
	if ev.PostalCode != "" {
		loc += " " + ev.PostalCode
	}
	return strings.TrimSpace(loc)
}

// ontracStatus maps the newest scan to the forward-only ladder.
func ontracStatus(ev ontracEvent) string {
	if ev.EventLabel == "" && ev.EventShort == "" && ev.EventLong == "" {
		return ""
	}
	low := strings.ToLower(ev.EventLabel + " " + ev.EventShort + " " + ev.EventLong)
	if strings.Contains(low, "attempted") {
		return "out_for_delivery" // a delivery attempt is still the delivery phase
	}
	return MapStatusText(ev.EventLabel, ev.EventShort, ev.EventLong)
}

// ontracDetail builds the card's "event — location" latest line.
func ontracDetail(ev ontracEvent) string {
	event := ev.EventShort
	if event == "" {
		event = ev.EventLabel
	}
	loc := ontracLocation(ev)
	switch {
	case event != "" && loc != "":
		return event + " — " + loc
	case event != "":
		return event
	default:
		return loc
	}
}
