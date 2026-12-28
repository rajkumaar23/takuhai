// Reconcile links shipments to their retailer orders and reports mismatches.
package orders

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/db"
)

// Finding kinds.
const (
	KindShipmentWithoutOrder = "shipment_without_order" // active package, no order mail found
	KindUntrackedOrder       = "untracked_order"        // order mail, nobody is tracking a package
	KindDuplicate            = "duplicate"              // two rows track one physical package
)

// Finding is one reconciliation mismatch for a human to look at.
type Finding struct {
	Kind       string `json:"kind"`
	Detail     string `json:"detail"`
	ShipmentID int64  `json:"shipment_id,omitempty"`
	OrderID    int64  `json:"order_id,omitempty"`
}

// Link ties a shipment to the order it belongs to.
type Link struct {
	ShipmentID int64  `json:"shipment_id"`
	OrderID    int64  `json:"order_id"`
	Retailer   string `json:"retailer"`
	OrderRef   string `json:"order_ref"`
	Items      string `json:"items"`
}

// Report is the outcome of one reconciliation pass.
type Report struct {
	GeneratedAt string    `json:"generated_at"`
	Findings    []Finding `json:"findings"`
	Links       []Link    `json:"links"`
}

// Reconcile links every shipment to a matching order (order number first,
// then tracking numbers seen in the order's mail) and computes findings.
// Links are persisted; findings are ephemeral (recomputed on demand).
func Reconcile(d *db.DB) (Report, error) {
	report := Report{GeneratedAt: db.UTCNowISO()}

	orders, err := d.ListOrders()
	if err != nil {
		return report, fmt.Errorf("list orders: %w", err)
	}
	shipments, err := d.ListShipments(0)
	if err != nil {
		return report, fmt.Errorf("list shipments: %w", err)
	}

	byRef := map[string]*db.Order{}
	byTN := map[string]*db.Order{}
	byID := map[int64]*db.Order{}
	for i := range orders {
		o := &orders[i]
		byID[o.ID] = o
		if o.OrderRef != "" {
			byRef[strings.ToLower(o.OrderRef)] = o
		}
		for _, tn := range splitList(o.TrackingNumbers) {
			if tn != "" {
				byTN[tn] = o
			}
		}
	}

	active := map[string]bool{
		"shipped": true, "in_transit": true, "out_for_delivery": true,
	}
	linkedOrders := map[int64]int{} // order id -> linked shipment count
	linkedShipments := map[int64]bool{}

	for i := range shipments {
		s := &shipments[i]
		// Already linked? Keep the link and keep reporting it.
		if s.OrderID != nil && *s.OrderID != 0 {
			linkedOrders[*s.OrderID]++
			linkedShipments[s.ID] = true
			if o, ok := byID[*s.OrderID]; ok {
				report.Links = append(report.Links, Link{
					ShipmentID: s.ID, OrderID: o.ID,
					Retailer: o.Retailer, OrderRef: o.OrderRef,
					Items: o.Items,
				})
			}
			continue
		}
		var match *db.Order
		if s.OrderRef != nil && *s.OrderRef != "" {
			match = byRef[strings.ToLower(*s.OrderRef)]
		}
		if match == nil && s.TrackingNumber != nil && *s.TrackingNumber != "" {
			match = byTN[*s.TrackingNumber]
		}
		if match == nil {
			if active[s.Status] && s.Manual == 0 {
				report.Findings = append(report.Findings, Finding{
					Kind:       KindShipmentWithoutOrder,
					ShipmentID: s.ID,
					Detail: fmt.Sprintf("%s %s has no matching order email",
						s.CarrierLabel, displayTN(s.TrackingNumber)),
				})
			}
			continue
		}
		if err := d.SetShipmentOrder(s.ID, match.ID); err != nil {
			return report, fmt.Errorf("link shipment %d: %w", s.ID, err)
		}
		linkedOrders[match.ID]++
		linkedShipments[s.ID] = true
		report.Links = append(report.Links, Link{
			ShipmentID: s.ID, OrderID: match.ID,
			Retailer: match.Retailer, OrderRef: match.OrderRef,
			Items: match.Items,
		})
	}

	// Orders nobody is tracking: not delivered/refunded/canceled, no linked
	// shipment, and recent enough that a package could still be on the way.
	// Ref-less orders are skipped — they are mostly notification noise and
	// too vague to act on.
	cutoff := time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02T15:04:05Z")
	for i := range orders {
		o := &orders[i]
		if linkedOrders[o.ID] > 0 || o.OrderRef == "" {
			continue
		}
		switch o.Status {
		case "delivered", "refunded", "canceled":
			continue
		}
		if o.LastEmailAt != nil && *o.LastEmailAt < cutoff {
			continue
		}
		detail := "Order #" + o.OrderRef + " is not being tracked by any shipment"
		if o.Retailer != "" {
			detail = o.Retailer + " " + detail
		}
		report.Findings = append(report.Findings, Finding{
			Kind:    KindUntrackedOrder,
			OrderID: o.ID,
			Detail:  detail,
		})
	}

	// Duplicates: two rows whose tracking numbers are prefix-related on the
	// same carrier (a truncated re-ingest of one physical package).
	for i := range shipments {
		if shipments[i].Status == "archived" {
			continue
		}
		for j := i + 1; j < len(shipments); j++ {
			a, b := shipments[i], shipments[j]
			if b.Status == "archived" {
				continue
			}
			if a.TrackingNumber == nil || b.TrackingNumber == nil {
				continue
			}
			if a.Carrier != b.Carrier || *a.TrackingNumber == *b.TrackingNumber {
				continue
			}
			ta, tb := *a.TrackingNumber, *b.TrackingNumber
			short, long := ta, tb
			if len(tb) < len(ta) {
				short, long = tb, ta
			}
			if len(short) < 12 || len(long) <= len(short) {
				continue
			}
			if !strings.HasPrefix(long, short) {
				continue
			}
			lo, hi := a.ID, b.ID
			if lo > hi {
				lo, hi = hi, lo
			}
			report.Findings = append(report.Findings, Finding{
				Kind:       KindDuplicate,
				ShipmentID: lo,
				Detail: fmt.Sprintf("%s %s and %s may track one package (number prefix overlap)",
					a.CarrierLabel, short, long),
			})
		}
	}

	sort.Slice(report.Findings, func(i, j int) bool {
		if report.Findings[i].Kind != report.Findings[j].Kind {
			return report.Findings[i].Kind < report.Findings[j].Kind
		}
		return report.Findings[i].ShipmentID < report.Findings[j].ShipmentID
	})
	return report, nil
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "; ")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func displayTN(tn *string) string {
	if tn == nil || *tn == "" {
		return "(no number)"
	}
	if len(*tn) <= 10 {
		return *tn
	}
	return (*tn)[:6] + "…" + (*tn)[len(*tn)-4:]
}
