// Parser tests against realistic shipping-email fixtures (ported from the
// Python suite — the fixtures are the safety net for the MIME port).
package parser

import (
	"os"
	"path/filepath"
	"testing"
)

func loadFacts(t *testing.T, name string) Fact {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixtures", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return ExtractFacts(ParseMessage(raw))
}

func TestFixtureFacts(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		carrier string
		tn      string
		status  string
		eta     string // asserted only when non-empty
	}{
		{"fedex shipped", "fedex_shipped.eml", "fedex", "771234567890123", "shipped", "2026-12-17"},
		{"ups shipped", "ups_shipped.eml", "ups", "1ZXY7890W123456789", "shipped", ""},
		{"ups out for delivery", "ups_out_for_delivery.eml", "ups", "1ZQQ11111111111111", "out_for_delivery", ""},
		{"usps delivered", "usps_delivered.eml", "usps", "9400111899223344556678", "delivered", ""},
		{"newsletter skipped", "newsletter.eml", "unknown", "", "shipped", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := loadFacts(t, tt.file)
			if f.Carrier != tt.carrier {
				t.Errorf("carrier = %q, want %q", f.Carrier, tt.carrier)
			}
			if f.TrackingNumber != tt.tn {
				t.Errorf("tracking = %q, want %q", f.TrackingNumber, tt.tn)
			}
			if f.Status != tt.status {
				t.Errorf("status = %q, want %q", f.Status, tt.status)
			}
			if tt.eta != "" && f.ETA != tt.eta {
				t.Errorf("eta = %q, want %q", f.ETA, tt.eta)
			}
		})
	}
}

func TestNewsletterNotShipping(t *testing.T) {
	f := loadFacts(t, "newsletter.eml")
	if LooksLikeShipping(f) {
		t.Error("newsletter should not look like shipping")
	}
}

func TestHTMLBodyFallback(t *testing.T) {
	raw := []byte(
		"From: tracking@fedex.com\n" +
			"To: me@example.com\n" +
			"Subject: Your FedEx delivery is on the way\n" +
			"Date: Mon, 14 Dec 2026 10:00:00 -0500\n" +
			"Message-ID: <html-1@fedex.com>\n" +
			"MIME-Version: 1.0\n" +
			"Content-Type: text/html; charset=\"utf-8\"\n" +
			"\n" +
			"<html><body><p>Track <b>771999888777666</b> - " +
			"expected delivery: Friday, December 18</p></body></html>")
	f := ExtractFacts(ParseMessage(raw))
	if f.Carrier != "fedex" {
		t.Errorf("carrier = %q, want fedex", f.Carrier)
	}
	if f.TrackingNumber != "771999888777666" {
		t.Errorf("tracking = %q, want 771999888777666", f.TrackingNumber)
	}
	if f.Status != "shipped" {
		t.Errorf("status = %q, want shipped", f.Status)
	}
	if f.ETA != "2026-12-18" {
		t.Errorf("eta = %q, want 2026-12-18", f.ETA)
	}
}

func TestETAYearRollover(t *testing.T) {
	// Email sent Dec 30 mentioning a Jan 3 delivery -> next year.
	raw := []byte(
		"From: tracking@fedex.com\n" +
			"To: me@example.com\n" +
			"Subject: Your FedEx package is on the way\n" +
			"Date: Tue, 30 Dec 2026 10:00:00 -0500\n" +
			"Message-ID: <rollover@fedex.com>\n" +
			"MIME-Version: 1.0\n" +
			"Content-Type: text/plain; charset=\"utf-8\"\n" +
			"\n" +
			"Tracking number: 771111222233333\n" +
			"Expected delivery: Sunday, January 3\n")
	f := ExtractFacts(ParseMessage(raw))
	if f.ETA != "2027-01-03" {
		t.Errorf("eta = %q, want 2027-01-03", f.ETA)
	}
}

func TestSyntheticMessageID(t *testing.T) {
	// No Message-ID header -> stable synthetic id (re-deliveries dedupe).
	raw := []byte(
		"From: a@ups.com\nTo: me@example.com\nSubject: Shipped\nDate: Mon, 14 Dec 2026 10:00:00 -0500\n" +
			"\nTracking number: 1ZXY7890W123456789\n")
	p1 := ParseMessage(raw)
	p2 := ParseMessage(raw)
	if p1.MessageID == "" || p1.MessageID != p2.MessageID {
		t.Errorf("synthetic message-id unstable or empty: %q vs %q", p1.MessageID, p2.MessageID)
	}
}
