package internal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

type QueueStatus struct {
	IsRunning      bool           `json:"isRunning"`
	CurrentSlot    int            `json:"currentSlot"`
	RunningSlots   []int          `json:"runningSlots"`
	PendingSlots   []int          `json:"pendingSlots"`
	AccountWorkers map[string]int `json:"accountWorkers"` // accountID -> active card slot
}

type batchAccountUsage struct {
	Name      string
	Tier      string
	Videos    int
	Spent     int
	Remaining int
	HasLive   bool
}

type QueueManager struct {
	store    *Store
	bm       *BrowserManager
	flow     *FlowAutomation
	gemini   *GeminiClient
	upscaler *VideoUpscaler
	emit     EmitFunc

	mu                sync.Mutex
	queue             []int
	runningCancels    map[int]context.CancelFunc
	busyAccounts      map[string]int          // accountID -> slot
	slotSeq           map[int]int             // slot -> strictly ordered output sequence (01., 02., 03., ...)
	failedSeq          map[int]int             // slot -> preserved sequence number if that card failed, so retry fills the exact gap!
	cardTriedAccounts  map[int]map[string]bool // slot -> accounts that already failed/had insufficient credits in this run
	creditBlockedUntil map[string]time.Time    // accountID -> temporarily skipped across ALL cards after Flow rejects it for credits
	errorCooldownUntil map[string]time.Time    // accountID -> short 5m cooldown after Flow returns "Terjadi error / Coba lagi" so healthy accounts run first
	batchUsage         map[string]*batchAccountUsage
	batchStartTime    time.Time
	stopRequested     bool

	// Optional test seam for simulating generation failures/account switches deterministically in unit tests.
	runGenOverride func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error)

	geminiMu       sync.Mutex
	lastGeminiCall time.Time
}

func NewQueueManager(store *Store, bm *BrowserManager, flow *FlowAutomation, emit EmitFunc) *QueueManager {
	return &QueueManager{
		store:             store,
		bm:                bm,
		flow:              flow,
		gemini:            NewGeminiClient(),
		upscaler:          NewVideoUpscaler(store.DataDir, emit),
		emit:              emit,
		queue:             []int{},
		runningCancels:    map[int]context.CancelFunc{},
		busyAccounts:      map[string]int{},
		slotSeq:           map[int]int{},
		failedSeq:          map[int]int{},
		cardTriedAccounts:  map[int]map[string]bool{},
		creditBlockedUntil: map[string]time.Time{},
		errorCooldownUntil: map[string]time.Time{},
		batchUsage:         map[string]*batchAccountUsage{},
	}
}

func (qm *QueueManager) GetStatus() QueueStatus {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	pending := make([]int, len(qm.queue))
	copy(pending, qm.queue)

	running := make([]int, 0, len(qm.runningCancels))
	for s := range qm.runningCancels {
		running = append(running, s)
	}
	sort.Ints(running)

	current := 0
	if len(running) > 0 {
		current = running[0]
	}

	workers := make(map[string]int, len(qm.busyAccounts))
	for accID, slot := range qm.busyAccounts {
		workers[accID] = slot
	}

	return QueueStatus{
		IsRunning:      len(running) > 0 || len(pending) > 0,
		CurrentSlot:    current,
		RunningSlots:   running,
		PendingSlots:   pending,
		AccountWorkers: workers,
	}
}

func (qm *QueueManager) broadcast() {
	qm.emit("queue", qm.GetStatus())
	qm.emit("cards", qm.store.GetCards())
	qm.emit("accounts", qm.store.GetAccounts())
}

// effectiveCostForAccount returns the actual credits needed on account `a`.
// For Omni 1.2 Flash Hemat (360p->720p = 10 cr), Non-Pro ("free") accounts cannot use 360p+upscale
// and automatically fall back to Omni 1.2 Flash Native 720p (30 cr).
func effectiveCostForAccount(card Card, a Account) int {
	base := card.CreditsCost
	if base <= 0 {
		base = 10
	}
	if card.Model == "omniflash-1.2" && card.DownloadUpscale && a.PlanTier == "free" {
		return 30
	}
	return base
}

func tierPriority(a Account) int {
	switch a.PlanTier {
	case "pro":
		return 0 // Highest priority: uses 10 credits (360p -> 720p upscale, 0 extra cr)
	case "":
		return 1 // Unknown yet: let Flow popover verify Pro vs Non-Pro
	default:
		return 2 // Non-Pro ("free"): falls back to 30 credits Native 720p
	}
}

func uiModePriority(a Account) int {
	switch a.UIMode {
	case "mode_a":
		return 0 // Highest priority: direct bottom composer (fast & stable)
	case "":
		return 1 // Unknown yet: let Flow discover Mode A vs Mode B
	default:
		return 2 // Mode B ("mode_b"): Agent panel, used as fallback when Mode A accounts are busy/low
	}
}

// acquireAccountLocked reserves an idle Flow account for `card` so no two workers ever collide on one Chrome profile.
// Returns (acc, true, nil) when acquired, (zero, false, nil) when eligible accounts exist but are currently busy,
// or (zero, false, err) when no eligible account exists at all.
func (qm *QueueManager) acquireAccountLocked(card Card, tried map[string]bool) (Account, bool, error) {
	settings := qm.store.GetSettings()
	accounts := qm.store.GetAccounts()
	cost := card.CreditsCost
	if cost <= 0 {
		cost = 10
	}

	if settings.Mode == "demo" && len(accounts) == 0 {
		virtualID := fmt.Sprintf("demo-virtual-%d", card.Slot)
		if qm.busyAccounts[virtualID] != 0 {
			return Account{}, false, nil
		}
		qm.busyAccounts[virtualID] = card.Slot
		return Account{
			ID:        virtualID,
			Name:      fmt.Sprintf("Demo Worker #%d", card.Slot),
			Email:     "demo@flow.local",
			Credits:   999,
			Status:    "logged_in",
			IsVirtual: true,
		}, true, nil
	}

	if len(accounts) == 0 {
		return Account{}, false, fmt.Errorf(`Belum ada akun Flow! Tambah minimal 1 akun di sidebar kiri lalu klik "Login".`)
	}

	// Priority RESUME lock: if this card ALREADY submitted a render to a Flow project URL on a specific account,
	// ALWAYS re-open that exact account first (regardless of remaining render credits!) so we can check & download
	// the existing video without spending render credits all over again!
	if strings.TrimSpace(card.FlowProjectURL) != "" && strings.TrimSpace(card.FlowProjectAccID) != "" && !tried[card.FlowProjectAccID] {
		if owner, ok := qm.store.GetAccountByID(card.FlowProjectAccID); ok {
			if qm.busyAccounts[owner.ID] != 0 {
				return Account{}, false, nil
			}
			qm.busyAccounts[owner.ID] = card.Slot
			return owner, true, nil
		}
	}

	// Manual mode: respect the card's explicitly pinned account (if set and not "auto"),
	// UNLESS it already failed/was tried or its known credits are below requirement (when AutoRotateAccount is on, auto-switch!).
	if settings.RenderMode == "manual" && card.AccountID != "" && card.AccountID != "auto" {
		pinned, ok := qm.store.GetAccountByID(card.AccountID)
		if !ok {
			if !settings.AutoRotateAccount {
				return Account{}, false, fmt.Errorf("Akun untuk Kartu %d tidak ditemukan.", card.Slot)
			}
		} else {
			pinnedNeed := effectiveCostForAccount(card, pinned)
			pinnedLowCredits := (pinned.CreditsSynced && pinned.Credits < pinnedNeed) || (!pinned.CreditsSynced && pinned.Credits > 0 && pinned.Credits < pinnedNeed)
			if !tried[pinned.ID] && !pinnedLowCredits {
				if qm.busyAccounts[pinned.ID] != 0 {
					// Wait in queue until this specific account finishes its current card
					return Account{}, false, nil
				}
				qm.busyAccounts[pinned.ID] = card.Slot
				return pinned, true, nil
			}
			if !settings.AutoRotateAccount {
				return Account{}, false, fmt.Errorf(`Kredit akun "%s" untuk Kartu %d tidak mencukupi (butuh %d cr, sisa %d cr).`, pinned.Name, card.Slot, pinnedNeed, pinned.Credits)
			}
			// Pinned account has insufficient credits or already failed -> fall through to Auto-Switch highest-credit account!
			tried[pinned.ID] = true
		}
	}

	// Auto-Switch mode (or fallback from failed/low-credit pinned account):
	// 1) Strictly SKIP any account whose credits do not meet the requirement (10 cr Pro / 30 cr Non-Pro).
	// 2) Prioritize PRO accounts (10 cr) over Non-Pro (30 cr fallback) when using the 10-credit Hemat preset.
	// 3) ALWAYS prioritize the account with the HIGHEST remaining credits first!
	active, _ := qm.store.GetActiveAccount()
	hasBusyEligible := false
	prefersPro := card.Model == "omniflash-1.2" && card.DownloadUpscale

	now := time.Now()
	isCreditBlocked := func(id string) bool {
		until, ok := qm.creditBlockedUntil[id]
		return ok && now.Before(until)
	}
	isErrorCooling := func(id string) bool {
		until, ok := qm.errorCooldownUntil[id]
		return ok && now.Before(until)
	}

	isEligible := func(a Account) bool {
		if tried[a.ID] || isCreditBlocked(a.ID) {
			return false
		}
		if settings.Mode == "live" && a.Status != "logged_in" {
			return false
		}
		need := effectiveCostForAccount(card, a)
		if a.CreditsSynced && a.Credits < need {
			return false
		}
		if !a.CreditsSynced && a.Credits > 0 && a.Credits < need {
			return false
		}
		return true
	}

	// Gather all eligible idle accounts
	var freeCandidates []Account
	for _, a := range accounts {
		if !isEligible(a) {
			continue
		}
		if qm.busyAccounts[a.ID] != 0 {
			hasBusyEligible = true
			continue
		}
		freeCandidates = append(freeCandidates, a)
	}

	if len(freeCandidates) > 0 {
		sort.SliceStable(freeCandidates, func(i, j int) bool {
			ai, aj := freeCandidates[i], freeCandidates[j]
			// 0) Always prefer healthy accounts over accounts currently on error cooldown (e.g. recently hit "Terjadi error. Coba lagi.")
			aiCool, ajCool := isErrorCooling(ai.ID), isErrorCooling(aj.ID)
			if aiCool != ajCool {
				return !aiCool
			}
			// 1) Prefer accounts with known sufficient credits over unverified 0-credit accounts
			aiKnown := ai.Credits >= effectiveCostForAccount(card, ai)
			ajKnown := aj.Credits >= effectiveCostForAccount(card, aj)
			if aiKnown != ajKnown {
				return aiKnown
			}
			// 2) When using the 10-credit Hemat preset, prefer PRO (10 cr) before Non-Pro (30 cr)
			if prefersPro {
				pi, pj := tierPriority(ai), tierPriority(aj)
				if pi != pj {
					return pi < pj
				}
			}
			// 3) Prefer fast & stable Mode A (direct bottom composer) accounts over Mode B (Agent panel) accounts!
			ui, uj := uiModePriority(ai), uiModePriority(aj)
			if ui != uj {
				return ui < uj
			}
			// 4) ALWAYS pick the account with the HIGHEST remaining credits first!
			if ai.Credits != aj.Credits {
				return ai.Credits > aj.Credits
			}
			// 5) Tie-breaker: keep active account first if credits are equal
			if ai.ID == active.ID && aj.ID != active.ID {
				return true
			}
			return false
		})

		pick := freeCandidates[0]
		if active.ID != "" && active.ID != pick.ID && active.Credits < effectiveCostForAccount(card, active) {
			_, _ = qm.store.SetActiveAccount(pick.ID)
			qm.emit("active_account", pick.ID)
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[AUTO-SWITCH] Kredit "%s" tidak cukup (%d cr) → skip & pindah ke "%s" (%d cr).`, active.Name, active.Credits, pick.Name, pick.Credits),
			})
		}
		qm.busyAccounts[pick.ID] = card.Slot
		return pick, true, nil
	}

	// If eligible accounts exist but all are currently rendering other cards, wait in queue!
	if hasBusyEligible {
		return Account{}, false, nil
	}

	// Fallback for live mode if user has accounts but none marked logged_in yet (still skip low credits & prefer highest credits!)
	if settings.Mode == "live" {
		var fallbackCands []Account
		for _, a := range accounts {
			need := effectiveCostForAccount(card, a)
			if tried[a.ID] || isCreditBlocked(a.ID) || (a.CreditsSynced && a.Credits < need) || (!a.CreditsSynced && a.Credits > 0 && a.Credits < need) {
				continue
			}
			if qm.busyAccounts[a.ID] != 0 {
				return Account{}, false, nil
			}
			fallbackCands = append(fallbackCands, a)
		}
		if len(fallbackCands) > 0 {
			sort.SliceStable(fallbackCands, func(i, j int) bool {
				return fallbackCands[i].Credits > fallbackCands[j].Credits
			})
			pick := fallbackCands[0]
			qm.busyAccounts[pick.ID] = card.Slot
			return pick, true, nil
		}
	}

	return Account{}, false, fmt.Errorf("Semua akun yang tersedia sudah dicoba atau kreditnya tidak mencukupi (butuh minimal %d cr Pro / 30 cr Non-Pro).", cost)
}

func (qm *QueueManager) containsSlotLocked(slot int) bool {
	if _, running := qm.runningCancels[slot]; running {
		return true
	}
	for _, s := range qm.queue {
		if s == slot {
			return true
		}
	}
	return false
}

func (qm *QueueManager) effectiveMaxParallel() int {
	mp := qm.store.GetSettings().MaxParallel
	if mp < 1 {
		return 1
	}
	if mp > 5 {
		return 5
	}
	return mp
}

func (qm *QueueManager) ClearFailedSeq(slot int) {
	qm.mu.Lock()
	delete(qm.failedSeq, slot)
	delete(qm.cardTriedAccounts, slot)
	qm.mu.Unlock()
}

// ClearAccountCreditBlock lifts the temporary batch credit-exhaustion skip & error cooldown for an account (e.g. after manual Sync or Edit).
func (qm *QueueManager) ClearAccountCreditBlock(accountID string) {
	qm.mu.Lock()
	if accountID == "" {
		qm.creditBlockedUntil = map[string]time.Time{}
		qm.errorCooldownUntil = map[string]time.Time{}
	} else {
		delete(qm.creditBlockedUntil, accountID)
		delete(qm.errorCooldownUntil, accountID)
	}
	qm.mu.Unlock()
}

func (qm *QueueManager) isSeqInUseLocked(seq int) bool {
	if seq <= 0 {
		return true
	}
	for _, s := range qm.slotSeq {
		if s == seq {
			return true
		}
	}
	return SeqExistsInDir(qm.store.GetSettings().DownloadDir, seq)
}

func (qm *QueueManager) nextBaseSeqLocked() int {
	base := ScanMaxDownloadSeq(qm.store.GetSettings().DownloadDir)
	for _, seq := range qm.slotSeq {
		if seq > base {
			base = seq
		}
	}
	return base
}

func (qm *QueueManager) EnqueueSingle(slot int) (QueueStatus, error) {
	card, ok := qm.store.GetCard(slot)
	if !ok {
		return QueueStatus{}, fmt.Errorf("Kartu %d tidak ditemukan", slot)
	}
	if strings.TrimSpace(card.ImagePath) == "" {
		return QueueStatus{}, fmt.Errorf("Kartu %d belum ada gambar! Upload atau paste gambar dulu sebelum generate.", slot)
	}
	stNow := qm.store.GetSettings()
	willAutoAI := stNow.PromptMode == "gemini" && strings.TrimSpace(stNow.GeminiAPIKey) != "" && qm.gemini != nil
	if strings.TrimSpace(card.Prompt) == "" && !willAutoAI {
		return QueueStatus{}, fmt.Errorf(`Prompt Kartu %d masih kosong! Isi dulu di sub-tab "Prompt & Default Flow" atau ketik langsung di kotak prompt kartu.`, slot)
	}

	qm.mu.Lock()
	if qm.containsSlotLocked(slot) {
		qm.mu.Unlock()
		return qm.GetStatus(), nil
	}
	if len(qm.runningCancels) == 0 && len(qm.queue) == 0 && qm.batchStartTime.IsZero() {
		qm.batchStartTime = time.Now().Truncate(time.Second)
	}
	// If this card previously failed, reuse its exact failed sequence number (e.g. 24) so there is ZERO gap!
	if prevSeq, hasFailed := qm.failedSeq[slot]; hasFailed && !qm.isSeqInUseLocked(prevSeq) {
		qm.slotSeq[slot] = prevSeq
		delete(qm.failedSeq, slot)
	} else {
		delete(qm.failedSeq, slot)
		qm.slotSeq[slot] = qm.nextBaseSeqLocked() + 1
	}
	delete(qm.cardTriedAccounts, slot)
	qm.stopRequested = false
	qm.queue = append(qm.queue, slot)
	qm.mu.Unlock()

	_, _ = qm.store.UpdateCard(slot, func(c *Card) {
		c.Status = "queued"
		c.Progress = 0
		c.Error = ""
		c.StatusMessage = "Menunggu worker..."
	})
	qm.broadcast()
	qm.dispatch()
	return qm.GetStatus(), nil
}

func isCardDoneAndSaved(c Card) bool {
	if c.Status != "completed" || !c.Downloaded || strings.TrimSpace(c.VideoLocalPath) == "" {
		return false
	}
	if st, err := os.Stat(c.VideoLocalPath); err == nil && st.Size() > 0 {
		return true
	}
	return false
}

func (qm *QueueManager) EnqueueAllSequential() (QueueStatus, error) {
	if !qm.store.GetSettings().AutoDownload {
		st := qm.store.UpdateSettings(func(s *Settings) { s.AutoDownload = true })
		qm.emit("settings", st)
	}

	cards := qm.store.GetCards()
	ready := []int{}
	hasAnyImage := false
	skippedDone := 0
	for _, c := range cards {
		if strings.TrimSpace(c.ImagePath) == "" {
			continue
		}
		hasAnyImage = true
		if c.Status == "running" {
			continue
		}
		// Skip cards whose video is ALREADY completed and saved on disk!
		if isCardDoneAndSaved(c) {
			skippedDone++
			continue
		}
		ready = append(ready, c.Slot)
	}
	if !hasAnyImage {
		return QueueStatus{}, fmt.Errorf("Belum ada kartu yang terisi gambar! Upload atau paste gambar di kartu terlebih dahulu.")
	}
	if len(ready) == 0 {
		return QueueStatus{}, fmt.Errorf("Semua kartu yang berisi gambar sudah selesai & tersimpan. Upload gambar baru atau klik Generate di kartu tertentu untuk render ulang.")
	}
	stNow := qm.store.GetSettings()
	willAutoAI := stNow.PromptMode == "gemini" && strings.TrimSpace(stNow.GeminiAPIKey) != "" && qm.gemini != nil
	if !willAutoAI {
		for _, slot := range ready {
			if c, ok := qm.store.GetCard(slot); ok && strings.TrimSpace(c.Prompt) == "" {
				return QueueStatus{}, fmt.Errorf(`Prompt Kartu %d masih kosong! Isi dulu di sub-tab "Prompt & Default Flow" atau ketik langsung di kotak prompt kartu.`, slot)
			}
		}
	}

	sort.Ints(ready)

	qm.mu.Lock()
	if len(qm.runningCancels) == 0 && len(qm.queue) == 0 {
		qm.batchStartTime = time.Now().Truncate(time.Second)
	}
	qm.stopRequested = false
	nextSeq := qm.nextBaseSeqLocked()
	added := 0
	for _, slot := range ready {
		if qm.containsSlotLocked(slot) {
			continue
		}
		if prevSeq, hasFailed := qm.failedSeq[slot]; hasFailed && !qm.isSeqInUseLocked(prevSeq) {
			qm.slotSeq[slot] = prevSeq
			delete(qm.failedSeq, slot)
		} else {
			delete(qm.failedSeq, slot)
			nextSeq++
			qm.slotSeq[slot] = nextSeq
		}
		delete(qm.cardTriedAccounts, slot)
		qm.queue = append(qm.queue, slot)
		added++
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "queued"
			c.Progress = 0
			c.Error = ""
			c.StatusMessage = "Menunggu giliran..."
		})
	}
	qm.mu.Unlock()

	mp := qm.effectiveMaxParallel()
	skipNote := ""
	if skippedDone > 0 {
		skipNote = fmt.Sprintf(" (%d kartu sudah tersimpan dilewati)", skippedDone)
	}
	if mp > 1 {
		qm.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("Batch dimulai untuk %d kartu (Mode Paralel maks %dx antar akun berbeda)%s.", added, mp, skipNote),
		})
	} else {
		qm.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("Auto Queue dimulai untuk %d kartu secara bergantian%s.", added, skipNote),
		})
	}
	qm.broadcast()
	qm.dispatch()
	return qm.GetStatus(), nil
}

func (qm *QueueManager) StopQueue() QueueStatus {
	qm.mu.Lock()
	qm.stopRequested = true
	cancelledPending := append([]int{}, qm.queue...)
	qm.queue = []int{}
	cancels := make([]context.CancelFunc, 0, len(qm.runningCancels))
	for _, fn := range qm.runningCancels {
		if fn != nil {
			cancels = append(cancels, fn)
		}
	}
	qm.mu.Unlock()

	for _, slot := range cancelledPending {
		qm.mu.Lock()
		delete(qm.slotSeq, slot)
		qm.mu.Unlock()
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Antrean dihentikan"
		})
	}
	for _, fn := range cancels {
		fn()
	}
	qm.emit("log", LogEntry{Level: "warn", Message: "Semua antrean & render aktif dihentikan oleh user."})
	qm.broadcast()
	return qm.GetStatus()
}

func (qm *QueueManager) CancelCard(slot int) QueueStatus {
	qm.mu.Lock()
	if cancel, ok := qm.runningCancels[slot]; ok && cancel != nil {
		qm.mu.Unlock()
		cancel()
		return qm.GetStatus()
	}
	next := make([]int, 0, len(qm.queue))
	removed := false
	for _, s := range qm.queue {
		if s == slot {
			removed = true
			continue
		}
		next = append(next, s)
	}
	qm.queue = next
	qm.mu.Unlock()

	if removed {
		qm.mu.Lock()
		delete(qm.slotSeq, slot)
		qm.mu.Unlock()
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Dibatalkan"
		})
		qm.broadcast()
	}
	return qm.GetStatus()
}

type launchedJob struct {
	slot       int
	acc        Account
	ctx        context.Context
	cancel     context.CancelFunc
	staggerIdx int
}

// dispatch inspects the pending queue and launches up to MaxParallel concurrent workers on distinct idle accounts.
func (qm *QueueManager) dispatch() {
	maxParallel := qm.effectiveMaxParallel()
	var toLaunch []launchedJob
	var immediateErrors []struct {
		slot int
		msg  string
	}

	qm.mu.Lock()
	if qm.stopRequested {
		qm.mu.Unlock()
		return
	}

	for len(qm.runningCancels) < maxParallel && len(qm.queue) > 0 {
		launchedAny := false
		for i := 0; i < len(qm.queue); i++ {
			slot := qm.queue[i]
			card, ok := qm.store.GetCard(slot)
			if !ok {
				qm.queue = append(qm.queue[:i], qm.queue[i+1:]...)
				i--
				continue
			}

			triedCopy := map[string]bool{}
			for id, v := range qm.cardTriedAccounts[slot] {
				triedCopy[id] = v
			}
			acc, acquired, err := qm.acquireAccountLocked(card, triedCopy)
			if err != nil {
				qm.queue = append(qm.queue[:i], qm.queue[i+1:]...)
				i--
				immediateErrors = append(immediateErrors, struct {
					slot int
					msg  string
				}{slot: slot, msg: err.Error()})
				continue
			}
			if !acquired {
				// Account(s) busy for this card right now; check next pending slot
				continue
			}

			// Remove slot from queue and register running worker
			qm.queue = append(qm.queue[:i], qm.queue[i+1:]...)
			ctx, cancel := context.WithCancel(context.Background())
			qm.runningCancels[slot] = cancel
			toLaunch = append(toLaunch, launchedJob{
				slot:       slot,
				acc:        acc,
				ctx:        ctx,
				cancel:     cancel,
				staggerIdx: len(toLaunch),
			})
			launchedAny = true
			break
		}
		if !launchedAny {
			break
		}
	}
	qm.mu.Unlock()

	for _, e := range immediateErrors {
		qm.markCardError(e.slot, e.msg)
	}

	for _, job := range toLaunch {
		go qm.runCardWorker(job)
	}
}

func (qm *QueueManager) runCardWorker(job launchedJob) {
	slot := job.slot
	acc := job.acc
	ctx := job.ctx
	cancel := job.cancel
	defer cancel()

	// Release running slot & account lock cleanly on exit, then dispatch next pending cards!
	currentAccID := acc.ID
	requeued := false
	defer func() {
		qm.mu.Lock()
		delete(qm.runningCancels, slot)
		if !requeued {
			delete(qm.slotSeq, slot)
			delete(qm.cardTriedAccounts, slot)
		}
		if currentAccID != "" && qm.busyAccounts[currentAccID] == slot {
			delete(qm.busyAccounts, currentAccID)
		}
		hasMore := len(qm.queue) > 0 && !qm.stopRequested
		activeCount := len(qm.runningCancels)
		var batchSummary string
		if !hasMore && activeCount == 0 && len(qm.batchUsage) > 0 {
			totalVideos := 0
			totalSpent := 0
			parts := make([]string, 0, len(qm.batchUsage))
			ids := make([]string, 0, len(qm.batchUsage))
			for id := range qm.batchUsage {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				u := qm.batchUsage[id]
				totalVideos += u.Videos
				totalSpent += u.Spent
				tierLbl := ""
				if u.Tier == "pro" {
					tierLbl = " [PRO]"
				} else if u.Tier == "free" {
					tierLbl = " [Non-Pro]"
				}
				parts = append(parts, fmt.Sprintf("%s%s: -%d cr (sisa %d)", u.Name, tierLbl, u.Spent, u.Remaining))
			}
			batchSummary = fmt.Sprintf("[RINGKASAN KREDIT] %d video selesai • Total habis: %d kredit | %s", totalVideos, totalSpent, strings.Join(parts, " | "))
			qm.batchUsage = map[string]*batchAccountUsage{}
		}
		qm.mu.Unlock()

		if batchSummary != "" {
			qm.emit("log", LogEntry{Level: "success", Message: batchSummary})
		}
		qm.broadcast()

		if hasMore {
			settings := qm.store.GetSettings()
			if activeCount == 0 && settings.DelayBetweenCardsSec > 0 && settings.MaxParallel == 1 {
				qm.emit("log", LogEntry{
					Level:   "info",
					Message: fmt.Sprintf("Jeda %d detik sebelum lanjut ke kartu berikutnya...", settings.DelayBetweenCardsSec),
				})
				time.Sleep(time.Duration(settings.DelayBetweenCardsSec) * time.Second)
			}
			qm.dispatch()
		}
	}()

	// Recover from any unexpected panic inside a worker so the desktop app NEVER closes silently!
	defer func() {
		if r := recover(); r != nil {
			stack := string(debug.Stack())
			crashPath := filepath.Join(qm.store.DataDir, "crash.log")
			_ = os.WriteFile(crashPath, []byte(fmt.Sprintf("[%s] worker Kartu #%d panic: %v\n%s\n", time.Now().Format(time.RFC3339), slot, r, stack)), 0o644)
			qm.markCardError(slot, fmt.Sprintf("Worker error internal (%v) — detail tersimpan di crash.log", r))
		}
	}()

	settings := qm.store.GetSettings()

	// Stagger simultaneous Chrome launches by 2.5s per extra worker in live mode to avoid CPU spike
	if settings.Mode == "live" && job.staggerIdx > 0 {
		delay := time.Duration(job.staggerIdx) * 2500 * time.Millisecond
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "running"
			c.Progress = 2
			c.UsedAccountName = acc.Name
			c.StatusMessage = fmt.Sprintf(`Menyiapkan browser "%s"...`, acc.Name)
		})
		qm.broadcast()
		select {
		case <-ctx.Done():
			qm.markCardError(slot, "Dibatalkan oleh user")
			return
		case <-time.After(delay):
		}
	}

	card, ok := qm.store.GetCard(slot)
	if !ok {
		return
	}
	qm.mu.Lock()
	assignedSeq := qm.slotSeq[slot]
	qm.mu.Unlock()
	if assignedSeq <= 0 {
		assignedSeq = slot
	}
	card.OutputSeq = assignedSeq

	// If PromptMode is "gemini" and this card has an image without a tailored prompt yet,
	// auto-generate BOTH the product name & prompt via Gemini Vision right before starting Flow!
	if settings.PromptMode == "gemini" &&
		card.ImagePath != "" &&
		strings.TrimSpace(card.PromptOverride) == "" &&
		strings.TrimSpace(settings.GeminiAPIKey) != "" &&
		qm.gemini != nil {

		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "running"
			c.Progress = 3
			c.UsedAccountName = acc.Name
			c.StatusMessage = "Membuat prompt AI (Gemini)..."
		})
		qm.broadcast()
		qm.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf("[Kartu %d] Auto-generate prompt dari gambar via Gemini (%s)...", slot, settings.GeminiModel),
		})

		qm.geminiMu.Lock()
		if !qm.lastGeminiCall.IsZero() {
			if gap := 650*time.Millisecond - time.Since(qm.lastGeminiCall); gap > 0 {
				time.Sleep(gap)
			}
		}
		aiProduct, aiPrompt, gErr := qm.gemini.GenerateProductAndPromptForImage(ctx, settings, card.ImagePath, card.Duration, card.AspectRatio, card.ProductName)
		qm.lastGeminiCall = time.Now()
		qm.geminiMu.Unlock()

		if gErr != nil {
			if strings.TrimSpace(card.Prompt) == "" {
				qm.markCardError(slot, "Gagal buat prompt Gemini: "+gErr.Error())
				return
			}
			qm.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[Kartu %d] Gemini gagal (%v) — lanjut pakai prompt utama.", slot, gErr),
			})
		} else if aiPrompt != "" {
			if updatedCard, errU := qm.store.UpdateCard(slot, func(c *Card) {
				c.PromptOverride = aiPrompt
				c.Prompt = aiPrompt
				if strings.TrimSpace(c.ProductName) == "" && aiProduct != "" {
					c.ProductName = aiProduct
				}
			}); errU == nil {
				card = updatedCard
				card.OutputSeq = assignedSeq
			}
			qm.emit("cards", qm.store.GetCards())
			qm.emit("log", LogEntry{
				Level:   "success",
				Message: fmt.Sprintf("[Kartu %d] Prompt AI siap (%d karakter)%s.", slot, len(aiPrompt), func() string {
					if aiProduct != "" {
						return " • Produk: " + aiProduct
					}
					return ""
				}()),
			})
		}
	} else if card.ImagePath != "" &&
		strings.TrimSpace(card.ProductName) == "" &&
		strings.TrimSpace(settings.GeminiAPIKey) != "" &&
		qm.gemini != nil {
		// In Manual prompt mode, if a pasted image has no ProductName yet, quickly identify the exact product
		// via Gemini Vision so both the prompt AND the saved .mp4 filename use the real product name!
		qm.geminiMu.Lock()
		if !qm.lastGeminiCall.IsZero() {
			if gap := 650*time.Millisecond - time.Since(qm.lastGeminiCall); gap > 0 {
				time.Sleep(gap)
			}
		}
		detectedProd, errP := qm.gemini.IdentifyProductNameFromImage(ctx, settings, card.ImagePath)
		qm.lastGeminiCall = time.Now()
		qm.geminiMu.Unlock()
		if errP == nil && detectedProd != "" {
			if updatedCard, errU := qm.store.UpdateCard(slot, func(c *Card) {
				if strings.TrimSpace(c.ProductName) == "" {
					c.ProductName = detectedProd
				}
			}); errU == nil {
				card = updatedCard
				card.OutputSeq = assignedSeq
			}
			qm.emit("cards", qm.store.GetCards())
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("[Kartu %d] Produk terdeteksi otomatis: %s", slot, detectedProd),
			})
		}
	}

	var res GenerationResult
	var err error
	triedAccounts := map[string]bool{}
	qm.mu.Lock()
	for id, v := range qm.cardTriedAccounts[slot] {
		triedAccounts[id] = v
	}
	qm.mu.Unlock()
	triedAccounts[acc.ID] = true
	creditsBefore := acc.Credits
	wasSyncedBefore := acc.CreditsSynced

	genericErrSwitches := 0
	for attempt := 0; attempt < 16; attempt++ {
		creditsBefore = acc.Credits
		wasSyncedBefore = acc.CreditsSynced
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "running"
			c.Progress = 5
			c.Error = ""
			c.StartedAt = time.Now().Format(time.RFC3339)
			c.CompletedAt = ""
			c.UsedAccountName = acc.Name
			c.StatusMessage = fmt.Sprintf(`Mulai generate dengan "%s"...`, acc.Name)
		})
		qm.broadcast()

		estCost := effectiveCostForAccount(card, acc)
		qm.emit("log", LogEntry{
			Level:   "info",
			Message: fmt.Sprintf(`[Kartu %d] Mulai generate (%s • %ds • est. %d cr) via "%s" (%d cr) [%s]`, slot, card.Model, card.Duration, estCost, acc.Name, acc.Credits, settings.Mode),
		})

		lastLoggedStage := ""
		lastPollLogAt := time.Time{}
		onProgress := func(p int, msg string) {
			_, _ = qm.store.UpdateCard(slot, func(c *Card) {
				c.Progress = p
				c.StatusMessage = msg
			})
			qm.emit("cards", qm.store.GetCards())

			isRenderPoll := len(msg) > 20 && (msg[:16] == "Menunggu render ")
			if isRenderPoll {
				if time.Since(lastPollLogAt) >= 8*time.Second {
					lastPollLogAt = time.Now()
					qm.emit("log", LogEntry{
						Level:   "info",
						Message: fmt.Sprintf("[Kartu #%d] %d%% — %s", slot, p, msg),
					})
				}
			} else if msg != lastLoggedStage {
				lastLoggedStage = msg
				qm.emit("log", LogEntry{
					Level:   "info",
					Message: fmt.Sprintf("[Kartu #%d] %d%% — %s", slot, p, msg),
				})
			}
		}

		if qm.runGenOverride != nil {
			res, err = qm.runGenOverride(ctx, card, acc, onProgress)
		} else if settings.Mode == "demo" {
			res, err = qm.flow.RunDemoGeneration(ctx, card, acc, onProgress)
		} else {
			res, err = qm.flow.RunLiveGeneration(ctx, card, acc, onProgress)
		}

		// NEVER auto-switch to another account and double-spend credits if the video was ALREADY submitted/rendering on Flow!
		if err != nil && errors.Is(err, ErrResumePendingVideo) {
			qm.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf(`[HEMAT KREDIT] Kartu #%d tidak diulang dari awal karena sudah masuk proses di Flow (%s). Klik Generate / Generate All lagi untuk lanjut cek & unduh otomatis.`, slot, acc.Name),
			})
			break
		}

		// NEVER auto-switch across 6 healthy accounts when Google Flow rejects a card's product image/prompt for content policy!
		if err != nil && errors.Is(err, ErrContentPolicy) {
			break
		}

		// Auto-switch to another highest-credit account on ANY account/render/upload/timeout/credit error
		// (never switch if user explicitly canceled or stopped the queue).
		// Always allow auto-switch when AutoRotateAccount is enabled OR when the card dropdown is set to "Auto-Switch Kredit".
		qm.mu.Lock()
		stopped := qm.stopRequested
		qm.mu.Unlock()
		canAutoSwitch := settings.AutoRotateAccount || card.AccountID == "" || card.AccountID == "auto"
		if err != nil && !errors.Is(err, ErrEmptyPrompt) && !errors.Is(err, ErrContentPolicy) && ctx.Err() == nil && !stopped && canAutoSwitch {
			isCreditErr := errors.Is(err, ErrInsufficientCredits)
			if !isCreditErr {
				// Put flagged/glitchy account on cooldown so healthy accounts run first;
				// accounts hit by Google's "unusual activity" rest for 60m to avoid worsening the flag!
				coolDur := 5 * time.Minute
				if errors.Is(err, ErrUnusualActivity) {
					coolDur = 60 * time.Minute
				}
				qm.mu.Lock()
				qm.errorCooldownUntil[acc.ID] = time.Now().Add(coolDur)
				qm.mu.Unlock()
				genericErrSwitches++
				if genericErrSwitches > 5 {
					err = fmt.Errorf("%v (sudah dicoba di %d akun berbeda)", err, len(triedAccounts))
					break
				}
			} else {
				// Block this account across ALL cards for 15 minutes so other cards skip it immediately without wasting time!
				qm.mu.Lock()
				qm.creditBlockedUntil[acc.ID] = time.Now().Add(15 * time.Minute)
				qm.mu.Unlock()
			}
			if settings.Mode == "live" && qm.bm != nil && !acc.IsVirtual {
				qm.bm.CloseChromeOnly(acc.ID)
				if errors.Is(err, ErrUnusualActivity) {
					if freed, _, cleanErr := qm.bm.CleanAccountCacheAndFlowCookies(acc.ID, false); cleanErr == nil && freed > 0 {
						qm.emit("log", LogEntry{
							Level:   "info",
							Message: fmt.Sprintf(`[CLEAN] Cache profil Chrome "%s" dibersihkan otomatis (%.1f MB).`, acc.Name, float64(freed)/1048576),
						})
					}
				}
			}
			if isCreditErr {
				qm.emit("log", LogEntry{
					Level:   "warn",
					Message: fmt.Sprintf(`[AUTO-SWITCH] "%s" kredit tidak cukup di Flow (di-skip otomatis) — pindah ke akun kredit terbanyak untuk Kartu #%d...`, acc.Name, slot),
				})
			} else {
				qm.emit("log", LogEntry{
					Level:   "warn",
					Message: fmt.Sprintf(`[AUTO-SWITCH] Kartu #%d kendala di "%s" (%v) — otomatis switch ke akun lain...`, slot, acc.Name, err),
				})
			}
			qm.mu.Lock()
			if currentAccID != "" && qm.busyAccounts[currentAccID] == slot {
				delete(qm.busyAccounts, currentAccID)
				currentAccID = ""
			}
			nextAcc, acquired, acqErr := qm.acquireAccountLocked(card, triedAccounts)
			if acqErr != nil {
				qm.mu.Unlock()
				// Keep the original descriptive error if no more accounts exist to switch to
				if !errors.Is(err, ErrInsufficientCredits) {
					err = fmt.Errorf("%v (semua akun cadangan sudah dicoba)", err)
				} else {
					err = acqErr
				}
				break
			}
			if !acquired {
				// Save triedAccounts so when re-dispatched, this card NEVER picks the same failed account again!
				savedTried := map[string]bool{}
				for id, v := range triedAccounts {
					savedTried[id] = v
				}
				qm.cardTriedAccounts[slot] = savedTried
				requeued = true
				if !qm.stopRequested {
					qm.queue = append([]int{slot}, qm.queue...)
				}
				qm.mu.Unlock()
				_, _ = qm.store.UpdateCard(slot, func(c *Card) {
					c.Status = "queued"
					c.Progress = 0
					c.StatusMessage = "Switch akun — menunggu akun lain yang luang..."
				})
				return
			}
			qm.mu.Unlock()
			acc = nextAcc
			currentAccID = nextAcc.ID
			triedAccounts[nextAcc.ID] = true
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[AUTO-SWITCH] Kartu #%d dilanjutkan pakai "%s" (%d cr).`, slot, nextAcc.Name, nextAcc.Credits),
			})
			continue
		}
		break
	}

	if err != nil {
		// Preserve this card's sequence number so retrying it fills the exact slot (e.g. 24 instead of jumping to 26)!
		if card.OutputSeq > 0 {
			qm.mu.Lock()
			qm.failedSeq[slot] = card.OutputSeq
			qm.mu.Unlock()
		}
		qm.markCardError(slot, err.Error())
		return
	}
	qm.mu.Lock()
	delete(qm.failedSeq, slot)
	delete(qm.errorCooldownUntil, acc.ID)
	qm.mu.Unlock()

	finalPath := res.LocalPath
	downloaded := true
	if !settings.AutoDownload {
		downloaded = false
		cachePath := filepath.Join(qm.store.CacheDir, res.FileName)
		if copyFile(res.LocalPath, cachePath) == nil {
			_ = os.Remove(res.LocalPath)
			finalPath = cachePath
		}
	}

	// Optional Hybrid Local Upscale (FFmpeg 720p/1080p or AI Real-ESRGAN 1080p):
	// Runs automatically after Flow download finishes so 360p fallbacks become crisp HD and 720p boosts to 1080p Full HD!
	if !res.IsDemo && qm.upscaler != nil && settings.LocalUpscaleMode != "" && settings.LocalUpscaleMode != UpscaleModeOff {
		if errUp := qm.upscaler.UpscaleVideoFile(ctx, finalPath, settings.LocalUpscaleMode, card.AspectRatio, func(pct int, msg string) {
			_, _ = qm.store.UpdateCard(slot, func(c *Card) {
				c.Progress = pct
				c.StatusMessage = msg
			})
			qm.emit("cards", qm.store.GetCards())
		}); errUp != nil {
			qm.emit("log", LogEntry{
				Level:   "warn",
				Message: fmt.Sprintf("[UPSCALE] Kartu #%d dilewati (video asli tetap tersimpan): %v", slot, errUp),
			})
		}
	}

	// Align ALL Windows NTFS timestamps (CreationTime, LastAccessTime, LastWriteTime) strictly by
	// sequence order (01 -> 02 -> 03 -> 04 -> 05) so Explorer NEVER shows 1, 2, 4, 3 regardless of sort mode!
	qm.mu.Lock()
	baseTs := qm.batchStartTime
	qm.mu.Unlock()
	if baseTs.IsZero() {
		baseTs = time.Now().Truncate(time.Second)
	}
	orderedTs := baseTs.Add(time.Duration(card.OutputSeq) * 2 * time.Second)
	SetFileOrderedTimes(finalPath, orderedTs)

	actualCost := res.ActualCreditsCost
	if actualCost <= 0 {
		actualCost = effectiveCostForAccount(card, acc)
	}

	if !acc.IsVirtual {
		updatedAcc, _ := qm.store.UpdateAccount(acc.ID, func(a *Account) {
			if a.Credits >= actualCost {
				a.Credits -= actualCost
			} else {
				a.Credits = 0
			}
		})
		syncedLiveAfter := false
		if settings.Mode == "live" && qm.bm != nil {
			if liveCredits, okLive := qm.bm.RefreshAccountCreditsLive(acc.ID); okLive {
				updatedAcc.Credits = liveCredits
				updatedAcc.CreditsSynced = true
				syncedLiveAfter = true
				if freshAcc, okF := qm.store.GetAccountByID(acc.ID); okF {
					updatedAcc = freshAcc
				}
			}
		}

		// Calculate real credits spent from Google Flow live delta when available
		spent := actualCost
		sourceTag := "Estimasi"
		if syncedLiveAfter {
			sourceTag = "Live Flow"
			if wasSyncedBefore && creditsBefore > updatedAcc.Credits {
				spent = creditsBefore - updatedAcc.Credits
				actualCost = spent
			}
		}

		tierTag := ""
		if updatedAcc.PlanTier == "pro" {
			tierTag = " [PRO]"
		} else if updatedAcc.PlanTier == "free" {
			tierTag = " [Non-Pro]"
		}
		if wasSyncedBefore {
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("[KREDIT] Kartu #%d (%s%s): habis %d kredit (%d → %d cr | %s)", slot, updatedAcc.Name, tierTag, spent, creditsBefore, updatedAcc.Credits, sourceTag),
			})
		} else {
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("[KREDIT] Kartu #%d (%s%s): est. -%d cr • sisa %d cr (%s)", slot, updatedAcc.Name, tierTag, spent, updatedAcc.Credits, sourceTag),
			})
		}

		// Record per-account spend for end-of-batch Live Terminal summary
		qm.mu.Lock()
		u, exists := qm.batchUsage[acc.ID]
		if !exists {
			u = &batchAccountUsage{Name: updatedAcc.Name}
			qm.batchUsage[acc.ID] = u
		}
		u.Tier = updatedAcc.PlanTier
		u.Videos++
		u.Spent += spent
		u.Remaining = updatedAcc.Credits
		u.HasLive = u.HasLive || syncedLiveAfter
		qm.mu.Unlock()

		nextNeed := effectiveCostForAccount(card, updatedAcc)
		if settings.Mode == "live" && qm.bm != nil && updatedAcc.CreditsSynced && updatedAcc.Credits < nextNeed {
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`Kredit "%s" habis (sisa %d kredit) — browser Flow otomatis ditutup.`, updatedAcc.Name, updatedAcc.Credits),
			})
			qm.bm.CloseChromeOnly(acc.ID)
		}
	}

	statusMsg := "Selesai — klik Download untuk simpan ke folder"
	if downloaded {
		statusMsg = fmt.Sprintf("Tersimpan (%s)", res.FileName)
	}

	_, _ = qm.store.UpdateCard(slot, func(c *Card) {
		c.Status = "completed"
		c.Progress = 100
		c.StatusMessage = statusMsg
		c.VideoFileName = res.FileName
		c.VideoLocalPath = finalPath
		c.VideoURL = fmt.Sprintf("/media/videos/%d?t=%d", slot, time.Now().UnixMilli())
		c.Downloaded = downloaded
		c.FlowProjectURL = ""
		c.FlowProjectAccID = ""
		c.CompletedAt = time.Now().Format(time.RFC3339)
		c.Error = ""
	})

	qm.store.AddHistory(HistoryEntry{
		Slot:        slot,
		Prompt:      card.Prompt,
		Model:       card.Model,
		Duration:    card.Duration,
		CreditsCost: actualCost,
		AccountName: acc.Name,
		FileName:    res.FileName,
		LocalPath:   finalPath,
		Downloaded:  downloaded,
		IsDemo:      res.IsDemo,
	})

	qm.emit("log", LogEntry{
		Level:   "success",
		Message: fmt.Sprintf("[Kartu %d] Selesai! %s", slot, statusMsg),
	})
	if downloaded {
		qm.emit("auto_download", map[string]any{
			"slot":     slot,
			"fileName": res.FileName,
		})
	}
}

func (qm *QueueManager) markCardError(slot int, msg string) {
	_, _ = qm.store.UpdateCard(slot, func(c *Card) {
		c.Status = "error"
		c.Progress = 0
		c.Error = msg
		c.StatusMessage = msg
	})
	qm.emit("log", LogEntry{Level: "error", Message: fmt.Sprintf("[Kartu %d] Gagal: %s", slot, msg)})
	qm.broadcast()
}

func (qm *QueueManager) SaveCardToDownloads(slot int) (string, string, error) {
	card, ok := qm.store.GetCard(slot)
	if !ok || card.VideoLocalPath == "" {
		return "", "", fmt.Errorf("Video untuk Kartu %d belum tersedia.", slot)
	}
	if _, err := os.Stat(card.VideoLocalPath); err != nil {
		return "", "", fmt.Errorf("File video Kartu %d tidak ditemukan di disk.", slot)
	}
	settings := qm.store.GetSettings()
	_ = os.MkdirAll(settings.DownloadDir, 0o755)
	targetPath := filepath.Join(settings.DownloadDir, card.VideoFileName)

	absSrc, _ := filepath.Abs(card.VideoLocalPath)
	absDst, _ := filepath.Abs(targetPath)
	if absSrc != absDst {
		if err := copyFile(card.VideoLocalPath, targetPath); err != nil {
			return "", "", err
		}
	}

	_, _ = qm.store.UpdateCard(slot, func(c *Card) {
		c.Downloaded = true
		c.VideoLocalPath = targetPath
		c.StatusMessage = fmt.Sprintf("Tersimpan di %s", settings.DownloadDir)
	})
	qm.broadcast()
	return targetPath, card.VideoFileName, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
