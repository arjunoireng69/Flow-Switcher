package internal

import (
	"os"
	"testing"
	"time"
)

func TestSequentialQueueAndAutoRotate(t *testing.T) {
	tmp := t.TempDir()
	store := NewStore(tmp, tmp+"/data")
	emit := func(event string, data any) {}
	bm := NewBrowserManager(store, emit)
	flow := NewFlowAutomation(store, bm, emit)
	qm := NewQueueManager(store, bm, flow, emit)

	cards := store.GetCards()
	if len(cards) != 5 {
		t.Fatalf("expected 5 cards, got %d", len(cards))
	}
	if cards[0].Model != "omniflash-1.2" || cards[0].Duration != 10 || cards[0].CreditsCost != 30 || cards[0].Resolution != "720p" {
		t.Fatalf("unexpected default spec: %+v", cards[0])
	}

	store.AddAccount("Akun A", "a@example.com", 30, "")
	store.AddAccount("Akun B", "b@example.com", 150, "")

	store.UpdateSettings(func(s *Settings) {
		s.Mode = "demo"
		s.AutoDownload = true
		s.AutoRotateAccount = true
		s.DelayBetweenCardsSec = 0
	})

	_, _ = store.UpdateCard(1, func(c *Card) { c.PromptOverride = "Sunrise drone shot" })
	_, _ = store.UpdateCard(2, func(c *Card) { c.PromptOverride = "Product orbit slow" })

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
	if c1.Status != "completed" || c2.Status != "completed" {
		t.Fatalf("cards did not complete: c1=%s (%s) c2=%s (%s)", c1.Status, c1.Error, c2.Status, c2.Error)
	}
	if c1.UsedAccountName != "a@example.com" || c2.UsedAccountName != "b@example.com" {
		t.Fatalf("auto-rotate / email-sync mismatch: c1=%s c2=%s", c1.UsedAccountName, c2.UsedAccountName)
	}
	if c1.VideoFileName != "Sunrise drone shot.mp4" {
		t.Fatalf("expected clean filename without 01 prefix, got %q", c1.VideoFileName)
	}
	if c2.VideoFileName != "Product orbit slow.mp4" {
		t.Fatalf("expected clean filename without 02 prefix, got %q", c2.VideoFileName)
	}
	if _, err := os.Stat(c1.VideoLocalPath); err != nil {
		t.Fatalf("card 1 output missing: %v", err)
	}
	if _, err := os.Stat(c2.VideoLocalPath); err != nil {
		t.Fatalf("card 2 output missing: %v", err)
	}
}
