// Package llm: a minimal OpenAI-compatible chat client used to parse
// shipping emails when the regex fast path comes up empty. It is deliberately
// dumb — send the email, get back a small JSON object — so any OpenAI-style
// endpoint (vLLM, Ollama, llama.cpp, hosted APIs) works.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// EmailAnalysis is the model's full verdict on one email: what it is
// (shipment / order / neither) and the facts it carries. The model is the
// first and only opinion on email CONTENT; callers apply thin shape
// validation before storing anything.
type EmailAnalysis struct {
	Shipping       bool   // a carrier will move a physical parcel
	Order          bool   // a retailer order mail (even without a TN)
	Carrier        string // fedex|ups|usps|dhl|ontrac|amazon|unknown
	TrackingNumber string // verbatim from the email; "" when none
	Title          string // item name when stated; "" otherwise
	OrderRef       string // retailer order number; "" when none
	Status         string // shipped|in_transit|out_for_delivery|delivered|confirmed|refunded|canceled|""
	Retailer       string // store/merchant name; "" for carrier mail
	ETA            string // YYYY-MM-DD when stated; "" otherwise
}

// Client talks to an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL string
	mu      sync.Mutex
	model   string
	key     string
	http    *http.Client
}

func (c *Client) getModel() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.model
}

// New builds a Client. baseURL looks like "http://host:8000/v1".
func New(baseURL, model, key string, deadline time.Duration) *Client {
	if deadline < 10*time.Second {
		deadline = 180 * time.Second // thinking-model runs on a loaded GPU
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		key:     key,
		http:    &http.Client{Timeout: deadline},
	}
}

const analyzeSystemPrompt = `You analyze one email for a self-hosted delivery tracker. Reply with ONLY a single JSON object — no markdown, no commentary:

{"shipping": bool, "order": bool, "carrier": "...", "tracking_number": "...", "title": "...", "order_ref": "...", "status": "...", "retailer": "...", "eta": "..."}

Field rules:
- shipping: true only when the email is about a physical parcel a carrier moves (UPS, FedEx, USPS, DHL, OnTrac, Amazon Logistics). Bank alerts, payment confirmations, newsletters, promos, loyalty/points mail, food delivery, locker access codes, and DIGESTS aggregating several packages: false.
- order: true for a retailer's mail about a purchase order — confirmation, shipping notice, delivery notice, refund or cancellation — even without a tracking number. Carrier mails: order is false.
- tracking_number: copy EXACTLY as printed in the email (body text or tracking URLs). NEVER invent, extend, or complete a number. Empty string when the email has none.
- carrier: fedex | ups | usps | dhl | ontrac | amazon | unknown — the carrier moving the parcel, or unknown. When the mail names no carrier, infer from the tracking number's shape: 1Z followed by 16 alphanumerics = ups; 9 followed by 19-25 digits = usps; TBA followed by 12 digits = amazon; 12 digits starting with 55 (FedEx Home Delivery) or 15 digits = fedex; roughly 15 mixed alphanumerics = ontrac. Anything ambiguous: unknown.
- title: a short item name when the email states one (product name); empty otherwise. Never reuse the subject's generic phrasing.
- order_ref: the retailer's order number exactly as printed; empty when none.
- status: one of shipped | in_transit | out_for_delivery | delivered | confirmed | refunded | canceled — or empty when not stated. Judge the CURRENT state from the latest information in the mail.
- retailer: the store or merchant name (ExampleMart, FictionShop, WidgetWorld, ...); empty for carrier mail and when unclear.
- eta: expected delivery date as YYYY-MM-DD when the email states one; empty otherwise.

Examples:

Email subject "Your package has shipped", from tracking@ups.com, body: "Tracking Number: 1Z9999999999999999 ... Expected delivery: Friday, December 18"
{"shipping": true, "order": false, "carrier": "ups", "tracking_number": "1Z9999999999999999", "title": "", "order_ref": "", "status": "shipped", "retailer": "", "eta": "2026-12-18"}

Email subject "Thanks for shopping with us! Here's your order #:123456789012345.", from orders@store.example, body: "Item: Example Widget ... Estimated arrival: December 20"
{"shipping": false, "order": true, "carrier": "unknown", "tracking_number": "", "title": "Example Widget", "order_ref": "123456789012345", "status": "confirmed", "retailer": "Example Store", "eta": "2026-12-20"}

Email subject "Your payment of $25.00 is scheduled", from bank@billing.example
{"shipping": false, "order": false, "carrier": "unknown", "tracking_number": "", "title": "", "order_ref": "", "status": "", "retailer": "", "eta": ""}

Email subject "Your daily USPS digest: 3 packages arriving", listing several tracking numbers
{"shipping": false, "order": false, "carrier": "unknown", "tracking_number": "", "title": "", "order_ref": "", "status": "", "retailer": "", "eta": ""}`

// AnalyzeEmail asks the model for its full verdict on one email. Returns
// nil on any failure (timeout, non-200, unparseable JSON) — the caller then
// falls back to its deterministic path.
func (c *Client) AnalyzeEmail(ctx context.Context, subject, body string, links []string) *EmailAnalysis {
	if rs := []rune(body); len(rs) > 8000 {
		body = string(rs[:8000])
	}
	var user strings.Builder
	user.WriteString("Subject: " + subject + "\n\nBody:\n" + body)
	if len(links) > 0 {
		user.WriteString("\n\nLinks:\n")
		for i, l := range links {
			if i >= 40 {
				break
			}
			user.WriteString(l + "\n")
		}
	}
	content, ok := c.chat(ctx, analyzeSystemPrompt, user.String())
	if !ok {
		return nil
	}
	return parseAnalysis(content)
}

// parseAnalysis pulls the first JSON object out of the model's reply and
// normalizes it. Returns nil when no object is present.
func parseAnalysis(content string) *EmailAnalysis {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil
	}
	var r struct {
		Shipping       bool   `json:"shipping"`
		Order          bool   `json:"order"`
		Carrier        string `json:"carrier"`
		TrackingNumber string `json:"tracking_number"`
		Title          string `json:"title"`
		OrderRef       string `json:"order_ref"`
		Status         string `json:"status"`
		Retailer       string `json:"retailer"`
		ETA            string `json:"eta"`
	}
	if err := json.Unmarshal([]byte(content[start:end+1]), &r); err != nil {
		return nil
	}
	a := &EmailAnalysis{
		Shipping:       r.Shipping,
		Order:          r.Order,
		Carrier:        strings.ToLower(strings.TrimSpace(r.Carrier)),
		TrackingNumber: strings.TrimSpace(r.TrackingNumber),
		Title:          strings.TrimSpace(r.Title),
		OrderRef:       strings.TrimSpace(r.OrderRef),
		Status:         strings.ToLower(strings.TrimSpace(r.Status)),
		Retailer:       strings.TrimSpace(r.Retailer),
		ETA:            strings.TrimSpace(r.ETA),
	}
	if a.Carrier == "" {
		a.Carrier = "unknown"
	}
	// A shipment claim without a number is unusable for tracking.
	if a.TrackingNumber == "" {
		a.Shipping = false
	}
	return a
}

// chat sends one system+user turn to the model and returns its reply text.
// On a 404 the endpoint's model identity changed since boot — re-resolve
// the single exposed model from /models once and retry.
func (c *Client) chat(ctx context.Context, system, user string) (string, bool) {
	content, ok, modelGone := c.chatOnce(ctx, system, user)
	if !ok && modelGone {
		if fresh, err := resolveSingleModel(c.baseURL, c.key); err == nil {
			c.mu.Lock()
			changed := fresh != c.model
			c.model = fresh
			c.mu.Unlock()
			if changed {
				slog.Info("llm: model id refreshed from /models after 404", "model", fresh)
				c2, ok2, _ := c.chatOnce(ctx, system, user)
				return c2, ok2
			}
		}
	}
	return content, ok
}

func (c *Client) chatOnce(ctx context.Context, system, user string) (string, bool, bool) {
	reqBody, _ := json.Marshal(map[string]any{
		"model": c.getModel(),
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return "", false, false
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		slog.Warn("llm: request failed", "err", err)
		return "", false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("llm: non-200 response", "status", resp.StatusCode)
		return "", false, resp.StatusCode == http.StatusNotFound
	}
	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil || len(chatResp.Choices) == 0 {
		return "", false, false
	}
	return chatResp.Choices[0].Message.Content, true, false
}

// statusLadder is the set of valid ClassifyTracking status answers.
var statusLadder = map[string]bool{
	"shipped": true, "in_transit": true, "out_for_delivery": true, "delivered": true,
}

const trackingSystemPrompt = `You are the status classifier for a self-hosted delivery tracker. From one package's tracking information, reply with ONLY a single JSON object — no markdown, no commentary:

{"status": "...", "eta": "..."}

- status: one of shipped | in_transit | out_for_delivery | delivered, or "" when genuinely undeterminable.
  shipped: label created, or the carrier is waiting to receive the package; it has not started moving.
  in_transit: moving through the carrier network — accepted, departed, arrived, en route, facility scans.
  out_for_delivery: on the delivery vehicle for today's delivery.
  delivered: ONLY when the latest scan or an explicit status line states the package was delivered. Promised or future-tense delivery ("expected to be delivered", "on track to be delivered", "will be delivered") is NOT delivered.
- eta: the expected delivery date as YYYY-MM-DD when the information states one; "" otherwise.

Judge by the LATEST scan; older scans describe the journey, not the current state.`

// ClassifyTracking asks the model for the shipment's current ladder status
// and expected delivery date from its page detail and recent scans.
// Returns ("", "") on any failure or an answer outside the ladder.
func (c *Client) ClassifyTracking(ctx context.Context, carrier, detail string, events []string) (string, string) {
	var b strings.Builder
	b.WriteString("Carrier: " + carrier + "\n")
	if detail != "" {
		b.WriteString("Tracking detail: " + detail + "\n")
	}
	if len(events) > 0 {
		b.WriteString("Recent scans (newest first):\n")
		for i, e := range events {
			if i >= 12 {
				break
			}
			b.WriteString("- " + e + "\n")
		}
	}
	reply, ok := c.chat(ctx, trackingSystemPrompt, b.String())
	if !ok {
		return "", ""
	}
	start := strings.Index(reply, "{")
	end := strings.LastIndex(reply, "}")
	if start < 0 || end <= start {
		return "", ""
	}
	var r struct {
		Status string `json:"status"`
		ETA    string `json:"eta"`
	}
	if err := json.Unmarshal([]byte(reply[start:end+1]), &r); err != nil {
		return "", ""
	}
	status := strings.ToLower(strings.TrimSpace(r.Status))
	if !statusLadder[status] {
		status = ""
	}
	eta := strings.TrimSpace(r.ETA)
	if len(eta) != 10 || eta[4] != '-' || eta[7] != '-' {
		eta = ""
	}
	return status, eta
}

// ResolveIfNeeded is the startup gate for a partially-configured LLM. The
// rule it implements is deliberately narrow — fail iff the model is unset
// AND the endpoint's model list does not contain exactly one model:
//
//	AI parsing off (no base URL)    -> no check, no request
//	model set explicitly            -> no check, no request (explicit wins)
//	base URL set + model unset      -> GET {base}/models:
//	    exactly 1 model             -> auto-select it
//	    0 or 2+ models              -> error (empty/ambiguous)
//	    unreachable / non-200 / junk -> error (cannot decide)
//
// The caller (serve) treats any error as fatal: better a loud boot failure
// than a silently regex-only tracker.
func ResolveIfNeeded(baseURL, model, key string) (string, error) {
	if baseURL == "" {
		return "", nil // AI parsing off — nothing to decide
	}
	if model != "" {
		return model, nil // explicit config always wins, never queried
	}
	return resolveSingleModel(baseURL, key)
}

// resolveSingleModel queries the OpenAI-compatible model list (GET
// {baseURL}/models) and returns the single model it exposes. Any other
// outcome is an error carrying the reason (count, status, parse failure).
func resolveSingleModel(baseURL, key string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/models", nil)
	if err != nil {
		return "", fmt.Errorf("bad LLM base URL %q: %w", baseURL, err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach the LLM endpoint at %s: %w", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("LLM endpoint %s/models returned HTTP %d", base, resp.StatusCode)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", fmt.Errorf("LLM endpoint %s/models did not return OpenAI-compatible JSON: %w", base, err)
	}
	if len(list.Data) == 0 {
		return "", fmt.Errorf("LLM endpoint %s/models exposes 0 models", base)
	}
	if len(list.Data) == 1 && strings.TrimSpace(list.Data[0].ID) == "" {
		return "", fmt.Errorf("LLM endpoint %s/models exposes 1 model with an empty id", base)
	}
	if len(list.Data) > 1 {
		ids := make([]string, 0, 5)
		for i, m := range list.Data {
			if i == 5 {
				ids = append(ids, "…")
				break
			}
			ids = append(ids, m.ID)
		}
		return "", fmt.Errorf("LLM endpoint %s/models exposes %d models (%s) — set TAKUHAI_LLM_MODEL to pick one",
			base, len(list.Data), strings.Join(ids, ", "))
	}
	return list.Data[0].ID, nil
}
