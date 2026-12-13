// Tracking parser tests against the captured real-world fixtures.
package tracking

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(b)
}

func TestMapStatusText(t *testing.T) {
	tests := []struct {
		name  string
		texts []string
		want  string
	}{
		{"delivered", []string{"Your package was delivered"}, "delivered"},
		{"delivery confirmed", []string{"Delivery confirmed"}, "delivered"},
		{"negated delivered", []string{"Not delivered"}, ""},
		{"out for delivery", []string{"Out for delivery"}, "out_for_delivery"},
		{"on the vehicle", []string{"On the vehicle for delivery"}, "out_for_delivery"},
		{"in transit", []string{"In transit"}, "in_transit"},
		{"departed", []string{"Departed FedEx location"}, "in_transit"},
		{"shipped", []string{"Has shipped"}, "shipped"},
		{"picked up", []string{"Picked up"}, "shipped"},
		{"most advanced wins", []string{"Label created", "Out for delivery"}, "out_for_delivery"},
		{"empty", nil, ""},
		{"unrecognized", []string{"Something else entirely"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MapStatusText(tt.texts...); got != tt.want {
				t.Errorf("MapStatusText(%v) = %q, want %q", tt.texts, got, tt.want)
			}
		})
	}
}

func TestParseFedExSummary(t *testing.T) {
	s, ok := ParseFedExSummary(readFixture(t, "fedex_summary.txt"))
	if !ok {
		t.Fatal("expected a parsable summary")
	}
	if s.StatusText != "Delivered" {
		t.Errorf("status_text = %q, want Delivered", s.StatusText)
	}
	if s.Detail != "Delivered Saturday, 12/12/2026 at 1:26 pm" {
		t.Errorf("detail = %q", s.Detail)
	}
}

func TestParseFedExSummaryNotFound(t *testing.T) {
	_, ok := ParseFedExSummary("We can't find that tracking number.")
	if ok {
		t.Error("expected not-found to be unparseable")
	}
}

func TestParseFedExHistory(t *testing.T) {
	events := ParseFedExHistory(readFixture(t, "fedex_history.txt"))
	if len(events) < 7 {
		t.Fatalf("only %d events parsed", len(events))
	}
	first := events[0]
	if first.At != "2026-12-02T13:39" {
		t.Errorf("first at = %q, want 2026-12-02T13:39", first.At)
	}
	if first.Stage != "Shipment information sent to FedEx" {
		t.Errorf("first stage = %q", first.Stage)
	}
	var delivered bool
	for _, e := range events {
		if e.Stage == "Delivered" {
			delivered = true
			if e.At != "2026-12-12T13:26" {
				t.Errorf("delivered at = %q, want 2026-12-12T13:26", e.At)
			}
		}
	}
	if !delivered {
		t.Error("no Delivered event parsed")
	}
}

func TestParseUPSSnapshot(t *testing.T) {
	r := ParseUPSSnapshot(readFixture(t, "ups_track_snapshot.txt"))
	if r.Status != "delivered" {
		t.Errorf("status = %q, want delivered", r.Status)
	}
	if !strings.Contains(r.Detail, "Wednesday, December 02") {
		t.Errorf("detail missing event: %q", r.Detail)
	}
}

func TestParseUPSHistory(t *testing.T) {
	events := ParseUPSHistory(readFixture(t, "ups_track_history.txt"))
	if len(events) == 0 {
		t.Fatal("no events parsed")
	}
	first := events[0]
	if first.At != "2026-12-02T20:49" {
		t.Errorf("first at = %q, want 2026-12-02T20:49", first.At)
	}
	if first.Stage != "Delivered" {
		t.Errorf("first stage = %q, want Delivered", first.Stage)
	}
	if first.Description != "DELIVERED" {
		t.Errorf("first description = %q, want DELIVERED", first.Description)
	}
	if first.Location != "MADISON, WA, US" {
		t.Errorf("first location = %q, want MADISON, WA, US", first.Location)
	}
	if first.Source != "ups" {
		t.Errorf("first source = %q, want ups", first.Source)
	}
}

func TestUpsDateToISO(t *testing.T) {
	tests := []struct{ date, time, want string }{
		{"12/02/2026", "8:49 P.M.", "2026-12-02T20:49"},
		{"12/02/2026", "8:53 A.M.", "2026-12-02T08:53"},
		{"12/02/2026", "12:30 P.M.", "2026-12-02T12:30"},
		{"12/02/2026", "12:30 A.M.", "2026-12-02T00:30"},
		{"bad", "", "bad"},
	}
	for _, tt := range tests {
		if got := upsDateToISO(tt.date, tt.time); got != tt.want {
			t.Errorf("upsDateToISO(%q,%q) = %q, want %q", tt.date, tt.time, got, tt.want)
		}
	}
}
