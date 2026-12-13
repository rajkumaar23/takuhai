// Validation of the UPS/USPS browser parsers against real captured page text
// (testdata/, captured 2026-12 through the user's trusted browser).
package tracking

import (
	"os"
	"path/filepath"
	"testing"
)

func readTD(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func TestParseUPSSummaryCapture(t *testing.T) {
	s, ok := ParseUPSSummary(readTD(t, "ups_summary.txt"))
	t.Logf("UPS summary: ok=%v status=%q detail=%q map=%q",
		ok, s.StatusText, s.Detail, MapStatusText(s.StatusText, s.Detail))
	if !ok {
		t.Fatalf("ParseUPSSummary returned not-ok")
	}
	if MapStatusText(s.StatusText, s.Detail) == "" {
		t.Errorf("status text did not map to a ladder status: %q", s.StatusText)
	}
}

func TestParseUPSHistoryCapture(t *testing.T) {
	evs := ParseUPSHistoryText(readTD(t, "ups_history.txt"))
	t.Logf("UPS history: %d events", len(evs))
	for _, e := range evs {
		t.Logf("  %s | stage=%q | desc=%q | loc=%q", e.At, e.Stage, e.Description, e.Location)
	}
	if len(evs) == 0 {
		t.Errorf("no UPS events parsed")
	}
}

func TestParseUSPSSummaryCapture(t *testing.T) {
	s, ok := ParseUSPSSummary(readTD(t, "usps_summary.txt"))
	t.Logf("USPS summary: ok=%v status=%q detail=%q map=%q",
		ok, s.StatusText, s.Detail, MapStatusText(s.StatusText, s.Detail))
	if !ok {
		t.Fatalf("ParseUSPSSummary returned not-ok")
	}
	if MapStatusText(s.StatusText, s.Detail) == "" {
		t.Errorf("status text did not map: %q", s.StatusText)
	}
}

func TestParseUSPSHistoryCapture(t *testing.T) {
	evs := ParseUSPSHistoryText(readTD(t, "usps_history.txt"))
	t.Logf("USPS history: %d events", len(evs))
	for _, e := range evs {
		t.Logf("  %s | stage=%q | desc=%q | loc=%q", e.At, e.Stage, e.Description, e.Location)
	}
	if len(evs) == 0 {
		t.Errorf("no USPS events parsed")
	}
}