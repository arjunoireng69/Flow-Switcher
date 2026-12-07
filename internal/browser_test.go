package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestRemoteAttachByListCDPTabsAndGracefulClose(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	bm := NewBrowserManager(store, func(string, any) {})
	if bm.DetectChromeExecutable() == "" {
		t.Skip("Chrome/Edge tidak ditemukan")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><h1>Google Flow</h1><button>+ Project baru</button><span>150 kredit</span></body></html>`))
	}))
	defer srv.Close()

	cfg := store.GetFlowConfig()
	cfg.FlowURL = srv.URL
	_, _ = store.SaveFlowConfig(cfg)

	acc := store.AddAccount("Test Acc", "", 100, "")
	acc.DebugPort = 9399
	_, _ = store.UpdateAccount(acc.ID, func(a *Account) { a.DebugPort = 9399 })

	if err := bm.startChromeProcess(acc, true); err != nil {
		t.Fatalf("startChromeProcess failed: %v", err)
	}
	defer bm.CloseAccountBrowser(acc.ID)

	time.Sleep(1200 * time.Millisecond)

	tabs, alive := listCDPTabs(9399)
	if !alive || len(tabs) == 0 {
		t.Fatalf("listCDPTabs returned alive=%v len=%d", alive, len(tabs))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Attach directly to existing tab via connectContext (allowNavigate=true so it matches localhost test URL)
	tabCtx, cleanup, err := bm.connectContext(ctx, acc.ID, true)
	if err != nil {
		t.Fatalf("connectContext failed: %v", err)
	}
	var bodyText string
	if err := chromedp.Run(tabCtx, chromedp.Evaluate(`document.body.innerText`, &bodyText)); err != nil {
		cleanup()
		t.Fatalf("chromedp Evaluate failed: %v", err)
	}
	cleanup()

	if bodyText == "" {
		t.Fatalf("expected non-empty body text from Chrome tab")
	}

	// Verify graceful close actually shuts down Chrome CDP
	bm.CloseChromeOnly(acc.ID)
	time.Sleep(800 * time.Millisecond)
	if IsCDPAlive(9399) {
		t.Fatalf("expected Chrome CDP on port 9399 to be closed after CloseChromeOnly")
	}
}
