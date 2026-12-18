package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

type EmitFunc func(event string, data any)

type BrowserManager struct {
	store        *Store
	emit         EmitFunc
	mu           sync.Mutex
	processes    map[string]*exec.Cmd
	watchers     map[string]context.CancelFunc
	headlessMode map[string]bool
}

func NewBrowserManager(store *Store, emit EmitFunc) *BrowserManager {
	return &BrowserManager{
		store:        store,
		emit:         emit,
		processes:    make(map[string]*exec.Cmd),
		watchers:     make(map[string]context.CancelFunc),
		headlessMode: make(map[string]bool),
	}
}

func (bm *BrowserManager) DetectChromeExecutable() string {
	if custom := strings.TrimSpace(bm.store.GetSettings().ChromePath); custom != "" {
		if _, err := os.Stat(custom); err == nil {
			return custom
		}
	}
	cfg := bm.store.GetFlowConfig()
	candidates := append([]string{}, cfg.ChromePaths...)
	candidates = append(candidates,
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
	)
	for _, c := range candidates {
		if c != "" {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	return ""
}

type cdpTargetInfo struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

func listCDPTabs(port int) ([]cdpTargetInfo, bool) {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, false
	}
	var tabs []cdpTargetInfo
	if err := json.NewDecoder(resp.Body).Decode(&tabs); err != nil {
		return nil, false
	}
	return tabs, true
}

func IsCDPAlive(port int) bool {
	client := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false
	}
	_, ok := payload["webSocketDebuggerUrl"]
	return ok
}

func isFlowURL(u string) bool {
	low := strings.ToLower(u)
	return strings.Contains(low, "flow.google.com") || strings.Contains(low, "labs.google")
}

func (bm *BrowserManager) startChromeProcess(acc Account, headless bool) error {
	cfg := bm.store.GetFlowConfig()
	flowURL := cfg.FlowURL
	if flowURL == "" {
		flowURL = "https://flow.google.com"
	}
	_ = os.MkdirAll(acc.ProfileDir, 0o755)

	if IsCDPAlive(acc.DebugPort) {
		return nil
	}

	chromeExe := bm.DetectChromeExecutable()
	if chromeExe == "" {
		return fmt.Errorf("Google Chrome / Edge tidak ditemukan. Set path chrome.exe di Settings.")
	}

	args := []string{
		fmt.Sprintf("--user-data-dir=%s", acc.ProfileDir),
		fmt.Sprintf("--remote-debugging-port=%d", acc.DebugPort),
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1280,860",
	}
	if headless {
		args = append(args, "--headless=new")
	}
	args = append(args, flowURL)

	cmd := exec.Command(chromeExe, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("gagal menjalankan Chrome: %w", err)
	}

	bm.mu.Lock()
	bm.processes[acc.ID] = cmd
	bm.headlessMode[acc.ID] = headless
	bm.mu.Unlock()

	go func(id string, c *exec.Cmd) {
		_ = c.Wait()
		bm.mu.Lock()
		if bm.processes[id] == c {
			delete(bm.processes, id)
		}
		bm.mu.Unlock()
		if cur, ok := bm.store.GetAccountByID(id); ok && cur.Status == "logging_in" {
			_, _ = bm.store.UpdateAccount(id, func(a *Account) { a.Status = "idle" })
			bm.emit("accounts", bm.store.GetAccounts())
		}
	}(acc.ID, cmd)

	for i := 0; i < 30; i++ {
		if IsCDPAlive(acc.DebugPort) {
			return nil
		}
		time.Sleep(450 * time.Millisecond)
	}
	return fmt.Errorf(`Chrome untuk "%s" tidak merespons di port %d.`, acc.Name, acc.DebugPort)
}

// LaunchLoginAndAutoClose opens visible Chrome for Google Login, passively watches tab URLs,
// reads email + credits once logged into Flow, then gracefully closes Chrome.
func (bm *BrowserManager) LaunchLoginAndAutoClose(accountID string) error {
	acc, ok := bm.store.GetAccountByID(accountID)
	if !ok {
		return fmt.Errorf("akun tidak ditemukan")
	}

	bm.CloseAccountBrowser(accountID)
	time.Sleep(350 * time.Millisecond)

	bm.emit("log", LogEntry{
		Level:   "info",
		Message: fmt.Sprintf(`Membuka Chrome untuk login "%s"... Window otomatis tertutup setelah login selesai.`, acc.Name),
	})

	if err := bm.startChromeProcess(acc, false); err != nil {
		return err
	}

	_, _ = bm.store.UpdateAccount(acc.ID, func(a *Account) {
		a.Status = "logging_in"
		a.LastCheckedAt = time.Now().Format(time.RFC3339)
	})
	bm.emit("accounts", bm.store.GetAccounts())

	bm.mu.Lock()
	if prevCancel, exists := bm.watchers[acc.ID]; exists {
		prevCancel()
	}
	watchCtx, cancelWatch := context.WithTimeout(context.Background(), 6*time.Minute)
	bm.watchers[acc.ID] = cancelWatch
	bm.mu.Unlock()

	go bm.watchLoginLoop(watchCtx, acc.ID)
	return nil
}

func (bm *BrowserManager) watchLoginLoop(ctx context.Context, accountID string) {
	defer func() {
		bm.mu.Lock()
		delete(bm.watchers, accountID)
		bm.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return
	case <-time.After(3500 * time.Millisecond):
	}

	ticker := time.NewTicker(2500 * time.Millisecond)
	defer ticker.Stop()

	lastErrLogged := ""

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			acc, ok := bm.store.GetAccountByID(accountID)
			if !ok {
				return
			}

			tabs, alive := listCDPTabs(acc.DebugPort)
			if !alive {
				if acc.Status == "logging_in" {
					_, _ = bm.store.UpdateAccount(accountID, func(a *Account) { a.Status = "idle" })
					bm.emit("accounts", bm.store.GetAccounts())
				}
				return
			}

			onAuthPage := false
			hasFlowTab := false
			for _, t := range tabs {
				if t.Type != "page" {
					continue
				}
				u := strings.ToLower(t.URL)
				if strings.Contains(u, "accounts.google.com") ||
					strings.Contains(u, "consent.google.com") ||
					strings.Contains(u, "myaccount.google.com") {
					onAuthPage = true
				}
				if isFlowURL(u) {
					hasFlowTab = true
				}
			}

			if onAuthPage || !hasFlowTab {
				continue
			}

			res, err := bm.inspectRunningTabPassive(accountID)
			if err != nil {
				if err.Error() != lastErrLogged {
					lastErrLogged = err.Error()
					bm.emit("log", LogEntry{
						Level:   "warn",
						Message: fmt.Sprintf(`Cek tab "%s": %s`, acc.Name, err.Error()),
					})
				}
				continue
			}

			if res.LoggedIn {
				// Give Flow a moment to finish hydrating user credits & profile header
				time.Sleep(1500 * time.Millisecond)
				if fresh, err2 := bm.inspectRunningTabPassive(accountID); err2 == nil && fresh.LoggedIn {
					res = fresh
				}

				// Always probe real credits & reset date from Flow's profile/menu popover BEFORE closing login browser!
				if res.DetectedCredits == nil || res.CreditResetInfo == "" {
					if probed, errP := bm.probeCreditsAndResetByID(accountID); errP == nil {
						if probed.DetectedCredits != nil {
							res.DetectedCredits = probed.DetectedCredits
						}
						if probed.CreditResetInfo != "" {
							res.CreditResetInfo = probed.CreditResetInfo
						}
						if probed.DetectedEmail != "" && res.DetectedEmail == "" {
							res.DetectedEmail = probed.DetectedEmail
						}
					}
				}

				_, _ = bm.store.UpdateAccount(accountID, func(a *Account) {
					a.Status = "logged_in"
					a.LastCheckedAt = time.Now().Format(time.RFC3339)
					if res.DetectedCredits != nil {
						a.Credits = *res.DetectedCredits
						a.CreditsSynced = true
					}
					if res.CreditResetInfo != "" {
						a.CreditResetInfo = res.CreditResetInfo
					}
					if res.DetectedEmail != "" {
						a.Email = res.DetectedEmail
						a.Name = res.DetectedEmail
					}
				})
				updatedAcc, _ := bm.store.GetAccountByID(accountID)
				bm.emit("accounts", bm.store.GetAccounts())

				creditMsg := ""
				if res.DetectedCredits != nil {
					creditMsg = fmt.Sprintf(" (%d kredit", *res.DetectedCredits)
					if res.CreditResetInfo != "" {
						creditMsg += " • " + res.CreditResetInfo
					}
					creditMsg += ")"
				}
				bm.emit("log", LogEntry{
					Level:   "success",
					Message: fmt.Sprintf(`Login "%s" berhasil%s! Menutup browser otomatis & siap generate.`, updatedAcc.Name, creditMsg),
				})
				bm.emit("login_success", map[string]any{
					"accountId": accountID,
					"name":      updatedAcc.Name,
					"email":     updatedAcc.Email,
					"credits":   res.DetectedCredits,
					"resetInfo": res.CreditResetInfo,
				})

				time.Sleep(1000 * time.Millisecond)
				bm.CloseChromeOnly(accountID)
				return
			}
		}
	}
}

// ConnectFlowContext attaches chromedp to the account's Flow browser for generation.
func (bm *BrowserManager) ConnectFlowContext(parentCtx context.Context, accountID string) (context.Context, context.CancelFunc, error) {
	if acc, ok := bm.store.GetAccountByID(accountID); ok {
		wantHeadless := bm.store.GetSettings().HeadlessGenerate
		bm.mu.Lock()
		runningHeadless, known := bm.headlessMode[accountID]
		bm.mu.Unlock()
		// If user wants visible browser (HeadlessGenerate=false) but a headless Chrome from Sync is still open,
		// close the hidden headless Chrome and relaunch visibly!
		if !wantHeadless && IsCDPAlive(acc.DebugPort) && (!known || runningHeadless) {
			bm.CloseChromeOnly(accountID)
		}
	}
	return bm.connectContext(parentCtx, accountID, true)
}

func (bm *BrowserManager) connectContext(parentCtx context.Context, accountID string, allowNavigate bool) (context.Context, context.CancelFunc, error) {
	acc, ok := bm.store.GetAccountByID(accountID)
	if !ok {
		return nil, nil, fmt.Errorf("akun tidak ditemukan")
	}

	if !IsCDPAlive(acc.DebugPort) {
		if !allowNavigate {
			return nil, nil, fmt.Errorf("Chrome belum aktif di port %d", acc.DebugPort)
		}
		headless := bm.store.GetSettings().HeadlessGenerate
		if err := bm.startChromeProcess(acc, headless); err != nil {
			return nil, nil, err
		}
	}

	// Pick existing target directly from HTTP /json/list (avoids chromedp.Targets(allocCtx) invalid-context bug!)
	tabs, alive := listCDPTabs(acc.DebugPort)
	if !alive {
		return nil, nil, fmt.Errorf("port CDP %d tidak merespons", acc.DebugPort)
	}

	var chosenID string
	for _, t := range tabs {
		if t.Type == "page" && isFlowURL(t.URL) {
			chosenID = t.ID
			break
		}
	}
	if chosenID == "" && allowNavigate {
		for _, t := range tabs {
			if t.Type == "page" && !strings.HasPrefix(t.URL, "devtools://") {
				chosenID = t.ID
				break
			}
		}
	}

	if chosenID == "" && !allowNavigate {
		return nil, nil, fmt.Errorf("tab Flow tidak ditemukan")
	}

	allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(parentCtx, fmt.Sprintf("http://127.0.0.1:%d/", acc.DebugPort))
	var taskCtx context.Context
	var cancelTask context.CancelFunc

	if chosenID != "" {
		taskCtx, cancelTask = chromedp.NewContext(allocCtx, chromedp.WithTargetID(target.ID(chosenID)))
	} else {
		taskCtx, cancelTask = chromedp.NewContext(allocCtx)
	}

	if allowNavigate {
		cfg := bm.store.GetFlowConfig()
		flowURL := cfg.FlowURL
		if flowURL == "" {
			flowURL = "https://flow.google.com"
		}
		var curURL string
		if err := chromedp.Run(taskCtx, chromedp.Location(&curURL)); err != nil || (!isFlowURL(curURL) && !strings.Contains(curURL, "accounts.google.com")) {
			_ = chromedp.Run(taskCtx, chromedp.Navigate(flowURL))
		}
	}

	cleanup := func() {
		cancelTask()
		cancelAlloc()
	}
	return taskCtx, cleanup, nil
}

type SessionCheckResult struct {
	Status          string `json:"status"`
	LoggedIn        bool   `json:"loggedIn"`
	DetectedCredits *int   `json:"detectedCredits"`
	CreditResetInfo string `json:"creditResetInfo"`
	DetectedEmail   string `json:"detectedEmail"`
	PlanTier        string `json:"planTier"` // "" | "pro" | "free"
	URL             string `json:"url"`
	Message         string `json:"message"`
}

const parseCreditsAndResetJS = `
function extractCreditsAndReset(extraSelector) {
	const chunks = [];
	if (extraSelector) {
		try {
			document.querySelectorAll(extraSelector).forEach(el => {
				if (el.innerText) chunks.push(el.innerText);
			});
		} catch {}
	}
	// Collect dialog/menu/popover text first (higher priority than landing copy)
	document.querySelectorAll('[role="dialog"], [role="menu"], [role="listbox"], [data-radix-popper-content-wrapper], .cdk-overlay-pane, [aria-modal="true"]').forEach(el => {
		if (el.innerText) chunks.push(el.innerText);
	});
	// Also include visible aria-labels mentioning credit/kredit
	document.querySelectorAll('[aria-label]').forEach(el => {
		const al = el.getAttribute('aria-label') || '';
		if (/credit|kredit/i.test(al)) chunks.push(al);
	});
	if (document.body && document.body.innerText) {
		chunks.push(document.body.innerText.slice(0, 6000));
	}

	const fullText = chunks.join('\n');
	const lines = fullText.split(/\r?\n/).map(l => l.trim()).filter(Boolean);

	let credits = null;
	// Try explicit credit patterns in strict priority order across ALL lines:
	// Pattern 0 ("1.050 kredit Google Flow" / "55 Google Flow credits") ALWAYS beats generic patterns!
	const patterns = [
		/(\d[\d.,]*)\s*(?:kredit\s*google\s*flow|google\s*flow\s*credits?)/i,
		/(\d[\d.,]*)\s*\/\s*\d[\d.,]*\s*(?:flow\s*|ai\s*)?(?:credits?|kredit)/i,
		/(\d[\d.,]*)\s*(?:flow\s*|ai\s*|monthly\s*|bulanan\s*)?(?:credits?|kredit)\b/i,
		/(?:sisa\s*|remaining\s*|available\s*|monthly\s*)?(?:flow\s*|ai\s*)?(?:credits?|kredit)\s*[:\-]?\s*(\d[\d.,]*)/i
	];
	const isCostOrPromoLine = (line) =>
		/per\s*video|\/\s*video|mulai\s*dari|starting\s*at|menggunakan\s*\d+|using\s*\d+|membuat\s*\d+\s*video|\(\s*\d+\s*(?:credits?|kredit)\s*\)|omni\s*1\.|veo\s*3/i.test(line);

	for (const re of patterns) {
		for (const line of lines) {
			if (isCostOrPromoLine(line)) continue;
			const m = line.match(re);
			if (m) {
				const rawNum = m[1].replace(/[.,](?=\d{3}\b)/g, '').replace(/[^\d]/g, '');
				const n = parseInt(rawNum, 10);
				if (Number.isFinite(n)) { credits = n; break; }
			}
		}
		if (credits !== null) break;
	}
	// Check adjacent lines: e.g. line "Kredit AI" followed by "100" or "1.000"
	if (credits === null) {
		for (let i = 0; i < lines.length - 1; i++) {
			if (/^(?:sisa\s*)?(?:flow\s*|ai\s*)?(?:credits?|kredit)(?:\s*ai)?$/i.test(lines[i])) {
				const m = lines[i + 1].match(/^(\d[\d.,]*)$/);
				if (m) {
					const rawNum = m[1].replace(/[.,](?=\d{3}\b)/g, '').replace(/[^\d]/g, '');
					const n = parseInt(rawNum, 10);
					if (Number.isFinite(n)) { credits = n; break; }
				}
			}
		}
	}

	// Check explicit zero-credit messages (Indonesian & English)
	if (credits === null) {
		if (/kredit\s*(?:anda\s*)?habis|tidak\s*ada\s*kredit|out\s*of\s*credits|no\s*credits\s*(?:left|remaining)/i.test(fullText)) {
			credits = 0;
		}
	}

	// Extract credit reset / refresh info (Indonesian & English)
	let resetInfo = '';
	const resetRe = /(?:reset|direset|diperbarui|diperpanjang|refresh(?:es)?|renew(?:s)?|isi\s*ulang|kredit\s*berikutnya|next\s*refill|refills?)/i;
	for (const line of lines) {
		if (resetRe.test(line) && line.length <= 90) {
			resetInfo = line;
			break;
		}
	}

	// Extract email
	let email = '';
	const acctEls = document.querySelectorAll("a[aria-label*='@'], button[aria-label*='@'], img[alt*='@'], [aria-label*='Google' i], [aria-label*='Akun' i]");
	for (const el of acctEls) {
		const lbl = (el.getAttribute('aria-label') || el.getAttribute('alt') || el.innerText || '');
		const em = lbl.match(/[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}/i);
		if (em) { email = em[0]; break; }
	}
	if (!email) {
		const em = fullText.match(/[A-Z0-9._%+-]+@gmail\.com/i);
		if (em) email = em[0];
	}

	// Extract plan tier (Google AI Pro / Ultra vs Free / Non-Pro)
	let planTier = '';
	const lowFull = fullText.toLowerCase();
	const hasUpgradePrompt =
		/upgrade\s*(?:to|ke)\s*(?:google\s*)?ai\s*pro|get\s*google\s*ai\s*pro|dapatkan\s*google\s*ai\s*pro|paket\s*gratis|free\s*plan|free\s*tier/i.test(lowFull);
	const hasProSubscription =
		/google\s*ai\s*(?:pro|ultra)|kelola\s*langganan|manage\s*subscription|ai\s*pro\s*member|anggota\s*ai\s*pro/i.test(lowFull);
	if (hasUpgradePrompt && !/kelola\s*langganan|manage\s*subscription|google\s*ai\s*ultra/i.test(lowFull)) {
		planTier = 'free';
	} else if (hasProSubscription) {
		planTier = 'pro';
	}

	return { credits, resetInfo, email, planTier };
}
`

// waitFlowLoaded waits until "Memuat..." / "Loading..." spinners finish on flow.google.com.
func (bm *BrowserManager) waitFlowLoaded(tabCtx context.Context, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		var stillLoading bool
		err := chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			if (document.readyState !== 'complete') return true;
			const txt = (document.body ? document.body.innerText : '').replace(/\s+/g, '');
			if (txt.length < 15) return true;
			if (/Memuat\.{0,3}/i.test(txt) || /Loading\.{0,3}/i.test(txt)) return true;
			return false;
		})()`, &stillLoading))
		if err == nil && !stillLoading {
			return
		}
		time.Sleep(650 * time.Millisecond)
	}
}

// parseCreditsFromJSON scans any JSON payload returned by flow.google.com APIs for credit balance & reset info.
func parseCreditsFromJSON(body string) (*int, string) {
	var credits *int
	var resetInfo string

	// Recursively walk decoded JSON
	var raw any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, ""
	}
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			for k, val := range node {
				lk := strings.ToLower(k)
				if credits == nil && (lk == "credits" || lk == "creditbalance" || lk == "remainingcredits" || lk == "availablecredits" || lk == "flowcredits" || lk == "aicredits" || lk == "balance" || lk == "credit_balance" || lk == "remaining_credits") {
					switch num := val.(type) {
					case float64:
						n := int(num)
						if n >= 0 && n <= 1000000 {
							credits = &n
						}
					}
				}
				if resetInfo == "" && (strings.Contains(lk, "reset") || strings.Contains(lk, "refill") || strings.Contains(lk, "renew") || strings.Contains(lk, "refresh")) {
					if s, ok := val.(string); ok && len(s) >= 4 && len(s) <= 80 {
						resetInfo = "Reset: " + s
					}
				}
				walk(val)
			}
		case []any:
			for _, item := range node {
				walk(item)
			}
		}
	}
	walk(raw)
	return credits, resetInfo
}

func (bm *BrowserManager) probeCreditsAndResetByID(accountID string) (SessionCheckResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tabCtx, cleanup, err := bm.connectContext(ctx, accountID, false)
	if err != nil {
		return SessionCheckResult{}, err
	}
	defer cleanup()
	return bm.probeCreditsAndResetOnTab(tabCtx)
}

func (bm *BrowserManager) probeCreditsAndResetOnTab(tabCtx context.Context) (SessionCheckResult, error) {
	cfg := bm.store.GetFlowConfig()

	bm.emit("log", LogEntry{Level: "info", Message: "[FLOW] Menunggu fitur akun Flow siap..."})
	bm.waitFlowLoaded(tabCtx, 8*time.Second)

	// Wait specifically until the Google Account Avatar & Flow header finish rendering (avoids layout-shift miss!)
	waitReadyDeadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(waitReadyDeadline) {
		var ready bool
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const av = document.querySelector("a[aria-label*='Akun Google' i], a[aria-label*='Google Account' i], button[aria-label*='Akun Google' i], button[aria-label*='Google Account' i], a[href*='SignOutOptions' i]");
			if (!av) return false;
			const r = av.getBoundingClientRect();
			const txt = (document.body ? document.body.innerText : '').toLowerCase();
			const hasFlowUI = txt.includes('project baru') || txt.includes('new project') || txt.includes('flow music') || txt.includes('terakhir diubah');
			return r.width > 0 && r.height > 0 && hasFlowUI;
		})()`, &ready))
		if ready {
			break
		}
		time.Sleep(450 * time.Millisecond)
	}
	// Brief settle delay so header layout shift finishes before clicking
	time.Sleep(500 * time.Millisecond)

	// Listen to XHR/fetch responses while opening profile popover to catch Flow's credits API JSON too
	var netMu sync.Mutex
	var netCredits *int
	var netReset string
	pendingReqIDs := map[network.RequestID]string{}

	_ = chromedp.Run(tabCtx, network.Enable())
	chromedp.ListenTarget(tabCtx, func(ev any) {
		switch e := ev.(type) {
		case *network.EventResponseReceived:
			if e.Response == nil {
				return
			}
			u := strings.ToLower(e.Response.URL)
			mime := strings.ToLower(e.Response.MimeType)
			if strings.Contains(mime, "json") && (strings.Contains(u, "flow.google") || strings.Contains(u, "labs.google") || strings.Contains(u, "googleapis.com")) {
				netMu.Lock()
				pendingReqIDs[e.RequestID] = e.Response.URL
				netMu.Unlock()
			}
		case *network.EventLoadingFinished:
			netMu.Lock()
			_, tracked := pendingReqIDs[e.RequestID]
			delete(pendingReqIDs, e.RequestID)
			netMu.Unlock()
			if !tracked {
				return
			}
			go func(rid network.RequestID) {
				defer func() { _ = recover() }()
				bCtx, bCancel := context.WithTimeout(tabCtx, 3*time.Second)
				defer bCancel()
				var body []byte
				err := chromedp.Run(bCtx, chromedp.ActionFunc(func(c context.Context) error {
					var e2 error
					body, e2 = network.GetResponseBody(rid).Do(c)
					return e2
				}))
				if err != nil || len(body) == 0 {
					return
				}
				cVal, rVal := parseCreditsFromJSON(string(body))
				if cVal != nil || rVal != "" {
					netMu.Lock()
					if netCredits == nil && cVal != nil {
						netCredits = cVal
					}
					if netReset == "" && rVal != "" {
						netReset = rVal
					}
					netMu.Unlock()
				}
			}(e.RequestID)
		}
	})

	type probeOut struct {
		PopoverOpen bool   `json:"popoverOpen"`
		Credits     *int   `json:"credits"`
		ResetInfo   string `json:"resetInfo"`
		Email       string `json:"email"`
		PlanTier    string `json:"planTier"`
		Snippet     string `json:"snippet"`
	}

	readFeatureJS := fmt.Sprintf(`(() => {
		%s
		const bodyText = document.body ? document.body.innerText : '';
		const low = bodyText.toLowerCase();
		const popoverOpen =
			low.includes('kredit google flow') ||
			low.includes('google flow credits') ||
			low.includes('kelola langganan') ||
			low.includes('manage subscription') ||
			low.includes('logout dari semua akun') ||
			low.includes('sign out of all accounts');
		const r = extractCreditsAndReset(%q);
		let snippet = '';
		if (popoverOpen) {
			const idx = Math.max(low.indexOf('kredit'), low.indexOf('credit'), low.indexOf('kelola langganan'));
			if (idx >= 0) snippet = bodyText.slice(Math.max(0, idx - 30), idx + 150).replace(/\s+/g, ' ');
		}
		return {
			popoverOpen,
			credits: r.credits,
			resetInfo: r.resetInfo,
			email: r.email,
			planTier: r.planTier,
			snippet
		};
	})()`, parseCreditsAndResetJS, cfg.Selectors.CreditBadge)

	// Feature-driven retry loop (up to 3 attempts):
	// Always locate the actual Google Account Avatar feature (no size guessing!),
	// click it, and verify the Flow credits & reset popover actually opened!
	var out probeOut
	for attempt := 1; attempt <= 3; attempt++ {
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(readFeatureJS, &out))
		if out.PopoverOpen && out.Credits != nil && out.ResetInfo != "" {
			break
		}

		if !out.PopoverOpen {
			var targetInfo struct {
				Found bool    `json:"found"`
				Label string  `json:"label"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const selectors = [
					"a[aria-label*='Akun Google' i]",
					"button[aria-label*='Akun Google' i]",
					"a[aria-label*='Google Account' i]",
					"button[aria-label*='Google Account' i]",
					"a[href*='SignOutOptions' i]",
					"[role='button'][aria-label*='@']",
					"a[aria-label*='@']",
					"button[aria-label*='@']",
					"a:has(img[src*='googleusercontent.com'])",
					"button:has(img[src*='googleusercontent.com'])"
				];
				for (const sel of selectors) {
					try {
						const el = document.querySelector(sel);
						if (!el) continue;
						const r = el.getBoundingClientRect();
						if (r.width > 0 && r.height > 0) {
							return { found: true, label: sel, x: r.left + r.width / 2, y: r.top + r.height / 2 };
						}
					} catch {}
				}
				return { found: false, label: '', x: 0, y: 0 };
			})()`, &targetInfo))

			if !targetInfo.Found {
				bm.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[FLOW] Percobaan %d: tombol Akun Google belum muncul, menunggu...", attempt)})
				time.Sleep(1200 * time.Millisecond)
				continue
			}

			bm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("[FLOW] Membuka profil Akun Google (percobaan %d)...", attempt),
			})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(targetInfo.X, targetInfo.Y))
			if attempt >= 2 {
				// Fallback JS click on retry if mouse click was swallowed by an overlay
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const el = document.querySelector("a[aria-label*='Akun Google' i], a[aria-label*='Google Account' i], a[href*='SignOutOptions' i], button[aria-label*='Akun Google' i]");
					if (el) el.click();
				})()`, nil))
			}
		}

		// Poll up to 3s for credits + reset text to appear in popover
		for i := 0; i < 6; i++ {
			time.Sleep(500 * time.Millisecond)
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(readFeatureJS, &out))
			if out.Credits != nil && out.ResetInfo != "" {
				break
			}
			if out.Credits != nil && i >= 3 {
				break
			}
		}

		if out.Credits != nil {
			break
		}
	}

	// Merge any credits captured from network JSON API
	netMu.Lock()
	if out.Credits == nil && netCredits != nil {
		out.Credits = netCredits
	}
	if out.ResetInfo == "" && netReset != "" {
		out.ResetInfo = netReset
	}
	netMu.Unlock()

	// Close avatar popover cleanly
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))

	if out.Credits != nil {
		bm.emit("log", LogEntry{
			Level:   "success",
			Message: fmt.Sprintf("[FLOW] Kredit terbaca: %d kredit %s", *out.Credits, out.ResetInfo),
		})
	} else if out.Snippet != "" {
		bm.emit("log", LogEntry{
			Level:   "warn",
			Message: fmt.Sprintf("[FLOW] Popover terbuka tapi angka kredit belum terbaca: %s", out.Snippet),
		})
	} else {
		bm.emit("log", LogEntry{
			Level:   "warn",
			Message: "[FLOW] Popover profil belum terbaca — coba klik Sync sekali lagi.",
		})
	}

	return SessionCheckResult{
		DetectedCredits: out.Credits,
		CreditResetInfo: out.ResetInfo,
		DetectedEmail:   out.Email,
		PlanTier:        out.PlanTier,
	}, nil
}

// inspectTab inspects an already-attached chromedp tab context without opening/closing tabs.
func (bm *BrowserManager) inspectTab(tabCtx context.Context) (SessionCheckResult, error) {
	var currentURL string
	var inspect struct {
		HasSignIn bool   `json:"hasSignIn"`
		Credits   *int   `json:"credits"`
		ResetInfo string `json:"resetInfo"`
		Email     string `json:"email"`
		PlanTier  string `json:"planTier"`
		Ready     bool   `json:"ready"`
	}

	cfg := bm.store.GetFlowConfig()
	js := fmt.Sprintf(`(() => {
		%s
		const bodyText = document.body ? document.body.innerText : '';
		const lowBody = bodyText.toLowerCase();
		const signInLink = document.querySelector("a[href*='accounts.google.com'], button[aria-label*='Sign in' i], button[aria-label*='Masuk' i]");
		const allClickable = Array.from(document.querySelectorAll('button, a, [role="button"]'));
		const signInBtns = allClickable.some(el => {
			const t = (el.innerText || '').trim().toLowerCase();
			return t === 'sign in' || t === 'sign in with google' || t === 'masuk' || t === 'login';
		});
		const hasWorkspaceSignal =
			lowBody.includes('project baru') ||
			lowBody.includes('new project') ||
			lowBody.includes('proyek baru');
		const hasSignIn = Boolean(signInLink) || signInBtns;

		const parsed = extractCreditsAndReset(%q);
		const acctBtn = document.querySelector("a[aria-label*='Google Account' i], button[aria-label*='Google Account' i], a[aria-label*='Akun Google' i], button[aria-label*='Akun Google' i], img[alt*='@'], [aria-label*='@']");
		const hasAccountAvatar = Boolean(acctBtn) || Boolean(document.querySelector("img[src*='googleusercontent.com/a/']"));
		const ready = document.readyState === 'complete' && bodyText.trim().length > 10;
		const loggedInSignal = hasWorkspaceSignal || hasAccountAvatar || !hasSignIn;
		return { hasSignIn: !loggedInSignal, credits: parsed.credits, resetInfo: parsed.resetInfo, email: parsed.email, planTier: parsed.planTier, ready };
	})()`, parseCreditsAndResetJS, cfg.Selectors.CreditBadge)

	if err := chromedp.Run(tabCtx,
		chromedp.Location(&currentURL),
		chromedp.Evaluate(js, &inspect),
	); err != nil {
		return SessionCheckResult{}, err
	}

	if strings.Contains(currentURL, "accounts.google.com") {
		return SessionCheckResult{
			Status:   "needs_login",
			LoggedIn: false,
			URL:      currentURL,
			Message:  "Menunggu login Google...",
		}, nil
	}

	loggedIn := isFlowURL(currentURL) && inspect.Ready && !inspect.HasSignIn
	status := "needs_login"
	msg := "Belum login — silakan login terlebih dahulu."
	if loggedIn {
		status = "logged_in"
		msg = "Login aktif di Google Flow"
	}

	return SessionCheckResult{
		Status:          status,
		LoggedIn:        loggedIn,
		DetectedCredits: inspect.Credits,
		CreditResetInfo: inspect.ResetInfo,
		DetectedEmail:   inspect.Email,
		PlanTier:        inspect.PlanTier,
		URL:             currentURL,
		Message:         msg,
	}, nil
}

func (bm *BrowserManager) inspectRunningTabPassive(accountID string) (SessionCheckResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	tabCtx, cleanup, err := bm.connectContext(ctx, accountID, false)
	if err != nil {
		return SessionCheckResult{}, err
	}
	defer cleanup()
	return bm.inspectTab(tabCtx)
}

// CheckAccountSession starts/reuses the headless Flow browser in background, navigates to flow.google.com,
// waits for it to finish loading, reads real credits + reset date, and keeps it running in background if keepAlive=true.
func (bm *BrowserManager) CheckAccountSession(accountID string, keepAlive bool) (SessionCheckResult, error) {
	acc, ok := bm.store.GetAccountByID(accountID)
	if !ok {
		return SessionCheckResult{}, fmt.Errorf("akun tidak ditemukan")
	}

	wasRunning := IsCDPAlive(acc.DebugPort)
	if !wasRunning {
		if err := bm.startChromeProcess(acc, true); err != nil {
			return SessionCheckResult{}, err
		}
	}

	if !keepAlive && !wasRunning {
		defer bm.CloseChromeOnly(accountID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Always allowNavigate=true so freshly launched headless Chrome navigates cleanly to flow.google.com
	tabCtx, cleanup, err := bm.connectContext(ctx, accountID, true)
	if err != nil {
		return SessionCheckResult{}, err
	}
	defer cleanup()

	// Always refresh flow.google.com on Sync when Chrome was already open so Flow fetches the latest server credits!
	if wasRunning {
		cfg := bm.store.GetFlowConfig()
		flowURL := cfg.FlowURL
		if flowURL == "" {
			flowURL = "https://flow.google.com"
		}
		var curURL string
		_ = chromedp.Run(tabCtx, chromedp.Location(&curURL))
		if strings.Contains(curURL, "/project") || !isFlowURL(curURL) {
			_ = chromedp.Run(tabCtx, chromedp.Navigate(flowURL))
		} else {
			_ = chromedp.Run(tabCtx, chromedp.Reload())
		}
		time.Sleep(1500 * time.Millisecond)
	}

	// Wait up to 12 seconds for flow.google.com (or redirect to accounts.google.com) to finish rendering
	var res SessionCheckResult
	var lastErr error
	for i := 0; i < 12; i++ {
		res, lastErr = bm.inspectTab(tabCtx)
		if lastErr == nil && (res.LoggedIn || res.Status == "needs_login") {
			if strings.Contains(res.URL, "accounts.google.com") || res.LoggedIn {
				break
			}
		}
		time.Sleep(1000 * time.Millisecond)
	}
	if lastErr != nil {
		return SessionCheckResult{}, lastErr
	}

	// ALWAYS open the Google Flow profile popover on Sync so we pull the real-time server credit balance & reset date!
	if res.LoggedIn {
		if probed, errP := bm.probeCreditsAndResetOnTab(tabCtx); errP == nil {
			if probed.DetectedCredits != nil {
				res.DetectedCredits = probed.DetectedCredits
			}
			if probed.CreditResetInfo != "" {
				res.CreditResetInfo = probed.CreditResetInfo
			}
			if probed.DetectedEmail != "" {
				res.DetectedEmail = probed.DetectedEmail
			}
			if probed.PlanTier != "" {
				res.PlanTier = probed.PlanTier
			}
		}
	}

	_, _ = bm.store.UpdateAccount(accountID, func(a *Account) {
		a.Status = res.Status
		a.LastCheckedAt = time.Now().Format(time.RFC3339)
		if res.DetectedCredits != nil {
			a.Credits = *res.DetectedCredits
			a.CreditsSynced = true
		}
		if res.CreditResetInfo != "" {
			a.CreditResetInfo = res.CreditResetInfo
		}
		if res.DetectedEmail != "" {
			a.Email = res.DetectedEmail
			a.Name = res.DetectedEmail
		}
		if res.PlanTier != "" {
			a.PlanTier = res.PlanTier
		}
	})
	bm.emit("accounts", bm.store.GetAccounts())

	if res.LoggedIn {
		if res.DetectedCredits != nil {
			res.Message = fmt.Sprintf("Tersinkron: %d kredit", *res.DetectedCredits)
			if res.CreditResetInfo != "" {
				res.Message += " • " + res.CreditResetInfo
			}
		} else {
			res.Message = "Terhubung di background (kredit belum terbaca otomatis — cek Log)"
		}
	}
	return res, nil
}

// RefreshAccountCreditsLive reads the latest real credit balance & reset date directly from
// an account's currently open Flow Chrome tab (e.g. right after generating a video) without navigating away.
func (bm *BrowserManager) RefreshAccountCreditsLive(accountID string) (int, bool) {
	acc, ok := bm.store.GetAccountByID(accountID)
	if !ok || !IsCDPAlive(acc.DebugPort) {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()

	tabCtx, cleanup, err := bm.connectContext(ctx, accountID, false)
	if err != nil {
		return 0, false
	}
	defer cleanup()

	probed, err := bm.probeCreditsAndResetOnTab(tabCtx)
	if err != nil || probed.DetectedCredits == nil {
		return 0, false
	}

	_, _ = bm.store.UpdateAccount(accountID, func(a *Account) {
		a.Credits = *probed.DetectedCredits
		a.CreditsSynced = true
		a.LastCheckedAt = time.Now().Format(time.RFC3339)
		if probed.CreditResetInfo != "" {
			a.CreditResetInfo = probed.CreditResetInfo
		}
		if probed.DetectedEmail != "" {
			a.Email = probed.DetectedEmail
			a.Name = probed.DetectedEmail
		}
		if probed.PlanTier != "" {
			a.PlanTier = probed.PlanTier
		}
	})
	bm.emit("accounts", bm.store.GetAccounts())
	return *probed.DetectedCredits, true
}

// CloseChromeOnly gracefully closes Chrome via CDP Browser.close (flushing cookies!)
// with a process-kill fallback if still running.
func (bm *BrowserManager) CloseChromeOnly(accountID string) {
	if acc, ok := bm.store.GetAccountByID(accountID); ok && IsCDPAlive(acc.DebugPort) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		allocCtx, cancelAlloc := chromedp.NewRemoteAllocator(ctx, fmt.Sprintf("http://127.0.0.1:%d/", acc.DebugPort))
		browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)
		_ = chromedp.Run(browserCtx, cdpbrowser.Close())
		cancelBrowser()
		cancelAlloc()
		cancel()
		time.Sleep(500 * time.Millisecond)
	}

	bm.mu.Lock()
	cmd, ok := bm.processes[accountID]
	delete(bm.processes, accountID)
	delete(bm.headlessMode, accountID)
	bm.mu.Unlock()
	if ok && cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (bm *BrowserManager) CloseAccountBrowser(accountID string) {
	bm.mu.Lock()
	if cancel, exists := bm.watchers[accountID]; exists {
		cancel()
		delete(bm.watchers, accountID)
	}
	bm.mu.Unlock()
	bm.CloseChromeOnly(accountID)
}

func dirSizeBytes(path string) int64 {
	var total int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// CleanAccountCacheAndFlowCookies clears bloated Chrome cache folders on disk (freeing MB/GB across profiles)
// and, when clearFlowCookies is true, deletes ONLY cookies & site storage belonging to flow.google.com / labs.google
// while preserving main Google login cookies (accounts.google.com / .google.com) so the account stays signed in!
func (bm *BrowserManager) CleanAccountCacheAndFlowCookies(accountID string, clearFlowCookies bool) (int64, int, error) {
	acc, ok := bm.store.GetAccountByID(accountID)
	if !ok {
		return 0, 0, fmt.Errorf("akun tidak ditemukan")
	}

	deletedCookies := 0
	if clearFlowCookies {
		// Connect (launch headless briefly if needed) to delete ONLY Flow-domain cookies & site storage without logging out of Google!
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		wasAlive := IsCDPAlive(acc.DebugPort)
		if !wasAlive {
			_ = bm.startChromeProcess(acc, true)
		}
		if tabCtx, cleanup, err := bm.connectContext(ctx, accountID, false); err == nil {
			var cookies []*network.Cookie
			_ = chromedp.Run(tabCtx, chromedp.ActionFunc(func(c context.Context) error {
				var errGet error
				cookies, errGet = network.GetCookies().Do(c)
				return errGet
			}))
			for _, ck := range cookies {
				dom := strings.ToLower(ck.Domain)
				// Strictly target ONLY Flow/Labs subdomains — NEVER delete root ".google.com" or "accounts.google.com" auth cookies!
				if strings.Contains(dom, "flow.google") || strings.Contains(dom, "labs.google") {
					if errDel := chromedp.Run(tabCtx, network.DeleteCookies(ck.Name).WithDomain(ck.Domain).WithPath(ck.Path)); errDel == nil {
						deletedCookies++
					}
				}
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				try {
					if (location.hostname.includes('flow.google') || location.hostname.includes('labs.google')) {
						localStorage.clear();
						sessionStorage.clear();
						if (window.caches && caches.keys) {
							caches.keys().then(keys => keys.forEach(k => caches.delete(k))).catch(() => {});
						}
					}
				} catch {}
			})()`, nil))
			cleanup()
		}
		cancel()
	}

	// Ensure Chrome is completely closed before removing disk cache directories so Windows never hits file locks!
	bm.CloseAccountBrowser(accountID)
	time.Sleep(350 * time.Millisecond)

	cacheDirs := []string{
		filepath.Join(acc.ProfileDir, "Default", "Cache"),
		filepath.Join(acc.ProfileDir, "Default", "Code Cache"),
		filepath.Join(acc.ProfileDir, "Default", "GPUCache"),
		filepath.Join(acc.ProfileDir, "Default", "DawnGraphiteCache"),
		filepath.Join(acc.ProfileDir, "Default", "DawnWebGPUCache"),
		filepath.Join(acc.ProfileDir, "Default", "GrShaderCache"),
		filepath.Join(acc.ProfileDir, "Default", "ShaderCache"),
		filepath.Join(acc.ProfileDir, "Default", "Service Worker", "CacheStorage"),
		filepath.Join(acc.ProfileDir, "Default", "Service Worker", "ScriptCache"),
		filepath.Join(acc.ProfileDir, "ShaderCache"),
		filepath.Join(acc.ProfileDir, "GrShaderCache"),
		filepath.Join(acc.ProfileDir, "Crashpad", "reports"),
	}
	if clearFlowCookies {
		cacheDirs = append(cacheDirs,
			filepath.Join(acc.ProfileDir, "Default", "IndexedDB", "https_flow.google.com_0.indexeddb.leveldb"),
			filepath.Join(acc.ProfileDir, "Default", "IndexedDB", "https_labs.google_0.indexeddb.leveldb"),
		)
	}

	var freed int64
	for _, dir := range cacheDirs {
		if _, err := os.Stat(dir); err == nil {
			freed += dirSizeBytes(dir)
			_ = os.RemoveAll(dir)
		}
	}
	return freed, deletedCookies, nil
}
