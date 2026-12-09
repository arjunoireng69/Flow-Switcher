package internal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type QueueStatus struct {
	IsRunning    bool  `json:"isRunning"`
	CurrentSlot  int   `json:"currentSlot"`
	PendingSlots []int `json:"pendingSlots"`
}

type QueueManager struct {
	store *Store
	bm    *BrowserManager
	flow  *FlowAutomation
	emit  EmitFunc

	mu            sync.Mutex
	queue         []int
	isRunning     bool
	currentSlot   int
	cancelCurrent context.CancelFunc
	stopRequested bool
}

func NewQueueManager(store *Store, bm *BrowserManager, flow *FlowAutomation, emit EmitFunc) *QueueManager {
	return &QueueManager{
		store: store,
		bm:    bm,
		flow:  flow,
		emit:  emit,
		queue: []int{},
	}
}

func (qm *QueueManager) GetStatus() QueueStatus {
	qm.mu.Lock()
	defer qm.mu.Unlock()
	pending := make([]int, len(qm.queue))
	copy(pending, qm.queue)
	return QueueStatus{
		IsRunning:    qm.isRunning,
		CurrentSlot:  qm.currentSlot,
		PendingSlots: pending,
	}
}

func (qm *QueueManager) broadcast() {
	qm.emit("queue", qm.GetStatus())
	qm.emit("cards", qm.store.GetCards())
	qm.emit("accounts", qm.store.GetAccounts())
}

func (qm *QueueManager) resolveAccount(card Card) (Account, error) {
	settings := qm.store.GetSettings()
	accounts := qm.store.GetAccounts()
	cost := card.CreditsCost
	if cost <= 0 {
		cost = 15
	}

	if settings.Mode == "demo" && len(accounts) == 0 {
		return Account{
			ID:        "demo-virtual",
			Name:      "Demo Account",
			Email:     "demo@flow.local",
			Credits:   999,
			Status:    "logged_in",
			IsVirtual: true,
		}, nil
	}

	if len(accounts) == 0 {
		return Account{}, fmt.Errorf(`Belum ada akun Flow! Tambah minimal 1 akun di sidebar kiri lalu klik "Login / Buka".`)
	}

	if card.AccountID != "" && card.AccountID != "auto" {
		pinned, ok := qm.store.GetAccountByID(card.AccountID)
		if !ok {
			return Account{}, fmt.Errorf("Akun untuk Kartu %d tidak ditemukan.", card.Slot)
		}
		return pinned, nil
	}

	active, ok := qm.store.GetActiveAccount()
	if !ok {
		active = accounts[0]
	}

	// Always auto-rotate when active account has fewer credits than needed
	if (active.CreditsSynced && active.Credits < cost) || (settings.AutoRotateAccount && active.Credits < cost) {
		var candidate *Account
		for i := range accounts {
			a := accounts[i]
			if a.ID == active.ID {
				continue
			}
			if a.CreditsSynced && a.Credits < cost {
				continue
			}
			if settings.Mode == "live" && a.Status != "logged_in" {
				continue
			}
			if a.Credits >= cost || !a.CreditsSynced {
				c := a
				candidate = &c
				break
			}
		}
		if candidate != nil {
			_, _ = qm.store.SetActiveAccount(candidate.ID)
			qm.emit("active_account", candidate.ID)
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[AUTO-SWITCH] Kredit "%s" habis (%d cr) → pindah otomatis ke "%s" (%d cr).`, active.Name, active.Credits, candidate.Name, candidate.Credits),
			})
			return *candidate, nil
		}
	}

	return active, nil
}

func (qm *QueueManager) containsSlotLocked(slot int) bool {
	if qm.currentSlot == slot {
		return true
	}
	for _, s := range qm.queue {
		if s == slot {
			return true
		}
	}
	return false
}

func (qm *QueueManager) EnqueueSingle(slot int) (QueueStatus, error) {
	card, ok := qm.store.GetCard(slot)
	if !ok {
		return QueueStatus{}, fmt.Errorf("Kartu %d tidak ditemukan", slot)
	}
	if card.ImagePath == "" && card.Prompt == "" {
		return QueueStatus{}, fmt.Errorf("Kartu %d masih kosong! Paste gambar atau isi prompt terlebih dahulu.", slot)
	}

	qm.mu.Lock()
	if qm.containsSlotLocked(slot) {
		qm.mu.Unlock()
		return qm.GetStatus(), nil
	}
	qm.queue = append(qm.queue, slot)
	shouldStart := !qm.isRunning
	if shouldStart {
		qm.isRunning = true
		qm.stopRequested = false
	}
	qm.mu.Unlock()

	_, _ = qm.store.UpdateCard(slot, func(c *Card) {
		c.Status = "queued"
		c.Progress = 0
		c.Error = ""
		c.StatusMessage = "Dalam antrean..."
	})
	qm.broadcast()

	if shouldStart {
		go qm.processLoop()
	}
	return qm.GetStatus(), nil
}

func (qm *QueueManager) EnqueueAllSequential() (QueueStatus, error) {
	// Ensure auto-download is active for Generate All so files download strictly in card order 1 -> 2 -> 3 -> 4 -> 5
	if !qm.store.GetSettings().AutoDownload {
		st := qm.store.UpdateSettings(func(s *Settings) { s.AutoDownload = true })
		qm.emit("settings", st)
	}

	cards := qm.store.GetCards()
	ready := []int{}
	for _, c := range cards {
		if (c.ImagePath != "" || c.Prompt != "") && c.Status != "running" {
			ready = append(ready, c.Slot)
		}
	}
	if len(ready) == 0 {
		return QueueStatus{}, fmt.Errorf("Belum ada kartu yang terisi gambar/prompt untuk di-generate.")
	}

	qm.mu.Lock()
	added := 0
	for _, slot := range ready {
		if qm.containsSlotLocked(slot) {
			continue
		}
		qm.queue = append(qm.queue, slot)
		added++
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "queued"
			c.Progress = 0
			c.Error = ""
			c.StatusMessage = "Menunggu giliran (Auto Queue)..."
		})
	}
	shouldStart := !qm.isRunning && len(qm.queue) > 0
	if shouldStart {
		qm.isRunning = true
		qm.stopRequested = false
	}
	qm.mu.Unlock()

	qm.emit("log", LogEntry{
		Level:   "info",
		Message: fmt.Sprintf("Auto Queue dimulai untuk %d kartu secara bergantian.", added),
	})
	qm.broadcast()

	if shouldStart {
		go qm.processLoop()
	}
	return qm.GetStatus(), nil
}

func (qm *QueueManager) StopQueue() QueueStatus {
	qm.mu.Lock()
	qm.stopRequested = true
	cancelled := append([]int{}, qm.queue...)
	qm.queue = []int{}
	cancel := qm.cancelCurrent
	qm.mu.Unlock()

	for _, slot := range cancelled {
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Antrean dihentikan"
		})
	}
	if cancel != nil {
		cancel()
	}
	qm.emit("log", LogEntry{Level: "warn", Message: "Queue dihentikan oleh user."})
	qm.broadcast()
	return qm.GetStatus()
}

func (qm *QueueManager) CancelCard(slot int) QueueStatus {
	qm.mu.Lock()
	if qm.currentSlot == slot && qm.cancelCurrent != nil {
		cancel := qm.cancelCurrent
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
		_, _ = qm.store.UpdateCard(slot, func(c *Card) {
			c.Status = "idle"
			c.Progress = 0
			c.StatusMessage = "Dibatalkan"
		})
		qm.broadcast()
	}
	return qm.GetStatus()
}

func (qm *QueueManager) processLoop() {
	for {
		qm.mu.Lock()
		if qm.stopRequested || len(qm.queue) == 0 {
			qm.isRunning = false
			qm.currentSlot = 0
			qm.stopRequested = false
			qm.cancelCurrent = nil
			qm.mu.Unlock()
			qm.broadcast()
			return
		}
		slot := qm.queue[0]
		qm.queue = qm.queue[1:]
		qm.currentSlot = slot
		ctx, cancel := context.WithCancel(context.Background())
		qm.cancelCurrent = cancel
		qm.mu.Unlock()

		card, ok := qm.store.GetCard(slot)
		if !ok {
			cancel()
			continue
		}
		settings := qm.store.GetSettings()

		var res GenerationResult
		var acc Account
		var err error
		triedAccounts := map[string]bool{}

		for attempt := 0; attempt < 10; attempt++ {
			acc, err = qm.resolveAccount(card)
			if err != nil {
				break
			}
			if triedAccounts[acc.ID] {
				err = fmt.Errorf("Semua akun yang login kreditnya sudah habis.")
				break
			}
			triedAccounts[acc.ID] = true

			_, _ = qm.store.UpdateCard(slot, func(c *Card) {
				c.Status = "running"
				c.Progress = 5
				c.Error = ""
				c.StartedAt = time.Now().Format(time.RFC3339)
				c.CompletedAt = ""
				c.UsedAccountName = acc.Name
				c.StatusMessage = fmt.Sprintf(`Mulai generate dengan akun "%s"...`, acc.Name)
			})
			qm.broadcast()

			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf(`[Kartu %d] Mulai generate (%s • %ds • est. %d cr) via "%s" [%s]`, slot, card.Model, card.Duration, card.CreditsCost, acc.Name, settings.Mode),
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

			if settings.Mode == "demo" {
				res, err = qm.flow.RunDemoGeneration(ctx, card, acc, onProgress)
			} else {
				res, err = qm.flow.RunLiveGeneration(ctx, card, acc, onProgress)
			}

			// If this account ran out of credits mid-flight, automatically switch to the next logged-in account & retry THIS card!
			if err != nil && errors.Is(err, ErrInsufficientCredits) {
				qm.emit("log", LogEntry{
					Level:   "warn",
					Message: fmt.Sprintf(`[AUTO-SWITCH] "%s" kehabisan kredit di Flow — mencari akun berikutnya untuk Kartu #%d...`, acc.Name, slot),
				})
				continue
			}
			break
		}
		cancel()

		if err != nil {
			qm.markCardError(slot, err.Error())
		} else {
			// Always auto-download sequentially in card order (1 -> 2 -> 3 -> 4 -> 5)
			// so files are saved in downloads/ immediately as 01 ..., 02 ..., 03 ...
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

			if !acc.IsVirtual {
				cost := card.CreditsCost
				if cost <= 0 {
					cost = 15
				}
				// First deduct locally for instant UI feedback, then pull the exact live credit balance from Google Flow!
				updatedAcc, _ := qm.store.UpdateAccount(acc.ID, func(a *Account) {
					if a.Credits >= cost {
						a.Credits -= cost
					} else {
						a.Credits = 0
					}
				})
				if settings.Mode == "live" && qm.bm != nil {
					if liveCredits, okLive := qm.bm.RefreshAccountCreditsLive(acc.ID); okLive {
						updatedAcc.Credits = liveCredits
						updatedAcc.CreditsSynced = true
					}
				}
				// Keep Flow browser alive while credits remain;
				// automatically close the account's Flow browser once credits are depleted!
				if settings.Mode == "live" && qm.bm != nil && updatedAcc.CreditsSynced && updatedAcc.Credits < cost {
					qm.emit("log", LogEntry{
						Level:   "info",
						Message: fmt.Sprintf(`Kredit "%s" habis (sisa %d kredit) — browser Flow otomatis ditutup.`, updatedAcc.Name, updatedAcc.Credits),
					})
					qm.bm.CloseChromeOnly(acc.ID)
				}
			}

			statusMsg := "Selesai — klik Download untuk simpan ke folder"
			if downloaded {
				statusMsg = fmt.Sprintf("Selesai & tersimpan otomatis (%s)", res.FileName)
			}

			_, _ = qm.store.UpdateCard(slot, func(c *Card) {
				c.Status = "completed"
				c.Progress = 100
				c.StatusMessage = statusMsg
				c.VideoFileName = res.FileName
				c.VideoLocalPath = finalPath
				c.VideoURL = fmt.Sprintf("/media/videos/%d?t=%d", slot, time.Now().UnixMilli())
				c.Downloaded = downloaded
				c.CompletedAt = time.Now().Format(time.RFC3339)
				c.Error = ""
			})

			qm.store.AddHistory(HistoryEntry{
				Slot:        slot,
				Prompt:      card.Prompt,
				Model:       card.Model,
				Duration:    card.Duration,
				CreditsCost: card.CreditsCost,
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
			qm.broadcast()
		}

		// Delay before next card
		qm.mu.Lock()
		hasMore := len(qm.queue) > 0 && !qm.stopRequested
		nextSlot := 0
		if hasMore {
			nextSlot = qm.queue[0]
		}
		qm.mu.Unlock()

		if hasMore && settings.DelayBetweenCardsSec > 0 {
			qm.emit("log", LogEntry{
				Level:   "info",
				Message: fmt.Sprintf("Jeda %d detik sebelum lanjut ke Kartu %d...", settings.DelayBetweenCardsSec, nextSlot),
			})
			time.Sleep(time.Duration(settings.DelayBetweenCardsSec) * time.Second)
		}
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
