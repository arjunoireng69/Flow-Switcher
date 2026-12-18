package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow-studio/internal"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

type App struct {
	ctx      context.Context
	store    *internal.Store
	bm       *internal.BrowserManager
	flow     *internal.FlowAutomation
	queue    *internal.QueueManager
	gemini   *internal.GeminiClient
	upscaler *internal.VideoUpscaler

	logMu  sync.Mutex
	emitMu sync.Mutex
	logs   []internal.LogEntry
}

func NewApp() *App {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	dataDir := filepath.Join(cwd, "data")
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		dataDir = filepath.Join(cfgDir, "FlowStudio")
	}
	a := &App{
		logs: []internal.LogEntry{},
	}
	a.store = internal.NewStore(cwd, dataDir)
	a.bm = internal.NewBrowserManager(a.store, a.emit)
	a.flow = internal.NewFlowAutomation(a.store, a.bm, a.emit)
	a.queue = internal.NewQueueManager(a.store, a.bm, a.flow, a.emit)
	a.gemini = internal.NewGeminiClient()
	a.upscaler = internal.NewVideoUpscaler(a.store.DataDir, a.emit)
	return a
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

func (a *App) shutdown(_ context.Context) {
	a.queue.StopQueue()
	for _, acc := range a.store.GetAccounts() {
		a.bm.CloseAccountBrowser(acc.ID)
	}
}

func (a *App) emit(event string, data any) {
	if event == "log" {
		if entry, ok := data.(internal.LogEntry); ok {
			if entry.Time == "" {
				entry.Time = time.Now().Format("15:04:05")
			}
			a.logMu.Lock()
			a.logs = append([]internal.LogEntry{entry}, a.logs...)
			if len(a.logs) > 80 {
				a.logs = a.logs[:80]
			}
			a.logMu.Unlock()
			data = entry
		}
	}
	if a.ctx != nil {
		a.emitMu.Lock()
		defer a.emitMu.Unlock()
		defer func() {
			if r := recover(); r != nil {
				_ = os.WriteFile(
					filepath.Join(a.store.DataDir, "crash.log"),
					[]byte(fmt.Sprintf("[%s] emit panic: %v\n%s\n", time.Now().Format(time.RFC3339), r, string(debug.Stack()))),
					0o644,
				)
			}
		}()
		wailsRuntime.EventsEmit(a.ctx, event, data)
	}
}

type BootstrapState struct {
	Accounts        []internal.Account      `json:"accounts"`
	ActiveAccountID string                  `json:"activeAccountId"`
	Cards           []internal.Card         `json:"cards"`
	Settings        internal.Settings       `json:"settings"`
	Queue           internal.QueueStatus    `json:"queue"`
	Presets         []internal.ModelPreset  `json:"presets"`
	FlowConfig      internal.FlowConfig     `json:"flowConfig"`
	History         []internal.HistoryEntry `json:"history"`
	Logs            []internal.LogEntry     `json:"logs"`
	DetectedChrome  string                  `json:"detectedChrome"`
	Upscaler        internal.UpscalerStatus `json:"upscaler"`
}

func (a *App) GetState() BootstrapState {
	a.logMu.Lock()
	logsCopy := make([]internal.LogEntry, len(a.logs))
	copy(logsCopy, a.logs)
	a.logMu.Unlock()

	return BootstrapState{
		Accounts:        a.store.GetAccounts(),
		ActiveAccountID: a.store.GetActiveAccountID(),
		Cards:           a.store.GetCards(),
		Settings:        a.store.GetSettings(),
		Queue:           a.queue.GetStatus(),
		Presets:         internal.ModelPresets,
		FlowConfig:      a.store.GetFlowConfig(),
		History:         a.store.GetHistory(),
		Logs:            logsCopy,
		DetectedChrome:  a.bm.DetectChromeExecutable(),
		Upscaler:        a.upscaler.Status(),
	}
}

// --- Accounts ---

type AccountInput struct {
	Name            string `json:"name"`
	Email           string `json:"email"`
	Credits         int    `json:"credits"`
	CreditResetInfo string `json:"creditResetInfo"`
	PlanTier        string `json:"planTier"` // "" | "pro" | "free"
	Notes           string `json:"notes"`
}

func (a *App) AddAccount(in AccountInput) map[string]any {
	acc := a.store.AddAccount(in.Name, in.Email, in.Credits, in.Notes)
	if strings.TrimSpace(in.CreditResetInfo) != "" || in.PlanTier == "pro" || in.PlanTier == "free" {
		acc, _ = a.store.UpdateAccount(acc.ID, func(ac *internal.Account) {
			if strings.TrimSpace(in.CreditResetInfo) != "" {
				ac.CreditResetInfo = strings.TrimSpace(in.CreditResetInfo)
			}
			if in.PlanTier == "pro" || in.PlanTier == "free" {
				ac.PlanTier = in.PlanTier
			}
		})
	}
	a.emit("accounts", a.store.GetAccounts())
	a.emit("log", internal.LogEntry{Level: "info", Message: fmt.Sprintf(`Akun "%s" ditambahkan.`, acc.Name)})
	return map[string]any{
		"account":         acc,
		"activeAccountId": a.store.GetActiveAccountID(),
	}
}

func (a *App) UpdateAccount(id string, in AccountInput) (internal.Account, error) {
	acc, err := a.store.UpdateAccount(id, func(ac *internal.Account) {
		cleanEmail := strings.TrimSpace(in.Email)
		if cleanEmail != "" {
			ac.Email = cleanEmail
			ac.Name = cleanEmail
		} else if strings.TrimSpace(in.Name) != "" {
			ac.Name = strings.TrimSpace(in.Name)
		}
		if in.Credits >= 0 {
			ac.Credits = in.Credits
			ac.CreditsSynced = true
		}
		ac.CreditResetInfo = strings.TrimSpace(in.CreditResetInfo)
		if in.PlanTier == "" || in.PlanTier == "pro" || in.PlanTier == "free" {
			ac.PlanTier = in.PlanTier
		}
		ac.Notes = strings.TrimSpace(in.Notes)
	})
	if err != nil {
		return internal.Account{}, err
	}
	a.queue.ClearAccountCreditBlock(id)
	a.emit("accounts", a.store.GetAccounts())
	return acc, nil
}

func (a *App) ActivateAccount(id string) (string, error) {
	acc, err := a.store.SetActiveAccount(id)
	if err != nil {
		return "", err
	}
	a.emit("accounts", a.store.GetAccounts())
	return acc.ID, nil
}

func (a *App) DeleteAccount(id string) (string, error) {
	a.bm.CloseAccountBrowser(id)
	removed, err := a.store.DeleteAccount(id)
	if err != nil {
		return "", err
	}
	a.emit("accounts", a.store.GetAccounts())
	a.emit("log", internal.LogEntry{Level: "warn", Message: fmt.Sprintf(`Akun "%s" dihapus.`, removed.Name)})
	return a.store.GetActiveAccountID(), nil
}

// CleanAccountBrowserData clears Chrome caches (and optionally Flow-specific cookies/site storage
// without logging out of Google) for a single account.
func (a *App) CleanAccountBrowserData(id string, clearFlowCookies bool) (map[string]any, error) {
	acc, ok := a.store.GetAccountByID(id)
	if !ok {
		return nil, fmt.Errorf("akun tidak ditemukan")
	}
	st := a.queue.GetStatus()
	if slot := st.AccountWorkers[id]; slot != 0 {
		return nil, fmt.Errorf(`Akun "%s" sedang dipakai render Kartu #%d — tunggu selesai dulu.`, acc.Name, slot)
	}
	freed, ckCount, err := a.bm.CleanAccountCacheAndFlowCookies(id, clearFlowCookies)
	if err != nil {
		return nil, err
	}
	mb := float64(freed) / 1048576
	msg := fmt.Sprintf(`[CLEAN] "%s": %.1f MB cache dibersihkan (%d cookie Flow dihapus, login Google tetap aman).`, acc.Name, mb, ckCount)
	a.emit("log", internal.LogEntry{Level: "success", Message: msg})
	return map[string]any{
		"freedBytes":     freed,
		"freedMB":        mb,
		"deletedCookies": ckCount,
		"message":        msg,
	}, nil
}

// CleanAllAccountsCache clears Chrome disk caches across all idle accounts cleanly without logging out.
func (a *App) CleanAllAccountsCache(clearFlowCookies bool) (map[string]any, error) {
	st := a.queue.GetStatus()
	accounts := a.store.GetAccounts()
	var totalFreed int64
	totalCookies := 0
	cleaned := 0
	for _, acc := range accounts {
		if st.AccountWorkers[acc.ID] != 0 {
			continue
		}
		freed, ck, err := a.bm.CleanAccountCacheAndFlowCookies(acc.ID, clearFlowCookies)
		if err == nil {
			totalFreed += freed
			totalCookies += ck
			cleaned++
		}
	}
	mb := float64(totalFreed) / 1048576
	msg := fmt.Sprintf(`[CLEAN] Selesai bersihkan %d akun: %.1f MB cache dihapus (login Google tetap aman).`, cleaned, mb)
	a.emit("log", internal.LogEntry{Level: "success", Message: msg})
	return map[string]any{
		"cleaned":        cleaned,
		"freedBytes":     totalFreed,
		"freedMB":        mb,
		"deletedCookies": totalCookies,
		"message":        msg,
	}, nil
}

// LaunchAccount opens Chrome for login and automatically closes it once Google Flow login succeeds.
func (a *App) LaunchAccount(id string) error {
	if err := a.bm.LaunchLoginAndAutoClose(id); err != nil {
		a.emit("log", internal.LogEntry{Level: "error", Message: err.Error()})
		return err
	}
	return nil
}

func (a *App) CheckAccount(id string) (internal.SessionCheckResult, error) {
	// Keep background Flow browser warm for this account until credits run out
	res, err := a.bm.CheckAccountSession(id, true)
	if err != nil {
		a.emit("log", internal.LogEntry{Level: "error", Message: err.Error()})
		return internal.SessionCheckResult{}, err
	}
	a.queue.ClearAccountCreditBlock(id)
	return res, nil
}

// SyncAllAccounts silently syncs email, live credits, and credit reset date for ALL accounts sequentially.
func (a *App) SyncAllAccounts() int {
	a.queue.ClearAccountCreditBlock("")
	accounts := a.store.GetAccounts()
	activeID := a.store.GetActiveAccountID()
	synced := 0
	for _, acc := range accounts {
		// Only skip brand-new accounts whose Chrome profile folder has never been used
		if acc.Status == "idle" && acc.Email == "" {
			if entries, err := os.ReadDir(acc.ProfileDir); err != nil || len(entries) == 0 {
				continue
			}
		}
		a.emit("log", internal.LogEntry{
			Level:   "info",
			Message: fmt.Sprintf(`Sync kredit terbaru "%s"...`, acc.Name),
		})
		// Keep active account warm only if headless background mode is enabled; otherwise close after sync to save RAM
		keepWarm := acc.ID == activeID && a.store.GetSettings().HeadlessGenerate
		if res, err := a.bm.CheckAccountSession(acc.ID, keepWarm); err == nil && res.LoggedIn {
			synced++
		}
	}
	a.emit("accounts", a.store.GetAccounts())
	a.emit("log", internal.LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("Sync selesai (%d akun diperbarui).", synced),
	})
	return synced
}

// --- Settings & Master Prompt ---

func (a *App) UpdateSettings(st internal.Settings) internal.Settings {
	updated := a.store.UpdateSettings(func(cur *internal.Settings) {
		if st.Mode != "" {
			cur.Mode = st.Mode
		}
		if st.RenderMode == "auto" || st.RenderMode == "manual" {
			cur.RenderMode = st.RenderMode
		}
		if st.MaxParallel >= 1 && st.MaxParallel <= 5 {
			cur.MaxParallel = st.MaxParallel
		}
		cur.HeadlessGenerate = st.HeadlessGenerate
		cur.AutoDownload = st.AutoDownload
		cur.AutoRotateAccount = st.AutoRotateAccount
		cur.MasterPrompt = st.MasterPrompt
		if st.PromptMode == "manual" || st.PromptMode == "gemini" {
			cur.PromptMode = st.PromptMode
		}
		cur.GeminiAPIKey = strings.TrimSpace(st.GeminiAPIKey)
		if strings.TrimSpace(st.GeminiModel) != "" {
			cur.GeminiModel = strings.TrimSpace(st.GeminiModel)
		}
		if st.GeminiLanguage == "en" || st.GeminiLanguage == "id" {
			cur.GeminiLanguage = st.GeminiLanguage
		}
		if strings.TrimSpace(st.GeminiStyle) != "" {
			cur.GeminiStyle = strings.TrimSpace(st.GeminiStyle)
		}
		cur.GeminiCustomPrompt = strings.TrimSpace(st.GeminiCustomPrompt)
		cur.GeminiAutoOnUpload = st.GeminiAutoOnUpload
		if strings.TrimSpace(st.DownloadDir) != "" {
			cur.DownloadDir = strings.TrimSpace(st.DownloadDir)
		}
		cur.ChromePath = strings.TrimSpace(st.ChromePath)
		if st.DefaultModel != "" {
			preset := internal.PresetByID(st.DefaultModel)
			internal.ApplyPresetToSettings(cur, preset)
		}
		if st.DefaultAspectRatio == "9:16" || st.DefaultAspectRatio == "16:9" {
			cur.DefaultAspectRatio = st.DefaultAspectRatio
		}
		cur.DefaultNativeAudio = st.DefaultNativeAudio
		if st.DelayBetweenCardsSec >= 0 {
			cur.DelayBetweenCardsSec = st.DelayBetweenCardsSec
		}
		switch st.LocalUpscaleMode {
		case internal.UpscaleModeOff, internal.UpscaleModeFFmpeg720, internal.UpscaleModeFFmpeg1080, internal.UpscaleModeAI1080:
			cur.LocalUpscaleMode = st.LocalUpscaleMode
		}
	})
	a.emit("settings", updated)
	a.emit("cards", a.store.GetCards())
	return updated
}

func (a *App) SaveFlowConfig(cfg internal.FlowConfig) (internal.FlowConfig, error) {
	saved, err := a.store.SaveFlowConfig(cfg)
	if err != nil {
		return cfg, err
	}
	a.emit("log", internal.LogEntry{Level: "info", Message: "Selector Google Flow disimpan."})
	return saved, nil
}

func (a *App) PickDownloadFolder() (string, error) {
	if a.ctx == nil {
		return "", fmt.Errorf("context belum siap")
	}
	dir, err := wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:            "Pilih Folder Download Video",
		DefaultDirectory: a.store.GetSettings().DownloadDir,
	})
	if err != nil || dir == "" {
		return "", err
	}
	updated := a.store.UpdateSettings(func(cur *internal.Settings) {
		cur.DownloadDir = dir
	})
	a.emit("settings", updated)
	return dir, nil
}

func openWindowsFolder(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	dir = filepath.Clean(dir)
	_ = os.MkdirAll(dir, 0o755)
	_ = exec.Command("explorer.exe", dir).Start()
	return dir
}

func (a *App) OpenDownloadsFolder() string {
	return openWindowsFolder(a.store.GetSettings().DownloadDir)
}

// OpenCardFolder opens Windows Explorer straight into the folder where the card's video is saved.
func (a *App) OpenCardFolder(slot int) string {
	if card, ok := a.store.GetCard(slot); ok && card.VideoLocalPath != "" {
		if _, err := os.Stat(card.VideoLocalPath); err == nil {
			return openWindowsFolder(filepath.Dir(card.VideoLocalPath))
		}
	}
	return a.OpenDownloadsFolder()
}

// --- Cards ---

func (a *App) UpdateCardPromptOverride(slot int, promptOverride string) (internal.Card, error) {
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.PromptOverride = promptOverride
	})
	if err != nil {
		return internal.Card{}, err
	}
	return card, nil
}

func (a *App) UpdateCardProductName(slot int, productName string) (internal.Card, error) {
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.ProductName = strings.TrimSpace(productName)
	})
	if err != nil {
		return internal.Card{}, err
	}
	return card, nil
}

func (a *App) UpdateCardAccount(slot int, accountID string) (internal.Card, error) {
	if strings.TrimSpace(accountID) == "" {
		accountID = "auto"
	}
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.AccountID = accountID
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
}

func (a *App) PickCardImagesBulk() ([]internal.Card, error) {
	if a.ctx == nil {
		return nil, fmt.Errorf("context belum siap")
	}
	paths, err := wailsRuntime.OpenMultipleFilesDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title: "Pilih 1–10 Gambar Produk",
		Filters: []wailsRuntime.FileFilter{
			{DisplayName: "Gambar (*.png;*.jpg;*.jpeg;*.webp)", Pattern: "*.png;*.jpg;*.jpeg;*.webp"},
		},
	})
	if err != nil || len(paths) == 0 {
		return a.store.GetCards(), err
	}

	cards := a.store.GetCards()
	// Fill empty slots first; if all slots are filled, overwrite sequentially from slot 1
	targetSlots := []int{}
	for _, c := range cards {
		if c.ImagePath == "" && c.Status != "running" {
			targetSlots = append(targetSlots, c.Slot)
		}
	}
	if len(targetSlots) == 0 {
		for _, c := range cards {
			if c.Status != "running" {
				targetSlots = append(targetSlots, c.Slot)
			}
		}
	}

	loaded := 0
	for i, srcPath := range paths {
		if i >= len(targetSlots) {
			break
		}
		raw, errR := os.ReadFile(srcPath)
		if errR != nil {
			continue
		}
		slot := targetSlots[i]
		fileName := filepath.Base(srcPath)
		ext := filepath.Ext(fileName)
		if ext == "" {
			ext = ".png"
		}
		storedName := fmt.Sprintf("card%d_%d%s", slot, time.Now().UnixMilli()+int64(i), ext)
		fullPath := filepath.Join(a.store.UploadsDir, storedName)
		if errW := os.WriteFile(fullPath, raw, 0o644); errW != nil {
			continue
		}
		mediaURL := "/media/uploads/" + storedName
		autoProd := internal.ExtractProductNameFromFilename(fileName)
		_, _ = a.store.UpdateCard(slot, func(c *internal.Card) {
			prevHadVideo := c.Status == "completed" || c.VideoLocalPath != ""
			c.ImagePath = fullPath
			c.ImageURL = mediaURL
			c.ImageName = fileName
			// Preserve product name if the user already filled it BEFORE uploading the image!
			if prevHadVideo {
				c.ProductName = autoProd
			} else if strings.TrimSpace(c.ProductName) == "" && autoProd != "" {
				c.ProductName = autoProd
			}
			// New image loaded -> reset previous completed/error render state so Generate All includes this card!
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Siap"
			c.Error = ""
			c.VideoFileName = ""
			c.VideoURL = ""
			c.VideoLocalPath = ""
			c.Downloaded = false
			c.FlowProjectURL = ""
			c.FlowProjectAccID = ""
		})
		a.queue.ClearFailedSeq(slot)
		loaded++
	}

	updated := a.store.GetCards()
	a.emit("cards", updated)
	if loaded > 0 {
		a.emit("log", internal.LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("%d gambar berhasil dimuat ke kartu render.", loaded),
		})
	}
	return updated, nil
}

func (a *App) UploadCardImage(slot int, fileName, base64Data string) (internal.Card, error) {
	if idx := strings.Index(base64Data, ","); idx != -1 {
		base64Data = base64Data[idx+1:]
	}
	raw, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return internal.Card{}, fmt.Errorf("gagal decode gambar: %w", err)
	}
	ext := filepath.Ext(fileName)
	if ext == "" {
		ext = ".png"
	}
	storedName := fmt.Sprintf("card%d_%d%s", slot, time.Now().UnixMilli(), ext)
	fullPath := filepath.Join(a.store.UploadsDir, storedName)
	if err := os.WriteFile(fullPath, raw, 0o644); err != nil {
		return internal.Card{}, err
	}

	mediaURL := "/media/uploads/" + storedName
	autoProd := internal.ExtractProductNameFromFilename(fileName)
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		prevHadVideo := c.Status == "completed" || c.VideoLocalPath != ""
		c.ImagePath = fullPath
		c.ImageURL = mediaURL
		if fileName != "" {
			c.ImageName = fileName
		} else {
			c.ImageName = storedName
		}
		// Preserve product name if the user already filled it BEFORE pasting/uploading the image!
		if prevHadVideo {
			c.ProductName = autoProd
		} else if strings.TrimSpace(c.ProductName) == "" && autoProd != "" {
			c.ProductName = autoProd
		}
		// New image uploaded/pasted -> clear previous completed/error state so Generate All renders it cleanly!
		c.Status = "idle"
		c.Progress = 0
		c.StatusMessage = "Siap"
		c.Error = ""
		c.VideoFileName = ""
		c.VideoURL = ""
		c.VideoLocalPath = ""
		c.Downloaded = false
		c.FlowProjectURL = ""
		c.FlowProjectAccID = ""
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.queue.ClearFailedSeq(slot)
	a.emit("cards", a.store.GetCards())
	return card, nil
}

func (a *App) RemoveCardImage(slot int) (internal.Card, error) {
	a.queue.ClearFailedSeq(slot)
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.ImagePath = ""
		c.ImageURL = ""
		c.ImageName = ""
		c.ProductName = ""
		if c.Status != "running" {
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Siap"
			c.Error = ""
			c.VideoFileName = ""
			c.VideoURL = ""
			c.VideoLocalPath = ""
			c.Downloaded = false
			c.FlowProjectURL = ""
			c.FlowProjectAccID = ""
		}
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
}

func (a *App) ResetCard(slot int) (internal.Card, error) {
	a.queue.CancelCard(slot)
	a.queue.ClearFailedSeq(slot)
	card, err := a.store.ResetCard(slot)
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
}

// ClearAllCardImages clears uploaded images & render results across all non-running cards in one click.
func (a *App) ClearAllCardImages() []internal.Card {
	cleared := 0
	for _, c := range a.store.GetCards() {
		if c.Status == "running" {
			continue
		}
		if c.ImagePath != "" || c.VideoLocalPath != "" || c.ProductName != "" || c.PromptOverride != "" {
			a.queue.CancelCard(c.Slot)
			a.queue.ClearFailedSeq(c.Slot)
			_, _ = a.store.ResetCard(c.Slot)
			cleared++
		}
	}
	updated := a.store.GetCards()
	a.emit("cards", updated)
	if cleared > 0 {
		a.emit("log", internal.LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("Semua gambar dibersihkan (%d kartu direset untuk batch baru).", cleared),
		})
	}
	return updated
}

// --- Gemini AI Prompt Generator ---

func (a *App) TestGeminiKey(apiKey, model string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	msg, err := a.gemini.TestKey(ctx, apiKey, model)
	if err != nil {
		a.emit("log", internal.LogEntry{Level: "error", Message: "Tes Gemini API Key gagal: " + err.Error()})
		return "", err
	}
	a.emit("log", internal.LogEntry{Level: "success", Message: msg})
	return msg, nil
}

func (a *App) ListGeminiModels(apiKey string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return a.gemini.ListModels(ctx, apiKey)
}

func (a *App) IdentifyCardProductName(slot int) (internal.Card, error) {
	card, ok := a.store.GetCard(slot)
	if !ok || card.ImagePath == "" {
		return card, nil
	}
	if strings.TrimSpace(card.ProductName) != "" {
		return card, nil
	}
	settings := a.store.GetSettings()
	if strings.TrimSpace(settings.GeminiAPIKey) == "" {
		return card, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	name, err := a.gemini.IdentifyProductNameFromImage(ctx, settings, card.ImagePath)
	if err != nil || name == "" {
		return card, err
	}
	updated, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		if strings.TrimSpace(c.ProductName) == "" {
			c.ProductName = name
		}
	})
	if err != nil {
		return card, err
	}
	a.emit("cards", a.store.GetCards())
	a.emit("log", internal.LogEntry{
		Level:   "info",
		Message: fmt.Sprintf("[Gemini] Nama produk Kartu #%d terdeteksi: %s", slot, name),
	})
	return updated, nil
}

func (a *App) GenerateCardPromptAI(slot int) (internal.Card, error) {
	card, ok := a.store.GetCard(slot)
	if !ok {
		return internal.Card{}, fmt.Errorf("Kartu %d tidak ditemukan", slot)
	}
	if card.ImagePath == "" {
		return internal.Card{}, fmt.Errorf("Upload gambar di Kartu %d dulu sebelum membuat prompt AI.", slot)
	}
	settings := a.store.GetSettings()
	if strings.TrimSpace(settings.GeminiAPIKey) == "" {
		return internal.Card{}, fmt.Errorf("Gemini API Key belum diisi. Buka Settings untuk mengaturnya.")
	}

	a.emit("log", internal.LogEntry{
		Level:   "info",
		Message: fmt.Sprintf("[Gemini] Menganalisis gambar Kartu #%d (%s)...", slot, settings.GeminiModel),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	productName, promptText, err := a.gemini.GenerateProductAndPromptForImage(ctx, settings, card.ImagePath, card.Duration, card.AspectRatio, card.ProductName)
	if err != nil {
		a.emit("log", internal.LogEntry{Level: "error", Message: fmt.Sprintf("[Gemini] Kartu #%d gagal: %v", slot, err)})
		return internal.Card{}, err
	}

	updated, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.PromptOverride = promptText
		c.Prompt = promptText
		if strings.TrimSpace(c.ProductName) == "" && productName != "" {
			c.ProductName = productName
		}
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	a.emit("log", internal.LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("[Gemini] Kartu #%d siap%s.", slot, func() string {
			if productName != "" {
				return " • Produk: " + productName
			}
			return ""
		}()),
	})
	return updated, nil
}

func (a *App) GenerateAllPromptsAI() ([]internal.Card, error) {
	settings := a.store.GetSettings()
	if strings.TrimSpace(settings.GeminiAPIKey) == "" {
		return nil, fmt.Errorf("Gemini API Key belum diisi. Buka Settings untuk memasukkan API Key.")
	}

	cards := a.store.GetCards()
	targets := []int{}
	for _, c := range cards {
		if c.ImagePath != "" && c.Status != "running" {
			targets = append(targets, c.Slot)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("Belum ada kartu yang terisi gambar untuk dibuatkan prompt AI.")
	}

	a.emit("log", internal.LogEntry{
		Level:   "info",
		Message: fmt.Sprintf("[Gemini] Membuat prompt AI untuk %d kartu...", len(targets)),
	})

	succeeded := 0
	var lastErr error
	for idx, slot := range targets {
		if idx > 0 {
			time.Sleep(650 * time.Millisecond)
		}
		if _, err := a.GenerateCardPromptAI(slot); err != nil {
			lastErr = err
			continue
		}
		succeeded++
	}

	updated := a.store.GetCards()
	if succeeded == 0 && lastErr != nil {
		return updated, lastErr
	}
	a.emit("log", internal.LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("[Gemini] Selesai membuat prompt AI untuk %d/%d kartu.", succeeded, len(targets)),
	})
	return updated, nil
}

// --- Queue & Downloads ---

func (a *App) GenerateCard(slot int) (internal.QueueStatus, error) {
	return a.queue.EnqueueSingle(slot)
}

func (a *App) CancelCard(slot int) internal.QueueStatus {
	return a.queue.CancelCard(slot)
}

func (a *App) StartQueueAll() (internal.QueueStatus, error) {
	return a.queue.EnqueueAllSequential()
}

func (a *App) StopQueue() internal.QueueStatus {
	return a.queue.StopQueue()
}

func (a *App) DownloadCard(slot int) (string, error) {
	targetPath, fileName, err := a.queue.SaveCardToDownloads(slot)
	if err != nil {
		return "", err
	}
	a.emit("log", internal.LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("[Kartu %d] Video tersimpan: %s", slot, fileName),
	})
	return targetPath, nil
}

func (a *App) DownloadAllCompleted() int {
	count := 0
	for _, c := range a.store.GetCards() {
		if c.Status == "completed" && c.VideoLocalPath != "" {
			if _, _, err := a.queue.SaveCardToDownloads(c.Slot); err == nil {
				count++
			}
		}
	}
	a.emit("log", internal.LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("%d video selesai disimpan ke folder downloads.", count),
	})
	return count
}

// --- Local Hybrid Upscaler (FFmpeg / AI Real-ESRGAN) ---

func (a *App) GetUpscalerStatus() internal.UpscalerStatus {
	return a.upscaler.Status()
}

func (a *App) InstallFFmpeg() (internal.UpscalerStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	st, err := a.upscaler.InstallFFmpeg(ctx)
	a.emit("upscaler", st)
	return st, err
}

func (a *App) InstallRealESRGAN() (internal.UpscalerStatus, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	st, err := a.upscaler.InstallRealESRGAN(ctx)
	a.emit("upscaler", st)
	return st, err
}

// UpscaleCardNow runs local FFmpeg or AI Real-ESRGAN upscale immediately on an already-saved card video
// so the user can test and compare 720p/1080p results without spending Flow credits!
func (a *App) UpscaleCardNow(slot int, mode string) (internal.Card, error) {
	card, ok := a.store.GetCard(slot)
	if !ok || strings.TrimSpace(card.VideoLocalPath) == "" {
		return card, fmt.Errorf("Kartu #%d belum memiliki video yang tersimpan", slot)
	}
	if strings.TrimSpace(mode) == "" || mode == internal.UpscaleModeOff {
		mode = a.store.GetSettings().LocalUpscaleMode
		if mode == "" || mode == internal.UpscaleModeOff {
			mode = internal.UpscaleModeFFmpeg1080
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if err := a.upscaler.UpscaleVideoFile(ctx, card.VideoLocalPath, mode, card.AspectRatio, func(pct int, msg string) {
		_, _ = a.store.UpdateCard(slot, func(c *internal.Card) {
			c.StatusMessage = msg
		})
		a.emit("cards", a.store.GetCards())
	}); err != nil {
		return card, err
	}

	updated, _ := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.VideoURL = fmt.Sprintf("/media/videos/%d?t=%d", slot, time.Now().UnixMilli())
		c.StatusMessage = "Selesai • Upscale lokal siap"
	})
	a.emit("cards", a.store.GetCards())
	return updated, nil
}

func (a *App) MediaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/media/uploads/") {
			name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/media/uploads/"))
			full := filepath.Join(a.store.UploadsDir, name)
			if _, err := os.Stat(full); err == nil {
				http.ServeFile(w, r, full)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/media/videos/") {
			slotStr := strings.TrimPrefix(r.URL.Path, "/media/videos/")
			if slot, err := strconv.Atoi(slotStr); err == nil {
				if card, ok := a.store.GetCard(slot); ok && card.VideoLocalPath != "" {
					if _, err := os.Stat(card.VideoLocalPath); err == nil {
						http.ServeFile(w, r, card.VideoLocalPath)
						return
					}
				}
			}
		}
		http.NotFound(w, r)
	})
}
