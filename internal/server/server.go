// Package server: tiny HTTP server — JSON API + static single-page UI.
package server

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rajkumaar23/takuhai/internal/carriers"
	"github.com/rajkumaar23/takuhai/internal/config"
	"github.com/rajkumaar23/takuhai/internal/db"
	"github.com/rajkumaar23/takuhai/internal/orders"
)

const maxBody = 64 << 10 // 64 KiB

// Server wires the HTTP handlers to the database, config, and web assets.
type Server struct {
	cfg         *config.Config
	db          *db.DB
	webDir      string
	pollTrigger chan struct{}
}

// New builds a Server. pollTrigger is signaled (non-blocking) by POST
// /api/poll to wake the IMAP worker immediately.
func New(cfg *config.Config, d *db.DB, webDir string, pollTrigger chan struct{}) *Server {
	return &Server{cfg: cfg, db: d, webDir: webDir, pollTrigger: pollTrigger}
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/shipments", s.listShipments)
	mux.HandleFunc("POST /api/shipments", s.addShipment)
	mux.HandleFunc("POST /api/shipments/{id}/move", s.moveShipment)
	mux.HandleFunc("GET /api/profiles", s.listProfiles)
	mux.HandleFunc("POST /api/profiles", s.createProfile)
	mux.HandleFunc("POST /api/profiles/{id}/rename", s.renameProfile)
	mux.HandleFunc("POST /api/profiles/{id}/delete", s.deleteProfile)
	mux.HandleFunc("POST /api/profiles/{id}/browser", s.setProfileBrowser)
	mux.HandleFunc("POST /api/profiles/{id}/imap", s.setProfileIMAP)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/shipments/{id}/events", s.getEvents)
	mux.HandleFunc("POST /api/shipments/{id}/events", s.addEvents)
	mux.HandleFunc("POST /api/shipments/{id}/restore", s.restore)
	mux.HandleFunc("POST /api/shipments/{id}/archive", s.archive)
	mux.HandleFunc("POST /api/shipments/{id}/delete", s.delete)
	mux.HandleFunc("POST /api/shipments/{id}/item", s.updateItem)
	mux.HandleFunc("GET /api/carriers", s.carriers)
	mux.HandleFunc("GET /api/orders", s.listOrders)
	mux.HandleFunc("GET /api/reconcile", s.reconcile)
	mux.HandleFunc("POST /api/reconcile", s.reconcile)
	mux.HandleFunc("POST /api/poll", s.poll)
	mux.HandleFunc("/", s.static)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true})
}

// shipmentOut is a Shipment plus the server-computed track_url + event_count.
type shipmentOut struct {
	db.Shipment
	TrackURL    *string           `json:"track_url"`
	EventCount  int               `json:"event_count"`
	Order       *orderMini        `json:"order,omitempty"`
	LatestEvent *db.TrackingEvent `json:"latest_event,omitempty"`
}

// orderMini is the order summary attached to a linked shipment.
type orderMini struct {
	ID       int64    `json:"id"`
	Retailer string   `json:"retailer"`
	OrderRef string   `json:"order_ref"`
	Items    []string `json:"items"`
	Status   string   `json:"status"`
}

// orderOut is a full order with parsed lists and its linked shipments.
type orderOut struct {
	db.Order
	Items     []string      `json:"items_list"`
	TNs       []string      `json:"tracking_numbers_list"`
	Shipments []shipmentOut `json:"shipments"`
}

type syncOut struct {
	LastSyncDate   *string `json:"last_sync_date"`
	LastPollAt     *string `json:"last_poll_at"`
	LastPollError  *string `json:"last_poll_error"`
	EmailsScanned  int     `json:"emails_scanned"`
	ShipmentsFound int     `json:"shipments_found"`
}

func (s *Server) listShipments(w http.ResponseWriter, r *http.Request) {
	var profile int64
	if p := r.URL.Query().Get("profile"); p != "" {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, 400, "invalid profile")
			return
		}
		profile = n
	}
	shipments, err := s.db.ListShipments(profile)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	evCounts, err := s.db.EventCounts()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	state, err := s.db.GetSyncState("default")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	orderIdx := s.ordersIndex()
	latestEv, _ := s.db.LatestCarrierEvents()
	out := make([]shipmentOut, 0, len(shipments))
	counts := map[string]int{}
	for _, sh := range shipments {
		out = append(out, s.shipOut(sh, evCounts, orderIdx, latestEv))
		counts[sh.Status]++
	}
	writeJSON(w, 200, map[string]any{
		"shipments": out,
		"counts":    counts,
		"sync": syncOut{
			LastSyncDate: state.LastSyncDate, LastPollAt: state.LastPollAt,
			LastPollError: state.LastPollError,
			EmailsScanned: state.EmailsScanned, ShipmentsFound: state.ShipmentsFound,
		},
		"config": s.cfg.SafeDict(),
	})
}

// ordersIndex maps order id -> order for attaching to shipments.
func (s *Server) ordersIndex() map[int64]db.Order {
	orders, err := s.db.ListOrders()
	if err != nil {
		return map[int64]db.Order{}
	}
	idx := make(map[int64]db.Order, len(orders))
	for _, o := range orders {
		idx[o.ID] = o
	}
	return idx
}

// shipOut renders one shipment with its track URL, event count, linked
// order (when it has one), and newest carrier scan (when it has one).
func (s *Server) shipOut(sh db.Shipment, evCounts map[int64]int,
	orderIdx map[int64]db.Order, latestEv map[int64]db.TrackingEvent) shipmentOut {
	var trackURL *string
	if sh.Carrier == "aliexpress" && sh.OrderRef != nil && *sh.OrderRef != "" {
		// AliExpress tracking is keyed by ORDER id, not the (Cainiao) tracking
		// number — build the per-order tracking-page URL from order_ref.
		u := "https://www.aliexpress.com/p/tracking/index.html?_login=yes&tradeOrderId=" +
			*sh.OrderRef
		trackURL = &u
	} else if sh.TrackingNumber != nil && *sh.TrackingNumber != "" {
		if u := carriers.TrackURL(sh.Carrier, *sh.TrackingNumber); u != "" {
			trackURL = &u
		}
	}
	so := shipmentOut{Shipment: sh, TrackURL: trackURL, EventCount: evCounts[sh.ID]}
	if sh.OrderID != nil {
		if o, ok := orderIdx[*sh.OrderID]; ok {
			so.Order = &orderMini{
				ID: o.ID, Retailer: o.Retailer, OrderRef: o.OrderRef,
				Items: splitList(o.Items), Status: o.Status,
			}
		}
	}
	if e, ok := latestEv[sh.ID]; ok {
		so.LatestEvent = &e
	}
	return so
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

// listOrders returns every order with its parsed lists and linked shipments.
func (s *Server) listOrders(w http.ResponseWriter, r *http.Request) {
	orders, err := s.db.ListOrders()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	evCounts, _ := s.db.EventCounts()
	orderIdx := s.ordersIndex()
	latestEv, _ := s.db.LatestCarrierEvents()
	out := make([]orderOut, 0, len(orders))
	for _, o := range orders {
		oo := orderOut{
			Order: o,
			Items: splitList(o.Items),
			TNs:   splitList(o.TrackingNumbers),
		}
		if ships, err := s.db.ShipmentsForOrder(o.ID); err == nil {
			for _, sh := range ships {
				oo.Shipments = append(oo.Shipments, s.shipOut(sh, evCounts, orderIdx, latestEv))
			}
		}
		out = append(out, oo)
	}
	writeJSON(w, 200, map[string]any{"orders": out})
}

// reconcile links shipments to orders and reports mismatches (GET and POST
// behave identically — the pass is cheap and idempotent).
func (s *Server) reconcile(w http.ResponseWriter, r *http.Request) {
	report, err := orders.Reconcile(s.db)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, report)
}

func (s *Server) addShipment(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		Carrier        string `json:"carrier"`
		TrackingNumber string `json:"tracking_number"`
		OrderRef       string `json:"order_ref"`
		ItemSummary    string `json:"item_summary"`
		ETA            string `json:"eta"`
		ProfileID      int64  `json:"profile_id"`
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &data); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid JSON"})
			return
		}
	}
	carrier := data.Carrier
	if carrier == "" {
		carrier = "unknown"
	}
	sid, errMsg, err := s.db.AddShipmentManual(carrier, data.TrackingNumber,
		strings.TrimSpace(data.OrderRef), strings.TrimSpace(data.ItemSummary),
		strings.TrimSpace(data.ETA), data.ProfileID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if errMsg != "" {
		writeJSON(w, 409, map[string]any{"ok": false, "error": errMsg})
		return
	}
	writeJSON(w, 201, map[string]any{"ok": true, "shipment_id": sid})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	state, err := s.db.GetSyncState("default")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true,
		"sync": syncOut{
			LastSyncDate: state.LastSyncDate, LastPollAt: state.LastPollAt,
			LastPollError: state.LastPollError,
			EmailsScanned: state.EmailsScanned, ShipmentsFound: state.ShipmentsFound,
		},
		"config": s.cfg.SafeDict(),
	})
}

func (s *Server) getEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	events, err := s.db.ListTrackingEvents(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if events == nil {
		events = []db.TrackingEvent{}
	}
	writeJSON(w, 200, map[string]any{"events": events})
}

func (s *Server) addEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		Events []struct {
			At          string `json:"at"`
			Stage       string `json:"stage"`
			Description string `json:"description"`
			Location    string `json:"location"`
		} `json:"events"`
		Source string `json:"source"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if len(data.Events) == 0 && data.Status == "" && data.Detail == "" {
		writeErr(w, 400, "events, status or detail required")
		return
	}
	source := data.Source
	if source == "" {
		source = "manual"
	}
	if len(source) > 40 {
		source = source[:40]
	}
	events := make([]db.TrackingEventIn, 0, len(data.Events))
	for _, e := range data.Events {
		events = append(events, db.TrackingEventIn{
			At: e.At, Stage: e.Stage, Description: e.Description, Location: e.Location,
		})
	}
	recorded, found, err := s.db.InjectEvents(id, events, source, data.Status, data.Detail)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "shipment not found")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "recorded": recorded})
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	okFlag, err := s.db.Restore(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	status := 200
	if !okFlag {
		status = 404
	}
	writeJSON(w, status, map[string]any{"ok": okFlag})
}

func (s *Server) archive(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	okFlag, err := s.db.ArchiveShipment(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	status := 200
	if !okFlag {
		status = 404
	}
	writeJSON(w, status, map[string]any{"ok": okFlag})
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	okFlag, err := s.db.DeleteShipment(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	status := 200
	if !okFlag {
		status = 404
	}
	writeJSON(w, status, map[string]any{"ok": okFlag})
}

// updateItem sets a shipment's user-supplied "what is it" label (annotation).
func (s *Server) updateItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		ItemSummary string `json:"item_summary"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if err := s.db.UpdateItemSummary(id, data.ItemSummary); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// moveShipment reassigns a shipment to another profile.
func (s *Server) moveShipment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		ProfileID int64 `json:"profile_id"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if data.ProfileID <= 0 {
		writeErr(w, 400, "profile_id required")
		return
	}
	found, err := s.db.MoveShipment(id, data.ProfileID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "shipment or profile not found")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) listProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.db.ListProfiles()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if profiles == nil {
		profiles = []db.Profile{}
	}
	writeJSON(w, 200, map[string]any{"profiles": profiles})
}

func (s *Server) createProfile(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	id, errMsg, err := s.db.CreateProfile(data.Name)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if errMsg != "" {
		writeJSON(w, 409, map[string]any{"ok": false, "error": errMsg})
		return
	}
	writeJSON(w, 201, map[string]any{"ok": true, "profile_id": id})
}

// profileNameBody parses the {"name": ...} body shared by rename.
func profileNameBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, ok := readBody(w, r)
	if !ok {
		return "", false
	}
	var data struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "invalid JSON")
		return "", false
	}
	return data.Name, true
}

func (s *Server) renameProfile(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	name, ok := profileNameBody(w, r)
	if !ok {
		return
	}
	_, errMsg, err := s.db.RenameProfile(id, name)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if errMsg != "" {
		status := 409 // validation/duplicate message
		if errMsg == "Profile not found." {
			status = 404
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": errMsg})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) deleteProfile(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	found, errMsg, err := s.db.DeleteProfile(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if errMsg != "" {
		status := 409
		if !found && errMsg == "Profile not found." {
			status = 404
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": errMsg})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// setProfileBrowser points a household profile at its own CDP-enabled
// browser (its member's signed-in Amazon/AliExpress session); an empty
// cdp_url falls back to the global BRAVE_CDP_URL. The endpoint is stored as
// runtime data — it never enters git.
func (s *Server) setProfileBrowser(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		CDPURL string `json:"cdp_url"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "Invalid JSON body.")
		return
	}
	u := strings.TrimSpace(data.CDPURL)
	if u != "" {
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			parsed.Host == "" || len(u) > 200 {
			writeErr(w, 400, "Browser URL must be http(s)://host:port.")
			return
		}
	}
	found, err := s.db.SetProfileBrowser(id, u)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "Profile not found.")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// setProfileIMAP stores a household profile's own mailbox credentials so
// its member's shipping emails are ingested and attributed to that
// profile; blanks all three to remove the mailbox. The password is
// sealed at rest (internal/secret) with TAKUHAI_SECRET_KEY — write-only,
// never returned by any endpoint, never in git. Saving needs the key;
// clearing works without it.
func (s *Server) setProfileIMAP(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var data struct {
		Host    string `json:"host"`
		Port    int    `json:"port"`
		User    string `json:"user"`
		Pass    string `json:"pass"`
		Mailbox string `json:"mailbox"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		writeErr(w, 400, "Invalid JSON body.")
		return
	}
	host, user, pass := strings.TrimSpace(data.Host), strings.TrimSpace(data.User), data.Pass
	mailbox := strings.TrimSpace(data.Mailbox)
	if host == "" && user == "" && strings.TrimSpace(pass) == "" {
		found, err := s.db.SetProfileIMAP(id, "", 0, "", "", "")
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if !found {
			writeErr(w, 404, "Profile not found.")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "cleared": true})
		return
	}
	if host == "" || user == "" || strings.TrimSpace(pass) == "" {
		writeErr(w, 400, "Host, email and password are all required.")
		return
	}
	if len(host) > 253 || len(user) > 254 || len(pass) > 512 {
		writeErr(w, 400, "Mailbox values too long.")
		return
	}
	if len(mailbox) > 100 {
		writeErr(w, 400, "Mailbox name too long.")
		return
	}
	if data.Port < 0 || data.Port > 65535 {
		writeErr(w, 400, "Port must be 1-65535.")
		return
	}
	if !s.db.MailKeyReady() {
		writeErr(w, 503, "Mailbox setup needs TAKUHAI_SECRET_KEY (set it in the takuhai-secrets Secret).")
		return
	}
	found, err := s.db.SetProfileIMAP(id, host, data.Port, user, pass, mailbox)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "Profile not found.")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) carriers(w http.ResponseWriter, r *http.Request) {
	list := make([]map[string]string, 0, len(carriers.All))
	for _, c := range carriers.All {
		list = append(list, map[string]string{"name": c.Name, "label": c.Label})
	}
	writeJSON(w, 200, map[string]any{"carriers": list})
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	select {
	case s.pollTrigger <- struct{}{}:
	default: // a poll is already pending
	}
	writeJSON(w, 200, map[string]any{"ok": true, "triggered": true})
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}
	full := filepath.Join(s.webDir, filepath.Clean(path))
	if !strings.HasPrefix(full, filepath.Clean(s.webDir)+string(os.PathSeparator)) &&
		full != filepath.Clean(s.webDir) {
		writeErr(w, 404, "not found")
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		writeErr(w, 404, "not found")
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(full))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	if ctype == "application/octet-stream" {
		ctype = "text/plain; charset=utf-8"
	}
	body, err := os.ReadFile(full)
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	// The UI shell must never be served stale — iOS caches standalone PWAs
	// aggressively and a cached index.html means users never see a fix.
	// Assets (icons, art) change rarely; cache them briefly.
	switch filepath.Base(full) {
	case "index.html", "manifest.json":
		w.Header().Set("Cache-Control", "no-store")
	default:
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 404, "not found")
		return 0, false
	}
	return id, true
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeErr(w, 400, "invalid JSON")
		return nil, false
	}
	if len(body) > maxBody {
		writeErr(w, 413, "body too large")
		return nil, false
	}
	return body, true
}
