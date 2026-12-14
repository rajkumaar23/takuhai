// Package cdp: a minimal Chrome DevTools Protocol client over WebSocket,
// used to drive a trusted desktop browser for tracking extraction.
//
// FedEx's (and USPS's) tracking data API is gated by Akamai *profile trust*:
// a freshly-spun automated browser cannot pass (verified 2026-12), but the
// user's own browser profile can — so we drive theirs over the LAN when it
// is reachable. Just enough CDP: HTTP target discovery, connect to a page
// target, send commands, await responses by id, evaluate JS.
package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/coder/websocket"
)

// maxRead is a generous cap so large innerText extractions fit; CDP frames
// here are never near it.
const maxRead = 32 << 20

// HTTPJSON performs a request against the browser's HTTP endpoint
// (/json/version, /json/list, /json/new, …) and returns the raw body.
func HTTPJSON(ctx context.Context, url, method string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, fmt.Errorf("cdp http request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cdp http %s: %w", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("cdp http read %s: %w", url, err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("cdp http %s: status %d", url, resp.StatusCode)
	}
	return json.RawMessage(body), nil
}

// Session is one page target's CDP connection: commands in, responses
// matched by id.
type Session struct {
	conn *websocket.Conn
	id   int
}

// NewSession dials a page target's WebSocket URL.
func NewSession(ctx context.Context, wsURL string) (*Session, error) {
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cdp dial: %w", err)
	}
	conn.SetReadLimit(maxRead)
	return &Session{conn: conn}, nil
}

// Command sends a CDP command and waits for the matching response. Events
// (frames without our id) are skipped. Callers control the deadline via ctx.
func (s *Session) Command(ctx context.Context, method string,
	params map[string]any) (map[string]any, error) {
	s.id++
	id := s.id
	payload, err := json.Marshal(map[string]any{
		"id": id, "method": method, "params": params,
	})
	if err != nil {
		return nil, fmt.Errorf("cdp marshal: %w", err)
	}
	if err := s.conn.Write(ctx, websocket.MessageText, payload); err != nil {
		return nil, fmt.Errorf("cdp send %s: %w", method, err)
	}
	for {
		_, data, err := s.conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("cdp recv %s: %w", method, err)
		}
		var msg struct {
			ID     json.Number     `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue // unparseable frame — ignore
		}
		if msg.ID.String() != strconv.Itoa(id) {
			continue // an event, not our response
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("cdp %s: %s", method, msg.Error.Message)
		}
		var result map[string]any
		if len(msg.Result) > 0 {
			_ = json.Unmarshal(msg.Result, &result)
		}
		return result, nil
	}
}

// Evaluate runs a JS expression in the page and returns its value
// (returnByValue). The value is any JSON-decoded type.
func (s *Session) Evaluate(ctx context.Context, expression string) (any, error) {
	result, err := s.Command(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	})
	if err != nil {
		return nil, err
	}
	if r, ok := result["result"].(map[string]any); ok {
		return r["value"], nil
	}
	return nil, nil
}

// Close tears the connection down.
func (s *Session) Close() { _ = s.conn.CloseNow() }
