package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGeminiGeneratePromptAndRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if !strings.Contains(r.URL.Path, "gemini-3.5-flash-lite:generateContent") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("key") != "test-api-key" {
			t.Errorf("unexpected api key query: %s", r.URL.Query().Get("key"))
		}
		if n == 1 {
			// Simulate transient 429 rate limit on first call to verify automatic retry
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Rate limited"}}`))
			return
		}
		var req geminiRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request: %v", err)
		}
		if len(req.Contents) == 0 || len(req.Contents[0].Parts) < 2 || req.Contents[0].Parts[0].InlineData == nil {
			t.Errorf("expected inline image data in request parts")
		}
		if !strings.Contains(req.Contents[0].Parts[1].Text, "Hydrating Glow Serum") {
			t.Errorf("expected user product hint in Gemini prompt text, got: %q", req.Contents[0].Parts[1].Text)
		}
		if strings.Contains(strings.ToLower(req.Contents[0].Parts[1].Text), "mall inline badge") {
			t.Errorf("expected Shopee badge noise stripped from product hint, got: %q", req.Contents[0].Parts[1].Text)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"PRODUCT: Hydrating Glow Serum\nPROMPT: Slow vertical handheld push-in toward the skincare bottle in soft morning daylight, gentle subtle hand turn showing glossy label details."}]}}]}`))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "product.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, 0o644); err != nil {
		t.Fatal(err)
	}

	gc := NewGeminiClient()
	gc.baseURL = srv.URL

	st := Settings{
		GeminiAPIKey:   "test-api-key",
		GeminiModel:    "gemini-3.5-flash-lite",
		GeminiLanguage: "en",
		GeminiStyle:    "ugc",
	}

	prod, out, err := gc.GenerateProductAndPromptForImage(context.Background(), st, imgPath, 10, "9:16", "mall inline badge Hydrating Glow Serum 50ml")
	if err != nil {
		t.Fatalf("GenerateProductAndPromptForImage failed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 requests (1 retry after 429), got %d", hits.Load())
	}
	if prod != "Hydrating Glow Serum" {
		t.Fatalf("unexpected product name: %q", prod)
	}
	if strings.HasPrefix(out, `"`) || !strings.Contains(out, "skincare bottle") {
		t.Fatalf("unexpected cleaned prompt: %q", out)
	}
}

func TestGeminiIdentifyProductName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Electric Mosquito Swatter"}]}}]}`))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "paste_123.png")
	if err := os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4E, 0x47}, 0o644); err != nil {
		t.Fatal(err)
	}

	gc := NewGeminiClient()
	gc.baseURL = srv.URL
	name, err := gc.IdentifyProductNameFromImage(context.Background(), Settings{
		GeminiAPIKey: "test-key",
		GeminiModel:  "gemini-3.5-flash-lite",
	}, imgPath)
	if err != nil {
		t.Fatalf("IdentifyProductNameFromImage failed: %v", err)
	}
	if name != "Electric Mosquito Swatter" {
		t.Fatalf("got %q, want %q", name, "Electric Mosquito Swatter")
	}
}
