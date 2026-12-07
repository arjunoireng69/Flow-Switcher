package internal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ModelPreset struct {
	ID              string      `json:"id"`
	Label           string      `json:"label"`
	FlowTextMatch   []string    `json:"flowTextMatch"`
	DefaultDuration int         `json:"defaultDuration"`
	DefaultCredits  int         `json:"defaultCredits"`
	Durations       []int       `json:"durations"`
	CreditsByDur    map[int]int `json:"creditsByDur"`
}

type Account struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Email           string `json:"email"`
	Credits         int    `json:"credits"`
	CreditsSynced   bool   `json:"creditsSynced"`
	CreditResetInfo string `json:"creditResetInfo"`
	Notes           string `json:"notes"`
	Color           string `json:"color"`
	DebugPort       int    `json:"debugPort"`
	ProfileDir      string `json:"profileDir"`
	Status          string `json:"status"` // idle | logging_in | logged_in | needs_login
	LastCheckedAt   string `json:"lastCheckedAt"`
	CreatedAt       string `json:"createdAt"`
	IsVirtual       bool   `json:"-"`
}

type Settings struct {
	Mode                   string `json:"mode"` // live | demo
	HeadlessGenerate       bool   `json:"headlessGenerate"`
	BrowserVisibleMigrated bool   `json:"browserVisibleMigrated"`
	AutoDownload           bool   `json:"autoDownload"`
	AutoRotateAccount    bool   `json:"autoRotateAccount"`
	DownloadDir          string `json:"downloadDir"`
	ChromePath           string `json:"chromePath"`
	MasterPrompt         string `json:"masterPrompt"`
	DefaultModel         string `json:"defaultModel"`
	DefaultDuration      int    `json:"defaultDuration"`
	DefaultCreditsCost   int    `json:"defaultCreditsCost"`
	DefaultAspectRatio   string `json:"defaultAspectRatio"` // 9:16 | 16:9 | 1:1
	DefaultResolution    string `json:"defaultResolution"`
	DefaultNativeAudio   bool   `json:"defaultNativeAudio"`
	DelayBetweenCardsSec int    `json:"delayBetweenCardsSec"`
}

type Card struct {
	Slot            int    `json:"slot"`
	ID              string `json:"id"`
	ImagePath       string `json:"imagePath"`
	ImageURL        string `json:"imageUrl"`
	ImageName       string `json:"imageName"`
	PromptOverride  string `json:"promptOverride"`
	Prompt          string `json:"prompt"` // Effective prompt used when generating
	Model           string `json:"model"`
	Duration        int    `json:"duration"`
	CreditsCost     int    `json:"creditsCost"`
	AspectRatio     string `json:"aspectRatio"`
	Resolution      string `json:"resolution"`
	NativeAudio     bool   `json:"nativeAudio"`
	AccountID       string `json:"accountId"`
	Status          string `json:"status"` // idle | queued | running | completed | error
	Progress        int    `json:"progress"`
	StatusMessage   string `json:"statusMessage"`
	VideoFileName   string `json:"videoFileName"`
	VideoURL        string `json:"videoUrl"`
	VideoLocalPath  string `json:"videoLocalPath"`
	Downloaded      bool   `json:"downloaded"`
	StartedAt       string `json:"startedAt"`
	CompletedAt     string `json:"completedAt"`
	UsedAccountName string `json:"usedAccountName"`
	Error           string `json:"error"`
}

type HistoryEntry struct {
	ID          string `json:"id"`
	CreatedAt   string `json:"createdAt"`
	Slot        int    `json:"slot"`
	Prompt      string `json:"prompt"`
	Model       string `json:"model"`
	Duration    int    `json:"duration"`
	CreditsCost int    `json:"creditsCost"`
	AccountName string `json:"accountName"`
	FileName    string `json:"fileName"`
	LocalPath   string `json:"localPath"`
	Downloaded  bool   `json:"downloaded"`
	IsDemo      bool   `json:"isDemo"`
}

type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type FlowTimeouts struct {
	PageLoadMs      int `json:"pageLoadMs"`
	UploadWaitMs    int `json:"uploadWaitMs"`
	GenerationMaxMs int `json:"generationMaxMs"`
	PollIntervalMs  int `json:"pollIntervalMs"`
}

type FlowSelectors struct {
	NewProjectButton    string `json:"newProjectButton"`
	ModeImageToVideo    string `json:"modeImageToVideo"`
	FileInput           string `json:"fileInput"`
	PromptInput         string `json:"promptInput"`
	SettingsButton      string `json:"settingsButton"`
	GenerateButton      string `json:"generateButton"`
	VideoResult         string `json:"videoResult"`
	DownloadButton      string `json:"downloadButton"`
	CreditBadge         string `json:"creditBadge"`
	LoggedOutIndicators string `json:"loggedOutIndicators"`
}

type FlowConfig struct {
	FlowURL     string        `json:"flowUrl"`
	ChromePaths []string      `json:"chromePaths"`
	Timeouts    FlowTimeouts  `json:"timeouts"`
	Selectors   FlowSelectors `json:"selectors"`
}

type PersistentState struct {
	ActiveAccountID string         `json:"activeAccountId"`
	Accounts        []Account      `json:"accounts"`
	Settings        Settings       `json:"settings"`
	History         []HistoryEntry `json:"history"`
}

var AccountColors = []string{
	"#6366f1", "#10b981", "#ec4899", "#f59e0b", "#06b6d4", "#8b5cf6", "#ef4444",
}

// ModelPresets mirrors Google Flow's video models, durations, and credit rates.
var ModelPresets = []ModelPreset{
	{
		ID:              "omniflash-1.1",
		Label:           "Omni 1.1 Flash",
		FlowTextMatch:   []string{"Omni 1.1 Flash", "Omni Flash 1.1", "Omni Flash"},
		DefaultDuration: 10,
		DefaultCredits:  15,
		Durations:       []int{4, 6, 8, 10},
		CreditsByDur:    map[int]int{4: 10, 6: 12, 8: 15, 10: 15},
	},
	{
		ID:              "omniflash-1.2",
		Label:           "Omni 1.2 Flash",
		FlowTextMatch:   []string{"Omni 1.2 Flash", "Omni Flash 1.2"},
		DefaultDuration: 10,
		DefaultCredits:  30,
		Durations:       []int{4, 6, 8, 10, 15},
		CreditsByDur:    map[int]int{4: 15, 6: 20, 8: 25, 10: 30, 15: 45},
	},
	{
		ID:              "omni-pro",
		Label:           "Omni Pro",
		FlowTextMatch:   []string{"Omni Pro", "Gemini Omni Pro"},
		DefaultDuration: 10,
		DefaultCredits:  50,
		Durations:       []int{4, 6, 8, 10},
		CreditsByDur:    map[int]int{4: 25, 6: 35, 8: 40, 10: 50},
	},
	{
		ID:              "veo-3.1-lite",
		Label:           "Veo 3.1 - Lite",
		FlowTextMatch:   []string{"Veo 3.1 - Lite", "Veo 3.1 Lite", "Veo Lite"},
		DefaultDuration: 8,
		DefaultCredits:  10,
		Durations:       []int{5, 8},
		CreditsByDur:    map[int]int{5: 10, 8: 10},
	},
	{
		ID:              "veo-3.1-fast",
		Label:           "Veo 3.1 - Fast",
		FlowTextMatch:   []string{"Veo 3.1 - Fast", "Veo 3.1 Fast", "Veo 3 Fast", "Veo Fast"},
		DefaultDuration: 8,
		DefaultCredits:  20,
		Durations:       []int{5, 8},
		CreditsByDur:    map[int]int{5: 15, 8: 20},
	},
	{
		ID:              "veo-3.1-quality",
		Label:           "Veo 3.1 - Quality",
		FlowTextMatch:   []string{"Veo 3.1 - Quality", "Veo 3.1 Quality", "Veo 3 Quality"},
		DefaultDuration: 8,
		DefaultCredits:  100,
		Durations:       []int{5, 8},
		CreditsByDur:    map[int]int{5: 60, 8: 100},
	},
}

func shortID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

type Store struct {
	mu           sync.RWMutex
	RootDir      string
	DataDir      string
	ProfilesDir  string
	UploadsDir   string
	CacheDir     string
	DownloadsDir string
	ConfigPath   string
	StatePath    string
	CardsPath    string

	state PersistentState
	cards []Card
}

func NewStore(rootDir, dataDir string) *Store {
	if dataDir == "" {
		dataDir = filepath.Join(rootDir, "data")
	}
	s := &Store{
		RootDir:      rootDir,
		DataDir:      dataDir,
		ProfilesDir:  filepath.Join(dataDir, "profiles"),
		UploadsDir:   filepath.Join(dataDir, "uploads"),
		CacheDir:     filepath.Join(dataDir, "video_cache"),
		DownloadsDir: filepath.Join(rootDir, "downloads"),
		ConfigPath:   filepath.Join(rootDir, "config", "flow-selectors.json"),
		StatePath:    filepath.Join(dataDir, "state.json"),
		CardsPath:    filepath.Join(dataDir, "cards.json"),
	}
	s.ensureDirs()
	s.load()
	return s
}

func (s *Store) ensureDirs() {
	for _, d := range []string{s.DataDir, s.ProfilesDir, s.UploadsDir, s.CacheDir, s.DownloadsDir, filepath.Dir(s.ConfigPath)} {
		_ = os.MkdirAll(d, 0o755)
	}
}

func (s *Store) defaultState() PersistentState {
	return PersistentState{
		Accounts: []Account{},
		Settings: Settings{
			Mode:                   "live",
			HeadlessGenerate:       false,
			BrowserVisibleMigrated: true,
			AutoDownload:           true,
			AutoRotateAccount:    true,
			DownloadDir:          s.DownloadsDir,
			MasterPrompt:         "",
			DefaultModel:         "omniflash-1.1",
			DefaultDuration:      10,
			DefaultCreditsCost:   15,
			DefaultAspectRatio:   "9:16", // Portrait default per user example
			DefaultResolution:    "720p", // 720p native Flow download default
			DefaultNativeAudio:   true,
			DelayBetweenCardsSec: 2,
		},
		History: []HistoryEntry{},
	}
}

func (s *Store) defaultCards() []Card {
	cards := make([]Card, 5)
	for i := 0; i < 5; i++ {
		cards[i] = Card{
			Slot:          i + 1,
			ID:            fmt.Sprintf("card-%d", i+1),
			Model:         "omniflash-1.1",
			Duration:      10,
			CreditsCost:   15,
			AspectRatio:   "9:16",
			Resolution:    "720p",
			NativeAudio:   true,
			AccountID:     "auto",
			Status:        "idle",
			StatusMessage: "Siap",
		}
	}
	return cards
}

func (s *Store) load() {
	s.state = s.defaultState()
	if raw, err := os.ReadFile(s.StatePath); err == nil {
		_ = json.Unmarshal(raw, &s.state)
	}
	if s.state.Settings.DownloadDir == "" {
		s.state.Settings.DownloadDir = s.DownloadsDir
	}
	_ = os.MkdirAll(s.state.Settings.DownloadDir, 0o755)
	if s.state.Settings.Mode == "" {
		s.state.Settings.Mode = "live"
	}
	if s.state.Settings.DefaultModel == "" {
		s.state.Settings.DefaultModel = "omniflash-1.1"
	}
	if s.state.Settings.DefaultDuration == 0 {
		s.state.Settings.DefaultDuration = 10
	}
	if s.state.Settings.DefaultCreditsCost == 0 {
		s.state.Settings.DefaultCreditsCost = 15
	}
	if s.state.Settings.DefaultAspectRatio == "" {
		s.state.Settings.DefaultAspectRatio = "9:16"
	}
	if !s.state.Settings.BrowserVisibleMigrated {
		s.state.Settings.HeadlessGenerate = false
		s.state.Settings.BrowserVisibleMigrated = true
		s.saveStateLocked()
	}
	if s.state.Accounts == nil {
		s.state.Accounts = []Account{}
	}
	for i := range s.state.Accounts {
		if s.state.Accounts[i].Status == "logging_in" || s.state.Accounts[i].Status == "browser_open" {
			s.state.Accounts[i].Status = "idle"
		}
		// Sync display name with detected email automatically
		if em := strings.TrimSpace(s.state.Accounts[i].Email); em != "" {
			s.state.Accounts[i].Name = em
		}
	}
	if s.state.History == nil {
		s.state.History = []HistoryEntry{}
	}

	s.cards = s.defaultCards()
	if raw, err := os.ReadFile(s.CardsPath); err == nil {
		var saved []Card
		if json.Unmarshal(raw, &saved) == nil && len(saved) == 5 {
			for i := range saved {
				if saved[i].Status == "running" || saved[i].Status == "queued" {
					saved[i].Status = "idle"
					saved[i].Progress = 0
					saved[i].StatusMessage = "Siap"
				}
				if saved[i].ImagePath != "" {
					if _, err := os.Stat(saved[i].ImagePath); err != nil {
						saved[i].ImagePath = ""
						saved[i].ImageURL = ""
						saved[i].ImageName = ""
					}
				}
				if saved[i].VideoLocalPath != "" {
					if _, err := os.Stat(saved[i].VideoLocalPath); err != nil {
						saved[i].VideoLocalPath = ""
						saved[i].VideoURL = ""
						saved[i].VideoFileName = ""
						saved[i].Downloaded = false
					}
				}
			}
			s.cards = saved
		}
	}
	s.syncCardsWithSettingsLocked()
	s.saveStateLocked()
	s.saveCardsLocked()
}

func (s *Store) syncCardsWithSettingsLocked() {
	st := s.state.Settings
	for i := range s.cards {
		s.cards[i].Model = st.DefaultModel
		s.cards[i].Duration = st.DefaultDuration
		s.cards[i].CreditsCost = st.DefaultCreditsCost
		s.cards[i].AspectRatio = st.DefaultAspectRatio
		s.cards[i].Resolution = st.DefaultResolution
		s.cards[i].NativeAudio = st.DefaultNativeAudio
		if strings.TrimSpace(s.cards[i].PromptOverride) != "" {
			s.cards[i].Prompt = s.cards[i].PromptOverride
		} else {
			s.cards[i].Prompt = st.MasterPrompt
		}
	}
}

func (s *Store) saveStateLocked() {
	s.ensureDirs()
	if b, err := json.MarshalIndent(s.state, "", "  "); err == nil {
		_ = os.WriteFile(s.StatePath, b, 0o644)
	}
}

func (s *Store) saveCardsLocked() {
	s.ensureDirs()
	if b, err := json.MarshalIndent(s.cards, "", "  "); err == nil {
		_ = os.WriteFile(s.CardsPath, b, 0o644)
	}
}

func (s *Store) GetFlowConfig() FlowConfig {
	cfg := FlowConfig{
		FlowURL: "https://flow.google.com",
		ChromePaths: []string{
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		},
		Timeouts: FlowTimeouts{
			PageLoadMs:      30000,
			UploadWaitMs:    20000,
			GenerationMaxMs: 300000,
			PollIntervalMs:  2500,
		},
	}
	if raw, err := os.ReadFile(s.ConfigPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	return cfg
}

func (s *Store) SaveFlowConfig(cfg FlowConfig) (FlowConfig, error) {
	s.ensureDirs()
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return cfg, err
	}
	return cfg, os.WriteFile(s.ConfigPath, b, 0o644)
}

func (s *Store) GetAccounts() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, len(s.state.Accounts))
	copy(out, s.state.Accounts)
	return out
}

func (s *Store) GetActiveAccountID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.ActiveAccountID
}

func (s *Store) GetAccountByID(id string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.state.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

func (s *Store) GetActiveAccount() (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.state.Accounts {
		if a.ID == s.state.ActiveAccountID {
			return a, true
		}
	}
	if len(s.state.Accounts) > 0 {
		return s.state.Accounts[0], true
	}
	return Account{}, false
}

func (s *Store) SetActiveAccount(id string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.ID == id {
			s.state.ActiveAccountID = a.ID
			s.saveStateLocked()
			return a, nil
		}
	}
	return Account{}, fmt.Errorf("akun tidak ditemukan")
}

func (s *Store) AddAccount(name, email string, credits int, notes string) Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	used := map[int]bool{}
	for _, a := range s.state.Accounts {
		used[a.DebugPort] = true
	}
	port := 9301
	for used[port] {
		port++
	}
	id := shortID("acc")
	profileDir := filepath.Join(s.ProfilesDir, id)
	_ = os.MkdirAll(profileDir, 0o755)
	cleanEmail := strings.TrimSpace(email)
	cleanName := strings.TrimSpace(name)
	if cleanEmail != "" {
		cleanName = cleanEmail
	} else if cleanName == "" {
		cleanName = fmt.Sprintf("Akun Flow %d", len(s.state.Accounts)+1)
	}
	synced := credits > 0
	if credits < 0 {
		credits = 0
		synced = false
	}
	acc := Account{
		ID:            id,
		Name:          cleanName,
		Email:         cleanEmail,
		Credits:       credits,
		CreditsSynced: synced,
		Notes:         strings.TrimSpace(notes),
		Color:         AccountColors[len(s.state.Accounts)%len(AccountColors)],
		DebugPort:     port,
		ProfileDir:    profileDir,
		Status:        "idle",
		CreatedAt:     time.Now().Format(time.RFC3339),
	}
	s.state.Accounts = append(s.state.Accounts, acc)
	if s.state.ActiveAccountID == "" {
		s.state.ActiveAccountID = acc.ID
	}
	s.saveStateLocked()
	return acc
}

func (s *Store) UpdateAccount(id string, fn func(a *Account)) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			fn(&s.state.Accounts[i])
			if s.state.Accounts[i].Credits < 0 {
				s.state.Accounts[i].Credits = 0
			}
			s.saveStateLocked()
			return s.state.Accounts[i], nil
		}
	}
	return Account{}, fmt.Errorf("akun tidak ditemukan")
}

func (s *Store) DeleteAccount(id string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.state.Accounts {
		if a.ID == id {
			s.state.Accounts = append(s.state.Accounts[:i], s.state.Accounts[i+1:]...)
			if s.state.ActiveAccountID == id {
				if len(s.state.Accounts) > 0 {
					s.state.ActiveAccountID = s.state.Accounts[0].ID
				} else {
					s.state.ActiveAccountID = ""
				}
			}
			s.saveStateLocked()
			return a, nil
		}
	}
	return Account{}, fmt.Errorf("akun tidak ditemukan")
}

func (s *Store) GetSettings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Settings
}

func (s *Store) UpdateSettings(fn func(st *Settings)) Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.state.Settings)
	if s.state.Settings.DownloadDir != "" {
		_ = os.MkdirAll(s.state.Settings.DownloadDir, 0o755)
	}
	s.syncCardsWithSettingsLocked()
	s.saveStateLocked()
	s.saveCardsLocked()
	return s.state.Settings
}

func (s *Store) GetCards() []Card {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Card, len(s.cards))
	copy(out, s.cards)
	return out
}

func (s *Store) GetCard(slot int) (Card, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if slot < 1 || slot > len(s.cards) {
		return Card{}, false
	}
	return s.cards[slot-1], true
}

func (s *Store) UpdateCard(slot int, fn func(c *Card)) (Card, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot < 1 || slot > len(s.cards) {
		return Card{}, fmt.Errorf("kartu %d tidak ditemukan", slot)
	}
	fn(&s.cards[slot-1])
	if strings.TrimSpace(s.cards[slot-1].PromptOverride) != "" {
		s.cards[slot-1].Prompt = s.cards[slot-1].PromptOverride
	} else {
		s.cards[slot-1].Prompt = s.state.Settings.MasterPrompt
	}
	s.saveCardsLocked()
	return s.cards[slot-1], nil
}

func (s *Store) ResetCard(slot int) (Card, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot < 1 || slot > len(s.cards) {
		return Card{}, fmt.Errorf("kartu %d tidak ditemukan", slot)
	}
	fresh := s.defaultCards()[slot-1]
	s.cards[slot-1] = fresh
	s.syncCardsWithSettingsLocked()
	s.saveCardsLocked()
	return s.cards[slot-1], nil
}

func (s *Store) AddHistory(entry HistoryEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.ID = shortID("hist")
	entry.CreatedAt = time.Now().Format(time.RFC3339)
	s.state.History = append([]HistoryEntry{entry}, s.state.History...)
	if len(s.state.History) > 50 {
		s.state.History = s.state.History[:50]
	}
	s.saveStateLocked()
}

func (s *Store) GetHistory() []HistoryEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]HistoryEntry, len(s.state.History))
	copy(out, s.state.History)
	return out
}
