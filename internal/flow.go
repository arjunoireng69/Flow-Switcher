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
)

var (
	ErrInsufficientCredits = errors.New("kredit Google Flow tidak cukup")
	invalidFileCharsRe     = regexp.MustCompile(`[\\/:*?"<>|\r\n\t]+`)
	multiSpaceRe           = regexp.MustCompile(`\s+`)
)

func sanitizeVideoTitle(s string) string {
	s = invalidFileCharsRe.ReplaceAllString(strings.TrimSpace(s), " ")
	s = multiSpaceRe.ReplaceAllString(s, " ")
	s = strings.Trim(s, " .-_")
	if len(s) > 42 {
		s = strings.TrimSpace(s[:42])
	}
	return s
}

// BuildOutputFilename creates a clean filename without leading 01/02 numbers
// so the user can rename files manually later. Avoids overwriting if the exact file already exists.
func BuildOutputFilename(downloadDir string, card Card) string {
	title := ""

	// Prefer meaningful image filename if user dropped/picked a named file (skip generic paste_*.png)
	if card.ImageName != "" {
		base := strings.TrimSuffix(filepath.Base(card.ImageName), filepath.Ext(card.ImageName))
		low := strings.ToLower(base)
		if !strings.HasPrefix(low, "paste_") && !strings.HasPrefix(low, "pasted_") && low != "image" {
			title = sanitizeVideoTitle(base)
		}
	}
	if title == "" {
		title = sanitizeVideoTitle(card.Prompt)
	}
	if title == "" {
		title = fmt.Sprintf("Flow Video Kartu %d", card.Slot)
	}

	candidate := title + ".mp4"
	if downloadDir != "" {
		if _, err := os.Stat(filepath.Join(downloadDir, candidate)); err == nil {
			for n := 2; n < 1000; n++ {
				alt := fmt.Sprintf("%s (%d).mp4", title, n)
				if _, errAlt := os.Stat(filepath.Join(downloadDir, alt)); os.IsNotExist(errAlt) {
					return alt
				}
			}
		}
	}
	return candidate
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
	FileName  string
	LocalPath string
	IsDemo    bool
}

type ProgressFunc func(progress int, msg string)

type FlowAutomation struct {
	store *Store
	bm    *BrowserManager
	emit  EmitFunc
}

func NewFlowAutomation(store *Store, bm *BrowserManager, emit EmitFunc) *FlowAutomation {
	return &FlowAutomation{store: store, bm: bm, emit: emit}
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
	fileName := BuildOutputFilename(settings.DownloadDir, card)
	localPath := filepath.Join(settings.DownloadDir, fileName)
	if err := createDemoVideoFile(localPath, card); err != nil {
		return GenerationResult{}, err
	}
	return GenerationResult{FileName: fileName, LocalPath: localPath, IsDemo: true}, nil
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

func (fa *FlowAutomation) RunLiveGeneration(ctx context.Context, card Card, acc Account, onProgress ProgressFunc) (GenerationResult, error) {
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

	// Step 1: Strictly ensure we are INSIDE a Flow project (/project/...) with the prompt composer ready!
	// Never proceed to upload/prompt while still on https://flow.google.com/ home page.
	onProgress(16, "Menyiapkan Project baru di Google Flow...")
	_ = chromedp.Run(tabCtx, chromedp.Location(&currentURL))

	var inProject bool
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`location.pathname.includes('/project')`, &inProject))

	if inProject {
		// Already inside a project (e.g. Kartu #2 after Kartu #1 finished):
		// wait briefly and clear any previously attached image chip so this card gets a clean upload.
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const clearBtns = Array.from(document.querySelectorAll('button[aria-label*="hapus" i], button[aria-label*="remove" i], button[aria-label*="delete" i], button[aria-label*="tutup" i], button[aria-label*="close" i]'))
				.filter(b => {
					const r = b.getBoundingClientRect();
					return r.width > 0 && r.height > 0 && r.top > window.innerHeight * 0.55;
				});
			clearBtns.forEach(b => b.click());
		})()`, nil))
		_ = sleepCtx(ctx, 500*time.Millisecond)
	} else {
		// Wait up to 18s for Flow home page "M e m u a t ..." to completely finish before clicking "+ Project baru"
		fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Menunggu halaman utama Flow selesai memuat..."})
		fa.bm.waitFlowLoaded(tabCtx, 18*time.Second)

		enteredProject := false
		for attempt := 1; attempt <= 3 && !enteredProject; attempt++ {
			var projBtn struct {
				Found    bool    `json:"found"`
				Disabled bool    `json:"disabled"`
				Text     string  `json:"text"`
				X        float64 `json:"x"`
				Y        float64 `json:"y"`
			}
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				%s
				let el = findBySmartSelector(%q);
				if (!el) {
					const needles = ['project baru', 'new project', 'proyek baru'];
					const all = Array.from(document.querySelectorAll('button, a, [role="button"], div, span'));
					for (const node of all) {
						const r = node.getBoundingClientRect();
						const t = (node.innerText || '').trim().toLowerCase();
						if (r.width > 40 && r.height > 20 && t.length < 40 && needles.some(n => t.includes(n))) {
							el = node.closest('button, a, [role="button"]') || node;
							break;
						}
					}
				}
				if (!el) return { found: false, disabled: false, text: '', x: 0, y: 0 };
				const r = el.getBoundingClientRect();
				const style = window.getComputedStyle(el);
				const disabled = Boolean(el.disabled) || el.getAttribute('aria-disabled') === 'true' || parseFloat(style.opacity || '1') < 0.4;
				return { found: true, disabled, text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 30), x: r.left + r.width / 2, y: r.top + r.height / 2 };
			})()`, smartDomHelperJS, sel.NewProjectButton), &projBtn))

			if !projBtn.Found || projBtn.Disabled {
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Menunggu tombol '+ Project baru' aktif (percobaan %d)...", attempt)})
				if err := sleepCtx(ctx, 2500*time.Millisecond); err != nil {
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
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
					%s
					const el = findBySmartSelector(%q);
					if (el) el.click();
				})()`, smartDomHelperJS, sel.NewProjectButton), nil))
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

	// Prepare model matching list with automatic fallback:
	// If Omni 1.1 Flash is chosen but unavailable on this account, automatically fall back to Omni 1.2 Flash (10s)!
	var modelMatches []string
	for _, m := range ModelPresets {
		if m.ID == card.Model {
			modelMatches = append(modelMatches, m.FlowTextMatch...)
			break
		}
	}
	if card.Model == "omniflash-1.1" {
		modelMatches = append(modelMatches, "Omni 1.2 Flash", "Omni Flash 1.2")
	}
	modelJSON, _ := json.Marshal(modelMatches)

	// Detect which Flow UI mode is active:
	// Mode A: Direct Bottom Composer Bar ("Video · 720p · 10 dtk · x1")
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
		// --- MODE A: Direct Bottom Composer Settings Popover ---
		onProgress(22, fmt.Sprintf("Mengatur Flow: %s • %s • %ddtk...", card.Model, card.AspectRatio, card.Duration))
		fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Membuka setelan composer ("%s")...`, settingsPill.Text)})
		_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(settingsPill.X, settingsPill.Y))
		_ = sleepCtx(ctx, 550*time.Millisecond)

		resLabel := card.Resolution
		if resLabel == "" || strings.EqualFold(resLabel, "1080p") || strings.EqualFold(resLabel, "4k") {
			resLabel = "720p"
		}
		durTokens := []string{fmt.Sprintf("%d dtk", card.Duration), fmt.Sprintf("%ds", card.Duration), fmt.Sprintf("%d sec", card.Duration), "10 dtk", "10s"}
		durTokensJSON, _ := json.Marshal(durTokens)

		// Step A1: Switch from Gambar (Nano Banana) -> Video FIRST and wait 400ms so Video options mount!
		var videoTabClicked string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const btns = Array.from(document.querySelectorAll('button, [role="tab"], [role="radio"], [role="option"]')).filter(el => {
				const r = el.getBoundingClientRect();
				return r.width > 30 && r.height > 18 && r.top > 60 && r.bottom < window.innerHeight - 60 && !el.disabled;
			});
			const vid = btns.find(b => (b.innerText || '').trim().toLowerCase() === 'video')
				|| btns.find(b => { const t = (b.innerText || '').trim().toLowerCase(); return t.length < 20 && t.includes('video'); });
			if (vid) { vid.click(); return (vid.innerText || '').trim(); }
			return '';
		})()`, &videoTabClicked))
		_ = sleepCtx(ctx, 450*time.Millisecond)

		// Step A2: Click Bahan (Ingredients), Aspect Ratio (9:16), Quality (720p), Duration (10 dtk), Output (x1)
		var appliedSummary string
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			const clickExactOrContains = (needles) => {
				const btns = Array.from(document.querySelectorAll('button, [role="tab"], [role="radio"], [role="option"]')).filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 20 && r.height > 16 && r.top > 60 && r.bottom < window.innerHeight - 60 && !el.disabled;
				});
				for (const n of needles) {
					const low = n.toLowerCase();
					const hit = btns.find(b => (b.innerText || '').trim().toLowerCase() === low)
						|| btns.find(b => {
							const t = (b.innerText || '').trim().toLowerCase();
							return t.length < 35 && t.includes(low);
						});
					if (hit) { hit.click(); return (hit.innerText || '').trim(); }
				}
				return '';
			};
			const picked = [];
			picked.push(clickExactOrContains(['Bahan', 'Ingredients']));
			picked.push(clickExactOrContains([%q]));
			picked.push(clickExactOrContains([%q, '720p']));
			picked.push(clickExactOrContains(%s));
			picked.push(clickExactOrContains(['x1']));
			return picked.filter(Boolean).join(' | ');
		})()`, card.AspectRatio, resLabel, string(durTokensJSON)), &appliedSummary))
		if videoTabClicked != "" {
			appliedSummary = videoTabClicked + " | " + appliedSummary
		}

		// Step A3: Select Model inside the Video settings dropdown (Omni 1.1 Flash -> fallback Omni 1.2 Flash)
		var modelDropdown struct {
			Found bool    `json:"found"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const btns = Array.from(document.querySelectorAll('button, [role="combobox"], [role="button"]')).filter(el => {
				const r = el.getBoundingClientRect();
				const t = (el.innerText || '').toLowerCase();
				return r.width > 120 && r.height > 20 && r.top > 100 && r.bottom < window.innerHeight - 60 && (t.includes('omni') || t.includes('veo'));
			});
			if (btns.length === 0) return { found: false, x: 0, y: 0 };
			const r = btns[0].getBoundingClientRect();
			return { found: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
		})()`, &modelDropdown))

		if modelDropdown.Found {
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(modelDropdown.X, modelDropdown.Y))
			_ = sleepCtx(ctx, 450*time.Millisecond)
			var pickedModel string
			_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
				const cands = %s.map(s => s.toLowerCase());
				const opts = Array.from(document.querySelectorAll('[role="option"], [role="menuitem"], li, button')).filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 80 && r.height > 18 && !el.disabled && el.getAttribute('aria-disabled') !== 'true';
				});
				for (const c of cands) {
					const hit = opts.find(el => (el.innerText || '').trim().toLowerCase().includes(c));
					if (hit) { hit.click(); return (hit.innerText || '').trim().slice(0, 35); }
				}
				return '';
			})()`, string(modelJSON)), &pickedModel))
			if pickedModel != "" {
				appliedSummary += " | " + pickedModel
				// Re-apply duration & x1 after model change in case switching models reset them
				_ = sleepCtx(ctx, 300*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
					const btns = Array.from(document.querySelectorAll('button, [role="tab"], [role="radio"]')).filter(el => {
						const r = el.getBoundingClientRect();
						return r.width > 20 && r.height > 16 && r.top > 60 && r.bottom < window.innerHeight - 60 && !el.disabled;
					});
					for (const n of %s) {
						const hit = btns.find(b => (b.innerText || '').trim().toLowerCase() === n.toLowerCase());
						if (hit) { hit.click(); break; }
					}
					const x1 = btns.find(b => (b.innerText || '').trim().toLowerCase() === 'x1');
					if (x1) x1.click();
				})()`, string(durTokensJSON)), nil))
			}
		}

		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))
		_ = sleepCtx(ctx, 400*time.Millisecond)
		if appliedSummary != "" {
			fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[FLOW] Setelan Video aktif: %s", appliedSummary)})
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
					// 2. Rasio aspek: 9:16
					const pickedRatio = clickBest(%s, false);
					if (pickedRatio) res.push(pickedRatio);
					// 3. Optional duration if shown
					const pickedDur = clickBest(%s, true);
					if (pickedDur) res.push(pickedDur);
					// 4. Jumlah output: x1
					const pickedOut = clickBest(['x1', '1', '1 output'], true);
					if (pickedOut) res.push('output:' + pickedOut);
					return res.join(' | ');
				})()`, string(modelJSON), string(ratioTokJSON), string(durJSON)), &chosenVideoCfg))

				if chosenVideoCfg != "" {
					fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf("[FLOW] Default video diset: %s", chosenVideoCfg)})
				}

				// Click Back ("arrow_back" / "←") until we are back at the "Apa yang ingin Anda buat?" composer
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

			// STRICTLY WAIT until Flow finishes uploading the image 100% (up to 90s!) before typing/submitting prompt!
			// While Flow shows e.g. "47%" on the blurred card or a blurred placeholder in the composer,
			// we NEVER proceed until 0%..99% finishes AND the new sharp <img> is 100% loaded & stable!
			onProgress(42, "Menunggu upload gambar ke Flow sampai 100%...")
			imgReady := false
			lastUploadPct := ""
			stableReadyTicks := 0
			lastDiagUploadAt := time.Now()
			imgDeadline := time.Now().Add(90 * time.Second)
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
				}
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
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
					// Look for upload percentage badge (0..99 or 100 percent) on the canvas/cards
					const pctMatch = bodyText.match(/\b(\d{1,3})%%/);
					const uploadPct = pctMatch ? pctMatch[1] + '%%' : '';
					const hasActivePct = Boolean(pctMatch && parseInt(pctMatch[1], 10) < 100);
					const hasSpinner = Boolean(document.querySelector('[role="progressbar"], .spinner, svg.animate-spin')) ||
						low.includes('mengunggah') || low.includes('uploading');
					// Still uploading if active <100 percent badge, spinner, OR attachment chip exists without loaded sharp <img> yet
					const uploading = hasActivePct || hasSpinner || (composerHasChip && !composerImgLoaded && !hasNewLoadedImg);
					return { composerImgLoaded, hasNewLoadedImg, composerHasChip, uploadPct, uploading };
				})()`, smartDomHelperJS, pickMainComposerJS, string(beforeImgSrcsJSON), sel.PromptInput), &imgState))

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
				return GenerationResult{}, fmt.Errorf("Upload gambar Kartu #%d ke Google Flow belum mencapai 100%% setelah 90 detik. Cek koneksi lalu coba lagi.", card.Slot)
			}
			fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[FLOW] Gambar Kartu #%d selesai diupload 100%%!", card.Slot)})
			_ = sleepCtx(ctx, 600*time.Millisecond)
		}
	}

	// Step 3: Type prompt RIGHT INSIDE the SAME "Apa yang ingin Anda buat?" composer box as the uploaded image!
	// Normalize newlines to spaces so Chromium CDP InsertText never breaks Slate/Lexical contenteditable editors.
	onProgress(54, "Menulis prompt di kotak Flow...")
	cleanPrompt := strings.Join(strings.Fields(card.Prompt), " ")
	if cleanPrompt == "" {
		cleanPrompt = strings.TrimSpace(card.Prompt)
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
		if respEv, ok := ev.(*network.EventResponseReceived); ok {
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
			const m = (document.body ? document.body.innerText : '').match(/\b(\d{1,2})%/);
			return m ? m[1] + '%' : '';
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
		const isBadBtn = (t) => t.includes('koleksi') || t.includes('avatar') || t.includes('moodboard') || t.includes('beberapa') || t.includes('project baru') || t === 'add' || t === '+';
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

		// Detect when Flow replaces arrow_forward with "info" icon (not enough credits!)
		const scopeText = (box ? box.innerText : (document.body ? document.body.innerText : '')).toLowerCase();
		const hasInfoBtn = cBtns.some(b => (b.innerText || '').trim().toLowerCase() === 'info');
		if (hasInfoBtn && !scopeText.includes('arrow_forward')) {
			return { found: false, disabled: true, insufficientCr: true, label: 'info', x: 0, y: 0 };
		}

		const enabledBtns = cBtns.filter(b => !isDisabled(b));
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
		// Credits on this Flow account are below the cost of 1 video — close its background browser & trigger auto-rotate!
		_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
			a.Credits = 0
			a.CreditsSynced = true
		})
		fa.emit("accounts", fa.store.GetAccounts())
		fa.bm.CloseChromeOnly(acc.ID)
		return GenerationResult{}, fmt.Errorf(`%w: akun "%s" kurang dari %d kredit`, ErrInsufficientCredits, acc.Name, card.CreditsCost)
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
			return txt.includes('kredit tidak cukup') || txt.includes('not enough credits') ||
				(txt.includes('spark_off') && txt.includes('info') && !txt.includes('arrow_forward'));
		})()`, &hasCreditBlock))
		if hasCreditBlock {
			_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
				a.Credits = 0
				a.CreditsSynced = true
			})
			fa.emit("accounts", fa.store.GetAccounts())
			fa.bm.CloseChromeOnly(acc.ID)
			return GenerationResult{}, fmt.Errorf(`%w: akun "%s" tidak bisa submit prompt (kredit habis)`, ErrInsufficientCredits, acc.Name)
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

	// Step 7: Smart Interactive Poll — handles Flow's Model Radio (SS2), "Selalu setujui di project" (SS3),
	// and detects video completion (Network MP4, new <video>, or new media card)!
	maxWait := time.Duration(cfg.Timeouts.GenerationMaxMs) * time.Millisecond
	if maxWait <= 0 {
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
	var existingThumbCount int
	_ = chromedp.Run(tabCtx, chromedp.Evaluate(`((document.body ? document.body.innerText : '').match(/\bthumb_up\b/gi) || []).length`, &existingThumbCount))

	start := time.Now()
	lastDiagAt := time.Now()
	var foundVideoSrc string
	var hasNewVideoCard bool
	lastClickedModelChoice := ""
	lastClickedApprovalAt := time.Time{}
	autoReplyCount := 0
	lastAutoReplyAt := time.Time{}
	stableDoneTicks := 0
	sawRenderPct := false

	for time.Since(start) < maxWait {
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return GenerationResult{}, err
		}
		elapsed := time.Since(start)

		// --- Auto-Handle SS 2: Model Choice Radio inside "Sesi tanpa judul" (e.g. "Use Omni 1.1 Flash (10s, 15 credits)") ---
		var modelChoice struct {
			Found bool    `json:"found"`
			Text  string  `json:"text"`
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(fmt.Sprintf(`(() => {
			const cands = %s.map(s => s.toLowerCase());
			const radios = Array.from(document.querySelectorAll('[role="radio"], input[type="radio"], label, button, [role="button"], li, div')).filter(el => {
				if (el.dataset && el.dataset.flowModelPicked === '1') return false;
				if (el.disabled || el.getAttribute('aria-disabled') === 'true' || el.getAttribute('aria-checked') === 'true') return false;
				const r = el.getBoundingClientRect();
				if (r.width < 60 || r.height < 18 || r.height > 76) return false;
				const t = (el.innerText || '').trim().replace(/\s+/g, ' ').toLowerCase();
				if (!t || t.length > 90 || t.includes('radio_button_checked')) return false;
				if (el.children.length > 5) return false;
				return (t.includes('use ') || t.includes('keep ') || t.includes('pakai ') || t.includes('gunakan ') || t.includes('credits') || t.includes('kredit')) &&
					(t.includes('omni') || t.includes('veo'));
			});
			// Sort tightest (smallest area) first so we click the exact option row, never a giant container
			radios.sort((a, b) => (a.getBoundingClientRect().width * a.getBoundingClientRect().height) - (b.getBoundingClientRect().width * b.getBoundingClientRect().height));
			for (const c of cands) {
				for (const el of radios) {
					const t = (el.innerText || '').trim();
					if (t.toLowerCase().includes(c)) {
						el.dataset.flowModelPicked = '1';
						el.scrollIntoView({ block: 'center', inline: 'nearest' });
						const r = el.getBoundingClientRect();
						return { found: true, text: t.replace(/\s+/g, ' ').slice(0, 60), x: r.left + r.width / 2, y: r.top + r.height / 2 };
					}
				}
			}
			return { found: false, text: '', x: 0, y: 0 };
		})()`, string(modelJSON)), &modelChoice))

		if modelChoice.Found && modelChoice.Text != lastClickedModelChoice {
			lastClickedModelChoice = modelChoice.Text
			fa.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[FLOW] Memilih mode otomatis: "%s"`, modelChoice.Text),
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
			Videos             []string `json:"videos"`
			PlayCards          int      `json:"playCards"`
			GeneratingCards    int      `json:"generatingCards"`
			DlBtnCount         int      `json:"dlBtnCount"`
			ThumbUpCount       int      `json:"thumbUpCount"`
			FlowPct            string   `json:"flowPct"`
			AgentStillRunning  bool     `json:"agentStillRunning"`
			AgentStartedRender bool     `json:"agentStartedRender"`
			ErrorBanner        string   `json:"errorBanner"`
		}
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
			const videos = Array.from(document.querySelectorAll('video'))
				.filter(v => { const r = v.getBoundingClientRect(); return r.width > 80 && r.height > 80 && r.top > 50; })
				.map(v => v.currentSrc || v.src || (v.querySelector('source') && v.querySelector('source').src) || '')
				.filter(Boolean);
			const bodyText = document.body ? document.body.innerText : '';
			const lowBody = bodyText.toLowerCase();
			const thumbUpCount = (bodyText.match(/\bthumb_up\b/gi) || []).length;
			const tailText = bodyText.slice(Math.max(0, bodyText.length - 360));
			const lowTail = tailText.toLowerCase();
			const agentStillRunning = tailText.includes('Hentikan') || /\bstop\b/i.test(tailText.slice(Math.max(0, tailText.length - 180)));
			const agentStartedRender = lowTail.includes('started generating') || lowTail.includes('mulai membuat') || lowTail.includes('sedang membuat') || lowTail.includes('generating your');

			// Inspect every play_circle card in the main media grid:
			// distinguish FINISHED cards (sharp <img>/<video>, no %) vs GENERATING cards (blurred grey box / shows 0%..99%)!
			const finishedSet = new Set();
			const generatingSet = new Set();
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
						const hasPct = /\b\d{1,3}%/.test(cardTxt);
						if (!hasPct) {
							finishedSet.add(cur);
						} else {
							generatingSet.add(cur);
						}
						break;
					}
					cur = cur.parentElement;
				}
			}
			const playCards = finishedSet.size;
			const generatingCards = generatingSet.size;
			const dlBtnCount = Array.from(document.querySelectorAll('button, a, [role="button"]')).filter(el => {
				const t = ((el.innerText || '') + ' ' + (el.getAttribute('aria-label') || '')).toLowerCase();
				return t.includes('download') || t.includes('unduh');
			}).length;
			const pctMatch = bodyText.match(/\b(\d{1,3})%/);
			const flowPct = pctMatch ? pctMatch[1] + '%' : '';
			let errorBanner = '';
			const errLines = bodyText.split(/\r?\n/).map(s => s.trim()).filter(Boolean);
			for (const l of errLines) {
				const low = l.toLowerCase();
				if (l.length < 160 && (
					low.includes('gagal membuat') || low.includes('failed to generate') ||
					low.includes('kredit tidak cukup') || low.includes('not enough credits') ||
					low.includes('melanggar kebijakan') || low.includes('violates') ||
					low.includes('something went wrong') || low.includes('terjadi kesalahan')
				)) {
					errorBanner = l;
					break;
				}
			}
			return { videos, playCards, generatingCards, dlBtnCount, thumbUpCount, flowPct, agentStillRunning, agentStartedRender, errorBanner };
		})()`, &pollState))

		// If Mode B Flow Agent stopped to ask a clarifying question or waits after a radio option is checked
		// instead of rendering video, automatically reply to confirm & start generation immediately (up to 3x)!
		// NEVER auto-reply if Flow already started generating a video card on the left!
		if autoReplyCount < 3 && elapsed >= 6*time.Second &&
			(lastAutoReplyAt.IsZero() || time.Since(lastAutoReplyAt) >= 12*time.Second) &&
			pollState.ThumbUpCount > existingThumbCount &&
			pollState.FlowPct == "" &&
			pollState.GeneratingCards == 0 &&
			!pollState.AgentStartedRender &&
			!pollState.AgentStillRunning &&
			pollState.PlayCards <= existingPlayCards &&
			foundVideoSrc == "" {
			autoReplyCount++
			lastAutoReplyAt = time.Now()
			existingThumbCount = pollState.ThumbUpCount
			fa.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[FLOW] Agen Flow menunggu konfirmasi (%d/3) → mengirim instruksi otomatis untuk langsung buat video...", autoReplyCount),
			})
			preset := PresetByID(card.Model)
			followUp := fmt.Sprintf("Yes, proceed using %s (%ds, %s, %s, 1 output, %d credits) based on the uploaded product image. Generate the video immediately without asking further questions.", preset.Label, preset.DefaultDuration, preset.DefaultAspectRatio, preset.DefaultResolution, preset.DefaultCredits)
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

		if pollState.ErrorBanner != "" {
			lowErr := strings.ToLower(pollState.ErrorBanner)
			if strings.Contains(lowErr, "kredit tidak cukup") || strings.Contains(lowErr, "not enough credits") || strings.Contains(lowErr, "kredit habis") {
				_, _ = fa.store.UpdateAccount(acc.ID, func(a *Account) {
					a.Credits = 0
					a.CreditsSynced = true
				})
				fa.emit("accounts", fa.store.GetAccounts())
				fa.bm.CloseChromeOnly(acc.ID)
				return GenerationResult{}, fmt.Errorf(`%w: %s`, ErrInsufficientCredits, pollState.ErrorBanner)
			}
			return GenerationResult{}, fmt.Errorf("Google Flow error: %s", pollState.ErrorBanner)
		}

		for _, src := range pollState.Videos {
			if !existingVideos[src] {
				foundVideoSrc = src
				break
			}
		}

		if pollState.FlowPct != "" || pollState.GeneratingCards > 0 {
			sawRenderPct = true
		}

		// Mark finished when:
		// 1) A real new MP4 URL was captured, OR
		// 2) A new main-grid video card has NO "%" badge (generatingCards == 0, flowPct == "", !agentStillRunning),
		//    confirmed for 2 consecutive polls AFTER either watching render "%" finish (sawRenderPct) OR >= 32s elapsed!
		readyByCard := pollState.PlayCards > existingPlayCards &&
			pollState.GeneratingCards == 0 &&
			pollState.FlowPct == "" &&
			!pollState.AgentStillRunning &&
			(sawRenderPct || elapsed >= 32*time.Second)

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
				Message: fmt.Sprintf("[FLOW] Cek (%ds) video=%d done=%d gen=%d | Layar Flow: %s", int(elapsed.Seconds()), len(pollState.Videos), pollState.PlayCards, pollState.GeneratingCards, chatTail),
			})
		}
	}

	if foundVideoSrc == "" && !hasNewVideoCard {
		return GenerationResult{}, fmt.Errorf(`Timeout menunggu video selesai (%d detik). Cek hasil langsung di Flow.`, int(maxWait.Seconds()))
	}

	// Step 8: Scrape & Download via Flow's context menu (SS 4: Right-click / ⋮ on newest video -> Download -> 720p Ukuran asli)
	// and save sequentially as "01 <nama video>.mp4", "02 <nama video>.mp4", ...
	quality := card.Resolution
	if quality == "" {
		quality = settings.DefaultResolution
	}
	if quality == "" {
		quality = "720p"
	}

	onProgress(95, fmt.Sprintf("Mengunduh video (%s)...", quality))
	_ = os.MkdirAll(settings.DownloadDir, 0o755)
	fileName := BuildOutputFilename(settings.DownloadDir, card)
	localPath := filepath.Join(settings.DownloadDir, fileName)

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
				if (!t || t.length > 44 || t.includes('720p') || t.includes('270p') || t.includes('1080p') || t.includes('favorit')) return false;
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
			// Hover AND click "Download ▸" to open the 270p / 720p Ukuran asli / 1080p / 4K submenu (SS 4!)
			_ = chromedp.Run(tabCtx,
				cdpinput.DispatchMouseEvent(cdpinput.MouseMoved, dlMenuPos.X, dlMenuPos.Y),
			)
			_ = sleepCtx(ctx, 650*time.Millisecond)

			qualCandidates := []string{quality}
			switch strings.ToLower(quality) {
			case "360p":
				qualCandidates = append(qualCandidates, "360p", "ukuran asli", "original size", "720p")
			case "720p":
				qualCandidates = append(qualCandidates, "720p", "ukuran asli", "original size")
			case "1080p":
				qualCandidates = append(qualCandidates, "1080p", "resolusi ditingkatkan", "upscaled")
			case "4k":
				qualCandidates = append(qualCandidates, "4k", "2160p")
			}
			qualJSON, _ := json.Marshal(qualCandidates)

			var qualPos struct {
				Found bool    `json:"found"`
				Label string  `json:"label"`
				X     float64 `json:"x"`
				Y     float64 `json:"y"`
			}
			findQualJS := fmt.Sprintf(`(() => {
				const cands = %s.map(s => s.toLowerCase());
				const isComposerPill = (t) => t.includes('dtk') || t.includes('crop_') || t.includes('spark') || t.includes('video ·') || t.includes('x1') || t.includes('x2');
				// Search ONLY inside popup menu/overlay items (and strictly above the bottom composer bar!)
				const menuScopes = Array.from(document.querySelectorAll('[role="menu"], [data-radix-menu-content], [data-radix-popper-content-wrapper], .cdk-overlay-pane'));
				const rawItems = menuScopes.length > 0
					? menuScopes.flatMap(sc => Array.from(sc.querySelectorAll('[role="menuitem"], [role="option"], li, button, div')))
					: Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], li'));
				const items = rawItems.filter(el => {
					const r = el.getBoundingClientRect();
					return r.width > 50 && r.height > 20 && r.height < 110 && r.bottom < window.innerHeight - 95 && el.children.length <= 5;
				});
				// Priority 1: exact "720p" + "ukuran asli" / "original"
				for (const el of items) {
					const t = (el.innerText || '').trim().toLowerCase();
					if (!t || t.length > 70 || t.includes('gif') || t.includes('upgrade') || isComposerPill(t)) continue;
					if (t.includes('ukuran asli') || t.includes('original size')) {
						const r = el.getBoundingClientRect();
						return { found: true, label: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 40), x: r.left + r.width / 2, y: r.top + r.height / 2 };
					}
				}
				// Priority 2: match chosen quality candidate (720p / 1080p / 4k)
				for (const c of cands) {
					for (const el of items) {
						const t = (el.innerText || '').trim().toLowerCase();
						if (!t || t.length > 70 || t.includes('gif') || t.includes('upgrade') || isComposerPill(t)) continue;
						if (t.includes(c)) {
							const r = el.getBoundingClientRect();
							return { found: true, label: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 40), x: r.left + r.width / 2, y: r.top + r.height / 2 };
						}
					}
				}
				return { found: false, label: '', x: 0, y: 0 };
			})()`, string(qualJSON))

			_ = chromedp.Run(tabCtx, chromedp.Evaluate(findQualJS, &qualPos))
			// If hover alone didn't open the submenu, click "Download" once then re-check!
			if !qualPos.Found {
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(dlMenuPos.X, dlMenuPos.Y))
				_ = sleepCtx(ctx, 600*time.Millisecond)
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(findQualJS, &qualPos))
			}

			// If chosen quality (e.g. 1080p/4K) was locked behind Upgrade, fall back to 720p Ukuran asli!
			if !qualPos.Found && strings.ToLower(quality) != "720p" {
				_ = chromedp.Run(tabCtx, chromedp.Evaluate(`(() => {
					const items = Array.from(document.querySelectorAll('[role="menuitem"], [role="option"], li')).filter(el => {
						const r = el.getBoundingClientRect();
						return r.width > 50 && r.height > 20 && r.height < 110 && r.bottom < window.innerHeight - 95;
					});
					for (const el of items) {
						const t = (el.innerText || '').trim().toLowerCase();
						if (t.includes('720p') && !t.includes('upgrade') && !t.includes('dtk')) {
							const r = el.getBoundingClientRect();
							return { found: true, label: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 40), x: r.left + r.width / 2, y: r.top + r.height / 2 };
						}
					}
					return { found: false, label: '', x: 0, y: 0 };
				})()`, &qualPos))
			}

			if qualPos.Found {
				fa.emit("log", LogEntry{Level: "info", Message: fmt.Sprintf(`[FLOW] Klik kualitas download: "%s"`, qualPos.Label)})
				_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(qualPos.X, qualPos.Y))

				// Wait up to 15s for CDP download in stageDir to finish
				dlDeadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(dlDeadline) {
					if err := sleepCtx(ctx, 600*time.Millisecond); err != nil {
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
							continue
						}
						if strings.HasSuffix(strings.ToLower(name), ".mp4") || strings.HasSuffix(strings.ToLower(name), ".webm") {
							readyFile = filepath.Join(stageDir, name)
						}
					}
					if readyFile != "" && !hasInProgress {
						if err := copyFile(readyFile, localPath); err == nil {
							_ = os.RemoveAll(stageDir)
							downloadedViaFlowUI = true
							fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan (%s): %s", qualPos.Label, fileName)})
							break
						}
					}
				}
			}
		}
		// Close any leftover menu cleanly
		_ = chromedp.Run(tabCtx, chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`, nil))
	}

	// Method B: Direct MP4 download fallback — if <video> isn't mounted yet, click the finished video card once
	// so Flow opens its player & mounts <video src="https://...">, then download cleanly via Go HTTP (ZERO CORS)!
	if !downloadedViaFlowUI {
		if foundVideoSrc == "" && vidCardPos.Found {
			fa.emit("log", LogEntry{Level: "info", Message: "[FLOW] Membuka player video untuk mengambil link MP4 asli..."})
			_ = chromedp.Run(tabCtx, chromedp.MouseClickXY(vidCardPos.X, vidCardPos.Y))
			for waitV := 0; waitV < 8; waitV++ {
				_ = sleepCtx(ctx, 600*time.Millisecond)
				netVidMu.Lock()
				if netVideoURL != "" && !existingVideos[netVideoURL] {
					foundVideoSrc = netVideoURL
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
			return GenerationResult{}, fmt.Errorf("Video selesai tapi URL/file download tidak ditemukan.")
		}

		savedDirect := false
		if strings.HasPrefix(foundVideoSrc, "http://") || strings.HasPrefix(foundVideoSrc, "https://") {
			fa.emit("log", LogEntry{Level: "info", Message: "[DOWNLOAD] Mengunduh MP4 langsung via Go HTTP (tanpa CORS)..."})
			httpClient := &http.Client{Timeout: 60 * time.Second}
			if resp, errH := httpClient.Get(foundVideoSrc); errH == nil {
				defer resp.Body.Close()
				if resp.StatusCode == 200 {
					if outFile, errF := os.Create(localPath); errF == nil {
						written, errCopy := io.Copy(outFile, resp.Body)
						_ = outFile.Close()
						if errCopy == nil && written > 10000 {
							savedDirect = true
							fa.emit("log", LogEntry{Level: "success", Message: fmt.Sprintf("[DOWNLOAD] Tersimpan (%d KB): %s", written/1024, fileName)})
						}
					}
				}
			}
		}

		if !savedDirect {
			var b64 string
			fetchJS := fmt.Sprintf(`(async () => {
				const resp = await fetch(%q);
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
				return GenerationResult{}, fmt.Errorf("Video selesai di Flow tapi gagal mengunduh bytes video: %v", err)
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

	return GenerationResult{FileName: fileName, LocalPath: localPath, IsDemo: false}, nil
}
