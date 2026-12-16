package internal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	geminiAPIBase      = "https://generativelanguage.googleapis.com/v1beta/models"
	DefaultGeminiModel = "gemini-3.5-flash-lite"
)

type GeminiClient struct {
	httpClient *http.Client
	baseURL    string
}

func NewGeminiClient() *GeminiClient {
	return &GeminiClient{
		httpClient: &http.Client{Timeout: 45 * time.Second},
		baseURL:    geminiAPIBase,
	}
}

type geminiPart struct {
	Text       string            `json:"text,omitempty"`
	InlineData *geminiInlineData `json:"inline_data,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiGenConfig struct {
	Temperature     float64 `json:"temperature,omitempty"`
	MaxOutputTokens int     `json:"maxOutputTokens,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent   `json:"system_instruction,omitempty"`
	Contents          []geminiContent  `json:"contents"`
	GenerationConfig  *geminiGenConfig `json:"generationConfig,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error,omitempty"`
}

func detectImageMime(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return "image/png"
	}
}

func buildGeminiSystemInstruction(st Settings, duration int, aspectRatio string) string {
	if duration <= 0 {
		duration = 10
	}
	if aspectRatio == "" {
		aspectRatio = "9:16"
	}
	orientDesc := "vertical 9:16 portrait video"
	if aspectRatio == "16:9" {
		orientDesc = "horizontal 16:9 widescreen landscape video"
	}

	langDirective := "Write the final video prompt in natural, vivid English (optimal for Google Flow)."
	if strings.EqualFold(st.GeminiLanguage, "id") {
		langDirective = "Tulis prompt video final dalam Bahasa Indonesia yang jelas, natural, dan sinematik."
	}

	var styleDirective string
	switch strings.ToLower(strings.TrimSpace(st.GeminiStyle)) {
	case "cinematic":
		styleDirective = "Style: High-end cinematic product commercial. Smooth slow-motion camera orbit or push-in, controlled studio rim lighting, subtle specular highlights, crisp product focus."
	case "minimalist":
		styleDirective = "Style: Clean minimalist studio showcase. Gentle tripod dolly or slow pan, soft diffused daylight, calm uncluttered background, faithful product proportions and texture."
	case "custom":
		styleDirective = "Style: Follow the custom user direction strictly while keeping realistic physical motion."
	default: // "ugc"
		styleDirective = "Style: Authentic UGC affiliate / TikTok product showcase. Natural handheld camera feel, realistic daylight, natural subtle movement showing the product clearly from flattering angles."
	}

	customExtra := ""
	if extra := strings.TrimSpace(st.GeminiCustomPrompt); extra != "" {
		customExtra = "\nAdditional user direction: " + extra
	}

	return fmt.Sprintf(`You are an expert Image-to-Video prompt director for Google Flow (%s, %d seconds).
Analyze the uploaded product image carefully and return TWO lines:
1) PRODUCT: a clean, short product name (2 to 5 words, e.g. "Automatic Soap Dispenser" or "Wooden Coat Rack", no special filename characters).
2) PROMPT: ONE concise, production-ready motion prompt that brings this exact image to life.

Rules:
- Format MUST match %s and %d seconds duration.
- %s
- %s
- Preserve the exact product appearance, colors, packaging, and details visible in the image.
- Describe concrete camera movement, subtle realistic subject/product motion, lighting, and atmosphere suitable for a %d-second clip.
- If a confirmed product name/title is provided by the user, combine BOTH that exact product identity AND the uploaded image so the action, grip/usage, and environment authentically demonstrate how this specific product is used (never guess a wrong category or unrelated object).
- NEVER write resolution labels like "4K", "8K", "UHD", "2160p", or "1080p" (use descriptive visual clarity like "crisp detail" instead).
- NEVER add on-screen text, captions, watermarks, logos, or abrupt scene cuts.
- Output ONLY these two lines with no markdown, no code fences, and no extra commentary:
PRODUCT: <short product name>
PROMPT: <45 to 85 word single-paragraph motion prompt>%s`,
		orientDesc, duration, orientDesc, duration, langDirective, styleDirective, duration, customExtra)
}

func cleanGeminiPromptText(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"'`)
	return strings.TrimSpace(s)
}

func parseGeminiProductAndPrompt(raw string) (string, string) {
	cleaned := cleanGeminiPromptText(raw)
	lines := strings.Split(cleaned, "\n")
	var prod string
	var promptLines []string
	inPrompt := false

	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.HasPrefix(low, "product:") || strings.HasPrefix(low, "produk:") {
			idx := strings.Index(t, ":")
			prod = sanitizeVideoTitle(strings.Trim(strings.TrimSpace(t[idx+1:]), `"'*`))
			continue
		}
		if strings.HasPrefix(low, "prompt:") {
			idx := strings.Index(t, ":")
			rest := strings.Trim(strings.TrimSpace(t[idx+1:]), `"'*`)
			if rest != "" {
				promptLines = append(promptLines, rest)
			}
			inPrompt = true
			continue
		}
		if inPrompt || prod != "" {
			promptLines = append(promptLines, t)
		} else {
			promptLines = append(promptLines, t)
		}
	}

	promptText := strings.Trim(strings.Join(strings.Fields(strings.Join(promptLines, " ")), " "), `"'`)
	if promptText == "" {
		promptText = strings.Trim(strings.Join(strings.Fields(cleaned), " "), `"'`)
	}
	return prod, promptText
}

func (gc *GeminiClient) callAPI(ctx context.Context, apiKey, model string, reqBody geminiRequest) (string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", fmt.Errorf("Gemini API Key belum diisi. Buka Settings untuk memasukkan API Key.")
	}
	model = strings.TrimSpace(strings.TrimPrefix(model, "models/"))
	if model == "" {
		model = DefaultGeminiModel
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/%s:generateContent?key=%s", strings.TrimRight(gc.baseURL, "/"), model, apiKey)

	var lastErr error
	backoffs := []time.Duration{0, 1500 * time.Millisecond, 3500 * time.Millisecond}
	for attempt, wait := range backoffs {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(wait):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := gc.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("gagal terhubung ke Gemini API: %w", err)
			continue
		}
		body, errRead := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if errRead != nil {
			lastErr = errRead
			continue
		}

		var parsed geminiResponse
		_ = json.Unmarshal(body, &parsed)

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			msg := fmt.Sprintf("Gemini API limit/sibuk (HTTP %d)", resp.StatusCode)
			if parsed.Error != nil && parsed.Error.Message != "" {
				msg = parsed.Error.Message
			}
			lastErr = fmt.Errorf("%s", msg)
			if attempt < len(backoffs)-1 {
				continue
			}
			return "", lastErr
		}

		if resp.StatusCode == http.StatusNotFound && model != DefaultGeminiModel {
			// Auto-fallback to the latest recommended model if a legacy model was retired by Google
			return gc.callAPI(ctx, apiKey, DefaultGeminiModel, reqBody)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if parsed.Error != nil && parsed.Error.Message != "" {
				return "", fmt.Errorf("Gemini API error (%d): %s", resp.StatusCode, parsed.Error.Message)
			}
			return "", fmt.Errorf("Gemini API error (HTTP %d)", resp.StatusCode)
		}

		var outParts []string
		for _, cand := range parsed.Candidates {
			for _, p := range cand.Content.Parts {
				if t := strings.TrimSpace(p.Text); t != "" {
					outParts = append(outParts, t)
				}
			}
			if len(outParts) > 0 {
				break
			}
		}
		finalText := cleanGeminiPromptText(strings.Join(outParts, " "))
		if finalText == "" {
			return "", fmt.Errorf("Gemini API tidak mengembalikan teks prompt.")
		}
		return finalText, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("gagal memanggil Gemini API")
}

func cleanProductHintForAI(raw string) string {
	return CleanProductTitleForPrompt(raw)
}

// GenerateProductAndPromptForImage reads BOTH the uploaded product image AND the optional user-entered
// product name/title (productHint) so Gemini Vision produces an accurate, non-hallucinated visual lock.
// When the user has a saved MasterPrompt ("Prompt Andalan"), Gemini keeps that MasterPrompt 100% intact
// and prepends a crisp, image-accurate Subject Lock describing the exact product appearance & usage!
func (gc *GeminiClient) GenerateProductAndPromptForImage(ctx context.Context, st Settings, imagePath string, duration int, aspectRatio string, productHint ...string) (string, string, error) {
	if strings.TrimSpace(imagePath) == "" {
		return "", "", fmt.Errorf("gambar belum diupload di kartu ini")
	}
	raw, err := os.ReadFile(imagePath)
	if err != nil {
		return "", "", fmt.Errorf("gagal membaca file gambar: %w", err)
	}
	if len(raw) == 0 {
		return "", "", fmt.Errorf("file gambar kosong")
	}

	hint := ""
	if len(productHint) > 0 {
		hint = cleanProductHintForAI(productHint[0])
	}

	masterPrompt := strings.TrimSpace(st.MasterPrompt)
	useHybridMaster := masterPrompt != ""

	sysPrompt := buildGeminiSystemInstruction(st, duration, aspectRatio)
	userText := "Identify the product name and generate the Image-to-Video motion prompt for this uploaded product image."
	if useHybridMaster {
		sysPrompt = `You are a visual product analyst for Google Flow Image-to-Video.
Inspect the uploaded product image (and the user's product title if provided) and return TWO lines:
1) PRODUCT: a clean, short product name (2 to 6 words, no promo/badge junk).
2) PROMPT: ONE concise 1-to-2 sentence visual Subject Lock (25 to 45 words) describing ONLY the exact physical appearance of the product in the image (exact shape, colors, packaging/bottle/material, visible label details) and how a person naturally holds or uses this exact product.

Rules:
- Preserve the EXACT product shown in the uploaded reference image — never invent a different item or category.
- NEVER write resolution labels ("4K", "8K", "UHD", "1080p") or on-screen text/logos.
- Output ONLY these two lines with no markdown or extra commentary:
PRODUCT: <short clean product name>
PROMPT: <concise 25-45 word visual appearance & authentic usage lock>`
		if hint != "" {
			userText = fmt.Sprintf("Confirmed product title: %q. Analyze BOTH this title AND the uploaded image to write the exact visual Subject Lock.", hint)
		} else {
			userText = "Analyze the uploaded product image and write the exact visual Subject Lock."
		}
	} else {
		if hint != "" {
			userText = fmt.Sprintf("Confirmed product name/title: %q. Analyze BOTH this confirmed product name AND the uploaded product image, then generate an accurate Image-to-Video motion prompt that demonstrates this exact product authentically.", hint)
		}
		if strings.EqualFold(st.GeminiLanguage, "id") {
			userText = "Identifikasi nama produk singkat dan buat prompt gerakan Image-to-Video untuk gambar produk yang diupload ini."
			if hint != "" {
				userText = fmt.Sprintf("Nama/judul produk dari user: %q. Analisis KEDUANYA (nama produk ini DAN gambar produk yang diupload), lalu buat prompt gerakan Image-to-Video yang akurat sesuai fungsi asli produk tersebut.", hint)
			}
		}
	}

	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{Text: sysPrompt}},
		},
		Contents: []geminiContent{
			{
				Role: "user",
				Parts: []geminiPart{
					{
						InlineData: &geminiInlineData{
							MimeType: detectImageMime(imagePath),
							Data:     base64.StdEncoding.EncodeToString(raw),
						},
					},
					{Text: userText},
				},
			},
		},
		GenerationConfig: &geminiGenConfig{
			Temperature:     0.5,
			MaxOutputTokens: 320,
		},
	}

	rawOut, err := gc.callAPI(ctx, st.GeminiAPIKey, st.GeminiModel, reqBody)
	if err != nil {
		return "", "", err
	}
	prod, visualLock := parseGeminiProductAndPrompt(rawOut)
	if useHybridMaster && visualLock != "" {
		cleanName := prod
		if cleanName == "" {
			cleanName = hint
		}
		baseWithProd := masterPrompt
		if cleanName != "" && reProductPlaceholder.MatchString(baseWithProd) {
			baseWithProd = reProductPlaceholder.ReplaceAllString(baseWithProd, cleanName)
		}
		if cleanName != "" {
			return prod, fmt.Sprintf("Subject Lock: The hero product in every frame MUST be the exact %q shown in the uploaded reference image. %s %s", cleanName, visualLock, baseWithProd), nil
		}
		return prod, fmt.Sprintf("Subject Lock: %s %s", visualLock, baseWithProd), nil
	}
	return prod, visualLock, nil
}

// GeneratePromptForImage reads a product image and asks Gemini Vision to generate a Flow-ready video prompt.
func (gc *GeminiClient) GeneratePromptForImage(ctx context.Context, st Settings, imagePath string, duration int, aspectRatio string) (string, error) {
	_, promptText, err := gc.GenerateProductAndPromptForImage(ctx, st, imagePath, duration, aspectRatio)
	return promptText, err
}

// IdentifyProductNameFromImage asks Gemini Vision for ONLY the short, specific product name visible in the image
// (e.g. "Electric Mosquito Swatter", "Laundry Detergent Capsules") so Manual-mode pasted images still get
// accurate product names in both the prompt and the saved .mp4 filename.
func (gc *GeminiClient) IdentifyProductNameFromImage(ctx context.Context, st Settings, imagePath string) (string, error) {
	if strings.TrimSpace(imagePath) == "" {
		return "", fmt.Errorf("gambar belum diupload di kartu ini")
	}
	raw, err := os.ReadFile(imagePath)
	if err != nil {
		return "", fmt.Errorf("gagal membaca file gambar: %w", err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("file gambar kosong")
	}

	reqBody := geminiRequest{
		SystemInstruction: &geminiContent{
			Parts: []geminiPart{{
				Text: `Look at the product image and reply with ONLY a clean, specific short product name (2 to 6 words, including brand if clearly visible, e.g. "COSRX Daily Sunscreen", "Electric Mosquito Swatter", "Laundry Detergent Capsules").
Rules:
- Never reply generic labels like "Product", "Commercial video", or "Item".
- Output ONLY the plain product name, no quotes, no punctuation, no markdown, no explanation.`,
			}},
		},
		Contents: []geminiContent{
			{
				Role: "user",
				Parts: []geminiPart{
					{
						InlineData: &geminiInlineData{
							MimeType: detectImageMime(imagePath),
							Data:     base64.StdEncoding.EncodeToString(raw),
						},
					},
					{Text: "Identify the exact short product name in this image."},
				},
			},
		},
		GenerationConfig: &geminiGenConfig{
			Temperature:     0.2,
			MaxOutputTokens: 32,
		},
	}

	rawOut, err := gc.callAPI(ctx, st.GeminiAPIKey, st.GeminiModel, reqBody)
	if err != nil {
		return "", err
	}
	name := sanitizeVideoTitle(strings.TrimPrefix(strings.TrimPrefix(rawOut, "PRODUCT:"), "Product:"))
	low := strings.ToLower(name)
	if name == "" || low == "product" || strings.Contains(low, "commercial video") {
		return "", nil
	}
	return name, nil
}

// TestKey sends a minimal text request to verify that the API key & model are valid and active.
func (gc *GeminiClient) TestKey(ctx context.Context, apiKey, model string) (string, error) {
	reqBody := geminiRequest{
		Contents: []geminiContent{
			{
				Role:  "user",
				Parts: []geminiPart{{Text: "Reply with only: OK"}},
			},
		},
		GenerationConfig: &geminiGenConfig{
			Temperature:     0,
			MaxOutputTokens: 16,
		},
	}
	reply, err := gc.callAPI(ctx, apiKey, model, reqBody)
	if err != nil {
		return "", err
	}
	if model == "" {
		model = DefaultGeminiModel
	}
	return fmt.Sprintf("API Key valid (%s merespons: %s)", model, reply), nil
}

// ListModels queries Gemini's /v1beta/models endpoint to fetch currently active generateContent models for this API key.
func (gc *GeminiClient) ListModels(ctx context.Context, apiKey string) ([]string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("Gemini API Key kosong")
	}
	url := fmt.Sprintf("%s?key=%s", strings.TrimRight(gc.baseURL, "/"), apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := gc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range parsed.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		low := strings.ToLower(id)
		if !strings.Contains(low, "gemini") || strings.Contains(low, "embedding") || strings.Contains(low, "tts") || strings.Contains(low, "image") || strings.Contains(low, "audio") {
			continue
		}
		supportsGen := false
		for _, meth := range m.SupportedGenerationMethods {
			if meth == "generateContent" {
				supportsGen = true
				break
			}
		}
		if supportsGen {
			out = append(out, id)
		}
	}
	return out, nil
}
