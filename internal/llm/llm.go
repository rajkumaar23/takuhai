// Package llm: a minimal OpenAI-compatible chat client used to parse
// shipping emails when the regex fast path comes up empty. It is deliberately
// dumb — send the email, get back a small JSON object — so any OpenAI-style
// endpoint (vLLM, Ollama, llama.cpp, hosted APIs) works.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Result is the shipment detail extracted from an email.
type Result struct {
	Carrier        string
	TrackingNumber string
	Title          string
}

// Client talks to an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	baseURL string
	model   string
	key     string
	http    *http.Client
}

// New builds a Client. baseURL looks like "http://host:8000/v1".
func New(baseURL, model, key string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		model:   model,
		key:     key,
		http:    &http.Client{Timeout: 45 * time.Second},
	}
}

const systemPrompt = `You extract shipment details from an email. Reply with ONLY one JSON object, no markdown or commentary:
{"carrier": "...", "tracking_number": "...", "title": "..."}

- carrier: exactly one of fedex, ups, usps, dhl, amazon, unknown.
- tracking_number: the carrier's own tracking number (e.g. a UPS 1Z... code, a FedEx number, a USPS number). If the email only contains an order/reference number and no carrier tracking number, use an empty string.
- title: a short human-readable name for the item being shipped, inferred from the email; empty string if unclear.
Tracking numbers are often embedded in the tracking links, so use the links as well as the body text.`

// ExtractShipment asks the model to pull carrier / tracking number / title
// from an email. Returns nil on any failure; the caller keeps the regex facts.
func (c *Client) ExtractShipment(ctx context.Context, subject, body string, links []string) *Result {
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
	content, ok := c.chat(ctx, systemPrompt, user.String())
	if !ok {
		return nil
	}
	return parseResult(content)
}

// chat sends one system+user turn to the model and returns its reply text.
func (c *Client) chat(ctx context.Context, system, user string) (string, bool) {
	reqBody, _ := json.Marshal(map[string]any{
		"model": c.model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		slog.Warn("llm: request failed", "err", err)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("llm: non-200 response", "status", resp.StatusCode)
		return "", false
	}
	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil || len(chatResp.Choices) == 0 {
		return "", false
	}
	return chatResp.Choices[0].Message.Content, true
}

// statusLadder is the set of valid ClassifyStatus answers.
var statusLadder = map[string]bool{
	"shipped": true, "in_transit": true, "out_for_delivery": true, "delivered": true,
}

const statusSystemPrompt = `You classify the current status of a package delivery from its tracking information. Reply with ONLY one of these exact words — no punctuation, no commentary:

shipped
in_transit
out_for_delivery
delivered

Definitions:
- shipped: the label was created or the carrier is waiting to receive the package; it has not started moving.
- in_transit: the package is moving through the carrier network — facility scans, departed, arrived, en route, "we have your package".
- out_for_delivery: the package is on the delivery vehicle for today's delivery.
- delivered: the package was delivered.

Judge by the LATEST scan; older scans describe the journey, not the current state.`

// ClassifyStatus asks the model for the shipment's current ladder status
// from its tracking detail and recent scans. Returns "" on any failure or
// an answer outside the ladder.
func (c *Client) ClassifyStatus(ctx context.Context, carrier, detail string, events []string) string {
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
	reply, ok := c.chat(ctx, statusSystemPrompt, b.String())
	if !ok {
		return ""
	}
	fields := strings.Fields(reply)
	if len(fields) == 0 {
		return ""
	}
	word := strings.Trim(strings.ToLower(fields[0]), ".,:;")
	if statusLadder[word] {
		return word
	}
	return ""
}

// parseResult pulls the first JSON object out of the model's reply.
func parseResult(content string) *Result {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil
	}
	var r struct {
		Carrier        string `json:"carrier"`
		TrackingNumber string `json:"tracking_number"`
		Title          string `json:"title"`
	}
	if err := json.Unmarshal([]byte(content[start:end+1]), &r); err != nil {
		return nil
	}
	r.Carrier = strings.ToLower(strings.TrimSpace(r.Carrier))
	r.TrackingNumber = strings.TrimSpace(r.TrackingNumber)
	r.Title = strings.TrimSpace(r.Title)
	return &Result{Carrier: r.Carrier, TrackingNumber: r.TrackingNumber, Title: r.Title}
}
