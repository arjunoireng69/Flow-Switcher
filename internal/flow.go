package internal

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	cdppage "github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

var (
	ErrInsufficientCredits = errors.New("kredit Google Flow tidak cukup")
	ErrEmptyPrompt         = errors.New("prompt video masih kosong")
	ErrResumePendingVideo  = errors.New("video sudah diproses di Flow (lanjut unduh tanpa ulang agar hemat kredit)")
	ErrContentPolicy       = errors.New("ditolak filter kebijakan konten Google Flow")
	ErrUnusualActivity     = errors.New("akun dibatasi sementara oleh Flow (aktivitas tidak biasa)")
	invalidFileCharsRe     = regexp.MustCompile(`[\\/:*?"<>|\r\n\t]+`)
	multiSpaceRe           = regexp.MustCompile(`\s+`)

	outputNameMu        sync.Mutex
	reservedOutputPaths = map[string]bool{}
)

var (
	reRatio916     = regexp.MustCompile(`\b9\s*:\s*16\b`)
	reRatio169     = regexp.MustCompile(`\b16\s*:\s*9\b`)
	reVertWord     = regexp.MustCompile(`(?i)\b(vertical|portrait|potret)\b`)
	reHorizWord    = regexp.MustCompile(`(?i)\b(horizontal|landscape|widescreen|lanskap)\b`)
	reDurationWord = regexp.MustCompile(`(?i)\b(\d{1,2})\s*[- ]?(seconds?|sec|dtk|detik)\b`)
	reConflictRes  = regexp.MustCompile(`(?i)\b(4k|8k|uhd|ultra\s*hd|2160p|1080p|full\s*hd)\b`)
	reLeadingSeq   = regexp.MustCompile(`^(\d{1,4})[.\s_-]+`)
)

// isLowCreditWarningText detects Google Flow's dismissible "credits running low / hampir habis" info banner
// (accounts with ~50-60 credits still have plenty of credits to render and must NOT be treated as out-of-credits!).
func isLowCreditWarningText(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	return strings.Contains(low, "hampir habis") ||
		strings.Contains(low, "running low") ||
		strings.Contains(low, "almost out of credits") ||
		strings.Contains(low, "akan direset setiap bulan") ||
		strings.Contains(low, "reset every month") ||
		strings.Contains(low, "tambah poin ai") ||
		strings.Contains(low, "isi ulang untuk menambah")
}

// isCreditErrorText detects English or Indonesian Google Flow messages indicating insufficient credits / upgrade required.
func isCreditErrorText(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	if isLowCreditWarningText(low) &&
		!strings.Contains(low, "kredit tidak cukup") &&
		!strings.Contains(low, "not enough credits") &&
		!strings.Contains(low, "insufficient credits") &&
		!strings.Contains(low, "upgrade or get more credits to continue") {
		return false
	}
	for _, needle := range []string{
		"get more credits to continue",
		"more credits to continue",
		"upgrade or get more credits",
		"upgrade to continue",
		"don't have enough credits",
		"do not have enough credits",
		"not enough credits",
		"insufficient credits",
		"out of credits",
		"no credits left",
		"kredit tidak cukup",
		"kredit anda tidak cukup",
		"tidak memiliki cukup kredit",
		"kredit anda habis",
		"upgrade untuk melanjutkan",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// alignPromptWithCardSettings keeps prompt orientation & duration cues aligned with the card's active Flow settings.
func alignPromptWithCardSettings(prompt string, card Card) string {
	p := strings.TrimSpace(prompt)
	if p == "" {
		return p
	}
	if card.AspectRatio == "16:9" {
		p = reRatio916.ReplaceAllString(p, "16:9")
		p = reVertWord.ReplaceAllString(p, "horizontal landscape")
	} else if card.AspectRatio == "9:16" {
		p = reRatio169.ReplaceAllString(p, "9:16")
		p = reHorizWord.ReplaceAllString(p, "vertical portrait")
	}
	if card.Duration > 0 {
		p = reDurationWord.ReplaceAllStringFunc(p, func(m string) string {
			low := strings.ToLower(m)
			switch {
			case strings.Contains(low, "detik"):
				return fmt.Sprintf("%d detik", card.Duration)
			case strings.Contains(low, "dtk"):
				return fmt.Sprintf("%d dtk", card.Duration)
			case strings.Contains(low, "second"):
				if strings.Contains(m, "-") {
					return fmt.Sprintf("%d-second", card.Duration)
				}
				return fmt.Sprintf("%d seconds", card.Duration)
			default:
				return fmt.Sprintf("%d sec", card.Duration)
			}
		})
	}
	// Rewrite resolution keywords like "4K" / "8K" / "1080p" that cause Google Flow Agent to pause and ask
	// "Would you like to generate it at 720p instead?" instead of rendering immediately!
	p = reConflictRes.ReplaceAllString(p, "high-definition")
	return strings.Join(strings.Fields(p), " ")
}

func sanitizeVideoTitle(s string) string {
	s = invalidFileCharsRe.ReplaceAllString(strings.TrimSpace(s), " ")
	s = multiSpaceRe.ReplaceAllString(s, " ")
	s = strings.Trim(s, " .-_")
	if len(s) > 80 {
		s = strings.TrimSpace(s[:80])
	}
	return s
}

// sanitizeFlowNativeBase preserves Google Flow's native product filename format (e.g. "Owala_water_bottle_advertisement_f9dbf7df").
func sanitizeFlowNativeBase(fileName string) string {
	if strings.TrimSpace(fileName) == "" {
		return ""
	}
	base := strings.TrimSuffix(filepath.Base(fileName), filepath.Ext(fileName))
	base = invalidFileCharsRe.ReplaceAllString(strings.TrimSpace(base), "_")
	base = reLeadingSeq.ReplaceAllString(base, "")
	base = strings.Trim(base, " .-_")
	low := strings.ToLower(base)
	if low == "" || low == "video" || low == "download" || strings.HasPrefix(low, "untitled") {
		return ""
	}
	if len(base) > 90 {
		base = strings.TrimSpace(base[:90])
	}
	return base
}

// ScanMaxDownloadSeq finds the highest existing leading sequence number (e.g. "01. ...", "10. ...") in downloadDir.
func ScanMaxDownloadSeq(downloadDir string) int {
	if strings.TrimSpace(downloadDir) == "" {
		return 0
	}
	entries, err := os.ReadDir(downloadDir)
	if err != nil {
		return 0
	}
	maxSeq := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if m := reLeadingSeq.FindStringSubmatch(e.Name()); len(m) >= 2 {
			var n int
			if _, errS := fmt.Sscanf(m[1], "%d", &n); errS == nil && n > maxSeq {
				maxSeq = n
			}
		}
	}
	return maxSeq
}

// SeqExistsInDir returns true if a file starting with seq (e.g. "24. ...") already exists in downloadDir.
func SeqExistsInDir(downloadDir string, seq int) bool {
	if seq <= 0 || strings.TrimSpace(downloadDir) == "" {
		return false
	}
	entries, err := os.ReadDir(downloadDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if m := reLeadingSeq.FindStringSubmatch(e.Name()); len(m) >= 2 {
			var n int
			if _, errS := fmt.Sscanf(m[1], "%d", &n); errS == nil && n == seq {
				return true
			}
		}
	}
	return false
}

// ExtractProductNameFromFilename derives a clean product name from an uploaded image filename,
// returning "" for generic clipboard/screenshot names like paste_*.png, image.png, or Screenshot_*.png.
func ExtractProductNameFromFilename(fileName string) string {
	if strings.TrimSpace(fileName) == "" {
		return ""
	}
	base := strings.TrimSuffix(filepath.Base(fileName), filepath.Ext(fileName))
	base = strings.ReplaceAll(base, "_", " ")
	low := strings.ToLower(strings.TrimSpace(base))
	if low == "" ||
		strings.HasPrefix(low, "paste ") || strings.HasPrefix(low, "paste_") ||
		strings.HasPrefix(low, "pasted ") || strings.HasPrefix(low, "pasted_") ||
		strings.HasPrefix(low, "screenshot") || strings.HasPrefix(low, "img ") ||
		strings.HasPrefix(low, "card") || low == "image" || low == "photo" || low == "download" {
		return ""
	}
	return sanitizeVideoTitle(base)
}

// ReserveOutputFilenameWithNative atomically reserves an ordered filename matching Google Flow's
// product naming style: "01. Owala_water_bottle_advertisement_f9dbf7df.mp4", "02. ...", etc.
func ReserveOutputFilenameWithNative(downloadDir string, card Card, flowNativeName string) (string, string, func()) {
	outputNameMu.Lock()
	defer outputNameMu.Unlock()

	ext := strings.ToLower(filepath.Ext(flowNativeName))
	if ext != ".mp4" && ext != ".webm" {
		ext = ".mp4"
	}

	// Priority: 1) User-edited ProductName, 2) Google Flow's exact native downloaded filename (SS 1!),
	// 3) Uploaded product image filename, 4) Neutral fallback (never the prompt text).
	title := sanitizeVideoTitle(card.ProductName)
	if title == "" {
		title = sanitizeFlowNativeBase(flowNativeName)
	}
	if title == "" {
		title = ExtractProductNameFromFilename(card.ImageName)
	}
	if title == "" {
		title = fmt.Sprintf("Flow_Video_%d", card.Slot)
	}

	seq := card.OutputSeq
	if seq <= 0 {
		seq = card.Slot
	}
	if seq <= 0 {
		seq = 1
	}
	prefix := fmt.Sprintf("%02d. %s", seq, title)

	isTaken := func(full string) bool {
		key := strings.ToLower(filepath.Clean(full))
		if reservedOutputPaths[key] {
			return true
		}
		if downloadDir != "" {
			if _, err := os.Stat(full); err == nil {
				return true
			}
		}
		return false
	}

	candidate := prefix + ext
	fullPath := filepath.Join(downloadDir, candidate)
	if isTaken(fullPath) {
		for n := 2; n < 1000; n++ {
			alt := fmt.Sprintf("%s (%d)%s", prefix, n, ext)
			altPath := filepath.Join(downloadDir, alt)
			if !isTaken(altPath) {
				candidate = alt
				fullPath = altPath
				break
			}
		}
	}

	key := strings.ToLower(filepath.Clean(fullPath))
	reservedOutputPaths[key] = true
	release := func() {
		outputNameMu.Lock()
		delete(reservedOutputPaths, key)
		outputNameMu.Unlock()
	}
	return candidate, fullPath, release
}

func ReserveOutputFilename(downloadDir string, card Card) (string, string, func()) {
	return ReserveOutputFilenameWithNative(downloadDir, card, "")
}

// BuildOutputFilename creates a clean filename without leading 01/02 numbers
// so the user can rename files manually later. Avoids overwriting if the exact file already exists.
func BuildOutputFilename(downloadDir string, card Card) string {
	name, _, release := ReserveOutputFilename(downloadDir, card)
	release()
	return name
}

func createDemoVideoFile(targetPath string, card Card) error {
	ftyp := []byte{
		0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70,
		0x6d, 0x70, 0x34, 0x32, 0x00, 0x00, 0x00, 0x00,
		0x6d, 0x70, 0x34, 0x32, 0x69, 0x73, 0x6f, 0x6d,
	}
	meta, _ := json.Marshal(map[string]any{
		"demo":        true,
		"slot":        card.Slot,
		"model":       card.Model,
		"duration":    card.Duration,
		"aspectRatio": card.AspectRatio,
		"prompt":      card.Prompt,
		"generatedAt": time.Now().Format(time.RFC3339),
	})
	freeHeader := make([]byte, 8)
	binary.BigEndian.PutUint32(freeHeader[0:4], uint32(8+len(meta)))
	copy(freeHeader[4:8], []byte("free"))

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	buf := append(append(ftyp, freeHeader...), meta...)
	return os.WriteFile(targetPath, buf, 0o644)
}

type GenerationResult struct {
	FileName              string
	LocalPath             string
	IsDemo                bool
	ActualCreditsCost     int
	UsedFallbackNative720 bool
}

type ProgressFunc func(progress int, msg string)

type FlowAutomation struct {
	store *Store
	bm    *BrowserManager
	emit  EmitFunc

	projMu             sync.Mutex
	needFreshProject   map[string]bool   // accountID -> true when previous run errored/stalled so next run opens "+ Project baru"
	lastGoodProjectURL map[string]string // accountID -> last healthy /project/... URL to reuse directly without creating a new project
}

func NewFlowAutomation(store *Store, bm *BrowserManager, emit EmitFunc) *FlowAutomation {
	return &FlowAutomation{
		store:              store,
		bm:                 bm,
		emit:               emit,
		needFreshProject:   map[string]bool{},
		lastGoodProjectURL: map[string]string{},
	}
}

func (fa *FlowAutomation) markProjectHealthy(accID, projURL string) {
	fa.projMu.Lock()
	defer fa.projMu.Unlock()
	if fa.needFreshProject == nil {
		fa.needFreshProject = map[string]bool{}
	}
	if fa.lastGoodProjectURL == nil {
		fa.lastGoodProjectURL = map[string]string{}
	}
	delete(fa.needFreshProject, accID)
	if strings.Contains(projURL, "/project") {
		fa.lastGoodProjectURL[accID] = projURL
	}
}

func (fa *FlowAutomation) markNeedFreshProject(accID string) {
	fa.projMu.Lock()
	defer fa.projMu.Unlock()
	if fa.needFreshProject == nil {
		fa.needFreshProject = map[string]bool{}
	}
	if fa.lastGoodProjectURL == nil {
		fa.lastGoodProjectURL = map[string]string{}
	}
	fa.needFreshProject[accID] = true
	delete(fa.lastGoodProjectURL, accID)
}

func (fa *FlowAutomation) consumeNeedFreshProject(accID string) bool {
	fa.projMu.Lock()
	defer fa.projMu.Unlock()
	if fa.needFreshProject == nil {
		return false
	}
	v := fa.needFreshProject[accID]
	delete(fa.needFreshProject, accID)
	return v
}

func (fa *FlowAutomation) getLastGoodProject(accID string) string {
	fa.projMu.Lock()
	defer fa.projMu.Unlock()
	if fa.lastGoodProjectURL == nil {
		return ""
	}
	return fa.lastGoodProjectURL[accID]
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("dibatalkan oleh user")
	case <-t.C:
		return nil
	}
}

func (fa *FlowAutomation) RunDemoGeneration(ctx context.Context, card Card, acc Account, onProgress ProgressFunc) (GenerationResult, error) {
	steps := []struct {
		p    int
		msg  string
		wait time.Duration
	}{
		{14, fmt.Sprintf(`[DEMO] Membuka workspace Flow (%s)...`, acc.Name), 500 * time.Millisecond},
		{32, fmt.Sprintf(`[DEMO] Upload gambar referensi (%s)...`, card.ImageName), 650 * time.Millisecond},
		{50, fmt.Sprintf(`[DEMO] Set model %s • %ds • %s...`, card.Model, card.Duration, card.AspectRatio), 600 * time.Millisecond},
		{72, `[DEMO] Mengirim prompt & mulai render video...`, 850 * time.Millisecond},
		{90, `[DEMO] Merender frame & sinkronisasi audio...`, 850 * time.Millisecond},
		{98, `[DEMO] Finalisasi output video...`, 450 * time.Millisecond},
	}

	for _, st := range steps {
		onProgress(st.p, st.msg)
		if err := sleepCtx(ctx, st.wait); err != nil {
			return GenerationResult{}, err
		}
	}

	settings := fa.store.GetSettings()
	_ = os.MkdirAll(settings.DownloadDir, 0o755)
	fileName, localPath, releaseName := ReserveOutputFilename(settings.DownloadDir, card)
	defer releaseName()
	if err := createDemoVideoFile(localPath, card); err != nil {
		return GenerationResult{}, err
	}
	actualCost := card.CreditsCost
	usedFallback := false
	if card.Model == "omniflash-1.2" && card.DownloadUpscale && acc.PlanTier == "free" {
		actualCost = 30
		usedFallback = true
	}
	return GenerationResult{
		FileName:              fileName,
		LocalPath:             localPath,
		IsDemo:                true,
		ActualCreditsCost:     actualCost,
		UsedFallbackNative720: usedFallback,
	}, nil
}

// Helper JS snippet that understands comma-separated CSS selectors AND ":has-text('...')"
const smartDomHelperJS = `
function findBySmartSelector(selectorList) {
	if (!selectorList) return null;
	const parts = selectorList.split(',').map(s => s.trim()).filter(Boolean);
	for (const part of parts) {
		const m = part.match(/^(.*):has-text\(['"](.+?)['"]\)$/i);
		if (m) {
			const baseSel = m[1].trim() || '*';
			const needle = m[2].toLowerCase();
			const els = Array.from(document.querySelectorAll(baseSel));
			for (const el of els) {
				const rect = el.getBoundingClientRect();
				if (rect.width > 0 && rect.height > 0 && (el.innerText || '').toLowerCase().includes(needle)) {
					return el;
				}
			}
		} else {
			try {
				const els = Array.from(document.querySelectorAll(part));
				for (const el of els) {
					const rect = el.getBoundingClientRect();
					if (rect.width > 0 && rect.height > 0) return el;
				}
			} catch {}
		}
	}
	return null;
}
function clickByTextCandidates(list) {
	const els = Array.from(document.querySelectorAll('button, [role="option"], [role="menuitem"], [role="tab"], li, div'));
	for (const needle of list) {
		const low = needle.toLowerCase();
		for (const el of els) {
			const rect = el.getBoundingClientRect();
			const txt = (el.innerText || '').trim().toLowerCase();
			if (rect.width > 0 && rect.height > 0 && txt && txt.length < 60 && txt.includes(low)) {
				el.click();
				return needle;
			}
		}
	}
	return '';
}
`

func (fa *FlowAutomation) RunLiveGeneration(ctx context.Context, card Card, acc Account, onProgress ProgressFunc) (genRes GenerationResult, retErr error) {
	cfg := fa.store.GetFlowConfig()
	sel := cfg.Selectors
	settings := fa.store.GetSettings()

	onProgress(8, fmt.Sprintf(`Menghubungkan ke Chrome profil "%s"...`, acc.Name))
	tabCtx, cleanup, err := fa.bm.ConnectFlowContext(ctx, acc.ID)
	if err != nil {
		return GenerationResult{}, err
	}
	defer cleanup()

	var currentURL string
	// Track project health for this account:
	// - On SUCCESS -> remember this /project/... URL so the next video reuses the SAME composer box without opening "+ Project baru"!
	// - On ANY error/stall -> flag needFreshProject so the next run cleanly opens "+ Project baru"!
	defer func() {
		if retErr != nil {
			fa.markNeedFreshProject(acc.ID)
		} else if strings.Contains(currentURL, "/project") {
			fa.markProjectHealthy(acc.ID, currentURL)
		}
	}()
	if err := chromedp.Run(tabCtx, chromedp.Location(&currentURL)); err != nil {
		return GenerationResult{}, fmt.Errorf("gagal membaca tab Chrome: %w", err)
	}

	if strings.Contains(currentURL, "accounts.google.com") {
		_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) { a.Status = "needs_login" })
		fa.emit("accounts", fa.store.GetAccounts())
		return GenerationResult{}, fmt.Errorf(`Akun "%s" perlu login dulu di window Chrome. Login lalu klik Generate lagi.`, acc.Name)
	}

	// Check for CAPTCHA / human verification (never bypass — pause cleanly for user)
	var hasChallenge bool
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
		const t = (document.body ? document.body.innerText : '').toLowerCase();
		return t.includes('verify you are human') || t.includes('unusual traffic') || Boolean(document.querySelector('iframe[src*="recaptcha"], iframe[src*="challenge"]'));
	})()`, &hasChallenge))
	if hasChallenge {
		return GenerationResult{}, fmt.Errorf(`Google menampilkan verifikasi manual di Chrome "%s". Selesaikan di Chrome lalu coba lagi.`, acc.Name)
	}

	// RESUME CHECK (Zero Double-Spend!):
	// If this card previously submitted a render on THIS account's Flow project (e.g. timed out or download failed),
	// open that exact project URL FIRST to check whether the video is ALREADY finished or still rendering!
	if strings.TrimSpace(card.FlowProjectURL) != "" && (card.FlowProjectAccID == "" || card.FlowProjectAccID == acc.ID) {
		onProgress(14, "Mengecek video yang sudah diproses di project Flow sebelumnya...")
		fa.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf(`[RESUME] Membuka ulang project Flow Kartu #%d (%s) untuk cek video tanpa generate ulang...`, card.Slot, card.FlowProjectURL),
		})
		resumed, okResumed, resErr := fa.tryResumeExistingProject(ctx, tabCtx, card, acc, cfg, settings, onProgress)
		if okResumed {
			return resumed, resErr
		}
		// Old project had no video & no active render -> clear stale pointer and proceed cleanly to new generation
		_, _ = fa.store.UpdateCard(card.Slot, func(c *Card) {
			c.FlowProjectURL = ""
			c.FlowProjectAccID = ""
		})
		fa.emit("cards", fa.store.GetCards())
	}

	// Step 1: Reuse the current healthy /project/... tab directly (returning straight to "Apa yang ingin Anda buat?")
	// whenever the previous video succeeded! ONLY open "+ Project baru" if this is the first video on the account,
	// OR if the previous run errored/stalled, OR if the prompt composer box is missing.
	onProgress(16, "Menyiapkan kotak prompt Google Flow...")
	_ = chromedp.Run(tabCtx, chromedp.Location(&currentURL))

	needFresh := fa.consumeNeedFreshProject(acc.ID)
	var inProject bool
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`location.pathname.includes('/project')`, &inProject))

	if inProject && needFresh {
		// Previous run on this account errored or stalled -> go back to Flow Home and open a clean "+ Project baru"!
		fa.emit("log", LogEntry{Level: "info", Message: `[FLOW] Project sebelumnya sempat kendala/macet — kembali ke Home untuk buka "+ Project baru" bersih...`})
		flowHome := cfg.FlowURL
		if flowHome == "" {
			flowHome = "https://flow.google.com"
		}
		_ = chromedp.Run(tabCtx, chromedp.Navigate(flowHome))
		_ = sleepCtx(ctx, 1200*time.Millisecond)
		inProject = false
	} else if !inProject && !needFresh {
		// If this account already has a healthy project URL from a prior succeeded video, jump straight back into it!
		if savedProj := fa.getLastGoodProject(acc.ID); savedProj != "" {
			fa.emit("log", LogEntry{Level: "info", Message: `[FLOW] Kembali ke project aktif sebelumnya (tanpa buat Project baru)...`})
			_ = chromedp.Run(tabCtx, chromedp.Navigate(savedProj))
			fa.bm.waitFlowLoaded(tabCtx, 12*time.Second)
			_ = sleepCtx(ctx, 900*time.Millisecond)
			_ = chromedp.Run(tabCtx, chromedp.Location(&currentURL))
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`location.pathname.includes('/project')`, &inProject))
		}
	}

	if inProject {
		// Dismiss any leftover download menu/popover & verify the prompt composer is actually visible and ready!
		_ = chromedp.Run(tabCtx, chromedp.KeyEvent(kb.Escape))
		_ = sleepCtx(ctx, 200*time.Millisecond)
		var hasComposer bool
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Boolean(document.querySelector("textarea, [contenteditable='true'], [contenteditable='plaintext-only'], [data-slate-editor='true'], [role='textbox']"))`, &hasComposer))
		if !hasComposer {
			fa.emit("log", LogEntry{Level: "warn", Message: `[FLOW] Kotak prompt tidak ditemukan di project aktif — kembali ke Home untuk buka "+ Project baru"...`})
			flowHome := cfg.FlowURL
			if flowHome == "" {
				flowHome = "https://flow.google.com"
			}
			_ = chromedp.Run(tabCtx, chromedp.Navigate(flowHome))
			_ = sleepCtx(ctx, 1200*time.Millisecond)
			inProject = false
		}
	}

	if inProject {
		// Already inside a healthy project (e.g. Kartu #2 after Kartu #1 succeeded):
		// stay right here, clear ANY leftover attached image chip (aria-label OR text "close"/"×") so two products NEVER blend,
		// and jump straight to "Apa yang ingin Anda buat?"!
		fa.emit("log", LogEntry{Level: "info", Message: `[FLOW] Lanjut di project aktif — langsung kembali ke kotak "Apa yang ingin Anda buat?" (tanpa buka Project baru).`})
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const clearBtns = Array.from(document.querySelectorAll('button, [role="button"]')).filter(b => {
				const r = b.getBoundingClientRect();
				if (r.width <= 0 || r.height <= 0 || r.width > 56 || r.height > 56 || r.top < window.innerHeight * 0.55) return false;
				const lbl = (b.getAttribute('aria-label') || '').trim().toLowerCase();
				const txt = (b.innerText || '').trim().toLowerCase();
				return lbl.includes('hapus') || lbl.includes('remove') || lbl.includes('delete') || lbl.includes('tutup') || lbl.includes('close') ||
					txt === 'close' || txt === '×' || txt === 'x';
			});
			clearBtns.forEach(b => b.click());
		})()`, nil))
		_ = sleepCtx(ctx, 400*time.Millisecond)
	} else {
		// Wait up to 18s for Flow home page "M e m u a t ..." to completely finish before clicking "+ Project baru"
		fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Menunggu halaman utama Flow selesai memuat..."})
		fa.bm.waitFlowLoaded(tabCtx, 18*time.Second)

		// New Flow Home UI (SS 1 & SS 2):
		// Top has "Halo, ...! Anda ingin membuat apa?" + promo cards + tabs ("Alur cepat" | "Project" | "Academy"),
		// and the "+ Project baru" / "+ New project" card sits BELOW the fold inside the "Project" tab!
		// Always ensure the "Project" tab is active, scroll to "+ Project baru" via DOM (never hardcoded screen coordinates!),
		// then re-measure its viewport bounding rect AFTER scrolling before clicking.
		enteredProject := false
		for attempt := 1; attempt <= 4 && !enteredProject; attempt++ {
			// Step 1-0: Dismiss ALL Google Flow Home onboarding tours ("Skip" / "Lewati" on "Welcome to the new Flow homepage 1/3")
			// AND cookie/consent banners ("Setuju", "Tidak, terima kasih", "Got it", "Accept", etc.) in a quick loop!
			for dismissPass := 0; dismissPass < 3; dismissPass++ {
				var dismissedPopup string
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const btns = Array.from(document.querySelectorAll('button, [role="button"], a')).filter(b => {
						const r = b.getBoundingClientRect();
						return r.width > 20 && r.height > 16 && !b.disabled;
					});
					// Prioritize "Skip" / "Lewati" FIRST to immediately close the 1/3 Welcome tour, then cookie/consent buttons
					const exactTargets = ['skip', 'lewati', 'skip tour', 'lewati tur', 'setuju', 'saya setuju', 'agree', 'i agree', 'accept', 'accept all', 'got it', 'mengerti', 'oke', 'ok', 'tidak, terima kasih', 'no thanks', 'no, thanks'];
					for (const target of exactTargets) {
						const hit = btns.find(b => (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase() === target);
						if (hit) {
							hit.click();
							return (hit.innerText || '').trim();
						}
					}
					return '';
				})()`, &dismissedPopup))
				if dismissedPopup == "" {
					break
				}
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Menutup popup/tur halaman Home ("%s")...`, dismissedPopup)})
				_ = sleepCtx(ctx, 450*time.Millisecond)
			}

			// Step 1a: On the new Flow Home UI (SS 1 & SS 2), "Alur cepat" may be active by default,
			// so "+ Project baru" is NOT mounted until the "Project" / "Projects" tab is clicked!
			// Note: Material icon text (e.g. "grid_view Project" / "dashboard Project") may precede "Project" in innerText!
			var switchedTab string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const tabs = Array.from(document.querySelectorAll('button, [role="tab"], [role="button"], a')).filter(el => {
					const r = el.getBoundingClientRect();
					if (r.width < 40 || r.height < 18 || el.disabled) return false;
					const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					if (!t || t.length > 36 || t.includes('baru') || t.includes('new')) return false;
					return t === 'project' || t === 'projects' || t === 'proyek' ||
						/\bprojects?$/.test(t) || /\bproyek$/.test(t);
				});
				if (tabs.length === 0) return '';
				// Prefer the tightest tab chip matching "Project"
				tabs.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
				const tab = tabs[0];
				const active = tab.getAttribute('aria-selected') === 'true' ||
					tab.getAttribute('aria-pressed') === 'true' ||
					tab.getAttribute('data-state') === 'active';
				if (!active) {
					tab.scrollIntoView({ behavior: 'instant', block: 'center' });
					tab.click();
					return (tab.innerText || '').trim().replace(/\s+/g, ' ');
				}
				return '';
			})()`, &switchedTab))
			if switchedTab != "" {
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik tab "%s" di halaman utama Flow...`, switchedTab)})
				_ = sleepCtx(ctx, 700*time.Millisecond)
			}

			// Step 1b: Locate "+ Project baru" / "+ New project" anywhere in DOM (even below the fold!),
			// scroll it into the center of the viewport, and measure its exact on-screen coordinates.
			var projBtn struct {
				Found    bool    `json:"found"`
				Disabled bool    `json:"disabled"`
				Text     string  `json:"text"`
				X        float64 `json:"x"`
				Y        float64 `json:"y"`
			}
			findAndScrollProjBtnJS := fmt.Sprintf(`(() => {
				%s
				const needles = ['project baru', 'new project', 'proyek baru'];
				const isMatch = (el) => {
					const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					return t.length > 0 && t.length <= 50 && needles.some(n => t.includes(n));
				};
				// Search full DOM regardless of current scroll position (below-the-fold cards included!)
				let candidates = Array.from(document.querySelectorAll('button, a, [role="button"], div, span')).filter(node => {
					if (!isMatch(node)) return false;
					const r = node.getBoundingClientRect();
					return r.width > 40 && r.height > 18;
				});
				let el = null;
				if (candidates.length > 0) {
					// Prefer tightest clickable card/button matching "+ Project baru"
					candidates.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
					const pick = candidates[0];
					el = pick.closest('button, a, [role="button"]') || pick;
				}
				if (!el) {
					el = findBySmartSelector(%q);
				}
				if (!el) {
					// Scroll page/main container down in case the Project grid is lazy-rendered below the promo cards
					window.scrollBy(0, 600);
					const scrollers = Array.from(document.querySelectorAll('main, [role="main"], div')).filter(d => d.scrollHeight > d.clientHeight + 80 && d.clientHeight > 200);
					for (const sc of scrollers.slice(0, 4)) sc.scrollTop += 600;
					return { found: false, disabled: false, text: '', x: 0, y: 0 };
				}
				el.dataset.flowNewProjectBtn = '1';
				el.scrollIntoView({ behavior: 'instant', block: 'center', inline: 'center' });
				const r = el.getBoundingClientRect();
				const style = window.getComputedStyle(el);
				const disabled = Boolean(el.disabled) || el.getAttribute('aria-disabled') === 'true' || parseFloat(style.opacity || '1') < 0.4;
				return { found: true, disabled, text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 35), x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, smartDomHelperJS, sel.NewProjectButton)

			_ = chromedp.Run(tabCtx, chromedp.Evaluate(findAndScrollProjBtnJS, &projBtn))
			if projBtn.Found {
				// Re-measure right after scroll settles so CDP MouseClickXY hits the exact on-screen center!
				_ = sleepCtx(ctx, 250*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const el = document.querySelector('[data-flow-new-project-btn="1"]');
					if (!el) return { found: false, disabled: false, text: '', x: 0, y: 0 };
					const r = el.getBoundingClientRect();
					return { found: r.width > 0 && r.height > 0, disabled: Boolean(el.disabled) || el.getAttribute('aria-disabled') === 'true', text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 35), x: r.left + r.width / 2, y: r.top + r.height / 2 };
				})()`, &projBtn))
			}

			if !projBtn.Found || projBtn.Disabled {
				if attempt == 2 {
					// Emit concise diagnostic of visible buttons/tabs so we immediately know if Flow changed labels
					var homeDiag string
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('button, [role="tab"], [role="button"], a')).map(b => (b.innerText || '').trim().replace(/\s+/g, ' ')).filter(t => t && t.length < 32).slice(0, 14).join(' | ')`, &homeDiag))
					if homeDiag != "" {
						fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Diagnostik halaman Home: " + homeDiag})
					}
				}
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Menunggu tombol '+ Project baru' aktif (percobaan %d)...", attempt)})
				if err := sleepCtx(ctx, 2000*time.Millisecond); err != nil {
					return GenerationResult{}, err
				}
				continue
			}

			fa.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[FLOW] Klik "%s" (percobaan %d)...`, projBtn.Text, attempt),
			})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(projBtn.X, projBtn.Y))
			if attempt >= 2 {
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const el = document.querySelector('[data-flow-new-project-btn="1"]');
					if (el) el.click();
				})()`, nil))
			}

			// Wait up to 12s for URL to actually move into /project/ AND finish loading!
			deadline := time.Now().Add(12 * time.Second)
			for time.Now().Before(deadline) {
				if err := sleepCtx(ctx, 700*time.Millisecond); err != nil {
					return GenerationResult{}, err
				}
				var status struct {
					URL       string `json:"url"`
					InProj    bool   `json:"inProj"`
					Loading   bool   `json:"loading"`
					HasPrompt bool   `json:"hasPrompt"`
				}
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const compact = (document.body ? document.body.innerText : '').replace(/\s+/g, '').toLowerCase();
					const loading = compact.includes('memuat') || compact.includes('loading');
					const inProj = location.pathname.includes('/project');
					const hasPrompt = Boolean(document.querySelector("textarea, [contenteditable='true'], [data-slate-editor='true'], [role='textbox']"));
					return { url: location.href, inProj, loading, hasPrompt };
				})()`, &status))
				if status.InProj && !status.Loading && status.HasPrompt {
					currentURL = status.URL
					enteredProject = true
					break
				}
				if status.InProj && !status.Loading && time.Until(deadline) < 4*time.Second {
					currentURL = status.URL
					enteredProject = true
					break
				}
			}
		}

		if !enteredProject {
			_ = chromedp.Run(tabCtx, chromedp.Location(&currentURL))
			return GenerationResult{}, fmt.Errorf("Gagal masuk ke halaman Project baru (masih di %s). Coba klik Sync atau Generate lagi.", currentURL)
		}
		fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[FLOW] Berhasil masuk project: %s", currentURL)})
		if err := sleepCtx(ctx, 1000*time.Millisecond); err != nil {
			return GenerationResult{}, err
		}
	}

	// Dismiss Flow's "Kredit Google Flow Anda hampir habis / credits are running low" info banner (click its X)
	// so accounts with 50+ remaining credits proceed cleanly without visual clutter or false credit detection!
	fa.dismissLowCreditWarningBanner(ctx, tabCtx)

	// Helper JS to locate the Google Flow composer box ("Apa yang ingin Anda buat?" + "+" + "->")
	const pickMainComposerJS = `
	function findFlowComposerBox() {
		const isBad = (t) => t.includes('koleksi') || t.includes('avatar') || t.includes('moodboard') || t.includes('project baru') || t.includes('beberapa');
		const btns = Array.from(document.querySelectorAll('button, [role="button"]')).filter(b => {
			const r = b.getBoundingClientRect();
			return r.width > 0 && r.height > 0 && r.top > window.innerHeight * 0.35;
		});
		// Priority 1: exact Flow submit icon "arrow_forward" (never hijacked by sidebar "Buat koleksi"!)
		let arrowBtn = btns.find(b => {
			const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).toLowerCase();
			return !isBad(t) && t.includes('arrow_forward');
		});
		// Priority 2: explicit send/generate button
		if (!arrowBtn) {
			arrowBtn = btns.find(b => {
				const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).trim().toLowerCase();
				return !isBad(t) && (t.includes('kirim') || t.includes('send') || t.includes('generate') || t === 'buat');
			});
		}
		if (arrowBtn) {
			let box = arrowBtn.parentElement;
			for (let i = 0; i < 8 && box; i++) {
				const r = box.getBoundingClientRect();
				const hasEditable = Boolean(box.querySelector("textarea, [contenteditable='true'], [contenteditable='plaintext-only'], [data-slate-editor='true'], [role='textbox']"));
				if (hasEditable && r.width > 180 && r.height < window.innerHeight * 0.85) return box;
				box = box.parentElement;
			}
		}
		for (const el of Array.from(document.querySelectorAll('div, form'))) {
			const t = (el.innerText || '').toLowerCase();
			const r = el.getBoundingClientRect();
			if (r.top > window.innerHeight * 0.35 && r.height < window.innerHeight * 0.8 && r.width > 180 && (t.includes('apa yang ingin') || t.includes('what do you want'))) {
				if (el.querySelector("textarea, [contenteditable='true'], [contenteditable='plaintext-only'], [data-slate-editor='true'], [role='textbox']")) return el;
			}
		}
		return null;
	}
	function findMainPromptInput(selectorList) {
		const box = findFlowComposerBox();
		if (box) {
			const ed = box.querySelector("textarea, [contenteditable='true'], [contenteditable='plaintext-only'], [data-slate-editor='true'], [role='textbox']");
			if (ed) return ed;
		}
		const isSearch = (el) => {
			const meta = ((el.getAttribute('type') || '') + ' ' + (el.getAttribute('aria-label') || '') + ' ' + (el.getAttribute('placeholder') || '')).toLowerCase();
			return meta.includes('search') || meta.includes('cari');
		};
		const candidates = Array.from(document.querySelectorAll("textarea, [contenteditable='true'], [contenteditable='plaintext-only'], [data-slate-editor='true'], [role='textbox']"))
			.filter(el => {
				if (isSearch(el)) return false;
				const r = el.getBoundingClientRect();
				return r.width > 60 && r.height > 14 && r.top > window.innerHeight * 0.4;
			});
		if (candidates.length > 0) {
			candidates.sort((a, b) => b.getBoundingClientRect().top - a.getBoundingClientRect().top);
			return candidates[0];
		}
		return findBySmartSelector(selectorList);
	}
	`

	// Prepare model matching list from active preset:
	preset := PresetByID(card.Model)
	var modelMatches []string
	modelMatches = append(modelMatches, preset.FlowTextMatch...)
	if card.Model == "omniflash-1.1" {
		modelMatches = append(modelMatches, "Omni 1.2 Flash", "Omni Flash 1.2")
	}
	modelJSON, _ := json.Marshal(modelMatches)

	renderRes := card.RenderResolution
	if renderRes == "" {
		renderRes = preset.RenderResolution
	}
	if renderRes == "" || strings.EqualFold(renderRes, "1080p") || strings.EqualFold(renderRes, "4k") {
		renderRes = "360p"
	}
	effectiveUpscale := card.DownloadUpscale
	if !effectiveUpscale && strings.EqualFold(renderRes, "360p") && strings.EqualFold(card.Resolution, "720p") {
		effectiveUpscale = true
	}
	effectiveCreditsCost := card.CreditsCost
	if effectiveCreditsCost <= 0 {
		effectiveCreditsCost = preset.DefaultCredits
	}
	usedFallbackNative720 := false

	// If this account is ALREADY known to be Non-Pro ("free") and user chose the 10-credit 360p->720p Omni 1.2 preset:
	// Non-Pro accounts cannot use 360p+upscale (10 cr) -> automatically fall back to Omni 1.2 Flash 720p Native (30 cr)!
	if card.Model == "omniflash-1.2" && strings.EqualFold(renderRes, "360p") && acc.PlanTier == "free" {
		if acc.CreditsSynced && acc.Credits < 30 {
			return GenerationResult{}, fmt.Errorf(`%w: akun Non-Pro "%s" butuh 30 kredit untuk Omni 1.2 Flash 720p (sisa %d kredit)`, ErrInsufficientCredits, acc.Name, acc.Credits)
		}
		renderRes = "720p"
		effectiveUpscale = false
		effectiveCreditsCost = 30
		usedFallbackNative720 = true
		fa.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf(`[FLOW] Akun "%s" Non-Pro → otomatis pakai Omni 1.2 Flash 720p Native (30 kredit) & download 720p Ukuran asli.`, acc.Name),
		})
	}
	sourceMode := card.SourceMode
	if sourceMode == "" {
		sourceMode = preset.FlowSourceMode
	}
	if sourceMode == "" {
		sourceMode = "Bahan"
	}
	sourceTokens := []string{sourceMode}
	if strings.EqualFold(sourceMode, "Bahan") {
		sourceTokens = append(sourceTokens, "Ingredients")
	} else if strings.EqualFold(sourceMode, "Frame") {
		sourceTokens = append(sourceTokens, "Frames")
	}
	sourceTokensJSON, _ := json.Marshal(sourceTokens)

	// Auto-convert Mode B (Agent panel "Sesi tanpa judul" / bottom Agent toggle) -> Mode A (Direct Bottom Composer):
	// 1) If right-side Agent panel ("Sesi tanpa judul" / "Untitled session") is open, click its rightmost collapse icon [|>]
	// 2) If bottom composer is in Agent mode ("Jelaskan tujuan Anda" / "Describe your goal" / active sparkle toggle [role="switch"]),
	//    click the sparkle toggle to turn Agent Mode OFF -> unlocks direct Mode A ("Video · 360p · 10 dtk · x1" = 10 credits, rock-solid!).
	var collapseAgentBtn struct {
		Found bool    `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
		const headers = Array.from(document.querySelectorAll('div, header')).filter(el => {
			const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
			const r = el.getBoundingClientRect();
			return (t.includes('sesi tanpa judul') || t.includes('untitled session')) &&
				t.length < 90 && r.height > 24 && r.height < 95 && r.top < 170 && r.left > window.innerWidth * 0.45;
		});
		if (headers.length === 0) return { found: false, x: 0, y: 0 };
		headers.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
		let headerEl = headers[0];
		for (let i = 0; i < 3 && headerEl; i++) {
			if (headerEl.querySelectorAll('button, [role="button"]').length >= 2) break;
			headerEl = headerEl.parentElement;
		}
		if (!headerEl) return { found: false, x: 0, y: 0 };
		const btns = Array.from(headerEl.querySelectorAll('button, [role="button"]')).filter(b => b.getBoundingClientRect().width > 0);
		if (btns.length < 2) return { found: false, x: 0, y: 0 };
		// Rightmost button on the "Sesi tanpa judul" header is always the collapse/dock-right [|>] button!
		btns.sort((a, b) => a.getBoundingClientRect().left - b.getBoundingClientRect().left);
		const dockBtn = btns[btns.length - 1];
		const r = dockBtn.getBoundingClientRect();
		return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
	})()`, &collapseAgentBtn))
	if collapseAgentBtn.Found {
		fa.emit("log", LogEntry{Level: "info", Message: `[FLOW] Menutup panel Agen ("Sesi tanpa judul") untuk beralih ke Mode A (stabil)...`})
		_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(collapseAgentBtn.X, collapseAgentBtn.Y))
		_ = sleepCtx(ctx, 550*time.Millisecond)
	}

	// Step 0B: If bottom composer is in Agent mode ("Gunakan panel samping" / "Use side panel" / "Jelaskan tujuan Anda" / active [role="switch"]),
	// locate the Agent Mode toggle switch [ ⚪ ✦ ] immediately to the left of the bottom-right submit arrow (→) and click it OFF!
	for toggleTry := 0; toggleTry < 2; toggleTry++ {
		var agentToggleBtn struct {
			Found  bool    `json:"found"`
			Reason string  `json:"reason"`
			X      float64 `json:"x"`
			Y      float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const bodyLow = (document.body ? document.body.innerText : '').toLowerCase();
			const hasPlaceholder = Boolean(document.querySelector('[placeholder*="tujuan" i], [placeholder*="goal" i], [data-placeholder*="tujuan" i], [data-placeholder*="goal" i]'));
			const inBottomAgentMode = hasPlaceholder ||
				bodyLow.includes('jelaskan tujuan anda') ||
				bodyLow.includes('describe your goal') ||
				bodyLow.includes('gunakan panel samping') ||
				bodyLow.includes('use side panel');

			// 1) Explicit ARIA/Radix switch or pressed sparkle toggle in the bottom composer
			const switches = Array.from(document.querySelectorAll('button[role="switch"], [role="switch"], input[type="checkbox"], label, button[aria-pressed="true"], button[data-state="checked"], button[data-state="on"]')).filter(el => {
				const r = el.getBoundingClientRect();
				if (r.width < 24 || r.width > 120 || r.height < 16 || r.height > 64) return false;
				if (r.top < window.innerHeight * 0.65 || r.left < window.innerWidth * 0.40) return false;
				const checked = el.getAttribute('aria-checked') === 'true' ||
					el.getAttribute('data-state') === 'checked' ||
					el.getAttribute('aria-pressed') === 'true' ||
					(el.tagName === 'INPUT' && el.checked);
				if (checked) return true;
				if (inBottomAgentMode && (el.getAttribute('role') === 'switch' || el.tagName === 'LABEL' || el.tagName === 'INPUT')) return true;
				return false;
			});
			if (switches.length > 0) {
				switches.sort((a, b) => b.getBoundingClientRect().right - a.getBoundingClientRect().right);
				const sw = switches[0];
				const r = sw.getBoundingClientRect();
				return { found: true, reason: 'switch:' + sw.tagName, x: r.left + r.width / 2, y: r.top + r.height / 2 };
			}
			if (!inBottomAgentMode) return { found: false, reason: '', x: 0, y: 0 };

			// 2) Geometry-invariant fallback: find the bottom-right submit arrow (→ / arrow_forward) and pick the clickable toggle
			//    IMMEDIATELY to its left on the same horizontal row ([ ⚙ ] [ ⚪ ✦ ] [ → ])!
			const allClickables = Array.from(document.querySelectorAll('button, [role="button"], [role="switch"], label, input[type="checkbox"], div[tabindex]')).filter(el => {
				const r = el.getBoundingClientRect();
				return r.width >= 20 && r.width <= 120 && r.height >= 20 && r.height <= 64 &&
					r.top >= window.innerHeight * 0.72 && r.left >= window.innerWidth * 0.45;
			});
			const arrowEl = allClickables.find(el => {
				const t = ((el.innerText || '') + ' ' + (el.getAttribute('aria-label') || '')).toLowerCase();
				return t.includes('arrow_forward') || t.includes('mulai pembuatan') || t.includes('send') || t.includes('kirim') || t.includes('submit');
			}) || (allClickables.length > 0 ? allClickables.slice().sort((a, b) => b.getBoundingClientRect().right - a.getBoundingClientRect().right)[0] : null);

			if (arrowEl) {
				const ar = arrowEl.getBoundingClientRect();
				const arCy = ar.top + ar.height / 2;
				const leftNeighbors = allClickables.filter(el => {
					if (el === arrowEl) return false;
					const r = el.getBoundingClientRect();
					const cy = r.top + r.height / 2;
					return Math.abs(cy - arCy) <= 18 && r.right <= ar.left + 4 && r.right >= ar.left - 45;
				});
				if (leftNeighbors.length > 0) {
					leftNeighbors.sort((a, b) => b.getBoundingClientRect().right - a.getBoundingClientRect().right);
					const pick = leftNeighbors[0];
					const r = pick.getBoundingClientRect();
					return { found: true, reason: 'left_of_arrow:' + pick.tagName, x: r.left + r.width / 2, y: r.top + r.height / 2 };
				}
			}
			return { found: false, reason: '', x: 0, y: 0 };
		})()`, &agentToggleBtn))
		if !agentToggleBtn.Found {
			break
		}
		fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Mematikan toggle Mode Agen (✦ → OFF, %s @ %.0f,%.0f) agar langsung pakai Mode A...`, agentToggleBtn.Reason, agentToggleBtn.X, agentToggleBtn.Y)})
		_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(agentToggleBtn.X, agentToggleBtn.Y))
		_ = sleepCtx(ctx, 650*time.Millisecond)
	}

	// Detect which Flow UI mode is active:
	// Mode A: Direct Bottom Composer Bar ("Video · 360p · 10 dtk · x1" / SS 1)
	// Mode B: Right-side Agent Panel ("Sesi tanpa judul" with gear icon -> "Setelan agen" -> "Default video")
	var settingsPill struct {
		Found bool    `json:"found"`
		Text  string  `json:"text"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
		%s
		%s
		const box = findFlowComposerBox() || document;
		const btns = Array.from(box.querySelectorAll('button, [role="button"]')).filter(b => {
			const r = b.getBoundingClientRect();
			return r.width > 50 && r.height > 18;
		});
		const pill = btns.find(b => {
			const t = (b.innerText || '').toLowerCase();
			return t.includes('nano banana') || t.includes('imagen') || t.includes('omni') || t.includes('veo') ||
				t.includes('crop_16_9') || t.includes('crop_9_16') || t.includes('crop_square') ||
				((t.includes('video') || t.includes('gambar') || t.includes('image')) &&
					(t.includes('dtk') || t.includes('sec') || t.includes('720p') || t.includes('360p') || t.includes('x1') || t.includes('x2')));
		});
		if (!pill) return { found: false, text: '', x: 0, y: 0 };
		const r = pill.getBoundingClientRect();
		return { found: true, text: (pill.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 45), x: r.left + r.width / 2, y: r.top + r.height / 2 };
	})()`, smartDomHelperJS, pickMainComposerJS), &settingsPill))

	if settingsPill.Found {
		// Record Mode A (direct bottom composer) on this account so QueueManager automatically prioritizes stable Mode A accounts first!
		if acc.UIMode != "mode_a" {
			_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) { a.UIMode = "mode_a" })
			fa.emit("accounts", fa.store.GetAccounts())
		}
		// Fast-path when reusing a healthy project: if the composer pill ALREADY matches Video + renderRes + Duration + Ratio + x1,
		// skip reopening the settings popover and jump STRAIGHT to image upload & "Apa yang ingin Anda buat?"!
		lowPill := strings.ToLower(settingsPill.Text)
		wantRatioIcon := "crop_9_16"
		if card.AspectRatio == "16:9" {
			wantRatioIcon = "crop_16_9"
		}
		durMatch := strings.Contains(lowPill, fmt.Sprintf("%d dtk", card.Duration)) ||
			strings.Contains(lowPill, fmt.Sprintf("%ds", card.Duration)) ||
			strings.Contains(lowPill, fmt.Sprintf("%d sec", card.Duration))
		pillAlreadyExact := inProject &&
			strings.Contains(lowPill, "video") &&
			!strings.Contains(lowPill, "nano banana") &&
			!strings.Contains(lowPill, "imagen") &&
			strings.Contains(lowPill, strings.ToLower(renderRes)) &&
			durMatch &&
			strings.Contains(lowPill, "x1") &&
			(strings.Contains(lowPill, wantRatioIcon) || strings.Contains(lowPill, strings.ToLower(card.AspectRatio)))

		if pillAlreadyExact {
			fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Setelan composer sudah sesuai ("%s") — langsung ke upload & kotak prompt!`, settingsPill.Text)})
		} else {
		// --- MODE A: Direct Bottom Composer Settings Popover (SS 1) ---
		// Exact workflow: Video -> Bahan -> 9:16 -> Model (Omni 1.2 Flash) -> 360p -> Durasi (10 Dtk slider/pill) -> x1
		onProgress(22, fmt.Sprintf("Mengatur Flow: Video • %s • %s • %s • %ddtk • x1...", sourceMode, card.AspectRatio, renderRes, card.Duration))
		fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Membuka setelan composer ("%s")...`, settingsPill.Text)})
		// Helper: open or re-open the Mode A composer settings popover using fresh pill coordinates + DOM click fallback
		openModeAPopover := func() {
			var freshPill struct {
				Found bool    `json:"found"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				%s
				const box = findFlowComposerBox() || document;
				const pill = Array.from(box.querySelectorAll('button, [role="button"]')).find(b => {
					const r = b.getBoundingClientRect();
					if (r.width <= 40 || r.height <= 16) return false;
					const t = (b.innerText || '').toLowerCase();
					return t.includes('nano banana') || t.includes('imagen') || t.includes('omni') || t.includes('veo') ||
						t.includes('crop_16_9') || t.includes('crop_9_16') || t.includes('crop_square') ||
						((t.includes('video') || t.includes('gambar') || t.includes('image')) &&
							(t.includes('dtk') || t.includes('sec') || t.includes('720p') || t.includes('360p') || t.includes('x1') || t.includes('x2')));
				});
				if (!pill) return { found: false, x: 0, y: 0 };
				const r = pill.getBoundingClientRect();
				return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, smartDomHelperJS, pickMainComposerJS), &freshPill))
			if freshPill.Found {
				settingsPill.X, settingsPill.Y = freshPill.X, freshPill.Y
			}
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(settingsPill.X, settingsPill.Y))
			_ = sleepCtx(ctx, 550*time.Millisecond)
		}

		openModeAPopover()

		durTokens := []string{fmt.Sprintf("%d dtk", card.Duration), fmt.Sprintf("%ds", card.Duration), fmt.Sprintf("%d sec", card.Duration)}
		durTokensJSON, _ := json.Marshal(durTokens)

		// Helper: strictly scope all Mode A popover lookups to the ACTUAL open settings popover by DOM semantics
		// (NEVER hardcoded screen widths/x-offsets so it works at ANY window size or DPI!).
		const modeAPopoverScopeJS = `
			const getPopoverButtons = () => {
				const isSettingsOverlay = (el) => {
					const r = el.getBoundingClientRect();
					if (r.width < 120 || r.height < 60) return false;
					if (el.closest('nav, aside')) return false;
					const t = (el.innerText || '').toLowerCase();
					const score =
						(t.includes('video') ? 1 : 0) +
						((t.includes('gambar') || t.includes('image')) ? 1 : 0) +
						((t.includes('bahan') || t.includes('ingredients') || t.includes('frame')) ? 1 : 0) +
						((t.includes('9:16') || t.includes('16:9')) ? 1 : 0) +
						((t.includes('360p') || t.includes('720p')) ? 1 : 0) +
						((t.includes('omni') || t.includes('veo') || t.includes('nano banana')) ? 1 : 0) +
						((t.includes('durasi') || t.includes('duration') || t.includes('kredit') || t.includes('credit')) ? 1 : 0);
					return score >= 2;
				};
				const overlays = Array.from(document.querySelectorAll('[data-radix-popper-content-wrapper], [data-radix-menu-content], [role="dialog"], [role="menu"], .cdk-overlay-pane'))
					.filter(isSettingsOverlay);
				const scope = overlays.length > 0 ? overlays[overlays.length - 1] : document;
				return Array.from(scope.querySelectorAll('button, [role="tab"], [role="radio"], [role="option"], [role="combobox"], [role="button"]')).filter(el => {
					if (el.closest('nav, aside, header')) return false;
					const r = el.getBoundingClientRect();
					return r.width > 20 && r.height > 16 && r.top > 10 && r.bottom < window.innerHeight - 5 && !el.disabled && el.getAttribute('aria-disabled') !== 'true';
				});
			};
		`

		// Step A1: Switch from Gambar (Nano Banana) -> Video FIRST inside the open popover (NEVER the left sidebar!),
		// using REAL CDP MouseClickXY so Radix/Material tab switches stick reliably!
		var videoTabClicked string
		clickPopoverVideoTab := func() bool {
			var vidTarget struct {
				Found    bool    `json:"found"`
				Selected bool    `json:"selected"`
				X        float64 `json:"x"`
				Y        float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				const isSelected = (el) =>
					el.getAttribute('aria-selected') === 'true' ||
					el.getAttribute('aria-pressed') === 'true' ||
					el.getAttribute('aria-checked') === 'true' ||
					el.getAttribute('data-state') === 'active' ||
					el.getAttribute('data-state') === 'on';
				const btns = getPopoverButtons();
				const vid = btns.find(b => (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase() === 'video')
					|| btns.find(b => {
						const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						return t.length < 28 && /\bvideo\b/.test(t) && !t.includes('default') && !t.includes('dtk') && !t.includes('nano banana');
					});
				if (!vid) return { found: false, selected: false, x: 0, y: 0 };
				const r = vid.getBoundingClientRect();
				return { found: true, selected: isSelected(vid), x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, modeAPopoverScopeJS), &vidTarget))
			if !vidTarget.Found {
				return false
			}
			if !vidTarget.Selected {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(vidTarget.X, vidTarget.Y))
				_ = sleepCtx(ctx, 450*time.Millisecond)
			}
			videoTabClicked = "Video"
			return true
		}
		if !clickPopoverVideoTab() {
			// Popover might not have opened on first click (e.g. layout shifted after closing banner); re-click pill & retry!
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				%s
				const box = findFlowComposerBox() || document;
				const pill = Array.from(box.querySelectorAll('button, [role="button"]')).find(b => {
					const t = (b.innerText || '').toLowerCase();
					return t.includes('nano banana') || t.includes('imagen') || t.includes('omni') || t.includes('veo') || t.includes('crop_');
				});
				if (pill) {
					pill.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, cancelable: true }));
					pill.click();
				}
			})()`, smartDomHelperJS, pickMainComposerJS), nil))
			_ = sleepCtx(ctx, 500*time.Millisecond)
			_ = clickPopoverVideoTab()
		}

		// Step A2: Click Bahan (Ingredients) and Aspect Ratio (9:16) BEFORE model dropdown
		var preModelSummary string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			const isSelected = (el) =>
				el.getAttribute('aria-selected') === 'true' ||
				el.getAttribute('aria-pressed') === 'true' ||
				el.getAttribute('aria-checked') === 'true' ||
				el.getAttribute('data-state') === 'active' ||
				el.getAttribute('data-state') === 'on';
			const clickOption = (needles) => {
				const btns = getPopoverButtons();
				for (const n of needles) {
					const low = n.toLowerCase();
					const hit = btns.find(b => (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase() === low)
						|| btns.find(b => {
							const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
							return t.length > 0 && t.length < 32 && t.includes(low) && !t.includes('kredit') && !t.includes('credit');
						});
					if (hit) {
						if (!isSelected(hit)) hit.click();
						return n;
					}
				}
				return '';
			};
			const picked = [];
			picked.push(clickOption(%s));
			picked.push(clickOption([%q]));
			return picked.filter(Boolean).join(' | ');
		})()`, modeAPopoverScopeJS, string(sourceTokensJSON), card.AspectRatio), &preModelSummary))
		_ = sleepCtx(ctx, 300*time.Millisecond)

		// Step A3: Select Model inside the Video settings dropdown (e.g. Omni 1.2 Flash or Veo 3.1 - Lite)
		var pickedModel string
		var modelDropdown struct {
			Found bool    `json:"found"`
			Label string  `json:"label"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			const btns = getPopoverButtons().filter(el => {
				const r = el.getBoundingClientRect();
				const t = (el.innerText || '').toLowerCase();
				return r.width > 120 && r.height > 20 && (t.includes('omni') || t.includes('veo'));
			});
			if (btns.length === 0) return { found: false, label: '', x: 0, y: 0 };
			const r = btns[0].getBoundingClientRect();
			return { found: true, label: (btns[0].innerText || '').trim().replace(/\s+/g, ' ').slice(0, 40), x: r.left + r.width / 2, y: r.top + r.height / 2 };
		})()`, modeAPopoverScopeJS), &modelDropdown))

		if modelDropdown.Found {
			alreadyMatchedModel := false
			lowCurModel := strings.ToLower(modelDropdown.Label)
			for _, m := range modelMatches {
				if strings.Contains(lowCurModel, strings.ToLower(m)) {
					alreadyMatchedModel = true
					pickedModel = modelDropdown.Label
					break
				}
			}
			if !alreadyMatchedModel {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(modelDropdown.X, modelDropdown.Y))
				_ = sleepCtx(ctx, 450*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
					const cands = %s.map(s => s.toLowerCase());
					const opts = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], li, button')).filter(el => {
						const r = el.getBoundingClientRect();
						return r.width > 80 && r.height > 18 && !el.disabled && el.getAttribute('aria-disabled') !== 'true';
					});
					for (const c of cands) {
						const hit = opts.find(el => (el.innerText || '').trim().toLowerCase().includes(c));
						if (hit) { hit.click(); return (hit.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 35); }
					}
					return '';
				})()`, string(modelJSON)), &pickedModel))
				_ = sleepCtx(ctx, 400*time.Millisecond)
			}
		}

		// Step A4: AFTER model is chosen, strictly enforce Bahan, Aspect Ratio (9:16 or 16:9), Render Resolution (360p = 10 cr),
		// Duration (pill or slider), and Output (x1) using REAL CDP MouseClickXY so Radix/Material toggles ALWAYS stick!
		ratioNeedles := []string{card.AspectRatio}
		if card.AspectRatio == "9:16" {
			ratioNeedles = append(ratioNeedles, "crop_9_16", "portrait", "potret")
		} else {
			ratioNeedles = append(ratioNeedles, "crop_16_9", "landscape", "lanskap")
		}
		ratioNeedlesJSON, _ := json.Marshal(ratioNeedles)

		type popoverTarget struct {
			Found    bool    `json:"found"`
			Selected bool    `json:"selected"`
			X        float64 `json:"x"`
			Y        float64 `json:"y"`
		}
		var postTargets struct {
			Source       popoverTarget `json:"source"`
			Ratio        popoverTarget `json:"ratio"`
			Res          popoverTarget `json:"res"`
			Res720       popoverTarget `json:"res720"`
			Out          popoverTarget `json:"out"`
			Dur          string        `json:"dur"`
			CreditNotice string        `json:"creditNotice"`
			SliderFound  bool          `json:"sliderFound"`
			SliderCur    int           `json:"sliderCur"`
			SliderX      float64       `json:"sliderX"`
			SliderY      float64       `json:"sliderY"`
		}

		locatePopoverTargetsJS := fmt.Sprintf(`(() => {
			%s
			const isSelected = (el) =>
				el.getAttribute('aria-selected') === 'true' ||
				el.getAttribute('aria-pressed') === 'true' ||
				el.getAttribute('aria-checked') === 'true' ||
				el.getAttribute('data-state') === 'active' ||
				el.getAttribute('data-state') === 'on';
			const popoverBtns = () => getPopoverButtons();
			const pack = (el, xFrac = 0.5) => {
				if (!el) return { found: false, selected: false, x: 0, y: 0 };
				const r = el.getBoundingClientRect();
				return { found: true, selected: isSelected(el), x: r.left + r.width * xFrac, y: r.top + r.height / 2 };
			};
			const btns = popoverBtns();

			// 1) Source mode: Bahan / Ingredients
			const srcNeedles = %s.map(s => s.toLowerCase());
			const srcBtn = btns.find(b => {
				const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				return t.length > 0 && t.length < 30 && srcNeedles.some(n => t === n || t.includes(n));
			});

			// 2) Aspect Ratio: 9:16 or 16:9 (handles Material icon text like "crop_9_16 9:16")
			const ratioNeedles = %s.map(s => s.toLowerCase());
			const ratioBtns = btns.filter(b => {
				const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				return t.length > 0 && t.length < 36 && !t.includes('dtk') && !t.includes('kredit') &&
					ratioNeedles.some(n => t === n || t.includes(n));
			});
			ratioBtns.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
			const ratioBtn = ratioBtns[0] || null;

			// 3) Render Resolution: 360p or 720p (click at xFrac=0.32 so we hit "360p" label, NOT the "(i)" tooltip icon!)
			const findResBtn = (label) => {
				const low = label.toLowerCase();
				const re = new RegExp('(^|\\s)' + low + '(\\b|\\s|$)');
				const hits = btns.filter(b => {
					const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					return t.length > 0 && t.length < 30 && re.test(t) &&
						!t.includes('dtk') && !t.includes('kredit') && !t.includes('ukuran') &&
						!t.includes('upgrade') && !t.includes('langganan');
				});
				hits.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
				return hits[0] || null;
			};
			const resBtn = findResBtn(%q);
			const res720Btn = findResBtn('720p');

			// 4) Output count: x1
			const x1Btn = btns.find(b => (b.innerText || '').trim().toLowerCase() === 'x1');

			// 5) Duration: pill or slider
			let durPicked = '';
			const targetDur = %d;
			const durTokens = %s.map(s => s.toLowerCase());
			const durBtn = btns.find(b => {
				const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				return durTokens.includes(t);
			});
			if (durBtn) {
				if (!isSelected(durBtn)) durBtn.click();
				durPicked = targetDur + ' Dtk';
			}

			let sliderFound = false, sliderCur = -1, sliderX = 0, sliderY = 0;
			if (!durPicked) {
				const roleSlider = Array.from(document.querySelectorAll('[role="slider"], input[type="range"]')).find(el => {
					const r = el.getBoundingClientRect();
					return r.width > 4 && r.height > 4 && r.top > 20 && r.bottom < window.innerHeight - 10;
				});
				if (roleSlider) {
					const r = roleSlider.getBoundingClientRect();
					sliderFound = true;
					sliderX = r.left + r.width / 2;
					sliderY = r.top + r.height / 2;
					const bodyM = (document.body ? document.body.innerText : '').match(/(?:Durasi|Duration|Length|Panjang)[^\d]{0,20}(\d{1,2})\s*(?:Dtk|s|sec)/i);
					if (bodyM) sliderCur = parseInt(bodyM[1], 10);
					else {
						const vn = parseInt(roleSlider.getAttribute('aria-valuenow') || roleSlider.value || '', 10);
						if (!Number.isNaN(vn)) sliderCur = vn;
					}
					if (sliderCur === targetDur) durPicked = targetDur + ' Dtk';
				}
			}

			const creditM = (document.body ? document.body.innerText : '').match(/(?:Pembuatan akan menggunakan|Generation will use)[^\n]{0,40}/i);
			const creditNotice = creditM ? creditM[0].trim() : '';

			return {
				source: pack(srcBtn, 0.5),
				ratio: pack(ratioBtn, 0.5),
				res: pack(resBtn, 0.32),
				res720: pack(res720Btn, 0.5),
				out: pack(x1Btn, 0.5),
				dur: durPicked,
				creditNotice,
				sliderFound,
				sliderCur,
				sliderX,
				sliderY
			};
		})()`, modeAPopoverScopeJS, string(sourceTokensJSON), string(ratioNeedlesJSON), renderRes, card.Duration, string(durTokensJSON))

		_ = chromedp.Run(tabCtx, chromedp.Evaluate(locatePopoverTargetsJS, &postTargets))
		if !postTargets.Res.Found && !postTargets.Res720.Found {
			// Popover may still be animating/mounting its resolution pills; wait briefly and re-scan once
			_ = sleepCtx(ctx, 500*time.Millisecond)
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(locatePopoverTargetsJS, &postTargets))
		}

		// Execute real CDP mouse clicks on Bahan, Aspect Ratio (9:16 / 16:9), Render Resolution (360p), and Output (x1)!
		if postTargets.Source.Found && !postTargets.Source.Selected {
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Source.X, postTargets.Source.Y))
			_ = sleepCtx(ctx, 220*time.Millisecond)
		}
		if postTargets.Ratio.Found && !postTargets.Ratio.Selected {
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Ratio.X, postTargets.Ratio.Y))
			_ = sleepCtx(ctx, 250*time.Millisecond)
		}
		if postTargets.Res.Found && !postTargets.Res.Selected {
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Res.X, postTargets.Res.Y))
			_ = sleepCtx(ctx, 260*time.Millisecond)
		}
		if postTargets.Out.Found && !postTargets.Out.Selected {
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Out.X, postTargets.Out.Y))
			_ = sleepCtx(ctx, 180*time.Millisecond)
		}

		// If Durasi is a slider (either Radix [role="slider"] OR native input[type="range"]),
		// ALWAYS read the real visible "Durasi XX Dtk" value AFTER clicking Bahan/Ratio/360p/x1,
		// focus the slider, and step cleanly with real CDP Arrow keys / proportional track click until it reaches card.Duration (10 Dtk = 10 kredit)!
		readLiveSliderDur := func() (bool, int, int, int, float64, float64, float64) {
			var res struct {
				Found bool    `json:"found"`
				Cur   int     `json:"cur"`
				Min   int     `json:"min"`
				Max   int     `json:"max"`
				Left  float64 `json:"left"`
				Width float64 `json:"width"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const cands = Array.from(document.querySelectorAll('[role="slider"], input[type="range"]')).filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 4 && r.height > 4 && r.top > 20 && r.bottom < window.innerHeight - 10;
				});
				if (cands.length === 0) return { found: false, cur: -1, min: 0, max: 0, left: 0, width: 0, y: 0 };
				const s = cands[cands.length - 1];
				// Read the REAL visible "Durasi XX Dtk" / "Duration XX s" / "Length XX s" text first so we never trust a stale synthetic .value!
				const bodyM = (document.body ? document.body.innerText : '').match(/(?:Durasi|Duration|Length|Panjang)[^\d]{0,24}(\d{1,2})\s*(?:Dtk|s|sec)/i);
				let cur = bodyM ? parseInt(bodyM[1], 10) : NaN;
				if (Number.isNaN(cur)) {
					const pillM = (document.body ? document.body.innerText : '').match(/\b(?:360p|720p)\s*[·•]\s*(\d{1,2})\s*(?:dtk|s|sec)\b/i);
					if (pillM) cur = parseInt(pillM[1], 10);
				}
				if (Number.isNaN(cur)) {
					cur = parseInt(s.getAttribute('aria-valuenow') || s.value || '', 10);
				}
				const mn = parseInt(s.getAttribute('aria-valuemin') || s.getAttribute('min') || '4', 10);
				const mx = parseInt(s.getAttribute('aria-valuemax') || s.getAttribute('max') || '15', 10);
				const sr = s.getBoundingClientRect();
				const track = (sr.width > 60) ? s : ((s.parentElement && s.parentElement.getBoundingClientRect().width > 60) ? s.parentElement : s);
				const tr = track.getBoundingClientRect();
				return { found: true, cur: Number.isNaN(cur) ? -1 : cur, min: Number.isNaN(mn) ? 4 : mn, max: Number.isNaN(mx) ? 15 : mx, left: tr.left, width: tr.width, y: tr.top + tr.height / 2 };
			})()`, &res))
			return res.Found, res.Cur, res.Min, res.Max, res.Left, res.Width, res.Y
		}
		if sliderPresent, curDur, minDur, maxDur, trLeft, trWidth, trY := readLiveSliderDur(); sliderPresent && curDur > 0 && curDur != card.Duration {
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const cands = Array.from(document.querySelectorAll('[role="slider"], input[type="range"]')).filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 4 && r.height > 4 && r.top > 20 && r.bottom < window.innerHeight - 10;
				});
				if (cands.length > 0) cands[cands.length - 1].focus();
			})()`, nil))
			_ = sleepCtx(ctx, 150*time.Millisecond)
			stepSlider := func() {
				for step := 0; step < 20 && curDur != card.Duration; step++ {
					key := kb.ArrowRight
					if curDur > card.Duration {
						key = kb.ArrowLeft
					}
					_ = chromedp.Run(tabCtx, chromedp.KeyEvent(key))
					_ = sleepCtx(ctx, 120*time.Millisecond)
					_, nextCur, _, _, _, _, _ := readLiveSliderDur()
					if nextCur <= 0 || nextCur == curDur {
						break
					}
					curDur = nextCur
				}
			}
			stepSlider()
			// If DOM .focus() alone didn't receive arrow keys, click the proportional target point on the track, then fine-tune!
			if curDur != card.Duration && trWidth > 40 && maxDur > minDur {
				frac := float64(card.Duration-minDur) / float64(maxDur-minDur)
				if frac < 0.05 {
					frac = 0.05
				} else if frac > 0.95 {
					frac = 0.95
				}
				targetX := trLeft + trWidth*frac
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(targetX, trY))
				_ = sleepCtx(ctx, 200*time.Millisecond)
				if _, refreshed, _, _, _, _, _ := readLiveSliderDur(); refreshed > 0 {
					curDur = refreshed
				}
				stepSlider()
			}
			postTargets.Dur = fmt.Sprintf("%d Dtk", curDur)
		}

		// Re-read bottom credit notice & detect Pro vs Non-Pro live from Flow's 360p (10 cr) availability!
		readCreditNotice := func() string {
			var cn string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const m = (document.body ? document.body.innerText : '').match(/(?:Pembuatan akan menggunakan|Generation will use)[^\n]{0,40}/i);
				return m ? m[0].trim() : '';
			})()`, &cn))
			return cn
		}
		postTargets.CreditNotice = readCreditNotice()
		if strings.EqualFold(renderRes, "360p") && strings.Contains(strings.ToLower(postTargets.CreditNotice), "30") && postTargets.Res.Found {
			fa.emit("log", LogEntry{Level: "warn", Message: "[FLOW] Credit Guard: Flow masih 30 kredit, klik ulang 360p (10 kredit)..."})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Res.X, postTargets.Res.Y))
			_ = sleepCtx(ctx, 350*time.Millisecond)
			postTargets.CreditNotice = readCreditNotice()
		}

		// Live Pro vs Non-Pro detection for Omni 1.2 Flash 360p (10 cr) workflow:
		// Only demote to Non-Pro ("free") when we have POSITIVE proof that 360p is unavailable
		// (i.e. 720p pill is visible while 360p is absent, OR CreditNotice still says 30 after clicking 360p).
		// Never demote if the popover simply failed to mount both resolution buttons!
		if card.Model == "omniflash-1.2" && strings.EqualFold(renderRes, "360p") {
			lowCN := strings.ToLower(postTargets.CreditNotice)
			is360Unavailable := (postTargets.Res720.Found && !postTargets.Res.Found) || strings.Contains(lowCN, "30")
			if is360Unavailable {
				// Confirmed Non-Pro account: 360p (10 cr) is unavailable -> save PlanTier="free" & switch to Omni 1.2 Flash 720p (30 cr)!
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					a.PlanTier = "free"
				})
				fa.emit("accounts", fa.store.GetAccounts())

				if acc.CreditsSynced && acc.Credits < 30 {
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))
					fa.emit("log", LogEntry{
						Level:   "warn",
						Message: fmt.Sprintf(`[FLOW] Akun "%s" terdeteksi Non-Pro (360p tidak tersedia; butuh 30 kredit, sisa %d) → cari akun lain...`, acc.Name, acc.Credits),
					})
					return GenerationResult{}, fmt.Errorf(`%w: akun Non-Pro "%s" butuh 30 kredit untuk Omni 1.2 Flash 720p (sisa %d)`, ErrInsufficientCredits, acc.Name, acc.Credits)
				}

				renderRes = "720p"
				effectiveUpscale = false
				effectiveCreditsCost = 30
				usedFallbackNative720 = true
				if postTargets.Res720.Found && !postTargets.Res720.Selected {
					_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Res720.X, postTargets.Res720.Y))
					_ = sleepCtx(ctx, 260*time.Millisecond)
					postTargets.CreditNotice = readCreditNotice()
				}
				fa.emit("log", LogEntry{
					Level:   "warn",
					Message: fmt.Sprintf(`[FLOW] Akun "%s" terdeteksi Non-Pro (360p tidak tersedia) → otomatis pakai Omni 1.2 Flash 720p Native (30 kredit) & download 720p Ukuran asli.`, acc.Name),
				})
			} else if postTargets.Res.Found && strings.Contains(lowCN, "10") && acc.PlanTier != "pro" {
				// Confirmed Pro account: 360p (10 cr) is active!
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					a.PlanTier = "pro"
				})
				fa.emit("accounts", fa.store.GetAccounts())
				fa.emit("log", LogEntry{
					Level:   "info",
					Message: fmt.Sprintf(`[FLOW] Akun "%s" terverifikasi PRO (render 360p 10 kredit + download 720p resolusi ditingkatkan gratis = 10 kredit).`, acc.Name),
				})
			}
		}

		// Close settings popover cleanly using real CDP Escape key (Radix popovers ignore synthetic JS KeyboardEvent!)
		_ = chromedp.Run(tabCtx, chromedp.KeyEvent(kb.Escape))
		_ = sleepCtx(ctx, 400*time.Millisecond)

		// Verify composer actually switched OUT of Image mode (Nano Banana / Imagen) into Video mode!
		var postPillText string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			%s
			const box = findFlowComposerBox() || document;
			const pill = Array.from(box.querySelectorAll('button, [role="button"]')).find(b => {
				const t = (b.innerText || '').toLowerCase();
				return t.includes('nano banana') || t.includes('imagen') || t.includes('omni') || t.includes('veo') || t.includes('crop_');
			});
			return pill ? (pill.innerText || '').trim().replace(/\s+/g, ' ') : '';
		})()`, smartDomHelperJS, pickMainComposerJS), &postPillText))
		lowPostPill := strings.ToLower(postPillText)
		if strings.Contains(lowPostPill, "nano banana") || strings.Contains(lowPostPill, "imagen") {
			fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf(`[FLOW] Composer masih di mode Gambar ("%s") — membuka ulang setelan untuk pindah ke Video...`, postPillText)})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(settingsPill.X, settingsPill.Y))
			_ = sleepCtx(ctx, 500*time.Millisecond)
			_ = clickPopoverVideoTab()
			_ = sleepCtx(ctx, 350*time.Millisecond)
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(locatePopoverTargetsJS, &postTargets))
			if postTargets.Source.Found && !postTargets.Source.Selected {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Source.X, postTargets.Source.Y))
				_ = sleepCtx(ctx, 200*time.Millisecond)
			}
			if postTargets.Ratio.Found && !postTargets.Ratio.Selected {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Ratio.X, postTargets.Ratio.Y))
				_ = sleepCtx(ctx, 220*time.Millisecond)
			}
			if postTargets.Res.Found && !postTargets.Res.Selected {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Res.X, postTargets.Res.Y))
				_ = sleepCtx(ctx, 220*time.Millisecond)
			}
			if postTargets.Out.Found && !postTargets.Out.Selected {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(postTargets.Out.X, postTargets.Out.Y))
				_ = sleepCtx(ctx, 180*time.Millisecond)
			}
			_ = chromedp.Run(tabCtx, chromedp.KeyEvent(kb.Escape))
			_ = sleepCtx(ctx, 350*time.Millisecond)

			// Re-verify after retry: NEVER proceed to upload & submit if Flow is STILL stuck on Image mode (Nano Banana / Imagen)!
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				%s
				const box = findFlowComposerBox() || document;
				const pill = Array.from(box.querySelectorAll('button, [role="button"]')).find(b => {
					const t = (b.innerText || '').toLowerCase();
					return t.includes('nano banana') || t.includes('imagen') || t.includes('omni') || t.includes('veo') || t.includes('crop_');
				});
				return pill ? (pill.innerText || '').trim().replace(/\s+/g, ' ') : '';
			})()`, smartDomHelperJS, pickMainComposerJS), &postPillText))
			lowPostPill = strings.ToLower(postPillText)
			if strings.Contains(lowPostPill, "nano banana") || strings.Contains(lowPostPill, "imagen") {
				return GenerationResult{}, fmt.Errorf(`Composer Flow gagal pindah dari mode Gambar (%s) ke mode Video`, postPillText)
			}
		}

		summaryParts := []string{}
		for _, p := range []string{videoTabClicked, sourceMode, card.AspectRatio, pickedModel, renderRes, postTargets.Dur, "x1"} {
			if strings.TrimSpace(p) != "" {
				summaryParts = append(summaryParts, strings.TrimSpace(p))
			}
		}
		appliedSummary := strings.Join(summaryParts, " | ")
		if postTargets.CreditNotice != "" {
			appliedSummary += " (" + postTargets.CreditNotice + ")"
		}
		if appliedSummary != "" {
			fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[FLOW] Setelan Video aktif: %s", appliedSummary)})
		}
		}
	} else {
		// --- MODE B: "Sesi tanpa judul" Agent Panel -> Setelan agen -> Default video ---
		// Configure: Izin = Selalu, Default video = Omni 1.1 Flash (auto-fallback Omni 1.2 Flash 10 dtk), rasio = 9:16, output = 1!
		var agentGear struct {
			Found bool    `json:"found"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			// Note: Material icon text (e.g. "spark" / "auto_awesome") appears BEFORE "Sesi tanpa judul",
			// so match includes() rather than startsWith(), and pick the tightest/innermost header!
			const headers = Array.from(document.querySelectorAll('div, header')).filter(el => {
				const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				const r = el.getBoundingClientRect();
				return (t.includes('sesi tanpa judul') || t.includes('untitled session')) &&
					t.length < 90 && r.height > 24 && r.height < 95 && r.top < 170 && r.left > window.innerWidth * 0.45;
			});
			if (headers.length === 0) return { found: false, x: 0, y: 0 };
			headers.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
			let headerEl = headers[0];
			// Ensure headerEl contains the action buttons (chat, gear, dock); if too tight, step up 1-2 levels
			for (let i = 0; i < 3 && headerEl; i++) {
				if (headerEl.querySelectorAll('button, [role="button"]').length >= 2) break;
				headerEl = headerEl.parentElement;
			}
			if (!headerEl) return { found: false, x: 0, y: 0 };
			const btns = Array.from(headerEl.querySelectorAll('button, [role="button"]')).filter(b => b.getBoundingClientRect().width > 0);
			let gear = btns.find(b => {
				const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).toLowerCase();
				return t.includes('setting') || t.includes('setelan') || t.includes('pengaturan');
			});
			if (!gear && btns.length >= 3) {
				btns.sort((a, b) => a.getBoundingClientRect().left - b.getBoundingClientRect().left);
				gear = btns[1];
			}
			if (!gear) return { found: false, x: 0, y: 0 };
			const r = gear.getBoundingClientRect();
			return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
		})()`, &agentGear))

		if agentGear.Found {
			// Record Mode B (Agent panel "Sesi tanpa judul") so QueueManager uses it as fallback after faster/more stable Mode A accounts!
			if acc.UIMode != "mode_b" {
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) { a.UIMode = "mode_b" })
				fa.emit("accounts", fa.store.GetAccounts())
			}
			onProgress(22, "Mengatur Setelan agen → Default video...")
			fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Membuka Setelan agen di panel Sesi tanpa judul..."})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(agentGear.X, agentGear.Y))
			_ = sleepCtx(ctx, 800*time.Millisecond)

			// Click "Jangan pernah" (never stop to ask permission before generating video) & locate "Default video"
			var permBtn struct {
				Found bool    `json:"found"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const cands = Array.from(document.querySelectorAll('button, [role="button"], [role="radio"], div')).filter(el => {
					const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					const r = el.getBoundingClientRect();
					return r.width > 40 && r.height > 20 && r.height < 64 && r.left > window.innerWidth * 0.45 &&
						el.children.length <= 4 && t.length < 30 &&
						(t.startsWith('jangan pernah') || t === 'never' || t.startsWith('never '));
				});
				if (cands.length === 0) return { found: false, x: 0, y: 0 };
				const pick = cands[cands.length - 1];
				pick.click();
				const r = pick.getBoundingClientRect();
				return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, &permBtn))
			if permBtn.Found {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(permBtn.X, permBtn.Y))
				_ = sleepCtx(ctx, 350*time.Millisecond)
			}

			var defVidBtn struct {
				Found   bool    `json:"found"`
				Summary string  `json:"summary"`
				X       float64 `json:"x"`
				Y       float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const rows = Array.from(document.querySelectorAll('button, [role="button"], div')).filter(el => {
					const r = el.getBoundingClientRect();
					const t = (el.innerText || '').trim().toLowerCase();
					return r.width > 140 && r.height > 32 && r.height < 110 && r.left > window.innerWidth * 0.45 &&
						el.children.length <= 6 && (t.includes('default video') || t.includes('video default')) && !t.includes('default gambar');
				});
				if (rows.length === 0) return { found: false, summary: '', x: 0, y: 0 };
				rows.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
				const pick = rows[0];
				const r = pick.getBoundingClientRect();
				return { found: true, summary: (pick.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 70), x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, &defVidBtn))

			if defVidBtn.Found {
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Setelan agen dibuka → "%s"`, defVidBtn.Summary)})
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(defVidBtn.X, defVidBtn.Y))
				_ = sleepCtx(ctx, 700*time.Millisecond)

				// Inside "Default video" (SS 2): directly click Model radio ("Omni 1.2 Flash" or "Veo 3.1 - Lite"),
				// Rasio aspek ("9:16"), and Jumlah output ("x1")!
				durTokens := []string{fmt.Sprintf("%d dtk", card.Duration), fmt.Sprintf("%ds", card.Duration), fmt.Sprintf("%d sec", card.Duration)}
				durJSON, _ := json.Marshal(durTokens)
				ratioTokens := []string{card.AspectRatio}
				switch card.AspectRatio {
				case "9:16":
					ratioTokens = append(ratioTokens, "Portrait", "Potret")
				case "16:9":
					ratioTokens = append(ratioTokens, "Landscape", "Lanskap")
				case "1:1":
					ratioTokens = append(ratioTokens, "Square", "Persegi")
				}
				ratioTokJSON, _ := json.Marshal(ratioTokens)

				var chosenVideoCfg string
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
					const rightPaneEls = () => Array.from(document.querySelectorAll('button, [role="radio"], [role="option"], [role="tab"], [role="menuitem"], label, li, div')).filter(el => {
						const r = el.getBoundingClientRect();
						if (r.width < 18 || r.height < 16 || r.height > 78 || r.left < window.innerWidth * 0.45) return false;
						if (el.disabled || el.getAttribute('aria-disabled') === 'true') return false;
						if (el.children.length > 6) return false;
						return true;
					});
					const clickBest = (needles, exactFirst = true) => {
						const els = rightPaneEls();
						// Sort tightest (smallest area) first so we click the exact radio/pill row
						els.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
						for (const n of needles) {
							const low = n.toLowerCase();
							if (exactFirst) {
								const ex = els.find(el => (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase() === low);
								if (ex) { ex.click(); return (ex.innerText || '').trim().replace(/\s+/g, ' '); }
							}
							const part = els.find(el => {
								const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
								return t.length > 0 && t.length < 48 && t.includes(low);
							});
							if (part) { part.click(); return (part.innerText || '').trim().replace(/\s+/g, ' '); }
						}
						return '';
					};
					const res = [];
					// 1. Model radio: Omni 1.2 Flash or Veo 3.1 - Lite
					const pickedModel = clickBest(%s, false);
					if (pickedModel) res.push(pickedModel);
					// 2. Render resolution if shown (360p / 720p)
					const pickedRes = clickBest([%q], false);
					if (pickedRes) res.push(pickedRes);
					// 3. Rasio aspek: 9:16
					const pickedRatio = clickBest(%s, false);
					if (pickedRatio) res.push(pickedRatio);
					// 4. Optional duration if shown
					const pickedDur = clickBest(%s, true);
					if (pickedDur) res.push(pickedDur);
					// 5. Jumlah output: x1
					const pickedOut = clickBest(['x1', '1', '1 output'], true);
					if (pickedOut) res.push('output:' + pickedOut);
					return res.join(' | ');
				})()`, string(modelJSON), renderRes, string(ratioTokJSON), string(durJSON)), &chosenVideoCfg))

				if chosenVideoCfg != "" {
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Default video diset: %s", chosenVideoCfg)})
				}

				// Click Back ("arrow_back" / "←") until we are back at the "Apa yang ingin Anda buat?" / "What do you want to create?" composer
				for backStep := 0; backStep < 4; backStep++ {
					_ = sleepCtx(ctx, 350*time.Millisecond)
					var wentBack bool
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
						const txt = (document.body ? document.body.innerText : '').toLowerCase();
						if (txt.includes('apa yang ingin anda buat') || txt.includes('what do you want to create')) return false;
						const backBtn = Array.from(document.querySelectorAll('button, [role="button"]')).find(b => {
							const r = b.getBoundingClientRect();
							if (r.width <= 0 || r.top > 180 || r.left < window.innerWidth * 0.45) return false;
							const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).toLowerCase();
							return t.includes('arrow_back') || t.includes('kembali') || t.includes('back') || t === '←';
						});
						if (backBtn) { backBtn.click(); return true; }
						return false;
					})()`, &wentBack))
					if !wentBack {
						break
					}
				}
				_ = sleepCtx(ctx, 500*time.Millisecond)
			} else {
				// If "Default video" row wasn't visible, close Agent settings immediately so we return straight to "What do you want to create?"!
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const backBtn = Array.from(document.querySelectorAll('button, [role="button"]')).find(b => {
						const r = b.getBoundingClientRect();
						if (r.width <= 0 || r.top > 180 || r.left < window.innerWidth * 0.45) return false;
						const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).toLowerCase();
						return t.includes('arrow_back') || t.includes('kembali') || t.includes('back') || t === '←' || t.includes('close');
					});
					if (backBtn) backBtn.click();
				})()`, nil))
				_ = sleepCtx(ctx, 400*time.Millisecond)
			}
		}
	}

	// Step 2: UPLOAD IMAGE FIRST inside the "Apa yang ingin Anda buat?" box via '+' + CDP FileChooser intercept,
	// and WAIT until the image finishes loading/attaching in Flow!
	if card.ImagePath != "" {
		if _, err := os.Stat(card.ImagePath); err == nil {
			onProgress(30, fmt.Sprintf("Upload gambar Kartu #%d (%s)...", card.Slot, card.ImageName))

			// Snapshot existing loaded <img> URLs before upload so we can accurately detect when the NEW image finishes 100%!
			var beforeImgSrcs []string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('img')).filter(i => {
				const r = i.getBoundingClientRect();
				return r.width > 18 && r.height > 18 && i.complete && i.naturalWidth > 0;
			}).map(i => i.currentSrc || i.src || '').filter(Boolean)`, &beforeImgSrcs))
			beforeImgSrcsJSON, _ := json.Marshal(beforeImgSrcs)

			// Enable CDP FileChooser interception (handles React's detached in-memory <input type="file">!)
			var chooserMu sync.Mutex
			chooserHandled := false
			chooserErr := ""
			_ = chromedp.Run(tabCtx, cdppage.SetInterceptFileChooserDialog(true))
			defer func() {
				_ = chromedp.Run(tabCtx, cdppage.SetInterceptFileChooserDialog(false))
			}()

			chromedp.ListenTarget(tabCtx, func(ev any) {
				if fc, ok := ev.(*cdppage.EventFileChooserOpened); ok {
					chooserMu.Lock()
					already := chooserHandled
					chooserHandled = true
					chooserMu.Unlock()
					if already {
						return
					}
					go func(nodeID cdp.BackendNodeID) {
						defer func() { _ = recover() }()
						upCtx, upCancel := context.WithTimeout(tabCtx, 8*time.Second)
						defer upCancel()
						if errSet := chromedp.Run(upCtx, dom.SetFileInputFiles([]string{card.ImagePath}).WithBackendNodeID(nodeID)); errSet != nil {
							chooserMu.Lock()
							chooserErr = errSet.Error()
							chooserMu.Unlock()
						}
					}(fc.BackendNodeID)
				}
			})

			// Locate the '+' ("add") button INSIDE the "Apa yang ingin Anda buat?" composer box (bottom-left of composer!)
			var addBtn struct {
				Found bool    `json:"found"`
				Label string  `json:"label"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				%s
				const box = findFlowComposerBox();
				if (!box) return { found: false, label: '', x: 0, y: 0 };
				const btns = Array.from(box.querySelectorAll('button, [role="button"]')).filter(b => {
					const r = b.getBoundingClientRect();
					return r.width > 0 && r.height > 0;
				});
				// Prefer the '+' / 'add' button (left-most button inside composer box!)
				let pick = btns.find(b => {
					const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).trim().toLowerCase();
					return t === '+' || t === 'add' || t.includes('tambah') || t.includes('unggah') || t.includes('upload') || t.includes('lampir');
				});
				if (!pick && btns.length >= 2) {
					btns.sort((a, b) => a.getBoundingClientRect().left - b.getBoundingClientRect().left);
					pick = btns[0];
				}
				if (!pick) return { found: false, label: '', x: 0, y: 0 };
				const r = pick.getBoundingClientRect();
				return { found: true, label: (pick.getAttribute('aria-label') || pick.innerText || '+').trim().slice(0, 28), x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, smartDomHelperJS, pickMainComposerJS), &addBtn))

			if addBtn.Found {
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik tombol "+" di kotak prompt (%s @ %.0f,%.0f)...`, addBtn.Label, addBtn.X, addBtn.Y)})
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(addBtn.X, addBtn.Y))
				_ = sleepCtx(ctx, 900*time.Millisecond)

				// Check if clicking '+' opened a menu with "Unggah" / "Upload" / "Dari perangkat"
				chooserMu.Lock()
				openedDirectly := chooserHandled
				chooserMu.Unlock()

				if !openedDirectly {
					var subBtn struct {
						Found bool    `json:"found"`
						Label string  `json:"label"`
						X     float64 `json:"x"`
						Y     float64 `json:"y"`
						Diag  string  `json:"diag"`
					}
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
						const items = Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], button, li, div')).filter(el => {
							const r = el.getBoundingClientRect();
							if (r.width < 24 || r.height < 18 || r.height > 80 || el.children.length > 5) return false;
							const t = ((el.innerText || '') + ' ' + (el.getAttribute('aria-label') || '')).trim().toLowerCase();
							return t.length > 0 && t.length < 55 && (
								t.includes('unggah') || t.includes('upload') || t.includes('dari perangkat') ||
								t.includes('from device') || t.includes('pilih file') || t.includes('add_photo') ||
								t.includes('cloud_upload') || t.includes('upload_file') || t.includes('komputer')
							);
						});
						if (items.length > 0) {
							const pick = items[items.length - 1];
							const r = pick.getBoundingClientRect();
							return { found: true, label: (pick.getAttribute('aria-label') || pick.innerText || 'upload').trim().slice(0, 32), x: r.left + r.width / 2, y: r.top + r.height / 2, diag: '' };
						}
						const pop = document.querySelector('[role="dialog"], [role="menu"], [data-radix-popper-content-wrapper], .cdk-overlay-pane');
						const diag = pop ? pop.innerText.replace(/\s+/g, ' ').slice(0, 140) : '';
						return { found: false, label: '', x: 0, y: 0, diag };
					})()`, &subBtn))
					if subBtn.Found {
						fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik menu upload: "%s"...`, subBtn.Label)})
						_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(subBtn.X, subBtn.Y))
						_ = sleepCtx(ctx, 1000*time.Millisecond)
					} else if subBtn.Diag != "" {
						fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Isi popup tombol '+': %s", subBtn.Diag)})
					}
				}
			}

			// Fallback if file chooser didn't trigger: check DOM <input type="file"> directly
			chooserMu.Lock()
			wasChosen := chooserHandled
			fcErr := chooserErr
			chooserMu.Unlock()
			if fcErr != "" {
				fa.emit("log", LogEntry{Level: "warn", Message: "[FLOW] FileChooser warning: " + fcErr})
			}

			if !wasChosen {
				var count int
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.querySelectorAll("input[type='file']").length`, &count))
				if count > 0 {
					if errUp := chromedp.Run(tabCtx, chromedp.SetUploadFiles("input[type='file']", []string{card.ImagePath}, chromedp.ByQuery)); errUp == nil {
						wasChosen = true
						fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Gambar diunggah lewat DOM input[type=file]."})
					}
				}
			}

			// Final fallback: synthetic paste/drop onto the composer
			if !wasChosen {
				if rawImg, errR := os.ReadFile(card.ImagePath); errR == nil {
					imgB64 := base64.StdEncoding.EncodeToString(rawImg)
					mime := "image/png"
					ext := strings.ToLower(filepath.Ext(card.ImagePath))
					if ext == ".jpg" || ext == ".jpeg" {
						mime = "image/jpeg"
					} else if ext == ".webp" {
						mime = "image/webp"
					}
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
						%s
						%s
						const target = findMainPromptInput(%q) || findFlowComposerBox() || document.body;
						target.focus && target.focus();
						const bin = atob(%q);
						const arr = new Uint8Array(bin.length);
						for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
						const file = new File([arr], %q, { type: %q });
						const dt = new DataTransfer();
						dt.items.add(file);
						target.dispatchEvent(new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt }));
						target.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt }));
					})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput, imgB64, filepath.Base(card.ImagePath), mime), nil))
					fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Fallback paste/drop gambar ke kotak prompt."})
				}
			} else {
				fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] File gambar terpilih, menunggu Flow selesai memuat gambar..."})
			}

			// Snapshot pre-existing error lines before waiting for upload so old chat errors in a reused project tab
			// NEVER falsely abort a healthy image upload!
			const uploadErrScanJS = `
				const isLowWarnLine = (ll) =>
					ll.includes('hampir habis') || ll.includes('running low') || ll.includes('almost out of credits') ||
					ll.includes('akan direset setiap bulan') || ll.includes('reset every month') || ll.includes('tambah poin ai');
				const isSpecificUploadErr = (ll) =>
					ll.includes('gagal mengunggah') || ll.includes('upload failed') ||
					ll.includes('failed to upload') || ll.includes('tidak dapat mengunggah');
				const isGenericUploadErr = (ll) =>
					ll.includes('terjadi error') || ll.includes('terjadi kesalahan') ||
					ll.includes('something went wrong') || ll.includes('kredit tidak cukup') ||
					ll.includes('not enough credits') || ll.includes('insufficient credits');
			`
			var beforeUploadErrCount int
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				const bt = document.body ? document.body.innerText : '';
				return bt.split(/\r?\n/).map(s => s.trim()).filter(l => {
					if (!l || l.length >= 160) return false;
					const ll = l.toLowerCase();
					if (isLowWarnLine(ll)) return false;
					return isSpecificUploadErr(ll) || isGenericUploadErr(ll);
				}).length;
			})()`, uploadErrScanJS), &beforeUploadErrCount))

			// STRICTLY WAIT until Flow finishes uploading the image 100% (up to 45s) before typing/submitting prompt!
			// If Flow shows a NEW upload error or stalls for 45s, fail fast so QueueManager immediately switches to another account.
			onProgress(42, "Menunggu upload gambar ke Flow sampai 100%...")
			imgReady := false
			lastUploadPct := ""
			stableReadyTicks := 0
			lastDiagUploadAt := time.Now()
			imgDeadline := time.Now().Add(45 * time.Second)
			for time.Now().Before(imgDeadline) {
				if err := sleepCtx(ctx, 800*time.Millisecond); err != nil {
					return GenerationResult{}, err
				}
				var imgState struct {
					ComposerImgLoaded bool   `json:"composerImgLoaded"`
					HasNewLoadedImg   bool   `json:"hasNewLoadedImg"`
					ComposerHasChip   bool   `json:"composerHasChip"`
					UploadPct         string `json:"uploadPct"`
					Uploading         bool   `json:"uploading"`
					UploadErr         string `json:"uploadErr"`
					UploadErrCount    int    `json:"uploadErrCount"`
					SpecificUploadErr bool   `json:"specificUploadErr"`
				}
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
					%s
					%s
					%s
					const beforeSet = new Set(%s);
					const isLoadedImg = (i) => {
						const r = i.getBoundingClientRect();
						const src = i.currentSrc || i.src || '';
						if (!src || src.includes('googleusercontent.com/a/')) return false;
						return r.width > 18 && r.height > 18 && i.complete && i.naturalWidth > 0;
					};
					// Walk up generously from promptEl/box so we ALWAYS include the attached image chip above the input!
					let compScope = findFlowComposerBox();
					const pEl = findMainPromptInput(%q);
					if (pEl) {
						let cur = pEl.parentElement;
						for (let i = 0; i < 6 && cur; i++) {
							const r = cur.getBoundingClientRect();
							if (r.width > 180 && r.height < window.innerHeight * 0.85 && cur.querySelector('img')) {
								compScope = cur;
								break;
							}
							cur = cur.parentElement;
						}
					}
					const composerImgs = compScope ? Array.from(compScope.querySelectorAll('img')).filter(isLoadedImg) : [];
					const composerImgLoaded = composerImgs.length > 0;
					const allLoadedImgs = Array.from(document.querySelectorAll('img')).filter(isLoadedImg);
					const hasNewLoadedImg = allLoadedImgs.some(i => !beforeSet.has(i.currentSrc || i.src || ''));
					// Check if composer has an attachment close button (×) indicating an image slot was created
					const composerHasChip = Boolean(compScope && Array.from(compScope.querySelectorAll('button, [role="button"]')).some(b => {
						const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).trim().toLowerCase();
						return t === 'close' || t === '×' || t.includes('hapus') || t.includes('remove');
					}));

					const bodyText = document.body ? document.body.innerText : '';
					const low = bodyText.toLowerCase();
					// Look ONLY for standalone upload percentage badge ("0%%".."100%%") on a media card/overlay,
					// NEVER matching stray "20%%" in zoom buttons, prompt text, or product names!
					let uploadPct = '';
					let uploadPctNum = -1;
					for (const el of Array.from(document.querySelectorAll('div, span'))) {
						if (el.children.length > 0) continue;
						const txt = (el.textContent || '').trim();
						const m = txt.match(/^(\d{1,3})%%$/);
						if (!m) continue;
						const r0 = el.getBoundingClientRect();
						if (r0.width <= 0 || r0.height <= 0 || r0.top < 60 || r0.bottom > window.innerHeight - 50) continue;
						if (el.closest('button, [role="button"], header, nav, footer, textarea, input')) continue;
						uploadPct = txt;
						uploadPctNum = parseInt(m[1], 10);
						break;
					}
					const hasActivePct = uploadPctNum >= 0 && uploadPctNum < 100;
					const hasSpinner = Boolean(document.querySelector('[role="progressbar"], .spinner, svg.animate-spin')) ||
						low.includes('mengunggah') || low.includes('uploading');
					// Still uploading if active <100 percent badge, spinner, OR attachment chip exists without loaded sharp <img> yet
					const uploading = hasActivePct || hasSpinner || (composerHasChip && !composerImgLoaded && !hasNewLoadedImg);
					let uploadErr = '';
					let uploadErrCount = 0;
					let specificUploadErr = false;
					for (const l of bodyText.split(/\r?\n/).map(s => s.trim()).filter(Boolean)) {
						if (l.length >= 160) continue;
						const ll = l.toLowerCase();
						if (isLowWarnLine(ll)) continue;
						if (isSpecificUploadErr(ll)) {
							uploadErrCount++;
							specificUploadErr = true;
							uploadErr = l;
						} else if (isGenericUploadErr(ll)) {
							uploadErrCount++;
							if (!specificUploadErr) uploadErr = l;
						}
					}
					return { composerImgLoaded, hasNewLoadedImg, composerHasChip, uploadPct, uploading, uploadErr, uploadErrCount, specificUploadErr };
				})()`, uploadErrScanJS, smartDomHelperJS, pickMainComposerJS, string(beforeImgSrcsJSON), sel.PromptInput), &imgState))

				if imgState.UploadErr != "" && (imgState.SpecificUploadErr || imgState.UploadErrCount > beforeUploadErrCount) && !(imgState.ComposerImgLoaded || imgState.HasNewLoadedImg) {
					if isCreditErrorText(imgState.UploadErr) {
						if liveCr, okLive := fa.bm.RefreshAccountCreditsLive(acc.ID); okLive && liveCr >= effectiveCreditsCost {
							fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Pesan kredit saat upload (%q) diabaikan karena kredit live "%s" masih %d cr.`, imgState.UploadErr, acc.Name, liveCr)})
						} else {
							_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
								if okLive {
									a.Credits = liveCr
								} else {
									a.Credits = 0
								}
								a.CreditsSynced = true
							})
							fa.emit("accounts", fa.store.GetAccounts())
							fa.bm.CloseChromeOnly(acc.ID)
							return GenerationResult{}, fmt.Errorf("%w: %s", ErrInsufficientCredits, imgState.UploadErr)
						}
					} else {
						return GenerationResult{}, fmt.Errorf("Gagal upload gambar ke Google Flow: %s", imgState.UploadErr)
					}
				}

				if imgState.UploadPct != "" && imgState.UploadPct != lastUploadPct {
					lastUploadPct = imgState.UploadPct
					onProgress(46, fmt.Sprintf("Upload gambar ke Flow %s...", imgState.UploadPct))
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Upload gambar Kartu #%d: %s...", card.Slot, imgState.UploadPct)})
				} else if time.Since(lastDiagUploadAt) >= 10*time.Second {
					lastDiagUploadAt = time.Now()
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Menunggu upload gambar 100%% (pct=%q, composerImg=%v, newImg=%v, uploading=%v)...", imgState.UploadPct, imgState.ComposerImgLoaded, imgState.HasNewLoadedImg, imgState.Uploading)})
				}

				if (imgState.ComposerImgLoaded || imgState.HasNewLoadedImg) && !imgState.Uploading {
					stableReadyTicks++
					// Require 2 consecutive clean checks (~1.6s) at 100% so Flow finishes unlocking the submit arrow
					if stableReadyTicks >= 2 {
						imgReady = true
						break
					}
				} else {
					stableReadyTicks = 0
				}
			}
			if !imgReady {
				return GenerationResult{}, fmt.Errorf("Upload gambar Kartu #%d ke Google Flow gagal/terlalu lama (>45 detik).", card.Slot)
			}
			fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[FLOW] Gambar Kartu #%d selesai diupload 100%%!", card.Slot)})
			_ = sleepCtx(ctx, 600*time.Millisecond)
		}
	}

	// Step 3: Type prompt RIGHT INSIDE the SAME "Apa yang ingin Anda buat?" composer box as the uploaded image!
	// Align prompt orientation/duration cues with active card settings (e.g. 9:16 Portrait vs 16:9 Landscape, 10s vs 8s)
	// and normalize newlines to spaces so Chromium CDP InsertText never breaks Slate/Lexical editors.
	onProgress(54, "Menulis prompt di kotak Flow...")
	cleanPrompt := alignPromptWithCardSettings(card.Prompt, card)
	if cleanPrompt == "" {
		cleanPrompt = strings.TrimSpace(card.Prompt)
	}
	if cleanPrompt == "" {
		return GenerationResult{}, fmt.Errorf(`%w: isi dulu di kotak prompt kartu atau sub-tab "Prompt & Default Flow"`, ErrEmptyPrompt)
	}
	// Mode B (Agent panel "Sesi tanpa judul") has NO 360p toggle in "Default video" settings, so it defaults to 720p (30 credits)
	// unless we explicitly instruct the Agent to render at 360p (10 credits)!
	if !settingsPill.Found && strings.EqualFold(renderRes, "360p") && !strings.Contains(strings.ToLower(cleanPrompt), "360p") {
		mName := "Omni 1.2 Flash"
		if len(preset.FlowTextMatch) > 0 {
			mName = preset.FlowTextMatch[0]
		}
		durVal := card.Duration
		if durVal <= 0 {
			durVal = preset.DefaultDuration
		}
		ratioVal := card.AspectRatio
		if ratioVal == "" {
			ratioVal = "9:16"
		}
		cleanPrompt = fmt.Sprintf("%s [Render settings: %s, 360p resolution (10 credits), %ds, %s, 1 output. Do NOT use 720p (30 credits).]", cleanPrompt, mName, durVal, ratioVal)
	}
	promptCheckPrefix := cleanPrompt
	if len(promptCheckPrefix) > 20 {
		promptCheckPrefix = promptCheckPrefix[:20]
	}

	var promptInfo struct {
		Found      bool    `json:"found"`
		Tag        string  `json:"tag"`
		HasOldText bool    `json:"hasOldText"`
		X          float64 `json:"x"`
		Y          float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
		%s
		%s
		const el = findMainPromptInput(%q);
		if (!el) return { found: false, tag: '', hasOldText: false, x: 0, y: 0 };
		el.scrollIntoView({ block: 'nearest', inline: 'nearest' });
		el.focus();
		const r = el.getBoundingClientRect();
		const raw = (el.value !== undefined ? el.value : el.innerText || '').trim();
		const low = raw.toLowerCase();
		const isPlaceholder = !raw || low.includes('apa yang ingin anda buat') || low.includes('what do you want to create');
		return {
			found: true,
			tag: el.tagName,
			hasOldText: !isPlaceholder && raw.length > 0,
			x: r.left + Math.min(60, Math.max(12, r.width / 2)),
			y: r.top + Math.min(24, Math.max(10, r.height / 2))
		};
	})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), &promptInfo))

	if !promptInfo.Found {
		var diag string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`location.href + ' | ' + (document.body ? document.body.innerText : '').replace(/\s+/g, ' ').slice(0, 180)`, &diag))
		fa.emit("log", LogEntry{Level: "warn", Message: "[FLOW] Diagnostik prompt: " + diag})
		return GenerationResult{}, fmt.Errorf(`Kolom prompt ("Apa yang ingin Anda buat?") tidak ditemukan.`)
	}

	// Click right inside the prompt box in the SAME composer as the uploaded image.
	// Only clear old text if real non-placeholder text is already present (never selectAll over an attached image!).
	_ = chromedp.Run(tabCtx,
		chromedp.MouseClickXY(promptInfo.X, promptInfo.Y),
		chromedp.Sleep(220*time.Millisecond),
	)
	if promptInfo.HasOldText {
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			%s
			const el = findMainPromptInput(%q);
			if (!el) return;
			el.focus();
			if (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT') {
				el.select();
			} else {
				const range = document.createRange();
				range.selectNodeContents(el);
				const sel = window.getSelection();
				sel.removeAllRanges();
				sel.addRange(range);
			}
		})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), nil),
			chromedp.KeyEvent("\b"),
			chromedp.Sleep(120*time.Millisecond),
		)
	}

	// Insert prompt via native CDP InsertText (Slate/Lexical/TipTap-friendly) + space/backspace nudge to sync React state!
	_ = chromedp.Run(tabCtx,
		cdpinput.InsertText(cleanPrompt),
		chromedp.Sleep(200*time.Millisecond),
		chromedp.KeyEvent(" "),
		chromedp.Sleep(80*time.Millisecond),
		chromedp.KeyEvent("\b"),
	)
	_ = sleepCtx(ctx, 350*time.Millisecond)

	// Verify prompt actually landed in the box; if not, try native Paste / execCommand('insertText') — NEVER raw el.textContent!
	var typedRes struct {
		Text   string `json:"text"`
		Method string `json:"method"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
		%s
		%s
		const el = findMainPromptInput(%q);
		if (!el) return { text: '', method: 'none' };
		const readVal = () => (el.value !== undefined ? el.value : el.innerText || '').trim();
		const pref = %q.toLowerCase();
		let v = readVal();
		if (v.toLowerCase().includes(pref)) {
			return { text: v.slice(0, 60), method: 'InsertText' };
		}
		el.focus();
		if (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT') {
			const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
			const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set;
			if (setter) setter.call(el, %q); else el.value = %q;
			el.dispatchEvent(new Event('input', { bubbles: true }));
			el.dispatchEvent(new Event('change', { bubbles: true }));
			v = readVal();
			return { text: v.slice(0, 60), method: 'NativeSetter' };
		}
		// Slate / Lexical / TipTap contenteditable: dispatch real ClipboardEvent paste first
		try {
			const dt = new DataTransfer();
			dt.setData('text/plain', %q);
			el.dispatchEvent(new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt }));
		} catch {}
		v = readVal();
		if (v.toLowerCase().includes(pref)) {
			return { text: v.slice(0, 60), method: 'PasteEvent' };
		}
		// Next fallback: execCommand('insertText') which fires real beforeinput/input in Chrome
		try {
			document.execCommand('insertText', false, %q);
		} catch {}
		v = readVal();
		return { text: v.slice(0, 60), method: v.toLowerCase().includes(pref) ? 'execCommand' : 'failed' };
	})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput, promptCheckPrefix, cleanPrompt, cleanPrompt, cleanPrompt, cleanPrompt), &typedRes))

	if typedRes.Text == "" || typedRes.Method == "failed" {
		return GenerationResult{}, fmt.Errorf(`Gagal mengetik prompt ke kotak "Apa yang ingin Anda buat?" (tag=%s).`, promptInfo.Tag)
	}
	fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Prompt terisi (%s via %s): "%s..."`, promptInfo.Tag, typedRes.Method, typedRes.Text)})
	if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
		return GenerationResult{}, err
	}

	// Keep promptPos alias for Step 6 fallback Enter
	promptPos := promptInfo

	// Snapshot existing video URLs & download buttons BEFORE clicking Generate
	var existingList []string
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('video')).map(v => v.currentSrc || v.src || (v.querySelector('source') && v.querySelector('source').src) || '').filter(Boolean)`, &existingList))
	existingVideos := map[string]bool{}
	for _, v := range existingList {
		existingVideos[v] = true
	}

	var existingDlCount int
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('button, a, [role="button"]')).filter(el => {
		const t = ((el.innerText || '') + ' ' + (el.getAttribute('aria-label') || '')).toLowerCase();
		return t.includes('download') || t.includes('unduh');
	}).length`, &existingDlCount))

	const flowErrorMatchJS = `
		const isFlowErrorLine = (l) => {
			if (!l || l.length > 360) return false;
			const low = l.toLowerCase();
			// Ignore dismissible "credits running low / hampir habis" info banner (account still has plenty of credits!)
			if (low.includes('hampir habis') || low.includes('running low') || low.includes('almost out of credits') ||
				low.includes('akan direset setiap bulan') || low.includes('reset every month') ||
				low.includes('tambah poin ai') || low.includes('isi ulang untuk menambah')) {
				return false;
			}
			return low.includes('terjadi error') || low.includes('terjadi kesalahan') ||
				low.includes('something went wrong') || low.includes('gagal membuat') ||
				low.includes('failed to generate') || low.includes('generation failed') ||
				low.includes('unable to generate') || low.includes('tidak dapat membuat') ||
				low.includes('kredit tidak cukup') || low.includes('kredit anda tidak cukup') ||
				low.includes('tidak memiliki cukup kredit') || low.includes('not enough credits') ||
				low.includes('don\'t have enough credits') || low.includes('do not have enough credits') ||
				low.includes('insufficient credits') || low.includes('kredit anda habis') ||
				low.includes('out of credits') || low.includes('get more credits to continue') ||
				low.includes('more credits to continue') || low.includes('upgrade or get more credits') ||
				low.includes('melanggar kebijakan') || low.includes('violates') ||
				low.includes('gagal mengunggah') || low.includes('upload failed') ||
				low.includes('quota exceeded') || low.includes('limit reached') ||
				low.includes('batas tercapai') ||
				low === 'coba lagi' || low === 'try again' ||
				low.startsWith('error terjadi error') || low.endsWith('terjadi error. coba lagi.');
		};
	`

	// Snapshot error count, thumb_up count, AND page tail STRICTLY BEFORE clicking Generate so instant errors (<1s)
	// are caught immediately WITHOUT ever misreading old chat messages from a reused project tab!
	var existingErrCount int
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
		%s
		const bodyText = document.body ? document.body.innerText : '';
		return bodyText.split(/\r?\n/).map(s => s.trim()).filter(isFlowErrorLine).length;
	})()`, flowErrorMatchJS), &existingErrCount))
	var existingThumbCount int
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`((document.body ? document.body.innerText : '').match(/\bthumb_up\b/gi) || []).length`, &existingThumbCount))
	var preSubmitTail string
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
		const bt = document.body ? document.body.innerText : '';
		const tail = bt.slice(Math.max(0, bt.length - 420));
		return tail.replace(/\s+/g, ' ').trim().slice(-200);
	})()`, &preSubmitTail))

	// Prepare isolated CDP download staging folder so clicking Flow's "Download -> 720p" saves cleanly
	stageDir := filepath.Join(fa.store.DataDir, "cdp_dl", fmt.Sprintf("card_%d", card.Slot))
	_ = os.RemoveAll(stageDir)
	_ = os.MkdirAll(stageDir, 0o755)
	_ = chromedp.Run(tabCtx, cdpbrowser.SetDownloadBehavior(cdpbrowser.SetDownloadBehaviorBehaviorAllow).WithDownloadPath(stageDir))

	// Listen to Network for newly generated video/mp4 responses (catches finished video even if <video> isn't mounted yet!)
	var netVidMu sync.Mutex
	var netVideoURL string
	_ = chromedp.Run(tabCtx, network.Enable())
	chromedp.ListenTarget(tabCtx, func(ev any) {
		if respEv, ok := ev.(*network.EventResponseReceived); ok && respEv.Response != nil {
			mime := strings.ToLower(respEv.Response.MimeType)
			u := respEv.Response.URL
			lu := strings.ToLower(u)
			if (strings.Contains(mime, "video/mp4") || strings.Contains(mime, "video/webm") || strings.Contains(lu, ".mp4")) &&
				!existingVideos[u] &&
				!strings.Contains(lu, "intro") && !strings.Contains(lu, "promo") && !strings.Contains(lu, "hero") {
				netVidMu.Lock()
				netVideoURL = u
				netVidMu.Unlock()
			}
		}
	})

	// Step 6: Wait if an image upload % is still finishing (Flow keeps arrow_forward dimmed until upload = 100%),
	// then click the composer's Generate / Arrow ("arrow_forward") button!
	// Works even when a long multi-paragraph prompt stretches the composer taller than 340px (e.g. Mode B right panel),
	// and NEVER touches left-sidebar buttons like "Buat koleksi" or "Buat avatar".
	uploadWaitEnd := time.Now().Add(15 * time.Second)
	for time.Now().Before(uploadWaitEnd) {
		var pctNow string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			for (const el of Array.from(document.querySelectorAll('div, span'))) {
				if (el.children.length > 0) continue;
				const txt = (el.textContent || '').trim();
				if (!/^\d{1,2}%$/.test(txt)) continue;
				const r0 = el.getBoundingClientRect();
				if (r0.width <= 0 || r0.height <= 0 || r0.top < 60 || r0.bottom > window.innerHeight - 50) continue;
				if (el.closest('button, [role="button"], header, nav, footer, textarea, input')) continue;
				return txt;
			}
			return '';
		})()`, &pctNow))
		if pctNow == "" {
			break
		}
		onProgress(58, fmt.Sprintf("Menunggu upload gambar selesai (%s)...", pctNow))
		if err := sleepCtx(ctx, 800*time.Millisecond); err != nil {
			return GenerationResult{}, err
		}
	}

	onProgress(60, "Menekan tombol Generate di Google Flow...")
	promptPrefix := promptCheckPrefix

	const findGenerateBtnJS = `(() => {
		%s
		%s
		const promptEl = findMainPromptInput(%q);
		const pRect = promptEl ? promptEl.getBoundingClientRect() : null;
		const isBadBtn = (t) => t.includes('koleksi') || t.includes('avatar') || t.includes('moodboard') || t.includes('beberapa') || t.includes('project baru') || t === 'add' || t === '+' || t === 'info';
		const isDisabled = (b) => Boolean(b.disabled) || b.getAttribute('aria-disabled') === 'true';

		// Helper: check whether a candidate button is in the composer region (NOT the left sidebar)
		const inComposerRegion = (r) => {
			if (r.width <= 0 || r.height <= 0) return false;
			if (pRect) {
				// Must be horizontally within/right of promptEl and vertically near/below promptEl
				if (r.left < pRect.left - 30) return false;
				if (r.top < pRect.top - 50 || r.top > pRect.bottom + 180) return false;
				return true;
			}
			return r.top > window.innerHeight * 0.35 && r.left > 240;
		};

		// Priority 1: Direct "arrow_forward" icon button (even inside custom div/span wrappers!)
		const arrowCandidates = [];
		for (const el of Array.from(document.querySelectorAll('button, [role="button"], span, i'))) {
			const txt = (el.textContent || '').trim().toLowerCase();
			const aria = (el.getAttribute('aria-label') || '').trim().toLowerCase();
			if (!txt.includes('arrow_forward') && !aria.includes('arrow_forward')) continue;
			const btn = el.closest('button, [role="button"]') || el;
			const r = btn.getBoundingClientRect();
			const fullT = ((btn.innerText || '') + ' ' + (btn.getAttribute('aria-label') || '')).trim().toLowerCase();
			if (!inComposerRegion(r) || isBadBtn(fullT)) continue;
			if (!arrowCandidates.includes(btn)) arrowCandidates.push(btn);
		}
		if (arrowCandidates.length > 0) {
			// Prefer enabled, then rightmost/bottom-most
			arrowCandidates.sort((a, b) => {
				const da = isDisabled(a) ? 1 : 0;
				const db = isDisabled(b) ? 1 : 0;
				if (da !== db) return da - db;
				const ra = a.getBoundingClientRect();
				const rb = b.getBoundingClientRect();
				return (rb.bottom + rb.right) - (ra.bottom + ra.right);
			});
			const pick = arrowCandidates[0];
			pick.scrollIntoView({ block: 'nearest', inline: 'nearest' });
			const r = pick.getBoundingClientRect();
			return {
				found: !isDisabled(pick),
				disabled: isDisabled(pick),
				insufficientCr: false,
				label: (pick.getAttribute('aria-label') || pick.innerText || 'arrow_forward').trim().replace(/\s+/g, ' ').slice(0, 28),
				x: r.left + r.width / 2,
				y: r.top + r.height / 2
			};
		}

		// Priority 2: Search within composer box (walking up from promptEl with generous height allowance)
		let box = findFlowComposerBox();
		if (!box && promptEl) {
			let cur = promptEl.parentElement;
			for (let i = 0; i < 8 && cur; i++) {
				const r = cur.getBoundingClientRect();
				if (r.height < window.innerHeight * 0.85 && cur.querySelectorAll('button, [role="button"]').length >= 2) {
					box = cur;
					break;
				}
				cur = cur.parentElement;
			}
		}
		const scope = box || document;
		const cBtns = Array.from(scope.querySelectorAll('button, [role="button"]')).filter(b => {
			const r = b.getBoundingClientRect();
			if (!inComposerRegion(r)) return false;
			const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).trim().toLowerCase();
			if (isBadBtn(t) || t.includes('video ·') || t.includes('nano banana') || t.includes('crop_') || t.includes('spark_off')) return false;
			return true;
		});

		const enabledBtns = cBtns.filter(b => !isDisabled(b));

		// Detect explicit out-of-credits ONLY inside THIS composer box (never from a bare "(i)" info icon on a warning banner or tooltip!).
		if (box && enabledBtns.length === 0) {
			const boxText = (box.innerText || '').toLowerCase();
			const isLowWarn = boxText.includes('hampir habis') || boxText.includes('running low');
			const hasExplicitCreditErr = !isLowWarn && (
				boxText.includes('kredit tidak cukup') || boxText.includes('not enough credits') ||
				boxText.includes('insufficient credits') || boxText.includes('kredit anda habis') ||
				boxText.includes('out of credits')
			);
			if (hasExplicitCreditErr) {
				return { found: false, disabled: true, insufficientCr: true, label: 'credit_block', x: 0, y: 0 };
			}
		}
		const matchBtn = enabledBtns.find(b => {
			const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).trim().toLowerCase();
			return t.includes('generate') || t.includes('kirim') || t.includes('send') || t === 'buat' || t === 'create';
		});
		if (matchBtn) {
			matchBtn.scrollIntoView({ block: 'nearest', inline: 'nearest' });
			const r = matchBtn.getBoundingClientRect();
			return { found: true, disabled: false, insufficientCr: false, label: (matchBtn.getAttribute('aria-label') || matchBtn.innerText || 'send').trim().slice(0, 28), x: r.left + r.width / 2, y: r.top + r.height / 2 };
		}

		// Fallback: rightmost enabled button inside THIS exact composer box
		if (box && enabledBtns.length > 0) {
			enabledBtns.sort((a, b) => b.getBoundingClientRect().right - a.getBoundingClientRect().right);
			const pick = enabledBtns[0];
			pick.scrollIntoView({ block: 'nearest', inline: 'nearest' });
			const r = pick.getBoundingClientRect();
			return { found: true, disabled: false, insufficientCr: false, label: (pick.getAttribute('aria-label') || pick.innerText || 'submit').trim().slice(0, 28), x: r.left + r.width / 2, y: r.top + r.height / 2 };
		}
		return { found: false, disabled: false, insufficientCr: false, label: '', x: 0, y: 0 };
	})()`

	checkPromptStillInBox := func() bool {
		var still bool
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			%s
			const el = findMainPromptInput(%q);
			if (!el) return false;
			const v = (el.value !== undefined ? el.value : el.innerText || '').trim();
			const low = v.toLowerCase();
			if (!v || low.includes('apa yang ingin anda buat') || low.includes('what do you want to create')) return false;
			const pref = %q.toLowerCase();
			if (pref && low.includes(pref)) return true;
			return v.length > 25;
		})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput, promptPrefix), &still))
		return still
	}

	// Dismiss low-credit warning banner again just in case it appeared after upload
	fa.dismissLowCreditWarningBanner(ctx, tabCtx)

	var genBtn struct {
		Found          bool    `json:"found"`
		Disabled       bool    `json:"disabled"`
		InsufficientCr bool    `json:"insufficientCr"`
		Label          string  `json:"label"`
		X              float64 `json:"x"`
		Y              float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(findGenerateBtnJS, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), &genBtn))

	if genBtn.InsufficientCr {
		// Verify live credits BEFORE ever zeroing credits or switching — prevents false positives on healthy accounts!
		if liveCr, okLive := fa.bm.RefreshAccountCreditsLive(acc.ID); okLive && liveCr >= effectiveCreditsCost {
			fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Abaikan deteksi kredit composer (%s) karena saldo live "%s" masih %d cr — lanjut submit...`, genBtn.Label, acc.Name, liveCr)})
			genBtn.InsufficientCr = false
		} else {
			_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
				if okLive {
					a.Credits = liveCr
				} else {
					a.Credits = 0
				}
				a.CreditsSynced = true
			})
			fa.emit("accounts", fa.store.GetAccounts())
			fa.bm.CloseChromeOnly(acc.ID)
			return GenerationResult{}, fmt.Errorf(`%w: akun "%s" kurang dari %d kredit`, ErrInsufficientCredits, acc.Name, effectiveCreditsCost)
		}
	}

	if genBtn.Found {
		fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik Generate (%s @ %.0f,%.0f)...`, genBtn.Label, genBtn.X, genBtn.Y)})
		_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(genBtn.X, genBtn.Y))
		_ = sleepCtx(ctx, 1200*time.Millisecond)
		if checkPromptStillInBox() {
			// Retry with direct DOM click on the arrow_forward button
			fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Prompt masih di kotak, coba klik DOM tombol arrow_forward..."})
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				for (const el of Array.from(document.querySelectorAll('button, [role="button"], span, i'))) {
					const t = ((el.textContent || '') + ' ' + (el.getAttribute('aria-label') || '')).toLowerCase();
					if (t.includes('arrow_forward')) {
						const btn = el.closest('button, [role="button"]') || el;
						const r = btn.getBoundingClientRect();
						if (r.width > 0 && r.height > 0 && !btn.disabled && btn.getAttribute('aria-disabled') !== 'true') {
							btn.click();
							return true;
						}
					}
				}
				return false;
			})()`, nil))
			_ = sleepCtx(ctx, 1200*time.Millisecond)
		}
	} else {
		fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[FLOW] Tombol Generate belum aktif (label=%q disabled=%v), coba Enter di composer...", genBtn.Label, genBtn.Disabled)})
	}

	if checkPromptStillInBox() {
		// Re-measure promptEl coordinates AFTER expansion, focus it, and send Enter
		var curPos struct {
			Found bool    `json:"found"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			%s
			const el = findMainPromptInput(%q);
			if (!el) return { found: false, x: 0, y: 0 };
			el.focus();
			const r = el.getBoundingClientRect();
			return { found: true, x: r.left + Math.min(40, r.width / 2), y: r.top + Math.min(24, r.height / 2) };
		})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), &curPos))
		if curPos.Found {
			promptPos.X, promptPos.Y = curPos.X, curPos.Y
		}
		fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Menekan Enter untuk kirim prompt..."})
		_ = chromedp.Run(tabCtx,
			chromedp.MouseClickXY(promptPos.X, promptPos.Y),
			chromedp.KeyEvent("\r"),
		)
		_ = sleepCtx(ctx, 1300*time.Millisecond)
	}

	// Final submit check: NEVER hang 5 minutes if prompt never left the composer box!
	if checkPromptStillInBox() {
		var hasCreditBlock bool
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const txt = (document.body ? document.body.innerText : '').toLowerCase();
			const cleaned = txt.replace(/kredit google flow anda hampir habis[\s\S]{0,200}/g, '').replace(/credits are running low[\s\S]{0,200}/g, '');
			return cleaned.includes('kredit tidak cukup') || cleaned.includes('not enough credits') ||
				cleaned.includes('insufficient credits') || cleaned.includes('kredit anda habis') ||
				cleaned.includes('out of credits');
		})()`, &hasCreditBlock))
		if hasCreditBlock {
			if liveCr, okLive := fa.bm.RefreshAccountCreditsLive(acc.ID); okLive && liveCr >= effectiveCreditsCost {
				fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf(`[FLOW] Prompt belum terkirim di "%s", tetapi saldo live masih %d cr (bukan habis kredit).`, acc.Name, liveCr)})
			} else {
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					if okLive {
						a.Credits = liveCr
					} else {
						a.Credits = 0
					}
					a.CreditsSynced = true
				})
				fa.emit("accounts", fa.store.GetAccounts())
				fa.bm.CloseChromeOnly(acc.ID)
				return GenerationResult{}, fmt.Errorf(`%w: akun "%s" tidak bisa submit prompt (kredit habis)`, ErrInsufficientCredits, acc.Name)
			}
		}
		var dbgShot []byte
		if errCap := chromedp.Run(tabCtx, chromedp.CaptureScreenshot(&dbgShot)); errCap == nil && len(dbgShot) > 0 {
			shotPath := filepath.Join(fa.store.DataDir, "debug_submit_fail.png")
			if os.WriteFile(shotPath, dbgShot, 0o644) == nil {
				fa.emit("log", LogEntry{Level: "warn", Message: "[FLOW] Screenshot debug disimpan: " + shotPath})
			}
		}
		return GenerationResult{}, fmt.Errorf(`Prompt belum terkirim dari kotak composer (tombol="%s", disabled=%v). Coba klik Generate lagi.`, genBtn.Label, genBtn.Disabled)
	}

	// Prompt successfully submitted! Save this exact Flow project URL + account ID immediately so if anything stalls
	// or download fails later, clicking Generate / Generate All resumes & downloads THIS video with 0 extra render credits!
	var submittedURL string
	_ = chromedp.Run(tabCtx, chromedp.Location(&submittedURL))
	if strings.Contains(submittedURL, "/project") {
		_, _ = fa.store.UpdateCard(card.Slot, func(c *Card) {
			c.FlowProjectURL = submittedURL
			c.FlowProjectAccID = acc.ID
		})
		fa.emit("cards", fa.store.GetCards())
	}

	clearPendingProject := func() {
		_, _ = fa.store.UpdateCard(card.Slot, func(c *Card) {
			c.FlowProjectURL = ""
			c.FlowProjectAccID = ""
		})
		fa.emit("cards", fa.store.GetCards())
	}

	// Step 7: Smart Interactive Poll — handles Flow's Model Radio (SS2), "Selalu setujui di project" (SS3),
	// detects errors/stalls accurately (NEVER killing an active render early!), and detects video completion!
	maxWait := time.Duration(cfg.Timeouts.GenerationMaxMs) * time.Millisecond
	if maxWait <= 0 || maxWait < 4*time.Minute {
		maxWait = 4 * time.Minute
	}
	if maxWait > 5*time.Minute {
		maxWait = 5 * time.Minute
	}
	pollInterval := time.Duration(cfg.Timeouts.PollIntervalMs) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = 2000 * time.Millisecond
	}

	// Count finished video cards in the main media grid (<video> or "play_circle*" cards WITHOUT a "%" progress badge).
	// Note: Flow renders video thumbnails via canvas/background-image/sibling layers (not always nested <img>),
	// so we distinguish generating vs finished strictly by presence/absence of a "%" render badge!
	const countPlayIconsJS = `(() => {
		const counted = new Set();
		for (const v of Array.from(document.querySelectorAll('video'))) {
			const r = v.getBoundingClientRect();
			if (r.width > 80 && r.height > 80 && r.top > 50 && r.left < window.innerWidth * 0.68) {
				counted.add(v);
			}
		}
		for (const el of Array.from(document.querySelectorAll('*'))) {
			if (el.children.length > 0) continue;
			const t = (el.textContent || '').trim().toLowerCase();
			if (t !== 'play_circle' && t !== 'play_circle_outline' && t !== 'play_circle_filled') continue;
			const r0 = el.getBoundingClientRect();
			if (r0.width <= 0 || r0.height <= 0 || r0.top < 50 || r0.left >= window.innerWidth * 0.68) continue;
			let cur = el.parentElement;
			for (let i = 0; i < 7 && cur; i++) {
				const r = cur.getBoundingClientRect();
				if (r.width >= 100 && r.height >= 100 && r.width <= 720 && r.height <= 800) {
					if (!/\b\d{1,3}%/.test(cur.innerText || '')) counted.add(cur);
					break;
				}
				cur = cur.parentElement;
			}
		}
		return counted.size;
	})()`

	var existingPlayCards int
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(countPlayIconsJS, &existingPlayCards))

	start := time.Now()
	lastDiagAt := time.Now()
	var foundVideoSrc string
	var hasNewVideoCard bool
	lastClickedModelChoice := ""
	lastClickedApprovalAt := time.Time{}
	autoReplyCount := 0
	lastAutoReplyAt := time.Time{}
	stableDoneTicks := 0
	bareRetryErrTicks := 0
	inPageRetryDone := false
	sawRenderPct := false
	sawRenderActive := false
	lastActiveAt := time.Now()
	lastSeenPct := ""
	lastPctChangeAt := time.Now()
	noProgressStallLimit := 75 * time.Second
	if settingsPill.Found {
		// Mode A (bottom composer) starts generating a visible card within ~5-12s; 45s with zero activity is a real stall!
		noProgressStallLimit = 45 * time.Second
	}
	const frozenPctStallLimit = 135 * time.Second

	for time.Since(start) < maxWait {
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return GenerationResult{}, err
		}
		elapsed := time.Since(start)

		// --- Auto-Handle SS 2 (MODE B ONLY): Model / Resolution Choice Radio inside right-hand "Sesi tanpa judul" Agent panel
		// NEVER run in Mode A and NEVER click video cards ("play_circle 360p") or back buttons ("arrow_back")! ---
		var modelChoice struct {
			Found bool    `json:"found"`
			Text  string  `json:"text"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		if !settingsPill.Found {
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				const cands = %s.map(s => s.toLowerCase());
				const want360 = %v;
				const radios = Array.from(document.querySelectorAll('[role="radio"], input[type="radio"], label, button, [role="button"], li, div')).filter(el => {
					if (el.dataset && el.dataset.flowModelPicked === '1') return false;
					if (el.disabled || el.getAttribute('aria-disabled') === 'true' || el.getAttribute('aria-checked') === 'true') return false;
					const r = el.getBoundingClientRect();
					// Strictly inside the RIGHT-HAND Mode B Agent panel!
					if (r.left < window.innerWidth * 0.45 || r.width < 60 || r.height < 18 || r.height > 76) return false;
					const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					if (!t || t.length > 110 || t.includes('radio_button_checked') || t.includes('play_circle') || t.includes('arrow_back') || t.includes('more_vert') || t.includes('favorite')) return false;
					if (el.children.length > 5) return false;
					if (want360 && (t.includes('360p') || t.includes('10 credits') || t.includes('10 kredit')) && (t.includes('credit') || t.includes('kredit') || t.includes('generate') || t.includes('use ') || t.includes('buat') || t.includes('pakai'))) return true;
					return (t.includes('use ') || t.includes('keep ') || t.includes('pakai ') || t.includes('gunakan ') || t.includes('credits') || t.includes('kredit')) &&
						(t.includes('omni') || t.includes('veo'));
				});
				// Sort tightest (smallest area) first so we click the exact option row, never a giant container
				radios.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
				const pickEl = (el) => {
					el.dataset.flowModelPicked = '1';
					el.scrollIntoView({ block: 'center', inline: 'nearest' });
					const r = el.getBoundingClientRect();
					return { found: true, text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 60), x: r.left + r.width / 2, y: r.top + r.height / 2 };
				};
				// Priority 1: explicitly pick 360p (10 credits) option whenever Flow offers options!
				if (want360) {
					const hit360 = radios.find(el => {
						const t = (el.innerText || '').toLowerCase();
						return (t.includes('360p') || t.includes('10 credits') || t.includes('10 kredit')) && !t.includes('30 credits') && !t.includes('30 kredit');
					});
					if (hit360) return pickEl(hit360);
				}
				for (const c of cands) {
					for (const el of radios) {
						const t = (el.innerText || '').trim();
						if (t.toLowerCase().includes(c)) {
							return pickEl(el);
						}
					}
				}
				return { found: false, text: '', x: 0, y: 0 };
			})()`, string(modelJSON), strings.EqualFold(renderRes, "360p")), &modelChoice))
		}

		if modelChoice.Found && modelChoice.Text != lastClickedModelChoice {
			lastClickedModelChoice = modelChoice.Text
			fa.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[FLOW] Memilih opsi hemat otomatis: "%s"`, modelChoice.Text),
			})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(modelChoice.X, modelChoice.Y))
			_ = sleepCtx(ctx, 900*time.Millisecond)
			// Also trigger DOM .click() on the picked radio if Flow didn't auto-submit it yet
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const list = Array.from(document.querySelectorAll('[data-flow-model-picked="1"]'));
				const el = list[list.length - 1];
				if (el && document.body.contains(el)) el.click();
			})()`, nil))
			_ = sleepCtx(ctx, 1000*time.Millisecond)
			// Snapshot updated tail/err count so an earlier "requires 30 credits... choose one of the options below" doesn't falsely abort!
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				const bodyText = document.body ? document.body.innerText : '';
				return bodyText.split(/\r?\n/).map(s => s.trim()).filter(isFlowErrorLine).length;
			})()`, flowErrorMatchJS), &existingErrCount))
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const bt = document.body ? document.body.innerText : '';
				const tail = bt.slice(Math.max(0, bt.length - 420));
				return tail.replace(/\s+/g, ' ').trim().slice(-200);
			})()`, &preSubmitTail))
			continue
		}

		// --- Auto-Handle SS 3: Credit Approval ("check Selalu setujui di project" / "check Setujui") ---
		// Flow renders these 3 rows ("check Setujui", "check Selalu setujui di project", "close Tolak") as clickable DIV/LI/BUTTON!
		// Always include div & li, pick the tightest matching row, scrollIntoView, and click via CDP MouseClickXY + DOM .click()!
		if time.Since(lastClickedApprovalAt) >= 3500*time.Millisecond {
			var approveBtn struct {
				Found bool    `json:"found"`
				Tag   string  `json:"tag"`
				Text  string  `json:"text"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const bodyLow = (document.body ? document.body.innerText : '').toLowerCase();
				// Only run when an active approval prompt with "Tolak"/"Reject" is currently visible!
				if (!bodyLow.includes('tolak') && !bodyLow.includes('reject')) {
					return { found: false, tag: '', text: '', x: 0, y: 0 };
				}
				const cands = Array.from(document.querySelectorAll('button, [role="button"], li, div')).filter(el => {
					if (el.disabled || el.getAttribute('aria-disabled') === 'true') return false;
					const r = el.getBoundingClientRect();
					if (r.width < 50 || r.height < 22 || r.height > 76) return false;
					if (el.children.length > 6) return false;
					const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
					if (!t || t.length > 65 || t.includes('tolak') || t.includes('reject') || t.includes('menggunakan') || t.includes('kredit')) return false;
					return true;
				});
				// Prefer tightest (smallest area) element so we hit the actual row rather than an outer container
				cands.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
				const priority = ['selalu setujui di project', 'always approve in project', 'always approve', 'setujui', 'approve'];
				for (const needle of priority) {
					for (const b of cands) {
						const t = (b.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (t.includes(needle) && !t.includes('disetujui') && !t.includes('approved')) {
							const clickTarget = b.closest('button, [role="button"], li') || b;
							clickTarget.setAttribute('data-flow-approve-target', '1');
							clickTarget.scrollIntoView({ block: 'center', inline: 'nearest' });
							const r = clickTarget.getBoundingClientRect();
							return {
								found: true,
								tag: clickTarget.tagName,
								text: (clickTarget.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 48),
								x: r.left + r.width / 2,
								y: r.top + r.height / 2
							};
						}
					}
				}
				return { found: false, tag: '', text: '', x: 0, y: 0 };
			})()`, &approveBtn))

			if approveBtn.Found {
				lastClickedApprovalAt = time.Now()
				fa.emit("log", LogEntry{
					Level:   "success",
					Message: fmt.Sprintf(`[FLOW] Klik persetujuan otomatis (%s): "%s" @ %.0f,%.0f`, approveBtn.Tag, approveBtn.Text, approveBtn.X, approveBtn.Y),
				})
				_ = chromedp.Run(tabCtx,
					cdpinput.DispatchMouseEvent(cdpinput.MouseMoved, approveBtn.X, approveBtn.Y),
					chromedp.Sleep(120*time.Millisecond),
					chromedp.MouseClickXY(approveBtn.X, approveBtn.Y),
				)
				_ = sleepCtx(ctx, 900*time.Millisecond)
				// If "Tolak" is STILL visible, also fire native DOM click + MouseEvent bubbling on the target (and its parent)!
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const low = (document.body ? document.body.innerText : '').toLowerCase();
					if (!low.includes('tolak') && !low.includes('reject')) return;
					const list = Array.from(document.querySelectorAll('[data-flow-approve-target="1"]'));
					const b = list[list.length - 1];
					if (b && document.body.contains(b)) {
						b.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
						b.dispatchEvent(new MouseEvent('mouseup', { bubbles: true, cancelable: true }));
						b.click();
						if (b.parentElement) b.parentElement.click();
					}
				})()`, nil))
				_ = sleepCtx(ctx, 1000*time.Millisecond)
			}
		}

		// Check network-captured MP4 first
		netVidMu.Lock()
		if netVideoURL != "" && !existingVideos[netVideoURL] {
			foundVideoSrc = netVideoURL
		}
		netVidMu.Unlock()

		var pollState struct {
			Videos              []string `json:"videos"`
			PlayCards           int      `json:"playCards"`
			GeneratingCards     int      `json:"generatingCards"`
			DlBtnCount          int      `json:"dlBtnCount"`
			ThumbUpCount        int      `json:"thumbUpCount"`
			FlowPct             string   `json:"flowPct"`
			AgentStillRunning   bool     `json:"agentStillRunning"`
			AgentStartedRender  bool     `json:"agentStartedRender"`
			HasLoadingIndicator bool     `json:"hasLoadingIndicator"`
			AgentAskingConfirm  bool     `json:"agentAskingConfirm"`
			AgentTail           string   `json:"agentTail"`
			ErrorBanner         string   `json:"errorBanner"`
			ErrorCount          int      `json:"errorCount"`
			FailedCardText      string   `json:"failedCardText"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			%s
			const videos = Array.from(document.querySelectorAll('video'))
				.filter(v => { const r = v.getBoundingClientRect(); return r.width > 80 && r.height > 80 && r.top > 50; })
				.map(v => v.currentSrc || v.src || (v.querySelector('source') && v.querySelector('source').src) || '')
				.filter(Boolean);
			const bodyText = document.body ? document.body.innerText : '';
			const thumbUpCount = (bodyText.match(/\bthumb_up\b/gi) || []).length;
			const tailText = bodyText.slice(Math.max(0, bodyText.length - 420));
			const lowTail = tailText.toLowerCase();
			const agentStillRunning = tailText.includes('Hentikan') || /\bstop\b/i.test(tailText.slice(Math.max(0, tailText.length - 180)));
			const hasFailedCardIcons = lowTail.includes('refresh') && lowTail.includes('undo') && lowTail.includes('delete_forever');
			const agentStartedRender = !hasFailedCardIcons && (
				lowTail.includes('started generating') || lowTail.includes('mulai membuat') ||
				lowTail.includes('sedang membuat') || lowTail.includes('generating your') ||
				lowTail.includes('creating your video') || lowTail.includes('making your video') ||
				lowTail.includes('membuat video') || lowTail.includes('sedang diproses') ||
				lowTail.includes('working on') || lowTail.includes('generating a ') ||
				lowTail.includes('generating the ')
			);

			// Detect active loading/rendering spinners, progress bars, shimmer/skeleton tiles, or "Membuat/Generating" text in the LEFT workspace!
			let hasLoadingIndicator = false;
			for (const el of Array.from(document.querySelectorAll('[role="progressbar"], progress, svg.animate-spin, [class*="shimmer" i], [class*="skeleton" i], [class*="spinner" i]'))) {
				const r = el.getBoundingClientRect();
				if (r.width >= 16 && r.height >= 16 && r.top > 50 && r.left < window.innerWidth * 0.68) {
					hasLoadingIndicator = true;
					break;
				}
			}
			if (!hasLoadingIndicator) {
				for (const el of Array.from(document.querySelectorAll('div, span, p'))) {
					if (el.children.length > 0) continue;
					const t = (el.textContent || '').trim().toLowerCase();
					if (!t || t.length > 36) continue;
					if (t.includes('generating') || t.includes('rendering') || t.includes('mengantre') || t.includes('queued') || t === 'membuat...' || t.startsWith('membuat video')) {
						const r = el.getBoundingClientRect();
						if (r.width > 0 && r.height > 0 && r.top > 60 && r.left < window.innerWidth * 0.68 && !el.closest('textarea, input')) {
							hasLoadingIndicator = true;
							break;
						}
					}
				}
			}

			// Strip Flow's composer placeholder ("Apa yang ingin Anda buat?") before checking if the Agent asked a question ending in "?"
			const replyOnlyTail = lowTail
				.replace(/apa yang ingin anda buat\?/g, '')
				.replace(/what do you want to create\?/g, '')
				.replace(/google flow dapat membuat kesalahan[\s\S]*/g, '')
				.replace(/google flow can make mistakes[\s\S]*/g, '')
				.trim();
			const agentAskingConfirm = !agentStillRunning && !agentStartedRender && !hasLoadingIndicator && (
				replyOnlyTail.includes('would you like') || replyOnlyTail.includes('instead?') ||
				replyOnlyTail.includes('shall i') || replyOnlyTail.includes('do you want') ||
				replyOnlyTail.includes('proceed?') || replyOnlyTail.includes('continue?') ||
				replyOnlyTail.includes('please specify') || replyOnlyTail.includes('could you clarify') ||
				replyOnlyTail.includes('let me know') || replyOnlyTail.includes('apakah anda ingin') ||
				replyOnlyTail.includes('ingin saya') || replyOnlyTail.includes('lanjutkan?') ||
				replyOnlyTail.includes('bisa sebutkan') || /\?\s*(?:thumb_up|content_copy|$)/.test(replyOnlyTail)
			);

			// Inspect every play_circle card & rendering tile in the LEFT media grid:
			// distinguish FINISHED cards (sharp <img>/<video>, no %%) vs GENERATING cards (blurred grey box / shows 0%%..99%%)!
			// NEVER read stray percentages (like canvas zoom "20%%" or prompt text) from document.body!
			const finishedSet = new Set();
			const generatingSet = new Set();
			let flowPct = '';
			for (const v of Array.from(document.querySelectorAll('video'))) {
				const r = v.getBoundingClientRect();
				if (r.width > 80 && r.height > 80 && r.top > 50 && r.left < window.innerWidth * 0.68) {
					finishedSet.add(v);
				}
			}
			for (const el of Array.from(document.querySelectorAll('*'))) {
				if (el.children.length > 0) continue;
				const t = (el.textContent || '').trim().toLowerCase();
				if (t !== 'play_circle' && t !== 'play_circle_outline' && t !== 'play_circle_filled') continue;
				const r0 = el.getBoundingClientRect();
				if (r0.width <= 0 || r0.height <= 0 || r0.top < 50 || r0.left >= window.innerWidth * 0.68) continue;
				let cur = el.parentElement;
				for (let i = 0; i < 7 && cur; i++) {
					const r = cur.getBoundingClientRect();
					if (r.width >= 100 && r.height >= 100 && r.width <= 720 && r.height <= 800) {
						const cardTxt = cur.innerText || '';
						const pm = cardTxt.match(/\b(\d{1,3})%%/);
						if (!pm) {
							finishedSet.add(cur);
						} else {
							generatingSet.add(cur);
							if (!flowPct) flowPct = pm[1] + '%%';
						}
						break;
					}
					cur = cur.parentElement;
				}
			}
			// Also detect rendering tile in the left media workspace that shows a standalone "XX%%" badge BEFORE play_circle appears
			// (strictly inside a large card >= 100x100 on the left side, NEVER zoom controls, toolbar buttons, or chat text!)
			if (!flowPct) {
				for (const el of Array.from(document.querySelectorAll('div, span'))) {
					if (el.children.length > 0) continue;
					const txt = (el.textContent || '').trim();
					if (!/^\d{1,2}%%$/.test(txt)) continue;
					const r0 = el.getBoundingClientRect();
					if (r0.width <= 0 || r0.height <= 0 || r0.top < 70 || r0.bottom > window.innerHeight - 60 || r0.left >= window.innerWidth * 0.66) continue;
					// Exclude zoom/toolbar controls (small button ancestors or near bottom toolbar)
					if (el.closest('button, [role="button"], header, nav, footer, textarea, input')) continue;
					let cur = el.parentElement;
					for (let i = 0; i < 6 && cur; i++) {
						const r = cur.getBoundingClientRect();
						if (r.width >= 110 && r.height >= 110 && r.width <= 720 && r.height <= 800) {
							generatingSet.add(cur);
							flowPct = txt;
							break;
						}
						cur = cur.parentElement;
					}
					if (flowPct) break;
				}
			}
			const playCards = finishedSet.size;
			const generatingCards = generatingSet.size;
			const dlBtnCount = Array.from(document.querySelectorAll('button, a, [role="button"]')).filter(el => {
				const t = ((el.innerText || '') + ' ' + (el.getAttribute('aria-label') || '')).toLowerCase();
				return t.includes('download') || t.includes('unduh');
			}).length;
			const errLines = bodyText.split(/\r?\n/).map(s => s.trim()).filter(isFlowErrorLine);
			const descErrLines = errLines.filter(l => {
				const ll = l.toLowerCase();
				return ll !== 'coba lagi' && ll !== 'try again';
			});
			const errorBanner = descErrLines.length > 0
				? descErrLines[descErrLines.length - 1]
				: (errLines.length > 0 ? errLines[errLines.length - 1] : '');
			// If a Mode A failed card (refresh + undo + delete_forever) is visible, extract its EXACT inner message
			// (e.g. "Kami mendapati aktivitas yang tidak biasa..." vs "Konten ini melanggar kebijakan...")!
			let failedCardText = '';
			if (hasFailedCardIcons) {
				const delNodes = Array.from(document.querySelectorAll('button, [role="button"], span, i')).filter(el => {
					const t = (el.textContent || '').trim().toLowerCase();
					return t === 'delete_forever';
				});
				for (let idx = delNodes.length - 1; idx >= 0; idx--) {
					let cur = delNodes[idx].parentElement;
					for (let i = 0; i < 8 && cur; i++) {
						const r = cur.getBoundingClientRect();
						if (r.width >= 100 && r.height >= 80 && r.width <= 720 && r.height <= 800) {
							const raw = (cur.innerText || '')
								.replace(/\b(refresh|undo|delete_forever|warning|error|report_problem)\b/gi, ' ')
								.replace(/\s+/g, ' ')
								.trim();
							if (raw.length > 4) {
								failedCardText = raw.slice(0, 220);
								break;
							}
						}
						cur = cur.parentElement;
					}
					if (failedCardText) break;
				}
			}
			const agentTail = tailText.replace(/\s+/g, ' ').trim().slice(-200);
			return { videos, playCards, generatingCards, dlBtnCount, thumbUpCount, flowPct, agentStillRunning, agentStartedRender, hasLoadingIndicator, agentAskingConfirm, agentTail, errorBanner, errorCount: errLines.length, failedCardText };
		})()`, flowErrorMatchJS), &pollState))

		// ALWAYS check NEW credit errors & Flow error banners BEFORE autoReply so we NEVER reply to an out-of-credits or errored account,
		// while strictly comparing against preSubmitTail & existingErrCount so stale text in a reused project tab NEVER causes a false switch!
		tailChanged := pollState.AgentTail != "" && pollState.AgentTail != preSubmitTail
		hasNewErrLine := pollState.ErrorBanner != "" && pollState.ErrorCount > existingErrCount
		hasNewAgentReply := tailChanged || pollState.ThumbUpCount > existingThumbCount
		creditErrDetected := (hasNewErrLine && isCreditErrorText(pollState.ErrorBanner)) ||
			(hasNewAgentReply && isCreditErrorText(pollState.AgentTail))
		// If Mode B says "requires 30 credits ... or choose one of the options below:" while we want 360p (10 credits),
		// do NOT kill the account yet on the first try — let autoReply instruct Flow to generate at 360p (10 credits)!
		combinedCreditMsg := strings.ToLower(pollState.ErrorBanner + " " + pollState.AgentTail)
		offeredCheaperOptions := strings.EqualFold(renderRes, "360p") &&
			(strings.Contains(combinedCreditMsg, "choose one of the options") || strings.Contains(combinedCreditMsg, "pilih salah satu opsi") || strings.Contains(combinedCreditMsg, "requires 30 credits"))
		if creditErrDetected && offeredCheaperOptions && autoReplyCount == 0 {
			creditErrDetected = false
			pollState.AgentAskingConfirm = true
		}
		if creditErrDetected && pollState.GeneratingCards == 0 && pollState.PlayCards <= existingPlayCards {
			errMsg := pollState.ErrorBanner
			if errMsg == "" {
				errMsg = "You can upgrade or get more credits to continue."
			}
			clearPendingProject()
			// Sync real remaining credits if readable (e.g. 20 cr < 30 cr Mode B cost), otherwise set 0 so user sees accurate status.
			if liveCr, okLive := fa.bm.RefreshAccountCreditsLive(acc.ID); okLive {
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					a.Credits = liveCr
					a.CreditsSynced = true
				})
			} else {
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					a.Credits = 0
					a.CreditsSynced = true
				})
			}
			fa.emit("accounts", fa.store.GetAccounts())
			fa.bm.CloseChromeOnly(acc.ID)
			return GenerationResult{}, fmt.Errorf(`%w: %s`, ErrInsufficientCredits, errMsg)
		}

		tailLowForErr := strings.ToLower(pollState.AgentTail)
		hasModeAFailedCard := hasNewAgentReply &&
			strings.Contains(tailLowForErr, "refresh") &&
			strings.Contains(tailLowForErr, "undo") &&
			strings.Contains(tailLowForErr, "delete_forever")
		tailHasFlowErr := hasModeAFailedCard || (hasNewAgentReply && (strings.Contains(tailLowForErr, "terjadi error") ||
			strings.Contains(tailLowForErr, "terjadi kesalahan") ||
			strings.Contains(tailLowForErr, "something went wrong") ||
			strings.Contains(tailLowForErr, "failed to generate") ||
			strings.Contains(tailLowForErr, "gagal membuat")))
		isRenderIdle := pollState.GeneratingCards == 0 && !pollState.HasLoadingIndicator && pollState.PlayCards <= existingPlayCards
		if isRenderIdle && (hasNewErrLine || tailHasFlowErr) {
			errLow := strings.ToLower(strings.TrimSpace(pollState.ErrorBanner))
			isBareRetryOnly := !tailHasFlowErr && (errLow == "coba lagi" || errLow == "try again")
			if isBareRetryOnly {
				bareRetryErrTicks++
			} else {
				bareRetryErrTicks = 2
			}
			if bareRetryErrTicks >= 2 {
				errText := pollState.ErrorBanner
				if hasModeAFailedCard && strings.TrimSpace(pollState.FailedCardText) != "" {
					errText = strings.TrimSpace(pollState.FailedCardText)
				}
				if errText == "" {
					if hasModeAFailedCard {
						errText = "Kartu render gagal di Google Flow (refresh/undo)"
					} else {
						errText = "Terjadi error. Coba lagi."
					}
				}
				lowErrTxt := strings.ToLower(errText)
				isPolicyBlock := strings.Contains(lowErrTxt, "melanggar kebijakan") ||
					strings.Contains(lowErrTxt, "kebijakan") ||
					strings.Contains(lowErrTxt, "violat") ||
					strings.Contains(lowErrTxt, "policy") ||
					strings.Contains(lowErrTxt, "guidelines") ||
					strings.Contains(lowErrTxt, "pedoman") ||
					strings.Contains(lowErrTxt, "unsafe") ||
					strings.Contains(lowErrTxt, "harmful") ||
					strings.Contains(lowErrTxt, "tidak aman") ||
					strings.Contains(lowErrTxt, "prohibited") ||
					strings.Contains(lowErrTxt, "tidak diizinkan") ||
					strings.Contains(lowErrTxt, "not allowed") ||
					strings.Contains(lowErrTxt, "sensitive") ||
					strings.Contains(lowErrTxt, "sensitif")
				isUnusualActivity := strings.Contains(lowErrTxt, "aktivitas yang tidak biasa") ||
					strings.Contains(lowErrTxt, "unusual activity")
				// Before switching away from a healthy account on a generic "Terjadi error. Coba lagi." hiccup,
				// click Flow's own "Coba lagi" / "Try again" button ONCE on the same account (never on policy or unusual activity)!
				if !inPageRetryDone && !isPolicyBlock && !isUnusualActivity {
					var retryBtn struct {
						Found bool    `json:"found"`
						X     float64 `json:"x"`
						Y     float64 `json:"y"`
					}
					_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
						const btns = Array.from(document.querySelectorAll('button, [role="button"]')).filter(b => {
							const r = b.getBoundingClientRect();
							if (r.width < 24 || r.height < 16 || b.disabled) return false;
							const t = (b.innerText || '').trim().toLowerCase();
							return t === 'coba lagi' || t === 'try again' || t === 'retry';
						});
						if (btns.length === 0) return { found: false, x: 0, y: 0 };
						const pick = btns[btns.length - 1];
						const r = pick.getBoundingClientRect();
						return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
					})()`, &retryBtn))
					if retryBtn.Found {
						inPageRetryDone = true
						bareRetryErrTicks = 0
						existingErrCount = pollState.ErrorCount
						preSubmitTail = pollState.AgentTail
						fa.emit("log", LogEntry{
							Level:   "info",
							Message: fmt.Sprintf("[FLOW] Flow tampilkan %q — coba klik tombol \"Coba lagi\" 1x di akun yang sama dulu...", errText),
						})
						_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(retryBtn.X, retryBtn.Y))
						_ = sleepCtx(ctx, 2500*time.Millisecond)
						continue
					}
				}
				clearPendingProject()
				if isPolicyBlock {
					fa.emit("log", LogEntry{
						Level:   "error",
						Message: fmt.Sprintf("[FILTER KONTEN] Kartu #%d ditolak kebijakan Google Flow: %q — stop tanpa pindah akun (ganti foto/nama produk lalu coba lagi).", card.Slot, errText),
					})
					return GenerationResult{}, fmt.Errorf("%w: %s", ErrContentPolicy, errText)
				}
				if isUnusualActivity {
					fa.emit("log", LogEntry{
						Level:   "warn",
						Message: fmt.Sprintf("[FLOW] Akun %q kena batas sementara Google Flow (%q) — istirahatkan & pindah ke akun sehat lain...", acc.Name, errText),
					})
					return GenerationResult{}, fmt.Errorf("%w: %s", ErrUnusualActivity, errText)
				}
				fa.emit("log", LogEntry{
					Level:   "warn",
					Message: fmt.Sprintf("[FLOW] Terdeteksi error di layar Flow (%ds, err=%d>%d): %q — batalkan & pindah akun...", int(elapsed.Seconds()), pollState.ErrorCount, existingErrCount, errText),
				})
				return GenerationResult{}, fmt.Errorf("Google Flow error: %s", errText)
			}
		} else {
			bareRetryErrTicks = 0
		}

		// If Mode B Flow Agent stopped to ask a clarifying question (e.g. "Would you like to generate it at 720p instead?" or placeholder location question)
		// or waits after a radio option is checked instead of rendering video, automatically reply to confirm & start immediately!
		// NEVER auto-reply if Flow already started generating a video card on the left!
		shouldAutoReply := pollState.AgentAskingConfirm || (pollState.ThumbUpCount > existingThumbCount && !pollState.AgentStartedRender && !pollState.HasLoadingIndicator)
		if autoReplyCount < 3 && elapsed >= 4*time.Second &&
			(lastAutoReplyAt.IsZero() || time.Since(lastAutoReplyAt) >= 10*time.Second) &&
			shouldAutoReply &&
			pollState.FlowPct == "" &&
			pollState.GeneratingCards == 0 &&
			!pollState.HasLoadingIndicator &&
			!pollState.AgentStillRunning &&
			pollState.PlayCards <= existingPlayCards &&
			foundVideoSrc == "" {
			autoReplyCount++
			lastAutoReplyAt = time.Now()
			existingThumbCount = pollState.ThumbUpCount
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[FLOW] Agen Flow meminta konfirmasi (%d/3) → menjawab otomatis untuk langsung render! (%s)", autoReplyCount, pollState.AgentTail),
			})
			pFlow := PresetByID(card.Model)
			modelShort := pFlow.Label
			if len(pFlow.FlowTextMatch) > 0 {
				modelShort = pFlow.FlowTextMatch[0]
			}
			activeRatio := card.AspectRatio
			if activeRatio == "" {
				activeRatio = pFlow.DefaultAspectRatio
			}
			activeDur := card.Duration
			if activeDur <= 0 {
				activeDur = pFlow.DefaultDuration
			}
			// Accept Flow's suggested defaults & explicitly enforce 360p (10 credits) when using Hemat preset so Mode B never spends 30 cr!
			resDirective := ""
			if strings.EqualFold(renderRes, "360p") {
				resDirective = " at 360p resolution (10 credits, NOT 720p)"
			}
			followUp := fmt.Sprintf("Yes, please proceed immediately using %s%s (%ds, %s, 1 output) based on the uploaded product image. Use natural creative choices for any unspecified details or placeholders and generate the video right now without asking further questions.", modelShort, resDirective, activeDur, activeRatio)
			var fPos struct {
				Found bool    `json:"found"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				%s
				const el = findMainPromptInput(%q);
				if (!el) return { found: false, x: 0, y: 0 };
				el.focus();
				const r = el.getBoundingClientRect();
				return { found: true, x: r.left + Math.min(40, r.width / 2), y: r.top + Math.min(20, r.height / 2) };
			})()`, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), &fPos))
			if fPos.Found {
				_ = chromedp.Run(tabCtx,
					chromedp.MouseClickXY(fPos.X, fPos.Y),
					chromedp.Sleep(200*time.Millisecond),
					cdpinput.InsertText(followUp),
					chromedp.Sleep(200*time.Millisecond),
					chromedp.KeyEvent(" "),
					chromedp.KeyEvent("\b"),
					chromedp.Sleep(250*time.Millisecond),
				)
				var fBtn struct {
					Found bool    `json:"found"`
					X     float64 `json:"x"`
					Y     float64 `json:"y"`
				}
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(findGenerateBtnJS, smartDomHelperJS, pickMainComposerJS, sel.PromptInput), &fBtn))
				if fBtn.Found {
					_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(fBtn.X, fBtn.Y))
				} else {
					_ = chromedp.Run(tabCtx, chromedp.KeyEvent("\r"))
				}
				_ = sleepCtx(ctx, 1500*time.Millisecond)
				continue
			}
		}

		for _, src := range pollState.Videos {
			if !existingVideos[src] {
				foundVideoSrc = src
				break
			}
		}

		if pollState.FlowPct != "" || pollState.GeneratingCards > 0 {
			sawRenderPct = true
			sawRenderActive = true
			lastActiveAt = time.Now()
			if pollState.FlowPct != "" && pollState.FlowPct != lastSeenPct {
				lastSeenPct = pollState.FlowPct
				lastPctChangeAt = time.Now()
			}
		}
		if pollState.HasLoadingIndicator || pollState.AgentStillRunning {
			sawRenderActive = true
			lastActiveAt = time.Now()
		} else if pollState.AgentStartedRender {
			sawRenderActive = true
		}

		// Fast fail if Mode A composer remained in Image mode ("Nano Banana" / "Imagen") with zero video activity!
		// Do NOT gate on !sawRenderActive because Nano Banana's brief image-generation spinner can flip sawRenderActive=true!
		if elapsed >= 15*time.Second &&
			pollState.GeneratingCards == 0 && !pollState.HasLoadingIndicator && pollState.PlayCards <= existingPlayCards && foundVideoSrc == "" &&
			(strings.Contains(strings.ToLower(pollState.AgentTail), "nano banana") || strings.Contains(strings.ToLower(pollState.AgentTail), "imagen")) {
			clearPendingProject()
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[FLOW] Composer masih di mode Gambar (Nano Banana) setelah %ds (tidak merender video) — batalkan & pindah akun...", int(elapsed.Seconds())),
			})
			return GenerationResult{}, fmt.Errorf("Composer Flow masih di mode Gambar (Nano Banana), gagal beralih ke Video")
		}

		// Fast fail at >=12s if Flow disabled submit by replacing "arrow_forward" with an "info" icon (and nothing is rendering):
		if !sawRenderActive && elapsed >= 12*time.Second &&
			pollState.GeneratingCards == 0 && !pollState.HasLoadingIndicator &&
			pollState.PlayCards <= existingPlayCards && foundVideoSrc == "" &&
			!strings.Contains(strings.ToLower(pollState.AgentTail), "arrow_forward") &&
			strings.Contains(strings.ToLower(pollState.AgentTail), " info ") {
			if liveCr, okLive := fa.bm.RefreshAccountCreditsLive(acc.ID); okLive && liveCr < effectiveCreditsCost {
				clearPendingProject()
				fa.bm.CloseChromeOnly(acc.ID)
				return GenerationResult{}, fmt.Errorf(`%w: akun "%s" hanya tersisa %d kredit (butuh %d cr)`, ErrInsufficientCredits, acc.Name, liveCr, effectiveCreditsCost)
			}
			clearPendingProject()
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf(`[FLOW] Tombol submit Flow terkunci/ikon "info" setelah %ds (%s) — pindah ke akun lain...`, int(elapsed.Seconds()), pollState.AgentTail),
			})
			return GenerationResult{}, fmt.Errorf("Flow menonaktifkan tombol Generate (ikon info — kemungkinan durasi/setelan/batas akun)")
		}

		// Reset stall clock if autoReply just sent a confirmation so Flow gets fresh time to start rendering!
		idleTooLong := (!sawRenderActive && elapsed >= noProgressStallLimit) ||
			(sawRenderActive && !sawRenderPct && time.Since(lastActiveAt) >= noProgressStallLimit)
		if !lastAutoReplyAt.IsZero() && time.Since(lastAutoReplyAt) < 35*time.Second {
			// Give Flow up to 35s after our confirmation reply before declaring no-progress stall
		} else if idleTooLong &&
			pollState.GeneratingCards == 0 &&
			pollState.FlowPct == "" &&
			!pollState.HasLoadingIndicator &&
			!pollState.AgentStartedRender &&
			pollState.PlayCards <= existingPlayCards &&
			foundVideoSrc == "" &&
			!pollState.AgentStillRunning {
			// Flow genuinely NEVER started rendering (no spinner, no shimmer, no AgentStartedRender, no %) for 90s ->
			// clear pending project and switch cleanly to another healthy account!
			clearPendingProject()
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[FLOW] Render belum juga dimulai setelah %d detik (gen=0, loading=false, done=%d) — pindah ke akun lain...", int(elapsed.Seconds()), pollState.PlayCards),
			})
			return GenerationResult{}, fmt.Errorf("Render Flow tidak dimulai setelah %d detik (akun tidak merespons)", int(elapsed.Seconds()))
		}
		// 2) Render started on a real card (generatingCards > 0) but percentage froze without moving for >135s ->
		// KEEP FlowProjectURL so clicking Generate resumes & downloads if Flow finishes it, NEVER double-spending credits!
		if sawRenderPct && pollState.GeneratingCards > 0 && lastSeenPct != "" && time.Since(lastPctChangeAt) >= frozenPctStallLimit &&
			pollState.PlayCards <= existingPlayCards && foundVideoSrc == "" {
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[FLOW] Render tertahan di %s selama %d detik — menyimpan sesi Flow agar bisa lanjut unduh tanpa ulang dari awal.", lastSeenPct, int(time.Since(lastPctChangeAt).Seconds())),
			})
			return GenerationResult{}, fmt.Errorf("%w: render tertahan di %s terlalu lama (klik Generate lagi untuk cek & lanjut unduh)", ErrResumePendingVideo, lastSeenPct)
		}

		// Mark finished when:
		// 1) A real new MP4 URL was captured, OR
		// 2) A new main-grid video card has NO generating spinner/badge (generatingCards == 0, !agentStillRunning),
		//    confirmed for 2 consecutive polls AFTER either watching render activity OR >= 32s elapsed!
		readyByCard := pollState.PlayCards > existingPlayCards &&
			pollState.GeneratingCards == 0 &&
			!pollState.AgentStillRunning &&
			(sawRenderActive || elapsed >= 32*time.Second)

		if readyByCard {
			stableDoneTicks++
			if stableDoneTicks >= 2 {
				hasNewVideoCard = true
			}
		} else {
			stableDoneTicks = 0
		}

		if foundVideoSrc != "" || hasNewVideoCard {
			fa.emit("log", LogEntry{
				Level:   "success",
				Message: fmt.Sprintf("[FLOW] Video selesai dirender dalam %d detik! (done=%d->%d, gen=%d) Menyiapkan download...", int(elapsed.Seconds()), existingPlayCards, pollState.PlayCards, pollState.GeneratingCards),
			})
			// Brief settle so the rendered video card finishes mounting its context menu
			_ = sleepCtx(ctx, 2000*time.Millisecond)
			break
		}

		pct := 62 + int((float64(elapsed)/float64(maxWait))*31)
		if pct > 93 {
			pct = 93
		}
		if pollState.FlowPct != "" {
			onProgress(pct, fmt.Sprintf("Render Google Flow %s (%ds)", pollState.FlowPct, int(elapsed.Seconds())))
		} else if pollState.HasLoadingIndicator || pollState.AgentStartedRender {
			onProgress(pct, fmt.Sprintf("Google Flow sedang merender... (%ds)", int(elapsed.Seconds())))
		} else {
			onProgress(pct, fmt.Sprintf("Menunggu render Google Flow... (%ds)", int(elapsed.Seconds())))
		}

		if time.Since(lastDiagAt) >= 15*time.Second {
			lastDiagAt = time.Now()
			var chatTail string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
				const txt = (document.body ? document.body.innerText : '').replace(/\s+/g, ' ').trim();
				return txt.slice(Math.max(0, txt.length - 220));
			})()`, &chatTail))
			fa.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("[FLOW] Cek (%ds) video=%d done=%d gen=%d loading=%v started=%v | Layar Flow: %s", int(elapsed.Seconds()), len(pollState.Videos), pollState.PlayCards, pollState.GeneratingCards, pollState.HasLoadingIndicator, pollState.AgentStartedRender, chatTail),
			})
		}
	}

	if foundVideoSrc == "" && !hasNewVideoCard {
		if sawRenderActive {
			// Render DID start on Flow — keep FlowProjectURL so clicking Generate resumes & downloads WITHOUT re-generating!
			return GenerationResult{}, fmt.Errorf(`%w: render di "%s" melewati %d detik (klik Generate / Generate All lagi untuk lanjut cek & unduh tanpa ulang)`, ErrResumePendingVideo, acc.Name, int(maxWait.Seconds()))
		}
		clearPendingProject()
		return GenerationResult{}, fmt.Errorf(`Timeout menunggu video selesai (%d detik). Cek hasil langsung di Flow.`, int(maxWait.Seconds()))
	}

	// Step 8: Scrape & Download via shared download helper (reused by both fresh renders and Resume!)
	return fa.downloadFlowVideo(ctx, tabCtx, card, settings, stageDir, existingVideos, &netVidMu, &netVideoURL, foundVideoSrc, effectiveUpscale, effectiveCreditsCost, usedFallbackNative720, onProgress)
}

func (fa *FlowAutomation) downloadFlowVideo(
	ctx context.Context,
	tabCtx context.Context,
	card Card,
	settings Settings,
	stageDir string,
	existingVideos map[string]bool,
	netVidMu *sync.Mutex,
	netVideoURL *string,
	foundVideoSrc string,
	effectiveUpscale bool,
	effectiveCreditsCost int,
	usedFallbackNative720 bool,
	onProgress ProgressFunc,
) (GenerationResult, error) {
	// Step 8: Scrape & Download via Flow's context menu (Right-click / ⋮ on newest video -> Download -> 720p Resolusi ditingkatkan (gratis / 0 cr), or Ukuran asli)
	quality := card.Resolution
	if quality == "" {
		quality = settings.DefaultResolution
	}
	if quality == "" {
		quality = "720p"
	}
	wantUpscale := effectiveUpscale

	dlProgressLabel := fmt.Sprintf("Mengunduh video (%s)...", quality)
	if wantUpscale {
		dlProgressLabel = fmt.Sprintf("Upscale & download (%s Resolusi ditingkatkan)...", quality)
	}
	onProgress(95, dlProgressLabel)
	_ = os.MkdirAll(settings.DownloadDir, 0o755)
	var fileName, localPath string
	var releaseName func()
	defer func() {
		if releaseName != nil {
			releaseName()
		}
	}()

	downloadedViaFlowUI := false

	// Locate the newest video card on the media grid (supports BOTH <video> AND Material "play_circle" thumbnail cards!)
	var vidCardPos struct {
		Found bool    `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
		const cards = [];
		// 1. Collect visible <video> elements
		for (const v of Array.from(document.querySelectorAll('video'))) {
			const r = v.getBoundingClientRect();
			if (r.width > 80 && r.height > 80 && r.top > 50) {
				cards.push({ x: r.left + r.width / 2, y: r.top + r.height / 2, top: r.top, left: r.left });
			}
		}
		// 2. Collect cards containing "play_circle*" across ANY tag (never "play_arrow" in agent chat!)
		for (const el of Array.from(document.querySelectorAll('*'))) {
			if (el.children.length > 0) continue;
			const t = (el.textContent || '').trim().toLowerCase();
			if (t !== 'play_circle' && t !== 'play_circle_outline' && t !== 'play_circle_filled') continue;
			const r0 = el.getBoundingClientRect();
			if (r0.width <= 0 || r0.height <= 0 || r0.top < 50) continue;
			// Walk up to the video thumbnail card box
			let box = el.parentElement;
			let added = false;
			for (let i = 0; i < 7 && box; i++) {
				const r = box.getBoundingClientRect();
				if (r.width >= 100 && r.height >= 100 && r.width <= 720 && r.height <= 800) {
					cards.push({ x: r.left + r.width / 2, y: r.top + r.height / 2, top: r.top, left: r.left });
					added = true;
					break;
				}
				box = box.parentElement;
			}
			if (!added) {
				cards.push({ x: r0.left + r0.width / 2, y: r0.top + r0.height / 2, top: r0.top, left: r0.left });
			}
		}
		if (cards.length === 0) return { found: false, x: 0, y: 0 };
		// Prefer video cards in the main media grid (left of right-side agent panel) so right-click opens Flow's Download menu!
		const mainGrid = cards.filter(c => c.left < window.innerWidth * 0.65);
		const pool = mainGrid.length > 0 ? mainGrid : cards;
		pool.sort((a, b) => {
			if (Math.abs(a.top - b.top) > 35) return a.top - b.top;
			return a.left - b.left;
		});
		return { found: true, x: pool[0].x, y: pool[0].y };
	})()`, &vidCardPos))

	if vidCardPos.Found {
		// Open SS 4 menu via right-click (contextmenu) directly on the newest video card!
		fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Membuka menu Download pada video baru → pilih %s...", quality)})
		_ = chromedp.Run(tabCtx,
			cdpinput.DispatchMouseEvent(cdpinput.MouseMoved, vidCardPos.X, vidCardPos.Y),
			cdpinput.DispatchMouseEvent(cdpinput.MousePressed, vidCardPos.X, vidCardPos.Y).WithButton(cdpinput.Right).WithClickCount(1),
			cdpinput.DispatchMouseEvent(cdpinput.MouseReleased, vidCardPos.X, vidCardPos.Y).WithButton(cdpinput.Right).WithClickCount(1),
		)
		_ = sleepCtx(ctx, 700*time.Millisecond)

		// Find "Download" / "Unduh" item inside the opened context menu (handles Material icon prefixes like "download Download arrow_right")
		var dlMenuPos struct {
			Found bool    `json:"found"`
			Label string  `json:"label"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		findDlMenuItemJS := `(() => {
			const items = Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], li, button, div')).filter(el => {
				const r = el.getBoundingClientRect();
				if (r.width < 40 || r.height < 18 || r.height > 80 || el.children.length > 5) return false;
				const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				if (!t || t.length > 44 || t.includes('360p') || t.includes('720p') || t.includes('270p') || t.includes('1080p') || t.includes('favorit')) return false;
				return t === 'download' || t === 'unduh' || t.includes('download') || t.includes('unduh');
			});
			if (items.length === 0) return { found: false, label: '', x: 0, y: 0 };
			items.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
			const pick = items[0];
			const r = pick.getBoundingClientRect();
			return { found: true, label: (pick.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 28), x: r.left + r.width / 2, y: r.top + r.height / 2 };
		})()`
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(findDlMenuItemJS, &dlMenuPos))

		// Fallback: if right-click didn't open menu, click the hover '⋮' (more_vert) button on the card
		if !dlMenuPos.Found {
			var morePos struct {
				Found bool    `json:"found"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				const btns = Array.from(document.querySelectorAll('button, [role="button"]')).filter(b => {
					const r = b.getBoundingClientRect();
					if (r.width <= 0 || r.height <= 0) return false;
					const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '')).toLowerCase();
					return (t.includes('more_vert') || t.includes('lainnya') || t.includes('opsi') || t.includes('more')) &&
						Math.abs(r.top - %f) < 220 && r.left < window.innerWidth * 0.68;
				});
				if (btns.length === 0) return { found: false, x: 0, y: 0 };
				const r = btns[0].getBoundingClientRect();
				return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, vidCardPos.Y), &morePos))
			if morePos.Found {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(morePos.X, morePos.Y))
				_ = sleepCtx(ctx, 600*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(findDlMenuItemJS, &dlMenuPos))
			}
		}

		if dlMenuPos.Found {
			// Hover AND click "Download ▸" to open the 270p / 360p Ukuran asli / 720p Resolusi ditingkatkan submenu (SS 2!)
			_ = chromedp.Run(tabCtx,
				cdpinput.DispatchMouseEvent(cdpinput.MouseMoved, dlMenuPos.X, dlMenuPos.Y),
			)
			_ = sleepCtx(ctx, 650*time.Millisecond)

			qualLow := strings.ToLower(quality)
			var qualPos struct {
				Found bool    `json:"found"`
				Label string  `json:"label"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			findQualJS := fmt.Sprintf(`(() => {
				const targetQ = %q;
				const wantUpscale = %v;
				const isComposerPill = (t) => t.includes('dtk') || t.includes('crop_') || t.includes('spark') || t.includes('video ·') || t.includes('x1') || t.includes('x2');
				const isValidQualItem = (t) =>
					t && t.length <= 90 && !t.includes('gif') && !t.includes('270p') &&
					!t.includes('upgrade') && !t.includes('langganan') && !t.includes('favorit') &&
					t !== 'download' && t !== 'unduh' && !isComposerPill(t);
				const isUpscaleText = (t) =>
					t.includes('resolusi ditingkatkan') || t.includes('upscaled') || t.includes('enhanced') ||
					t.includes('1 kredit') || t.includes('1 credit');
				const isOrigText = (t) => t.includes('ukuran asli') || t.includes('original size');

				// Search ONLY inside popup menu/overlay items (and strictly above the bottom composer bar!)
				const menuScopes = Array.from(document.querySelectorAll('[role="menu"], [data-radix-menu-content], [data-radix-popper-content-wrapper], .cdk-overlay-pane'));
				const rawItems = menuScopes.length > 0
					? menuScopes.flatMap(sc => Array.from(sc.querySelectorAll('[role="menuitem"], [role="option"], li, button, div')))
					: Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], li'));
				const items = rawItems.filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 50 && r.height > 20 && r.height < 120 && r.bottom < window.innerHeight - 60 && el.children.length <= 6;
				});
				// Sort smallest bounding-box area first so we click the tightest submenu item row
				items.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));

				const pack = (el) => {
					const r = el.getBoundingClientRect();
					return { found: true, label: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 55), x: r.left + r.width / 2, y: r.top + r.height / 2 };
				};

				if (wantUpscale) {
					// Priority 1: targetQ (720p) + "Resolusi ditingkatkan" / "Upscaled" / "Enhanced" (0 extra credits)
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (t.includes(targetQ) && isUpscaleText(t)) return pack(el);
					}
					// Priority 2: targetQ (720p) even if label changed or already upscaled
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (t.includes(targetQ)) return pack(el);
					}
					// Priority 3: fallback to original size ONLY if targetQ is absent
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (isOrigText(t)) return pack(el);
					}
				} else {
					// Priority 1: targetQ + "Ukuran asli" / "Original size"
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (t.includes(targetQ) && isOrigText(t)) return pack(el);
					}
					// Priority 2: targetQ
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (t.includes(targetQ)) return pack(el);
					}
					// Priority 3: "Ukuran asli" / "Original size"
					for (const el of items) {
						const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
						if (!isValidQualItem(t)) continue;
						if (isOrigText(t)) return pack(el);
					}
				}
				return { found: false, label: '', x: 0, y: 0 };
			})()`, qualLow, wantUpscale)

			_ = chromedp.Run(tabCtx, chromedp.Evaluate(findQualJS, &qualPos))
			// If hover alone didn't open the submenu, click "Download" once then re-check!
			if !qualPos.Found {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(dlMenuPos.X, dlMenuPos.Y))
				_ = sleepCtx(ctx, 600*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(findQualJS, &qualPos))
			}

			// If chosen quality (e.g. 1080p/4K) was locked behind Upgrade, fall back to 720p!
			if !qualPos.Found && qualLow != "720p" {
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const items = Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], li')).filter(el => {
						const r = el.getBoundingClientRect();
						return r.width > 50 && r.height > 20 && r.height < 110 && r.bottom < window.innerHeight - 60;
					});
					for (const el of items) {
						const t = (el.innerText || '').trim().toLowerCase();
						if (t.includes('720p') && !t.includes('upgrade') && !t.includes('dtk')) {
							const r = el.getBoundingClientRect();
							return { found: true, label: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 55), x: r.left + r.width / 2, y: r.top + r.height / 2 };
						}
					}
					return { found: false, label: '', x: 0, y: 0 };
				})()`, &qualPos))
			}

			if qualPos.Found {
				lowQualLabel := strings.ToLower(qualPos.Label)
				isUpscaleClick := wantUpscale ||
					strings.Contains(lowQualLabel, "ditingkatkan") ||
					strings.Contains(lowQualLabel, "upscal") ||
					strings.Contains(lowQualLabel, "enhanc")

				dlTimeout := 25 * time.Second
				if isUpscaleClick {
					dlTimeout = 120 * time.Second
					onProgress(96, fmt.Sprintf("Upscale ke %s (Resolusi ditingkatkan) & mengunduh...", quality))
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik kualitas download upscale: "%s" (menunggu Flow upscale & unduh hingga 120 detik...)`, qualPos.Label)})
				} else {
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik kualitas download: "%s"`, qualPos.Label)})
				}
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(qualPos.X, qualPos.Y))

				dlStart := time.Now()
				dlDeadline := dlStart.Add(dlTimeout)
				lastDlLogAt := dlStart
				loggedCrDownload := false
				for time.Now().Before(dlDeadline) {
					if err := sleepCtx(ctx, 750*time.Millisecond); err != nil {
						return GenerationResult{}, err
					}
					entries, _ := os.ReadDir(stageDir)
					var readyFile string
					hasInProgress := false
					for _, e := range entries {
						if e.IsDir() {
							continue
						}
						name := e.Name()
						if strings.HasSuffix(name, ".crdownload") || strings.HasSuffix(name, ".tmp") {
							hasInProgress = true
							if !loggedCrDownload {
								loggedCrDownload = true
								onProgress(98, fmt.Sprintf("Mengunduh file %s...", quality))
								fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[DOWNLOAD] File %s mulai terunduh dari Google Flow...", quality)})
							}
							continue
						}
						if strings.HasSuffix(strings.ToLower(name), ".mp4") || strings.HasSuffix(strings.ToLower(name), ".webm") {
							readyFile = filepath.Join(stageDir, name)
						}
					}
					if readyFile != "" && !hasInProgress {
						// Preserve Google Flow's native product filename (e.g. "Owala_water_bottle_advertisement_f9dbf7df.mp4")
						// prefixed strictly by the card's batch sequence ("01. ", "02. ", ...)!
						fileName, localPath, releaseName = ReserveOutputFilenameWithNative(settings.DownloadDir, card, filepath.Base(readyFile))
						if err := copyFile(readyFile, localPath); err == nil {
							_ = os.RemoveAll(stageDir)
							downloadedViaFlowUI = true
							fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan (%s): %s", qualPos.Label, fileName)})
							break
						}
					}
					if isUpscaleClick && time.Since(lastDlLogAt) >= 12*time.Second {
						lastDlLogAt = time.Now()
						sec := int(time.Since(dlStart).Seconds())
						onProgress(97, fmt.Sprintf("Menunggu upscale %s & download... (%ds)", quality, sec))
						fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Menunggu proses upscale %s selesai & otomatis terunduh... (%ds)", quality, sec)})
						// Fail fast if Flow displays an insufficient credits / upscale error toast
						var upscaleErr string
						_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
							const txt = (document.body ? document.body.innerText : '').toLowerCase();
							for (const p of ['kredit tidak cukup', 'insufficient credit', 'not enough credit', 'out of credit', 'gagal meningkatkan', 'upscale failed']) {
								if (txt.includes(p)) return p;
							}
							return '';
						})()`, &upscaleErr))
						if upscaleErr != "" {
							fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[FLOW] Upscale %s gagal (%s) — lanjut fallback download ukuran asli.", quality, upscaleErr)})
							break
						}
					}
				}
				if !downloadedViaFlowUI && isUpscaleClick {
					fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[DOWNLOAD] Upscale %s belum selesai dalam %d detik — mencoba fallback stream video langsung.", quality, int(dlTimeout.Seconds()))})
				}
			}
		}
		// Close any leftover menu cleanly
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))
	}

	// Method B: Direct MP4 download fallback — if <video> isn't mounted yet, click the finished video card once
	// so Flow opens its player & mounts <video src="https://...">, then download cleanly via Go HTTP (ZERO CORS)!
	if !downloadedViaFlowUI {
		if fileName == "" {
			fileName, localPath, releaseName = ReserveOutputFilenameWithNative(settings.DownloadDir, card, "")
		}
		if foundVideoSrc == "" && vidCardPos.Found {
			fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Membuka player video untuk mengambil link MP4 asli..."})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(vidCardPos.X, vidCardPos.Y))
			for waitV := 0; waitV < 8; waitV++ {
				_ = sleepCtx(ctx, 600*time.Millisecond)
				netVidMu.Lock()
				if *netVideoURL != "" && !existingVideos[*netVideoURL] {
					foundVideoSrc = *netVideoURL
				}
				netVidMu.Unlock()
				if foundVideoSrc != "" {
					break
				}
				var vids []string
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('video')).map(v => v.currentSrc || v.src || (v.querySelector('source') && v.querySelector('source').src) || '').filter(Boolean)`, &vids))
				for _, src := range vids {
					if !existingVideos[src] {
						foundVideoSrc = src
						break
					}
				}
				if foundVideoSrc != "" {
					break
				}
			}
			// Close lightbox back to project grid so Kartu #2 starts cleanly
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))
		}
		if foundVideoSrc == "" {
			var vids []string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`Array.from(document.querySelectorAll('video')).map(v => v.currentSrc || v.src || '').filter(Boolean)`, &vids))
			if len(vids) > 0 {
				foundVideoSrc = vids[0]
			}
		}
		if foundVideoSrc == "" {
			var dbgShot []byte
			if errCap := chromedp.Run(tabCtx, chromedp.CaptureScreenshot(&dbgShot)); errCap == nil && len(dbgShot) > 0 {
				shotPath := filepath.Join(fa.store.DataDir, "debug_download_fail.png")
				if os.WriteFile(shotPath, dbgShot, 0o644) == nil {
					fa.emit("log", LogEntry{Level: "warn", Message: "[FLOW] Screenshot debug download: " + shotPath})
				}
			}
			return GenerationResult{}, fmt.Errorf("%w: video selesai tapi URL/file download belum ketemu (klik Generate lagi untuk lanjut unduh tanpa ulang)", ErrResumePendingVideo)
		}

		savedDirect := false
		if strings.HasPrefix(foundVideoSrc, "http://") || strings.HasPrefix(foundVideoSrc, "https://") {
			fa.emit("log", LogEntry{Level: "info", Message: "[DOWNLOAD] Mengunduh MP4 langsung via Go HTTP (dengan Cookie Chrome, tanpa CORS)..."})
			var cookieHeader string
			var ua string
			_ = chromedp.Run(tabCtx, chromedp.ActionFunc(func(cctx context.Context) error {
				if cookies, errC := network.GetCookies().WithURLs([]string{foundVideoSrc, "https://flow.google.com", "https://labs.google"}).Do(cctx); errC == nil && len(cookies) > 0 {
					parts := make([]string, 0, len(cookies))
					seen := map[string]bool{}
					for _, ck := range cookies {
						if ck.Name != "" && !seen[ck.Name] {
							seen[ck.Name] = true
							parts = append(parts, ck.Name+"="+ck.Value)
						}
					}
					cookieHeader = strings.Join(parts, "; ")
				}
				return nil
			}))
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(`navigator.userAgent`, &ua))

			httpClient := &http.Client{Timeout: 90 * time.Second}
			if req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, foundVideoSrc, nil); errReq == nil {
				if cookieHeader != "" {
					req.Header.Set("Cookie", cookieHeader)
				}
				req.Header.Set("Referer", "https://flow.google.com/")
				if ua != "" {
					req.Header.Set("User-Agent", ua)
				}
				if resp, errH := httpClient.Do(req); errH == nil {
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
						if outFile, errF := os.Create(localPath); errF == nil {
							written, errCopy := io.Copy(outFile, resp.Body)
							_ = outFile.Close()
							if errCopy == nil && written > 10000 {
								savedDirect = true
								fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan (%d KB): %s", written/1024, fileName)})
							}
						}
					} else {
						fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[DOWNLOAD] Go HTTP status %d — mencoba unduh native Chrome...", resp.StatusCode)})
					}
				} else {
					fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[DOWNLOAD] Go HTTP gagal (%v) — mencoba unduh native Chrome...", errH)})
				}
			}
		}

		// Tier 2: Native Chrome <a download> into CDP stageDir (zero CORS, uses full browser session!)
		if !savedDirect {
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				const a = document.createElement('a');
				a.href = %q;
				a.download = 'flow_video.mp4';
				a.rel = 'noopener';
				document.body.appendChild(a);
				a.click();
				setTimeout(() => a.remove(), 500);
			})()`, foundVideoSrc), nil))

			nativeDeadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(nativeDeadline) {
				if err := sleepCtx(ctx, 700*time.Millisecond); err != nil {
					return GenerationResult{}, err
				}
				entries, _ := os.ReadDir(stageDir)
				inProgress := false
				var doneFile string
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					n := e.Name()
					low := strings.ToLower(n)
					if strings.HasSuffix(low, ".crdownload") || strings.HasSuffix(low, ".tmp") {
						inProgress = true
						continue
					}
					if strings.HasSuffix(low, ".mp4") || strings.HasSuffix(low, ".webm") {
						if info, errS := e.Info(); errS == nil && info.Size() > 10000 {
							doneFile = filepath.Join(stageDir, n)
						}
					}
				}
				if doneFile != "" && !inProgress {
					if copyFile(doneFile, localPath) == nil {
						_ = os.Remove(doneFile)
						savedDirect = true
						if stInfo, errI := os.Stat(localPath); errI == nil {
							fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan via Chrome (%d KB): %s", stInfo.Size()/1024, fileName)})
						}
						break
					}
				}
			}
		}

		if !savedDirect {
			var b64 string
			fetchJS := fmt.Sprintf(`(async () => {
				const resp = await fetch(%q, { credentials: 'include' });
				if (!resp.ok) throw new Error('HTTP ' + resp.status);
				const blob = await resp.blob();
				return await new Promise((resolve, reject) => {
					const r = new FileReader();
					r.onloadend = () => resolve(String(r.result || '').split(',')[1] || '');
					r.onerror = () => reject(new Error('FileReader gagal'));
					r.readAsDataURL(blob);
				});
			})()`, foundVideoSrc)

			if err := chromedp.Run(tabCtx,
				chromedp.Evaluate(fetchJS, &b64, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams {
					return p.WithAwaitPromise(true)
				}),
			); err != nil || len(b64) < 100 {
				return GenerationResult{}, fmt.Errorf("%w: video selesai di Flow tapi gagal mengunduh bytes (%v) — klik Generate lagi untuk lanjut unduh tanpa ulang", ErrResumePendingVideo, err)
			}

			rawBytes, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return GenerationResult{}, fmt.Errorf("gagal decode video: %w", err)
			}
			if err := os.WriteFile(localPath, rawBytes, 0o644); err != nil {
				return GenerationResult{}, fmt.Errorf("gagal menyimpan file video: %w", err)
			}
			fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan: %s", fileName)})
		}
	}

	return GenerationResult{
		FileName:              fileName,
		LocalPath:             localPath,
		IsDemo:                false,
		ActualCreditsCost:     effectiveCreditsCost,
		UsedFallbackNative720: usedFallbackNative720,
	}, nil
}

// tryResumeExistingProject opens a previously submitted Flow project URL on the same account
// and either immediately downloads an already-finished video OR continues waiting for an active render,
// completely avoiding re-generating from scratch and wasting credits!
// Returns (result, handled, err). If handled == false, caller should clear FlowProjectURL and start fresh.
func (fa *FlowAutomation) tryResumeExistingProject(
	ctx context.Context,
	tabCtx context.Context,
	card Card,
	acc Account,
	cfg FlowConfig,
	settings Settings,
	onProgress ProgressFunc,
) (GenerationResult, bool, error) {
	if err := chromedp.Run(tabCtx, chromedp.Navigate(card.FlowProjectURL)); err != nil {
		return GenerationResult{}, false, nil
	}
	fa.bm.waitFlowLoaded(tabCtx, 15*time.Second)
	if err := sleepCtx(ctx, 2000*time.Millisecond); err != nil {
		return GenerationResult{}, true, err
	}

	var curURL string
	_ = chromedp.Run(tabCtx, chromedp.Location(&curURL))
	if !strings.Contains(curURL, "/project") {
		return GenerationResult{}, false, nil
	}

	probeProjectJS := `(() => {
		const videos = Array.from(document.querySelectorAll('video'))
			.filter(v => { const r = v.getBoundingClientRect(); return r.width > 80 && r.height > 80 && r.top > 50; })
			.map(v => v.currentSrc || v.src || (v.querySelector('source') && v.querySelector('source').src) || '')
			.filter(Boolean);
		const finishedSet = new Set();
		const generatingSet = new Set();
		let flowPct = '';
		for (const v of Array.from(document.querySelectorAll('video'))) {
			const r = v.getBoundingClientRect();
			if (r.width > 80 && r.height > 80 && r.top > 50 && r.left < window.innerWidth * 0.68) {
				finishedSet.add(v);
			}
		}
		for (const el of Array.from(document.querySelectorAll('*'))) {
			if (el.children.length > 0) continue;
			const t = (el.textContent || '').trim().toLowerCase();
			if (t !== 'play_circle' && t !== 'play_circle_outline' && t !== 'play_circle_filled') continue;
			const r0 = el.getBoundingClientRect();
			if (r0.width <= 0 || r0.height <= 0 || r0.top < 50 || r0.left >= window.innerWidth * 0.68) continue;
			let cur = el.parentElement;
			for (let i = 0; i < 7 && cur; i++) {
				const r = cur.getBoundingClientRect();
				if (r.width >= 100 && r.height >= 100 && r.width <= 720 && r.height <= 800) {
					const cardTxt = cur.innerText || '';
					const pm = cardTxt.match(/\b(\d{1,3})%/);
					if (!pm) finishedSet.add(cur);
					else { generatingSet.add(cur); if (!flowPct) flowPct = pm[1] + '%'; }
					break;
				}
				cur = cur.parentElement;
			}
		}
		let hasLoading = false;
		for (const el of Array.from(document.querySelectorAll('[role="progressbar"], progress, svg.animate-spin, [class*="shimmer" i], [class*="skeleton" i], [class*="spinner" i]'))) {
			const r = el.getBoundingClientRect();
			if (r.width >= 16 && r.height >= 16 && r.top > 50 && r.left < window.innerWidth * 0.68) {
				hasLoading = true;
				break;
			}
		}
		const bodyLow = (document.body ? document.body.innerText : '').toLowerCase();
		const hasError = bodyLow.includes('terjadi error') || bodyLow.includes('something went wrong') ||
			bodyLow.includes('failed to generate') || bodyLow.includes('gagal membuat') ||
			bodyLow.includes('melanggar kebijakan') || bodyLow.includes('violates');
		return { videos, playCards: finishedSet.size, generatingCards: generatingSet.size, flowPct, hasLoading, hasError };
	})()`

	type projProbe struct {
		Videos          []string `json:"videos"`
		PlayCards       int      `json:"playCards"`
		GeneratingCards int      `json:"generatingCards"`
		FlowPct         string   `json:"flowPct"`
		HasLoading      bool     `json:"hasLoading"`
		HasError        bool     `json:"hasError"`
	}
	var st projProbe
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(probeProjectJS, &st))

	hasReadyVideo := len(st.Videos) > 0 || st.PlayCards > 0
	isStillRendering := !hasReadyVideo && (st.GeneratingCards > 0 || st.FlowPct != "" || st.HasLoading)

	if !hasReadyVideo && !isStillRendering {
		fa.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("[RESUME] Project Flow lama Kartu #%d belum ada video (error=%v) — mulai generate bersih...", card.Slot, st.HasError),
		})
		return GenerationResult{}, false, nil
	}

	// Prepare CDP download staging & network listener
	stageDir := filepath.Join(fa.store.DataDir, "cdp_dl", fmt.Sprintf("card_%d", card.Slot))
	_ = os.RemoveAll(stageDir)
	_ = os.MkdirAll(stageDir, 0o755)
	_ = chromedp.Run(tabCtx, cdpbrowser.SetDownloadBehavior(cdpbrowser.SetDownloadBehaviorBehaviorAllow).WithDownloadPath(stageDir))

	var netVidMu sync.Mutex
	var netVideoURL string
	_ = chromedp.Run(tabCtx, network.Enable())
	chromedp.ListenTarget(tabCtx, func(ev any) {
		if respEv, ok := ev.(*network.EventResponseReceived); ok && respEv.Response != nil {
			mime := strings.ToLower(respEv.Response.MimeType)
			u := respEv.Response.URL
			lu := strings.ToLower(u)
			if (strings.Contains(mime, "video/mp4") || strings.Contains(mime, "video/webm") || strings.Contains(lu, ".mp4")) &&
				!strings.Contains(lu, "intro") && !strings.Contains(lu, "promo") && !strings.Contains(lu, "hero") {
				netVidMu.Lock()
				netVideoURL = u
				netVidMu.Unlock()
			}
		}
	})

	var foundVideoSrc string
	if len(st.Videos) > 0 {
		foundVideoSrc = st.Videos[0]
	}

	if hasReadyVideo {
		fa.emit("log", LogEntry{
			Level:   "success",
			Message: fmt.Sprintf("[RESUME] Video Kartu #%d SUDAH JADI di Flow! Langsung lanjut unduh tanpa generate ulang (0 kredit render tambahan).", card.Slot),
		})
		onProgress(92, "Video sudah jadi di Flow — langsung lanjut unduh...")
	} else {
		fa.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("[RESUME] Video Kartu #%d masih dirender di Flow (%s) — lanjut menunggu tanpa generate ulang (0 kredit tambahan)...", card.Slot, st.FlowPct),
		})
		resumeWait := 210 * time.Second
		start := time.Now()
		stableTicks := 0
		for time.Since(start) < resumeWait {
			if err := sleepCtx(ctx, 2500*time.Millisecond); err != nil {
				return GenerationResult{}, true, err
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(probeProjectJS, &st))
			netVidMu.Lock()
			if netVideoURL != "" {
				foundVideoSrc = netVideoURL
			}
			netVidMu.Unlock()
			if len(st.Videos) > 0 {
				foundVideoSrc = st.Videos[0]
			}
			if foundVideoSrc != "" || (st.PlayCards > 0 && st.GeneratingCards == 0) {
				stableTicks++
				if foundVideoSrc != "" || stableTicks >= 2 {
					hasReadyVideo = true
					break
				}
			} else {
				stableTicks = 0
			}
			if st.HasError && st.GeneratingCards == 0 && !st.HasLoading && st.PlayCards == 0 {
				fa.emit("log", LogEntry{Level: "warn", Message: fmt.Sprintf("[RESUME] Render sebelumnya di Flow ternyata error — mulai bersih...")})
				return GenerationResult{}, false, nil
			}
			elapsed := int(time.Since(start).Seconds())
			pct := 70 + int((float64(elapsed)/resumeWait.Seconds())*22)
			if pct > 92 {
				pct = 92
			}
			if st.FlowPct != "" {
				onProgress(pct, fmt.Sprintf("Lanjut tunggu render Flow %s (%ds)", st.FlowPct, elapsed))
			} else {
				onProgress(pct, fmt.Sprintf("Lanjut tunggu render Flow... (%ds)", elapsed))
			}
		}
		if !hasReadyVideo && foundVideoSrc == "" {
			return GenerationResult{}, true, fmt.Errorf("%w: video masih belum selesai setelah lanjut tunggu (%ds)", ErrResumePendingVideo, int(resumeWait.Seconds()))
		}
		fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[RESUME] Video Kartu #%d selesai! Langsung lanjut unduh...", card.Slot)})
		_ = sleepCtx(ctx, 1800*time.Millisecond)
	}

	preset := PresetByID(card.Model)
	wantUpscale := card.DownloadUpscale
	usedFallback720 := false
	if card.Model == "omniflash-1.2" && acc.PlanTier == "free" {
		wantUpscale = false
		usedFallback720 = true
	}
	// Render credits were ALREADY paid on the previous run; 720p upscale download now costs 0 extra credits (preset.DownloadCredits = 0).
	extraCredits := 0
	if wantUpscale {
		extraCredits = preset.DownloadCredits
	}

	res, err := fa.downloadFlowVideo(ctx, tabCtx, card, settings, stageDir, map[string]bool{}, &netVidMu, &netVideoURL, foundVideoSrc, wantUpscale, extraCredits, usedFallback720, onProgress)
	return res, true, err
}

// dismissLowCreditWarningBanner closes Google Flow's "Kredit Google Flow Anda hampir habis / credits are running low"
// banner by clicking its X (close) button so accounts with remaining credits (e.g. 55 cr) continue cleanly.
func (fa *FlowAutomation) dismissLowCreditWarningBanner(ctx context.Context, tabCtx context.Context) {
	var closeBtn struct {
		Found bool    `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
		const needles = ['hampir habis', 'running low', 'almost out of credits', 'tambah poin ai', 'add ai credits', 'akan direset setiap bulan', 'reset every month', 'reset monthly'];
		const containers = Array.from(document.querySelectorAll('div, section, aside, [role="alert"], [role="status"]')).filter(el => {
			const r = el.getBoundingClientRect();
			if (r.width < 180 || r.height < 36 || r.height > 360 || r.top < 10) return false;
			const t = (el.innerText || '').toLowerCase();
			if (t.length > 500) return false;
			return needles.some(n => t.includes(n));
		});
		if (containers.length === 0) return { found: false, x: 0, y: 0 };
		// Pick the tightest (smallest area) banner container
		containers.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
		const banner = containers[0];
		const btns = Array.from(banner.querySelectorAll('button, [role="button"]')).filter(b => {
			const r = b.getBoundingClientRect();
			return r.width > 12 && r.height > 12 && r.width < 80 && r.height < 80;
		});
		let target = btns.find(b => {
			const t = ((b.innerText || '') + ' ' + (b.getAttribute('aria-label') || '') + ' ' + (b.getAttribute('title') || '')).toLowerCase();
			return t.includes('close') || t.includes('tutup') || t.includes('dismiss') || t.trim() === '×' || t.trim() === 'x';
		});
		if (!target && btns.length > 0) {
			// Fallback: rightmost small icon button inside the warning banner is the X close button
			btns.sort((a, b) => b.getBoundingClientRect().right - a.getBoundingClientRect().right);
			target = btns[0];
		}
		if (!target) return { found: false, x: 0, y: 0 };
		const r = target.getBoundingClientRect();
		return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
	})()`, &closeBtn))
	if closeBtn.Found {
		_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(closeBtn.X, closeBtn.Y))
		fa.emit("log", LogEntry{Level: "info", Message: `[FLOW] Menutup banner peringatan "kredit hampir habis" (×) — lanjut proses render...`})
		_ = sleepCtx(ctx, 300*time.Millisecond)
	}
}
