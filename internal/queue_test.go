package internal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeDummyTestImage(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSequentialQueueAndAutoRotate(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	cards := store.GetCards()
	if len(cards) != 10 {
		t.Fatalf("expected 10 cards, got %d", len(cards))
	}
	if cards[0].Model != "omniflash-1.2" ||
		cards[0].SourceMode != "Bahan" ||
		cards[0].AspectRatio != "9:16" ||
		cards[0].Duration != 10 ||
		cards[0].RenderResolution != "360p" ||
		cards[0].Resolution != "720p" ||
		!cards[0].DownloadUpscale ||
		cards[0].CreditsCost != 10 {
		t.Fatalf("unexpected default spec: %+v", cards[0])
	}

	store.AddAccount("Akun A", "a@example.com", 10, "")
	store.AddAccount("Akun B", "b@example.com", 150, "")

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.MasterPrompt = "Master prompt should NOT trigger empty cards 3, 4, 5"
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "Automatic_Soap_Dispenser.png")
	img2 := writeDummyTestImage(t, tmp, "Wooden Coat Rack.png")
	_, _ = store.UpdateCard(1, func(c *Card) {
		c.ImagePath = img1
		c.ImageName = "Automatic_Soap_Dispenser.png"
		c.ProductName = "Automatic Soap Dispenser"
		c.PromptOverride = "A 10-second vertical commercial shot that must NOT become the filename"
	})
	_, _ = store.UpdateCard(2, func(c *Card) {
		c.ImagePath = img2
		c.ImageName = "Wooden Coat Rack.png"
		c.PromptOverride = "Another long prompt that must NOT become the filename"
	})

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		st := qm.GetStatus()
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		if !st.IsRunning && c1.Status == "completed" && c2.Status == "completed" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	c1, _ := store.GetCard(1)
	c2, _ := store.GetCard(2)
	c3, _ := store.GetCard(3)
	if c1.Status != "completed" || c2.Status != "completed" {
		t.Fatalf("cards did not complete: c1=%s (%s) c2=%s (%s)", c1.Status, c1.Error, c2.Status, c2.Error)
	}
	// Verify empty cards (no image) were NOT queued even though MasterPrompt is set!
	if c3.Status != "idle" {
		t.Fatalf("expected card 3 (no image) to remain idle, got %q", c3.Status)
	}
	if c1.UsedAccountName != "b@example.com" || c2.UsedAccountName != "b@example.com" {
		t.Fatalf("expected highest-credit account (b@example.com, 150 cr) to be prioritized, got c1=%s c2=%s", c1.UsedAccountName, c2.UsedAccountName)
	}
	if c1.VideoFileName != "01. Automatic Soap Dispenser.mp4" {
		t.Fatalf("expected SS 1 ordered filename, got %q", c1.VideoFileName)
	}
	if c2.VideoFileName != "02. Wooden Coat Rack.mp4" {
		t.Fatalf("expected SS 1 ordered filename, got %q", c2.VideoFileName)
	}
	st1, err1 := os.Stat(c1.VideoLocalPath)
	if err1 != nil {
		t.Fatalf("card 1 output missing: %v", err1)
	}
	st2, err2 := os.Stat(c2.VideoLocalPath)
	if err2 != nil {
		t.Fatalf("card 2 output missing: %v", err2)
	}
	if !st1.ModTime().Before(st2.ModTime()) {
		t.Fatalf("expected card 1 modtime (%v) < card 2 modtime (%v)", st1.ModTime(), st2.ModTime())
	}
}

func TestParallelMultiAccountWorkersAndUniqueFilenames(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	store.AddAccount("Akun 1", "acc1@example.com", 100, "")
	store.AddAccount("Akun 2", "acc2@example.com", 100, "")
	store.AddAccount("Akun 3", "acc3@example.com", 100, "")

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.RenderMode = "auto"
		s.MaxParallel = 3
		s.MasterPrompt = "Same master prompt for pasted cards"
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	// All 3 pasted cards share the SAME MasterPrompt & paste_*.png naming -> filenames must NEVER collide!
	for slot := 1; slot <= 3; slot++ {
		img := writeDummyTestImage(t, tmp, "paste_img.png")
		_, _ = store.UpdateCard(slot, func(c *Card) {
			c.ImagePath = img
			c.ImageName = "paste_img.png"
		})
	}

	start := time.Now()
	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue parallel failed: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st := qm.GetStatus()
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		c3, _ := store.GetCard(3)
		if !st.IsRunning && c1.Status == "completed" && c2.Status == "completed" && c3.Status == "completed" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	elapsed := time.Since(start)
	if elapsed > 9*time.Second {
		t.Fatalf("expected parallel 3x execution to finish <9s, took %v", elapsed)
	}

	c1, _ := store.GetCard(1)
	c2, _ := store.GetCard(2)
	c3, _ := store.GetCard(3)
	if c1.Status != "completed" || c2.Status != "completed" || c3.Status != "completed" {
		t.Fatalf("parallel cards did not complete: c1=%s c2=%s c3=%s", c1.Status, c2.Status, c3.Status)
	}
	used := map[string]bool{
		c1.UsedAccountName: true,
		c2.UsedAccountName: true,
		c3.UsedAccountName: true,
	}
	if len(used) != 3 {
		t.Fatalf("expected 3 distinct accounts used in parallel, got %v", used)
	}
	paths := map[string]bool{
		c1.VideoLocalPath: true,
		c2.VideoLocalPath: true,
		c3.VideoLocalPath: true,
	}
	if len(paths) != 3 {
		t.Fatalf("parallel workers collided on output filename: %v", paths)
	}
	if c1.VideoFileName != "01. Flow_Video_1.mp4" || c2.VideoFileName != "02. Flow_Video_2.mp4" || c3.VideoFileName != "03. Flow_Video_3.mp4" {
		t.Fatalf("expected ordered non-prompt fallback filenames, got %q, %q, %q", c1.VideoFileName, c2.VideoFileName, c3.VideoFileName)
	}
	st1, _ := os.Stat(c1.VideoLocalPath)
	st2, _ := os.Stat(c2.VideoLocalPath)
	st3, _ := os.Stat(c3.VideoLocalPath)
	if !(st1.ModTime().Before(st2.ModTime()) && st2.ModTime().Before(st3.ModTime())) {
		t.Fatalf("expected strictly ordered folder timestamps c1<c2<c3, got %v, %v, %v", st1.ModTime(), st2.ModTime(), st3.ModTime())
	}
}

func TestAlignPromptWithCardSettings(t *testing.T) {
	gotLand := alignPromptWithCardSettings("A 10-second vertical 9:16 commercial shot", Card{AspectRatio: "16:9", Duration: 8})
	if !strings.Contains(gotLand, "16:9") || !strings.Contains(gotLand, "8-second") || !strings.Contains(strings.ToLower(gotLand), "landscape") {
		t.Fatalf("unexpected landscape alignment: %q", gotLand)
	}
	gotPort := alignPromptWithCardSettings("A 8-second horizontal 16:9 widescreen shot", Card{AspectRatio: "9:16", Duration: 10})
	if !strings.Contains(gotPort, "9:16") || !strings.Contains(gotPort, "10-second") || !strings.Contains(strings.ToLower(gotPort), "portrait") {
		t.Fatalf("unexpected portrait alignment: %q", gotPort)
	}
	gotNo4K := alignPromptWithCardSettings("Vertical 9:16 cinematic product commercial, 10 seconds, ultra-sharp 4K, 8K UHD, 1080p lighting", Card{AspectRatio: "9:16", Duration: 10})
	low := strings.ToLower(gotNo4K)
	if strings.Contains(low, "4k") || strings.Contains(low, "8k") || strings.Contains(low, "uhd") || strings.Contains(low, "1080p") {
		t.Fatalf("expected conflicting resolution tokens stripped so Flow Agent doesn't stall asking for 720p, got %q", gotNo4K)
	}
	if !strings.Contains(low, "high-definition") {
		t.Fatalf("expected clean high-definition replacement, got %q", gotNo4K)
	}
}

func TestProVsNonProCreditRouting(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	// Non-Pro account with only 20 credits: NOT enough for Omni 1.2 720p (needs 30 cr!)
	freeLow := store.AddAccount("Free Low", "freelow@example.com", 20, "")
	_, _ = store.UpdateAccount(freeLow.ID, func(a *Account) { a.PlanTier = "free"; a.CreditsSynced = true })

	// Non-Pro account with 60 credits: enough for fallback 720p Native (30 cr)
	freeHigh := store.AddAccount("Free High", "freehigh@example.com", 60, "")
	_, _ = store.UpdateAccount(freeHigh.ID, func(a *Account) { a.PlanTier = "free"; a.CreditsSynced = true })

	// Pro account with 10 credits: SHOULD BE PRIORITIZED FIRST (only needs 10 cr: 360p 10 cr + 720p upscale 0 cr!)
	proAcc := store.AddAccount("Pro Acc", "pro@example.com", 10, "")
	_, _ = store.UpdateAccount(proAcc.ID, func(a *Account) { a.PlanTier = "pro"; a.CreditsSynced = true })

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "p1.png")
	img2 := writeDummyTestImage(t, tmp, "p2.png")
	_, _ = store.UpdateCard(1, func(c *Card) { c.ImagePath = img1; c.ImageName = "p1.png"; c.PromptOverride = "Pro Clip" })
	_, _ = store.UpdateCard(2, func(c *Card) { c.ImagePath = img2; c.ImageName = "p2.png"; c.PromptOverride = "Non-Pro Fallback Clip" })

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		st := qm.GetStatus()
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		if !st.IsRunning && c1.Status == "completed" && c2.Status == "completed" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	c1, _ := store.GetCard(1)
	c2, _ := store.GetCard(2)
	// Card 1 must prioritize Pro account (10 cr), leaving 0 cr; Card 2 must skip freelow (20 < 30) and use freehigh (30 cr)!
	if c1.UsedAccountName != "pro@example.com" {
		t.Fatalf("expected card 1 to prioritize Pro account, got %s", c1.UsedAccountName)
	}
	if c2.UsedAccountName != "freehigh@example.com" {
		t.Fatalf("expected card 2 to skip low Non-Pro (20 cr) and fall back to freehigh (60 cr), got %s", c2.UsedAccountName)
	}
	pAfter, _ := store.GetAccountByID(proAcc.ID)
	fAfter, _ := store.GetAccountByID(freeHigh.ID)
	if pAfter.Credits != 0 {
		t.Fatalf("expected Pro account to spend 10 cr (10 -> 0), got %d", pAfter.Credits)
	}
	if fAfter.Credits != 30 {
		t.Fatalf("expected Non-Pro account to spend 30 cr (60 -> 30), got %d", fAfter.Credits)
	}
}

func TestNormalizeCreditResetInfo(t *testing.T) {
	cases := map[string]string{
		"Direset pada 27 Des pukul 14.35":   "Resets on 27 Dec at 14:35",
		"Direset pada 7 Jan pukul 09.05":    "Resets on 7 Jan at 09:05",
		"Direset pada 18 Des pukul 16:40":   "Resets on 18 Dec at 16:40",
		"Resets on 19 Dec at 15:35":         "Resets on 19 Dec at 15:35",
		"Resets on Dec 9 at 9:16 PM":        "Resets on 9 Dec at 21:16",
		"Direset pada 1 Jan":                "Resets on 1 Jan",
	}
	for in, want := range cases {
		if got := NormalizeCreditResetInfo(in); got != want {
			t.Errorf("NormalizeCreditResetInfo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReserveFlowNativeFilenameStyle(t *testing.T) {
	tmp := t.TempDir()
	name, _, rel := ReserveOutputFilenameWithNative(tmp, Card{Slot: 1, OutputSeq: 1}, "Owala_water_bottle_advertisement_f9dbf7df.mp4")
	rel()
	want := "01. Owala_water_bottle_advertisement_f9dbf7df.mp4"
	if name != want {
		t.Fatalf("got %q, want %q", name, want)
	}

	name2, _, rel2 := ReserveOutputFilenameWithNative(tmp, Card{Slot: 4, OutputSeq: 10}, "Skincare_product_promotional_video_014c7018.mp4")
	rel2()
	want2 := "10. Skincare_product_promotional_video_014c7018.mp4"
	if name2 != want2 {
		t.Fatalf("got %q, want %q", name2, want2)
	}
}

func TestInjectProductIntoPrompt(t *testing.T) {
	base := "A 10-second vertical 9:16 promotional commercial video featuring the exact product from the reference image."
	dirtyProd := "mall inline badge 【3-day Delivery】 [SG Stock] 6-Layer Muslin Cotton Blanket"
	cleanProd := CleanProductTitleForPrompt(dirtyProd)
	if cleanProd != "6-Layer Muslin Cotton Blanket" {
		t.Fatalf("expected Shopee junk stripped, got %q", cleanProd)
	}
	got := InjectProductIntoPrompt(base, dirtyProd)
	if !strings.Contains(got, "Subject Lock:") || !strings.Contains(got, cleanProd) || strings.Contains(strings.ToLower(got), "mall inline badge") {
		t.Fatalf("expected clean Subject Lock with product name, got %q", got)
	}
	if !strings.Contains(got, "promotional commercial video") {
		t.Fatalf("expected MasterPrompt preserved intact, got %q", got)
	}
	// Running again must NOT duplicate Subject Lock
	if again := InjectProductIntoPrompt(got, dirtyProd); again != got {
		t.Fatalf("expected no duplicate injection, got %q", again)
	}
	// Placeholder support keeps user's MasterPrompt structure intact
	ph := InjectProductIntoPrompt("Showcase {produk} in daylight", dirtyProd)
	if !strings.Contains(ph, "Subject Lock:") || !strings.Contains(ph, "Showcase "+cleanProd+" in daylight") {
		t.Fatalf("placeholder mismatch: %q", ph)
	}
}

func TestRetryFailedCardReusesSequenceNumber(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	// Simulate downloads/ already having 21, 22, 23, and 25 (because card 4 = #24 failed!)
	dlDir := store.GetSettings().DownloadDir
	for _, f := range []string{"21. Alpha.mp4", "22. Beta.mp4", "23. Gamma.mp4", "25. Epsilon.mp4"} {
		if err := os.WriteFile(filepath.Join(dlDir, f), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	store.AddAccount("Pro Acc", "pro@example.com", 100, "")
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.DelayBetweenCardsSec = 0
	})

	img4 := writeDummyTestImage(t, tmp, "Dr_ville_Shampoo.png")
	_, _ = store.UpdateCard(4, func(c *Card) {
		c.ImagePath = img4
		c.ImageName = "Dr_ville_Shampoo.png"
		c.ProductName = "Dr.ville Shampoo"
	})

	// Simulate previous failure on card 4 at sequence #24
	qm.mu.Lock()
	qm.failedSeq[4] = 24
	qm.mu.Unlock()

	if _, err := qm.EnqueueSingle(4); err != nil {
		t.Fatalf("retry card 4 failed: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		c4, _ := store.GetCard(4)
		if !qm.GetStatus().IsRunning && c4.Status == "completed" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	c4, _ := store.GetCard(4)
	if c4.VideoFileName != "24. Dr.ville Shampoo.mp4" {
		t.Fatalf("expected retry to reuse #24 instead of jumping to #26, got %q", c4.VideoFileName)
	}
}

func TestGenerateAllSkipsCompletedAndSavedCards(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	acc := store.AddAccount("Pro Acc", "pro@example.com", 100, "")
	_, _ = store.UpdateAccount(acc.ID, func(a *Account) { a.PlanTier = "pro"; a.CreditsSynced = true })
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.DelayBetweenCardsSec = 0
	})

	dlDir := store.GetSettings().DownloadDir
	existingFile := filepath.Join(dlDir, "01. Already Saved.mp4")
	if err := os.WriteFile(existingFile, []byte("saved-video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	img1 := writeDummyTestImage(t, tmp, "Already_Saved.png")
	img2 := writeDummyTestImage(t, tmp, "Failed_Product.png")

	// Card 1 is ALREADY completed & saved on disk
	_, _ = store.UpdateCard(1, func(c *Card) {
		c.ImagePath = img1
		c.ImageName = "Already_Saved.png"
		c.ProductName = "Already Saved"
		c.Status = "completed"
		c.Downloaded = true
		c.VideoFileName = "01. Already Saved.mp4"
		c.VideoLocalPath = existingFile
	})
	// Card 2 failed previously and needs resuming
	_, _ = store.UpdateCard(2, func(c *Card) {
		c.ImagePath = img2
		c.ImageName = "Failed_Product.png"
		c.ProductName = "Failed Product"
		c.Status = "error"
		c.Downloaded = false
	})

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		c2, _ := store.GetCard(2)
		if !qm.GetStatus().IsRunning && c2.Status == "completed" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Only Card 2 should have spent credits (100 - 10 = 90), Card 1 must be untouched!
	accAfter, _ := store.GetAccountByID(acc.ID)
	if accAfter.Credits != 90 {
		t.Fatalf("expected only 1 card resumed (100 -> 90 cr), got %d cr", accAfter.Credits)
	}
	c2, _ := store.GetCard(2)
	if c2.VideoFileName != "02. Failed Product.mp4" {
		t.Fatalf("expected card 2 to save as 02, got %q", c2.VideoFileName)
	}
	// Clicking Generate All again when all cards are saved should NOT re-run anything!
	if _, err := qm.EnqueueAllSequential(); err == nil {
		t.Fatalf("expected informative error when all cards are already saved")
	}
}

func TestHighestCreditsPrioritySkipLowAndAutoSwitchOnAnyError(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	// Add accounts in mixed order: low-credit account (must be skipped) + 3 Pro accounts with 200, 1020, 500 credits
	lowAcc := store.AddAccount("Low", "low@example.com", 4, "")
	medAcc := store.AddAccount("Med", "med@example.com", 200, "")
	topAcc := store.AddAccount("Top", "top@example.com", 1020, "")
	midAcc := store.AddAccount("Mid", "mid@example.com", 500, "")
	for _, id := range []string{lowAcc.ID, medAcc.ID, topAcc.ID, midAcc.ID} {
		_, _ = store.UpdateAccount(id, func(a *Account) {
			a.Status = "logged_in"
			a.PlanTier = "pro"
			a.CreditsSynced = true
		})
	}

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img := writeDummyTestImage(t, tmp, "TJean_Oven.png")
	_, _ = store.UpdateCard(1, func(c *Card) {
		c.ImagePath = img
		c.ImageName = "TJean_Oven.png"
		c.ProductName = "TJean Oven"
	})

	var attemptOrder []string
	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		attemptOrder = append(attemptOrder, acc.Name)
		switch acc.Name {
		case "top@example.com":
			return GenerationResult{}, fmt.Errorf("Google Flow error: Terjadi error. Coba lagi.")
		case "mid@example.com":
			return GenerationResult{}, fmt.Errorf("Upload gambar Kartu #1 ke Google Flow gagal/terlalu lama (>45 detik).")
		case "med@example.com":
			outName, outPath, _ := ReserveOutputFilename(store.GetSettings().DownloadDir, card)
			_ = os.WriteFile(outPath, []byte("fake-mp4-video-bytes"), 0o644)
			return GenerationResult{
				FileName:          outName,
				LocalPath:         outPath,
				ActualCreditsCost: 10,
			}, nil
		default:
			return GenerationResult{}, fmt.Errorf("unexpected account picked: %s", acc.Name)
		}
	}

	if _, err := qm.EnqueueSingle(1); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		if !qm.GetStatus().IsRunning && c1.Status == "completed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	c1, _ := store.GetCard(1)
	if c1.Status != "completed" {
		t.Fatalf("expected card 1 to auto-switch and complete, got status=%q err=%q attempts=%v", c1.Status, c1.Error, attemptOrder)
	}
	wantOrder := "top@example.com -> mid@example.com -> med@example.com"
	gotOrder := strings.Join(attemptOrder, " -> ")
	if gotOrder != wantOrder {
		t.Fatalf("expected highest-credit switch order %q (skipping low@example.com), got %q", wantOrder, gotOrder)
	}
	if c1.UsedAccountName != "med@example.com" {
		t.Fatalf("expected final used account med@example.com, got %q", c1.UsedAccountName)
	}
}

func TestCreditErrorDetectionAndBatchAccountSkip(t *testing.T) {
	for _, sample := range []string{
		"You can upgrade or get more credits to continue.",
		"Sorry, you don't have enough credits for this generation.",
		"Kredit Anda tidak cukup untuk membuat video ini.",
		"Upgrade untuk melanjutkan.",
	} {
		if !isCreditErrorText(sample) {
			t.Fatalf("expected isCreditErrorText(%q) == true", sample)
		}
	}
	if isCreditErrorText("Would you like to generate it at 720p instead?") {
		t.Fatalf("expected normal confirmation question NOT to match credit error")
	}
	for _, warnBanner := range []string{
		"Kredit Google Flow Anda hampir habis. Kredit Anda akan direset setiap bulan. Anda dapat melakukan isi ulang untuk menambah kredit sekarang. Tambah poin AI",
		"Your Google Flow credits are running low. Your credits reset every month. You can top up to get more credits now.",
	} {
		if isCreditErrorText(warnBanner) {
			t.Fatalf("expected dismissible low-credit warning banner NOT to be treated as out-of-credits error: %q", warnBanner)
		}
	}

	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	staleHigh := store.AddAccount("Stale High", "stale@example.com", 1000, "")
	goodAcc := store.AddAccount("Good Acc", "good@example.com", 500, "")
	for _, id := range []string{staleHigh.ID, goodAcc.ID} {
		_, _ = store.UpdateAccount(id, func(a *Account) {
			a.Status = "logged_in"
			a.PlanTier = "pro"
			a.CreditsSynced = true
		})
	}
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "Shoe.png")
	img2 := writeDummyTestImage(t, tmp, "Mat.png")
	_, _ = store.UpdateCard(1, func(c *Card) { c.ImagePath = img1; c.ProductName = "Shoe" })
	_, _ = store.UpdateCard(2, func(c *Card) { c.ImagePath = img2; c.ProductName = "Mat" })

	staleHits := 0
	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		if acc.Name == "stale@example.com" {
			staleHits++
			return GenerationResult{}, fmt.Errorf("%w: You can upgrade or get more credits to continue.", ErrInsufficientCredits)
		}
		outName, outPath, _ := ReserveOutputFilename(store.GetSettings().DownloadDir, card)
		_ = os.WriteFile(outPath, []byte("fake-mp4"), 0o644)
		return GenerationResult{FileName: outName, LocalPath: outPath, ActualCreditsCost: 10}, nil
	}

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		if !qm.GetStatus().IsRunning && c1.Status == "completed" && c2.Status == "completed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if staleHits != 1 {
		t.Fatalf("expected stale@example.com tried ONCE then globally skipped by Card 2, got %d hits", staleHits)
	}
	c1, _ := store.GetCard(1)
	c2, _ := store.GetCard(2)
	if c1.Status != "completed" || c2.Status != "completed" {
		t.Fatalf("expected both cards completed, got c1=%s c2=%s", c1.Status, c2.Status)
	}
	if c1.UsedAccountName != "good@example.com" || c2.UsedAccountName != "good@example.com" {
		t.Fatalf("expected both cards to use good@example.com, got c1=%s c2=%s", c1.UsedAccountName, c2.UsedAccountName)
	}
}

func TestResumePendingFlowProjectNeverDoubleSpends(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	accA := store.AddAccount("Acc A", "acca@example.com", 50, "")
	accB := store.AddAccount("Acc B", "accb@example.com", 1000, "")
	for _, id := range []string{accA.ID, accB.ID} {
		_, _ = store.UpdateAccount(id, func(a *Account) {
			a.Status = "logged_in"
			a.PlanTier = "pro"
			a.CreditsSynced = true
		})
	}
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "Sport_Shorts.png")
	_, _ = store.UpdateCard(1, func(c *Card) {
		c.ImagePath = img1
		c.ProductName = "Sport Shorts"
		c.FlowProjectURL = "https://flow.google.com/project/existing-render-123"
		c.FlowProjectAccID = accA.ID
	})

	var usedAccounts []string
	callNum := 0
	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		callNum++
		usedAccounts = append(usedAccounts, acc.Name)
		if callNum == 1 {
			// Simulate download stall after video already rendered -> MUST NOT switch to accB!
			return GenerationResult{}, fmt.Errorf("%w: download macet sementara", ErrResumePendingVideo)
		}
		outName, outPath, _ := ReserveOutputFilename(store.GetSettings().DownloadDir, card)
		_ = os.WriteFile(outPath, []byte("resumed-mp4"), 0o644)
		return GenerationResult{FileName: outName, LocalPath: outPath, ActualCreditsCost: 0}, nil
	}

	// Run 1: must pick accA (owner of existing FlowProjectURL) and stop cleanly without switching to accB!
	if _, err := qm.EnqueueSingle(1); err != nil {
		t.Fatalf("run 1 enqueue failed: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		if !qm.GetStatus().IsRunning && c1.Status == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(usedAccounts) != 1 || usedAccounts[0] != "acca@example.com" {
		t.Fatalf("expected ONLY acca@example.com tried on ErrResumePendingVideo (no double-spend switch to accB!), got %v", usedAccounts)
	}
	c1Mid, _ := store.GetCard(1)
	if c1Mid.FlowProjectURL != "https://flow.google.com/project/existing-render-123" {
		t.Fatalf("expected FlowProjectURL preserved for resume, got %q", c1Mid.FlowProjectURL)
	}

	// Run 2: user clicks Generate again -> must STILL pick accA to resume download & then clear FlowProjectURL!
	if _, err := qm.EnqueueSingle(1); err != nil {
		t.Fatalf("run 2 enqueue failed: %v", err)
	}
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		if !qm.GetStatus().IsRunning && c1.Status == "completed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(usedAccounts) != 2 || usedAccounts[1] != "acca@example.com" {
		t.Fatalf("expected resume run to pick acca@example.com, got %v", usedAccounts)
	}
	c1End, _ := store.GetCard(1)
	if c1End.Status != "completed" || c1End.FlowProjectURL != "" || c1End.FlowProjectAccID != "" {
		t.Fatalf("expected completed card with cleared resume pointers, got status=%q url=%q acc=%q", c1End.Status, c1End.FlowProjectURL, c1End.FlowProjectAccID)
	}
}

func TestGlitchyAccountDeprioritizedForOtherCards(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	glitchy := store.AddAccount("Glitchy", "tatang@example.com", 1000, "")
	healthy := store.AddAccount("Healthy", "tarmiyatun@example.com", 500, "")
	for _, id := range []string{glitchy.ID, healthy.ID} {
		_, _ = store.UpdateAccount(id, func(a *Account) {
			a.Status = "logged_in"
			a.PlanTier = "pro"
			a.CreditsSynced = true
		})
	}
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "P1.png")
	img2 := writeDummyTestImage(t, tmp, "P2.png")
	_, _ = store.UpdateCard(1, func(c *Card) { c.ImagePath = img1; c.ProductName = "P1" })
	_, _ = store.UpdateCard(2, func(c *Card) { c.ImagePath = img2; c.ProductName = "P2" })

	glitchyHits := 0
	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		if acc.Name == "tatang@example.com" {
			glitchyHits++
			return GenerationResult{}, fmt.Errorf("Google Flow error: Terjadi error. Coba lagi.")
		}
		outName, outPath, _ := ReserveOutputFilename(store.GetSettings().DownloadDir, card)
		_ = os.WriteFile(outPath, []byte("ok-mp4"), 0o644)
		return GenerationResult{FileName: outName, LocalPath: outPath, ActualCreditsCost: 10}, nil
	}

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		if !qm.GetStatus().IsRunning && c1.Status == "completed" && c2.Status == "completed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if glitchyHits != 1 {
		t.Fatalf("expected glitchy account tried ONCE on Card 1 then deprioritized for Card 2, got %d hits", glitchyHits)
	}
}

func TestModeAAccountPrioritizedOverModeB(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	modeBHigh := store.AddAccount("Mode B High", "modeb@example.com", 900, "")
	modeAMed := store.AddAccount("Mode A Med", "modea@example.com", 10, "")
	_, _ = store.UpdateAccount(modeBHigh.ID, func(a *Account) {
		a.Status = "logged_in"
		a.PlanTier = "pro"
		a.UIMode = "mode_b"
		a.CreditsSynced = true
	})
	_, _ = store.UpdateAccount(modeAMed.ID, func(a *Account) {
		a.Status = "logged_in"
		a.PlanTier = "pro"
		a.UIMode = "mode_a"
		a.CreditsSynced = true
	})

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img1 := writeDummyTestImage(t, tmp, "A1.png")
	img2 := writeDummyTestImage(t, tmp, "A2.png")
	_, _ = store.UpdateCard(1, func(c *Card) { c.ImagePath = img1; c.ProductName = "A1" })
	_, _ = store.UpdateCard(2, func(c *Card) { c.ImagePath = img2; c.ProductName = "A2" })

	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		outName, outPath, _ := ReserveOutputFilename(store.GetSettings().DownloadDir, card)
		_ = os.WriteFile(outPath, []byte("ok-mp4"), 0o644)
		return GenerationResult{FileName: outName, LocalPath: outPath, ActualCreditsCost: 10}, nil
	}

	if _, err := qm.EnqueueAllSequential(); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		c2, _ := store.GetCard(2)
		if !qm.GetStatus().IsRunning && c1.Status == "completed" && c2.Status == "completed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	c1, _ := store.GetCard(1)
	c2, _ := store.GetCard(2)
	if c1.UsedAccountName != "modea@example.com" {
		t.Fatalf("expected Card 1 to prioritize stable Mode A account first, got %q", c1.UsedAccountName)
	}
	if c2.UsedAccountName != "modeb@example.com" {
		t.Fatalf("expected Card 2 to fall back to Mode B after Mode A spent its 10 cr, got %q", c2.UsedAccountName)
	}
}

func TestContentPolicyStopsImmediatelyWithoutSwitchingAccounts(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	for _, email := range []string{"acc1@example.com", "acc2@example.com", "acc3@example.com"} {
		a := store.AddAccount(email, email, 100, "")
		_, _ = store.UpdateAccount(a.ID, func(ac *Account) {
			ac.Status = "logged_in"
			ac.PlanTier = "pro"
			ac.CreditsSynced = true
		})
	}
	store.UpdateSettings(func(s *Settings) {
		s.Mode = "live"
		s.RenderMode = "auto"
		s.MaxParallel = 1
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	img := writeDummyTestImage(t, tmp, "KidsToothpaste.png")
	_, _ = store.UpdateCard(1, func(c *Card) { c.ImagePath = img; c.ProductName = "Kids Toothpaste" })

	attempts := 0
	qm.runGenOverride = func(ctx context.Context, card Card, acc Account, onProgress func(int, string)) (GenerationResult, error) {
		attempts++
		return GenerationResult{}, fmt.Errorf("%w: Konten ini mungkin melanggar kebijakan kami", ErrContentPolicy)
	}

	if _, err := qm.EnqueueSingle(1); err != nil {
		t.Fatalf("enqueue failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := store.GetCard(1)
		if !qm.GetStatus().IsRunning && c1.Status == "error" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if attempts != 1 {
		t.Fatalf("expected ErrContentPolicy to stop on attempt 1 without burning other accounts, got %d attempts", attempts)
	}
}

func TestCleanAccountCachePreservesLoginCookies(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)

	acc := store.AddAccount("Clean Test", "clean@example.com", 50, "")
	cacheFile := filepath.Join(acc.ProfileDir, "Default", "Cache", "data_0")
	codeCacheFile := filepath.Join(acc.ProfileDir, "Default", "Code Cache", "js", "index")
	loginCookiesFile := filepath.Join(acc.ProfileDir, "Default", "Network", "Cookies")
	for _, p := range []string{cacheFile, codeCacheFile, loginCookiesFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 2048), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	freed, _, err := bm.CleanAccountCacheAndFlowCookies(acc.ID, false)
	if err != nil {
		t.Fatalf("CleanAccountCacheAndFlowCookies failed: %v", err)
	}
	if freed < 4096 {
		t.Fatalf("expected >= 4096 bytes freed, got %d", freed)
	}
	if _, err := os.Stat(cacheFile); !os.IsNotExist(err) {
		t.Fatalf("expected Cache to be deleted")
	}
	if _, err := os.Stat(loginCookiesFile); err != nil {
		t.Fatalf("expected main Google login Cookies file to remain untouched: %v", err)
	}
}
