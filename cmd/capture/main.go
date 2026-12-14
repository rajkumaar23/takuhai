// Command capture: one-off diagnostic — dump a carrier tracking page's
// innerText (whitespace-collapsed, exactly what the parsers see, plus the
// raw line-structured version) through the user's trusted browser over CDP.
// Opens its own tab and closes it afterwards; never touches user tabs.
//
// Usage: go run ./cmd/capture <cdpURL> <ups|usps> <trackingNumber> <outDir>
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/cdp"
)

const (
	collapsedJS = `(document.body.innerText||'').replace(/\s+/g,' ')`
	rawTextJS   = `(document.body.innerText||'')`
)

func main() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: capture <cdpURL> <ups|usps> <tn> <outDir>")
		os.Exit(2)
	}
	cdpURL := strings.TrimRight(os.Args[1], "/")
	carrier, tn, outDir := os.Args[2], os.Args[3], os.Args[4]

	var trackURL string
	switch carrier {
	case "ups":
		trackURL = "https://www.ups.com/track?tracknum=" + url.QueryEscape(tn)
	case "usps":
		trackURL = "https://tools.usps.com/tracking/" + url.QueryEscape(tn)
	default:
		fmt.Fprintln(os.Stderr, "carrier must be ups|usps")
		os.Exit(2)
	}

	ctx := context.Background()
	raw, err := cdp.HTTPJSON(ctx, cdpURL+"/json/new?url="+url.QueryEscape("about:blank"), "PUT")
	if err != nil {
		fmt.Fprintln(os.Stderr, "new tab:", err)
		os.Exit(1)
	}
	var tab map[string]any
	_ = json.Unmarshal(raw, &tab)
	ws, _ := tab["webSocketDebuggerUrl"].(string)
	tabID, _ := tab["id"].(string)
	if ws == "" {
		fmt.Fprintln(os.Stderr, "tab has no websocket url")
		os.Exit(1)
	}
	sess, err := cdp.NewSession(ctx, ws)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session:", err)
		os.Exit(1)
	}
	defer sess.Close()
	defer closeTab(cdpURL, tabID)

	nctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, _ = sess.Command(nctx, "Page.navigate", map[string]any{"url": trackURL})
	cancel()

	// Wait for the summary to render.
	var summary string
	for i := 0; i < 12; i++ {
		time.Sleep(3 * time.Second)
		summary = evalStr(sess, ctx, collapsedJS)
		low := strings.ToLower(summary)
		if strings.Contains(low, "not found") || strings.Contains(low, "no results") ||
			strings.Contains(low, "we're sorry") {
			fmt.Fprintln(os.Stderr, "page reports not-found/error")
			os.Exit(3)
		}
		if summaryRendered(carrier, summary) {
			break
		}
	}
	dump(outDir, carrier+"_summary_collapsed.txt", summary)
	dump(outDir, carrier+"_summary_raw.txt", evalStr(sess, ctx, rawTextJS))

	// Expand the scan history when offered.
	detailsJS := ""
	switch carrier {
	case "ups":
		detailsJS = `(() => { const b=[...document.querySelectorAll('button,a')].find(x=>/show details/i.test(x.textContent||'')); if(b){b.click(); return 1} return 0; })()`
	case "usps":
		detailsJS = `(() => { const b=[...document.querySelectorAll('button,a')].find(x=>/see all tracking history/i.test(x.textContent||'')); if(b){b.click(); return 1} return 0; })()`
	}
	if detailsJS != "" {
		ectx, ec := context.WithTimeout(ctx, 10*time.Second)
		_, _ = sess.Evaluate(ectx, detailsJS)
		ec()
	}
	var history string
	for i := 0; i < 8; i++ {
		time.Sleep(3 * time.Second)
		history = evalStr(sess, ctx, collapsedJS)
		if historyReady(carrier, history) {
			break
		}
	}
	dump(outDir, carrier+"_history_collapsed.txt", history)
	dump(outDir, carrier+"_history_raw.txt", evalStr(sess, ctx, rawTextJS))
	fmt.Println("captured:", carrier, tn, "->", outDir)
}

func summaryRendered(carrier, txt string) bool {
	switch carrier {
	case "ups":
		return strings.Contains(txt, "Delivery Notice") || strings.Contains(txt, "Tracking No.")
	case "usps":
		return strings.Contains(txt, "Tracking Number:") || strings.Contains(txt, "Expected Delivery")
	}
	return false
}

func historyReady(carrier, txt string) bool {
	switch carrier {
	case "ups":
		return strings.Contains(txt, "Package History")
	case "usps":
		return strings.Contains(txt, "Tracking History")
	}
	return false
}

func evalStr(sess *cdp.Session, ctx context.Context, expr string) string {
	ectx, ec := context.WithTimeout(ctx, 10*time.Second)
	defer ec()
	v, err := sess.Evaluate(ectx, expr)
	if err != nil {
		return ""
	}
	return fmt.Sprint(v)
}

func dump(dir, name, content string) {
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func closeTab(cdpURL, tabID string) {
	bctx, bc := context.WithTimeout(context.Background(), 8*time.Second)
	defer bc()
	verRaw, err := cdp.HTTPJSON(bctx, cdpURL+"/json/version", "GET")
	if err != nil {
		return
	}
	var ver map[string]any
	_ = json.Unmarshal(verRaw, &ver)
	bws, _ := ver["webSocketDebuggerUrl"].(string)
	if bws == "" {
		return
	}
	b, err := cdp.NewSession(bctx, bws)
	if err != nil {
		return
	}
	_, _ = b.Command(bctx, "Target.closeTarget", map[string]any{"targetId": tabID})
	b.Close()
}
