package cdp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHTTPJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl": "ws://x/y", "Browser": "Brave/1"}`))
	}))
	defer srv.Close()
	raw, err := HTTPJSON(context.Background(), srv.URL+"/json/version", "GET")
	if err != nil {
		t.Fatalf("HTTPJSON: %v", err)
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v["Browser"] != "Brave/1" {
		t.Errorf("got %v", v)
	}
}

func TestHTTPJSONError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	if _, err := HTTPJSON(context.Background(), srv.URL, "GET"); err == nil {
		t.Error("expected error for 403")
	}
}

func TestEvaluateSkipsEvents(t *testing.T) {
	// Mock CDP page target: sends a stray event, then answers Runtime.evaluate.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText,
			[]byte(`{"method":"Page.loadEventFired","params":{}}`))
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var cmd struct {
			ID json.Number `json:"id"`
		}
		_ = json.Unmarshal(data, &cmd)
		resp := `{"id":` + cmd.ID.String() +
			`,"result":{"result":{"type":"string","value":"hello"}}}`
		_ = conn.Write(ctx, websocket.MessageText, []byte(resp))
		// Hold the connection open until the client closes it.
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				break
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := NewSession(ctx, wsURL)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	val, err := sess.Evaluate(ctx, "1+1")
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if val != "hello" {
		t.Errorf("got %v, want hello", val)
	}
}
