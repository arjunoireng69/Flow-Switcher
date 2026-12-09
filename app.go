package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"flow-studio/internal"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

type App struct {
	ctx   context.Context
	store *internal.Store
	bm    *internal.BrowserManager
	flow  *internal.FlowAutomation
	queue *internal.QueueManager

	logMu sync.Mutex
	logs  []internal.LogEntry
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
	}
}

// --- Accounts ---

type AccountInput struct {
	Name            string `json:"name"`
	Email           string `json:"email"`
	Credits         int    `json:"credits"`
	CreditResetInfo string `json:"creditResetInfo"`
	Notes           string `json:"notes"`
}

func (a *App) AddAccount(in AccountInput) map[string]any {
	acc := a.store.AddAccount(in.Name, in.Email, in.Credits, in.Notes)
	if strings.TrimSpace(in.CreditResetInfo) != "" {
		acc, _ = a.store.UpdateAccount(acc.ID, func(ac *internal.Account) {
			ac.CreditResetInfo = strings.TrimSpace(in.CreditResetInfo)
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
		ac.Notes = strings.TrimSpace(in.Notes)
	})
	if err != nil {
		return internal.Account{}, err
	}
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
	return res, nil
}

// SyncAllAccounts silently syncs email, live credits, and credit reset date for ALL accounts sequentially.
func (a *App) SyncAllAccounts() int {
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
		cur.HeadlessGenerate = st.HeadlessGenerate
		cur.AutoDownload = st.AutoDownload
		cur.AutoRotateAccount = st.AutoRotateAccount
		cur.MasterPrompt = st.MasterPrompt
		if strings.TrimSpace(st.DownloadDir) != "" {
			cur.DownloadDir = strings.TrimSpace(st.DownloadDir)
		}
		cur.ChromePath = strings.TrimSpace(st.ChromePath)
		if st.DefaultModel != "" {
			preset := internal.PresetByID(st.DefaultModel)
			cur.DefaultModel = preset.ID
			cur.DefaultDuration = preset.DefaultDuration
			cur.DefaultCreditsCost = preset.DefaultCredits
			cur.DefaultAspectRatio = preset.DefaultAspectRatio
			cur.DefaultResolution = preset.DefaultResolution
		}
		cur.DefaultNativeAudio = st.DefaultNativeAudio
		if st.DelayBetweenCardsSec >= 0 {
			cur.DelayBetweenCardsSec = st.DelayBetweenCardsSec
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
	a.emit("cards", a.store.GetCards())
	return card, nil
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
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.ImagePath = fullPath
		c.ImageURL = mediaURL
		if fileName != "" {
			c.ImageName = fileName
		} else {
			c.ImageName = storedName
		}
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
}

func (a *App) RemoveCardImage(slot int) (internal.Card, error) {
	card, err := a.store.UpdateCard(slot, func(c *internal.Card) {
		c.ImagePath = ""
		c.ImageURL = ""
		c.ImageName = ""
	})
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
}

func (a *App) ResetCard(slot int) (internal.Card, error) {
	a.queue.CancelCard(slot)
	card, err := a.store.ResetCard(slot)
	if err != nil {
		return internal.Card{}, err
	}
	a.emit("cards", a.store.GetCards())
	return card, nil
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
