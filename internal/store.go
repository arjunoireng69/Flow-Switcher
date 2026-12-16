package internal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ModelPreset struct {
	ID                 string      `json:"id"`
	Label              string      `json:"label"`
	FlowTextMatch      []string    `json:"flowTextMatch"`
	FlowSourceMode     string      `json:"flowSourceMode"` // Bahan | Frame
	DefaultDuration    int         `json:"defaultDuration"`
	RenderCredits      int         `json:"renderCredits"`
	DownloadCredits    int         `json:"downloadCredits"`
	DefaultCredits     int         `json:"defaultCredits"` // Total estimated credits (RenderCredits + DownloadCredits)
	DefaultAspectRatio string      `json:"defaultAspectRatio"`
	RenderResolution   string      `json:"renderResolution"`  // Resolution selected in Flow composer (e.g. 360p)
	DefaultResolution  string      `json:"defaultResolution"` // Final download resolution (e.g. 720p)
	DownloadUpscale    bool        `json:"downloadUpscale"`   // Click "720p Resolusi ditingkatkan" on download (0 extra credits)
	OutputCount        int         `json:"outputCount"`       // Output count in Flow composer (x1)
	Durations          []int       `json:"durations"`
	CreditsByDur       map[int]int `json:"creditsByDur"`
}

type Account struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Email           string `json:"email"`
	Credits         int    `json:"credits"`
	CreditsSynced   bool   `json:"creditsSynced"`
	CreditResetInfo string `json:"creditResetInfo"`
	PlanTier        string `json:"planTier"` // "" (auto/unknown) | "pro" | "free"
	UIMode          string `json:"uiMode"`   // "" (unknown) | "mode_a" (direct composer, fast & stable) | "mode_b" (Agent panel)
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
	Mode                    string `json:"mode"`        // live | demo
	RenderMode              string `json:"renderMode"`  // auto | manual
	MaxParallel             int    `json:"maxParallel"` // 1..5 concurrent multi-account workers
	HeadlessGenerate        bool   `json:"headlessGenerate"`
	BrowserVisibleMigrated  bool   `json:"browserVisibleMigrated"`
	AutoDownload            bool   `json:"autoDownload"`
	AutoRotateAccount       bool   `json:"autoRotateAccount"`
	DownloadDir             string `json:"downloadDir"`
	ChromePath              string `json:"chromePath"`
	MasterPrompt            string `json:"masterPrompt"`
	PromptMode              string `json:"promptMode"` // manual | gemini
	GeminiAPIKey            string `json:"geminiApiKey"`
	GeminiModel             string `json:"geminiModel"`
	GeminiLanguage          string `json:"geminiLanguage"` // en | id
	GeminiStyle             string `json:"geminiStyle"`    // ugc | cinematic | minimalist | custom
	GeminiCustomPrompt      string `json:"geminiCustomPrompt"`
	GeminiAutoOnUpload      bool   `json:"geminiAutoOnUpload"`
	DefaultModel            string `json:"defaultModel"`
	DefaultSourceMode       string `json:"defaultSourceMode"` // Bahan | Frame
	DefaultDuration         int    `json:"defaultDuration"`
	DefaultRenderCredits    int    `json:"defaultRenderCredits"`
	DefaultDownloadCredits  int    `json:"defaultDownloadCredits"`
	DefaultCreditsCost      int    `json:"defaultCreditsCost"`
	DefaultAspectRatio      string `json:"defaultAspectRatio"` // 9:16 | 16:9 | 1:1
	DefaultRenderResolution string `json:"defaultRenderResolution"`
	DefaultResolution       string `json:"defaultResolution"`
	DefaultDownloadUpscale  bool   `json:"defaultDownloadUpscale"`
	DefaultOutputCount      int    `json:"defaultOutputCount"`
	DefaultNativeAudio      bool   `json:"defaultNativeAudio"`
	DelayBetweenCardsSec    int    `json:"delayBetweenCardsSec"`
	LocalUpscaleMode        string `json:"localUpscaleMode"` // off | ffmpeg_720 | ffmpeg_1080 | ai_1080
}

type Card struct {
	Slot            int    `json:"slot"`
	ID              string `json:"id"`
	ImagePath       string `json:"imagePath"`
	ImageURL        string `json:"imageUrl"`
	ImageName       string `json:"imageName"`
	ProductName     string `json:"productName"`
	OutputSeq       int    `json:"-"` // Assigned batch sequence number (01., 02., 03., ...)
	PromptOverride  string `json:"promptOverride"`
	Prompt           string `json:"prompt"` // Effective prompt used when generating
	Model            string `json:"model"`
	SourceMode       string `json:"sourceMode"`
	Duration         int    `json:"duration"`
	CreditsCost      int    `json:"creditsCost"`
	AspectRatio      string `json:"aspectRatio"`
	RenderResolution string `json:"renderResolution"`
	Resolution       string `json:"resolution"`
	DownloadUpscale  bool   `json:"downloadUpscale"`
	OutputCount      int    `json:"outputCount"`
	NativeAudio      bool   `json:"nativeAudio"`
	AccountID       string `json:"accountId"`
	Status          string `json:"status"` // idle | queued | running | completed | error
	Progress        int    `json:"progress"`
	StatusMessage   string `json:"statusMessage"`
	VideoFileName    string `json:"videoFileName"`
	VideoURL         string `json:"videoUrl"`
	VideoLocalPath   string `json:"videoLocalPath"`
	Downloaded       bool   `json:"downloaded"`
	FlowProjectURL   string `json:"flowProjectUrl"`
	FlowProjectAccID string `json:"flowProjectAccId"`
	StartedAt        string `json:"startedAt"`
	CompletedAt      string `json:"completedAt"`
	UsedAccountName  string `json:"usedAccountName"`
	Error            string `json:"error"`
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

// ModelPresets mirrors Google Flow's active video models & exact render/download workflows:
// 1) Omni 1.2 Flash Hemat (default): Video • Bahan • 9:16 • Render 360p (10 cr) • 10 Dtk • x1 -> Download 720p Resolusi ditingkatkan (0 cr) = 10 credits total!
// 2) Omni 1.2 Flash Native 720p: Video • Bahan • 9:16 • Render 720p (30 cr) • 10 Dtk • x1 -> Download 720p Ukuran asli = 30 credits
// 3) Veo 3.1 - Lite Hemat: Video • Bahan • 9:16 • Render 360p (10 cr) • 8 Dtk • x1 -> Download 720p Resolusi ditingkatkan (0 cr) = 10 credits
// 4) Veo 3.1 - Lite Asli: Video • Bahan • 9:16 • Render 360p (10 cr) • 8 Dtk • x1 -> Download 360p Ukuran asli = 10 credits
var ModelPresets = []ModelPreset{
	{
		ID:                 "omniflash-1.2",
		Label:              "Omni 1.2 Flash — Hemat (360p → 720p Upscale)",
		FlowTextMatch:      []string{"Omni 1.2 Flash", "Omni Flash 1.2"},
		FlowSourceMode:     "Bahan",
		DefaultDuration:    10,
		RenderCredits:      10,
		DownloadCredits:    0,
		DefaultCredits:     10,
		DefaultAspectRatio: "9:16",
		RenderResolution:   "360p",
		DefaultResolution:  "720p",
		DownloadUpscale:    true,
		OutputCount:        1,
		Durations:          []int{10},
		CreditsByDur:       map[int]int{10: 10},
	},
	{
		ID:                 "omniflash-1.2-native720",
		Label:              "Omni 1.2 Flash — Native 720p",
		FlowTextMatch:      []string{"Omni 1.2 Flash", "Omni Flash 1.2"},
		FlowSourceMode:     "Bahan",
		DefaultDuration:    10,
		RenderCredits:      30,
		DownloadCredits:    0,
		DefaultCredits:     30,
		DefaultAspectRatio: "9:16",
		RenderResolution:   "720p",
		DefaultResolution:  "720p",
		DownloadUpscale:    false,
		OutputCount:        1,
		Durations:          []int{10},
		CreditsByDur:       map[int]int{10: 30},
	},
	{
		ID:                 "veo-3.1-lite-up720",
		Label:              "Veo 3.1 - Lite — Hemat (360p → 720p Upscale)",
		FlowTextMatch:      []string{"Veo 3.1 - Lite", "Veo 3.1 Lite", "Veo 3 Lite", "Veo Lite"},
		FlowSourceMode:     "Bahan",
		DefaultDuration:    8,
		RenderCredits:      10,
		DownloadCredits:    0,
		DefaultCredits:     10,
		DefaultAspectRatio: "9:16",
		RenderResolution:   "360p",
		DefaultResolution:  "720p",
		DownloadUpscale:    true,
		OutputCount:        1,
		Durations:          []int{8},
		CreditsByDur:       map[int]int{8: 10},
	},
	{
		ID:                 "veo-3.1-lite",
		Label:              "Veo 3.1 - Lite — 360p Asli",
		FlowTextMatch:      []string{"Veo 3.1 - Lite", "Veo 3.1 Lite", "Veo 3 Lite", "Veo Lite"},
		FlowSourceMode:     "Bahan",
		DefaultDuration:    8,
		RenderCredits:      10,
		DownloadCredits:    0,
		DefaultCredits:     10,
		DefaultAspectRatio: "9:16",
		RenderResolution:   "360p",
		DefaultResolution:  "360p",
		DownloadUpscale:    false,
		OutputCount:        1,
		Durations:          []int{8},
		CreditsByDur:       map[int]int{8: 10},
	},
}

func PresetByID(id string) ModelPreset {
	for _, p := range ModelPresets {
		if p.ID == id {
			return p
		}
	}
	return ModelPresets[0]
}

func ApplyPresetToSettings(cur *Settings, preset ModelPreset) {
	cur.DefaultModel = preset.ID
	cur.DefaultSourceMode = preset.FlowSourceMode
	cur.DefaultDuration = preset.DefaultDuration
	cur.DefaultRenderCredits = preset.RenderCredits
	cur.DefaultDownloadCredits = preset.DownloadCredits
	cur.DefaultCreditsCost = preset.DefaultCredits
	// Preserve user's chosen orientation (9:16 Portrait default, or 16:9 Landscape)
	if cur.DefaultAspectRatio != "9:16" && cur.DefaultAspectRatio != "16:9" {
		cur.DefaultAspectRatio = preset.DefaultAspectRatio
	}
	cur.DefaultRenderResolution = preset.RenderResolution
	cur.DefaultResolution = preset.DefaultResolution
	cur.DefaultDownloadUpscale = preset.DownloadUpscale
	cur.DefaultOutputCount = preset.OutputCount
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
	p := ModelPresets[0]
	return PersistentState{
		Accounts: []Account{},
		Settings: Settings{
			Mode:                    "live",
			RenderMode:              "auto",
			MaxParallel:             2,
			HeadlessGenerate:        false,
			BrowserVisibleMigrated:  true,
			AutoDownload:            true,
			AutoRotateAccount:       true,
			DownloadDir:             s.DownloadsDir,
			MasterPrompt:            "A 10-second vertical 9:16 commercial video featuring the exact product from the reference image, smooth cinematic camera motion, natural studio lighting, sharp realistic details, clean product showcase.",
			PromptMode:              "manual",
			GeminiAPIKey:            "",
			GeminiModel:             DefaultGeminiModel,
			GeminiLanguage:          "en",
			GeminiStyle:             "ugc",
			GeminiCustomPrompt:      "",
			GeminiAutoOnUpload:      true,
			DefaultModel:            p.ID,
			DefaultSourceMode:       p.FlowSourceMode,
			DefaultDuration:         p.DefaultDuration,
			DefaultRenderCredits:    p.RenderCredits,
			DefaultDownloadCredits:  p.DownloadCredits,
			DefaultCreditsCost:      p.DefaultCredits,
			DefaultAspectRatio:      p.DefaultAspectRatio,
			DefaultRenderResolution: p.RenderResolution,
			DefaultResolution:       p.DefaultResolution,
			DefaultDownloadUpscale:  p.DownloadUpscale,
			DefaultOutputCount:      p.OutputCount,
			DefaultNativeAudio:      true,
			DelayBetweenCardsSec:    2,
			LocalUpscaleMode:        UpscaleModeFFmpeg1080,
		},
		History: []HistoryEntry{},
	}
}

const TotalCardSlots = 10

func (s *Store) defaultCards() []Card {
	p := ModelPresets[0]
	cards := make([]Card, TotalCardSlots)
	for i := 0; i < TotalCardSlots; i++ {
		cards[i] = Card{
			Slot:             i + 1,
			ID:               fmt.Sprintf("card-%d", i+1),
			Model:            p.ID,
			SourceMode:       p.FlowSourceMode,
			Duration:         p.DefaultDuration,
			CreditsCost:      p.DefaultCredits,
			AspectRatio:      p.DefaultAspectRatio,
			RenderResolution: p.RenderResolution,
			Resolution:       p.DefaultResolution,
			DownloadUpscale:  p.DownloadUpscale,
			OutputCount:      p.OutputCount,
			NativeAudio:      true,
			AccountID:        "auto",
			Status:           "idle",
			StatusMessage:    "Siap",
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
	if s.state.Settings.RenderMode != "manual" && s.state.Settings.RenderMode != "auto" {
		s.state.Settings.RenderMode = "auto"
	}
	if s.state.Settings.MaxParallel < 1 {
		s.state.Settings.MaxParallel = 2
	} else if s.state.Settings.MaxParallel > 5 {
		s.state.Settings.MaxParallel = 5
	}
	if s.state.Settings.PromptMode != "manual" && s.state.Settings.PromptMode != "gemini" {
		s.state.Settings.PromptMode = "manual"
	}
	if gm := strings.TrimSpace(s.state.Settings.GeminiModel); gm == "" || gm == "gemini-2.5-flash" || gm == "gemini-2.0-flash" {
		s.state.Settings.GeminiModel = DefaultGeminiModel
	}
	if s.state.Settings.GeminiLanguage != "en" && s.state.Settings.GeminiLanguage != "id" {
		s.state.Settings.GeminiLanguage = "en"
	}
	if s.state.Settings.GeminiStyle == "" {
		s.state.Settings.GeminiStyle = "ugc"
	}
	switch s.state.Settings.LocalUpscaleMode {
	case UpscaleModeOff, UpscaleModeFFmpeg720, UpscaleModeFFmpeg1080, UpscaleModeAI1080:
	default:
		s.state.Settings.LocalUpscaleMode = UpscaleModeFFmpeg1080
	}
	// Normalize model to one of the supported Google Flow presets & enforce its exact render/download specs!
	preset := PresetByID(s.state.Settings.DefaultModel)
	ApplyPresetToSettings(&s.state.Settings, preset)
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
		if s.state.Accounts[i].CreditResetInfo != "" {
			s.state.Accounts[i].CreditResetInfo = NormalizeCreditResetInfo(s.state.Accounts[i].CreditResetInfo)
		}
	}
	s.sortAccountsLocked()
	if s.state.History == nil {
		s.state.History = []HistoryEntry{}
	}

	s.cards = s.defaultCards()
	if raw, err := os.ReadFile(s.CardsPath); err == nil {
		var saved []Card
		if json.Unmarshal(raw, &saved) == nil && len(saved) > 0 && len(saved) <= TotalCardSlots {
			for i := range saved {
				saved[i].Slot = i + 1
				saved[i].ID = fmt.Sprintf("card-%d", i+1)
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
				s.cards[i] = saved[i]
			}
		}
	}
	s.syncCardsWithSettingsLocked()
	s.saveStateLocked()
	s.saveCardsLocked()
}

var (
	reProductPlaceholder = regexp.MustCompile(`(?i)\{(?:produk|product)\}|\[(?:produk|product)\]`)
	reExactProductPhrase = regexp.MustCompile(`(?i)\bthe exact product\b`)
	reProdukIniPhrase    = regexp.MustCompile(`(?i)\bproduk ini\b`)
	reShopeeJunkBadges   = regexp.MustCompile(`(?i)(?:mall\s+inline\s+badge|fbs-logo-[a-z0-9-]+|ready\s+stock(?:\s+sg)?|sg\s+in\s+stock|sg\s+stock|ship(?:s)?\s+(?:in|within)\s+\d+\s*(?:h|hr|hrs|hours?|days?)|3-day\s+delivery|100%\s+authentic|free\s+gift(?:\s+only)?|worth\s+u\.?p\.?\s*\$?\d+)`)
	rePromoBrackets      = regexp.MustCompile(`(?i)(?:\[[^\]]*(?:stock|sg|ship|delivery|promo|sale|gift|official|authentic|bundle|ready)[^\]]*\]|【[^】]*】)`)
)

// CleanProductTitleForPrompt strips Shopee/marketplace badge spam (e.g. "mall inline badge", "[SG Stock]",
// "fbs-logo-sg-my-th-ph", "【3-day Delivery】") strictly for prompt injection without altering the saved filename.
func CleanProductTitleForPrompt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = rePromoBrackets.ReplaceAllString(s, " ")
	s = reShopeeJunkBadges.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "|", " ")
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	s = strings.Trim(s, " -–—:,./\\[]()【】")
	if len(s) > 90 {
		cut := s[:90]
		if idx := strings.LastIndex(cut, " "); idx > 40 {
			cut = cut[:idx]
		}
		s = strings.TrimSpace(cut)
	}
	if s == "" {
		return strings.TrimSpace(raw)
	}
	return s
}

// InjectProductIntoPrompt preserves the user's MasterPrompt 100% intact while prepending a strong
// visual subject lock tying Google Flow strictly to BOTH the cleaned product name AND the uploaded reference image.
func InjectProductIntoPrompt(basePrompt, productName string) string {
	p := strings.TrimSpace(basePrompt)
	prod := CleanProductTitleForPrompt(productName)
	if prod == "" || p == "" {
		return p
	}
	if strings.Contains(strings.ToLower(p), "subject lock:") {
		return p
	}
	// Replace explicit placeholders if the user included {produk} / {product} in their MasterPrompt
	if reProductPlaceholder.MatchString(p) {
		p = reProductPlaceholder.ReplaceAllString(p, prod)
	} else if loc := reExactProductPhrase.FindStringIndex(p); loc != nil && !strings.Contains(strings.ToLower(p), strings.ToLower(prod)) {
		p = p[:loc[0]] + "the exact " + prod + " product" + p[loc[1]:]
	} else if loc := reProdukIniPhrase.FindStringIndex(p); loc != nil && !strings.Contains(strings.ToLower(p), strings.ToLower(prod)) {
		p = p[:loc[0]] + "produk " + prod + " ini" + p[loc[1]:]
	}
	lock := fmt.Sprintf("Subject Lock: The hero product in every frame MUST be the exact %q shown in the uploaded reference image — faithfully preserve its exact shape, color, packaging, label, material, and proportions without redesigning or replacing it.", prod)
	return lock + " " + p
}

func (s *Store) syncCardsWithSettingsLocked() {
	st := s.state.Settings
	for i := range s.cards {
		s.cards[i].Model = st.DefaultModel
		s.cards[i].SourceMode = st.DefaultSourceMode
		s.cards[i].Duration = st.DefaultDuration
		s.cards[i].CreditsCost = st.DefaultCreditsCost
		s.cards[i].AspectRatio = st.DefaultAspectRatio
		s.cards[i].RenderResolution = st.DefaultRenderResolution
		s.cards[i].Resolution = st.DefaultResolution
		s.cards[i].DownloadUpscale = st.DefaultDownloadUpscale
		s.cards[i].OutputCount = st.DefaultOutputCount
		s.cards[i].NativeAudio = st.DefaultNativeAudio
		basePrompt := st.MasterPrompt
		if strings.TrimSpace(s.cards[i].PromptOverride) != "" {
			basePrompt = s.cards[i].PromptOverride
		}
		s.cards[i].Prompt = InjectProductIntoPrompt(basePrompt, s.cards[i].ProductName)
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

var (
	reResetDayMonth = regexp.MustCompile(`(?i)(\d{1,2})\s+([a-z]{3,12})`)
	reResetMonthDay = regexp.MustCompile(`(?i)\b(jan(?:uary|uari)?|feb(?:ruary|ruari)?|mar(?:ch|et)?|apr(?:il)?|may|mei|jun(?:e|i)?|jul(?:y|i)?|aug(?:ust)?|agu(?:stus)?|agt|sep(?:t|tember)?|oct(?:ober)?|okt(?:ober)?|nov(?:ember)?|dec(?:ember)?|des(?:ember)?)\s+(\d{1,2})\b`)
	reResetTime     = regexp.MustCompile(`(?i)(?:pukul|at|jam)?\s*(\d{1,2})[:.](\d{2})(?:\s*(am|pm))?`)
)

func shortEngMonth(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "jan", "january", "januari":
		return "Jan"
	case "feb", "february", "februari":
		return "Feb"
	case "mar", "march", "maret":
		return "Mar"
	case "apr", "april":
		return "Apr"
	case "may", "mei":
		return "May"
	case "jun", "june", "juni":
		return "Jun"
	case "jul", "july", "juli":
		return "Jul"
	case "aug", "august", "agu", "agt", "agustus":
		return "Aug"
	case "sep", "sept", "september":
		return "Sep"
	case "oct", "october", "okt", "oktober":
		return "Oct"
	case "nov", "november":
		return "Nov"
	case "dec", "december", "des", "desember":
		return "Dec"
	default:
		return ""
	}
}

// NormalizeCreditResetInfo converts Indonesian or English Flow reset strings into a uniform,
// compact format: "Resets on 19 Dec at 15:35" so every account card displays the full date & time cleanly.
func NormalizeCreditResetInfo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	day := ""
	month := ""
	if m := reResetDayMonth.FindStringSubmatch(s); len(m) == 3 {
		if mon := shortEngMonth(m[2]); mon != "" {
			day = strings.TrimLeft(m[1], "0")
			if day == "" {
				day = m[1]
			}
			month = mon
		}
	}
	if month == "" {
		if m := reResetMonthDay.FindStringSubmatch(s); len(m) == 3 {
			if mon := shortEngMonth(m[1]); mon != "" {
				day = strings.TrimLeft(m[2], "0")
				if day == "" {
					day = m[2]
				}
				month = mon
			}
		}
	}
	if day == "" || month == "" {
		return s
	}

	timePart := ""
	if tm := reResetTime.FindStringSubmatch(s); len(tm) >= 3 {
		h, _ := strconv.Atoi(tm[1])
		min := tm[2]
		ampm := strings.ToLower(strings.TrimSpace(tm[3]))
		if ampm == "pm" && h < 12 {
			h += 12
		} else if ampm == "am" && h == 12 {
			h = 0
		}
		timePart = fmt.Sprintf(" at %02d:%s", h, min)
	}
	return fmt.Sprintf("Resets on %s %s%s", day, month, timePart)
}

func accountSortKey(a Account) string {
	if em := strings.TrimSpace(a.Email); em != "" {
		return strings.ToLower(em)
	}
	return strings.ToLower(strings.TrimSpace(a.Name))
}

func (s *Store) sortAccountsLocked() {
	sort.SliceStable(s.state.Accounts, func(i, j int) bool {
		ki, kj := accountSortKey(s.state.Accounts[i]), accountSortKey(s.state.Accounts[j])
		if ki != kj {
			return ki < kj
		}
		return s.state.Accounts[i].ID < s.state.Accounts[j].ID
	})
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
	s.sortAccountsLocked()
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
			if s.state.Accounts[i].CreditResetInfo != "" {
				s.state.Accounts[i].CreditResetInfo = NormalizeCreditResetInfo(s.state.Accounts[i].CreditResetInfo)
			}
			updated := s.state.Accounts[i]
			s.sortAccountsLocked()
			s.saveStateLocked()
			return updated, nil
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
	basePrompt := s.state.Settings.MasterPrompt
	if strings.TrimSpace(s.cards[slot-1].PromptOverride) != "" {
		basePrompt = s.cards[slot-1].PromptOverride
	}
	s.cards[slot-1].Prompt = InjectProductIntoPrompt(basePrompt, s.cards[slot-1].ProductName)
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
