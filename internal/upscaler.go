package internal

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	UpscaleModeOff        = "off"
	UpscaleModeFFmpeg720  = "ffmpeg_720"
	UpscaleModeFFmpeg1080 = "ffmpeg_1080"
	UpscaleModeAI1080     = "ai_1080"
)

type UpscalerStatus struct {
	FFmpegReady     bool   `json:"ffmpegReady"`
	FFmpegPath      string `json:"ffmpegPath"`
	RealESRGANReady bool   `json:"realEsrganReady"`
	RealESRGANPath  string `json:"realEsrganPath"`
	ToolsDir        string `json:"toolsDir"`
}

type VideoUpscaler struct {
	dataDir string
	emit    EmitFunc
}

func NewVideoUpscaler(dataDir string, emit EmitFunc) *VideoUpscaler {
	return &VideoUpscaler{
		dataDir: dataDir,
		emit:    emit,
	}
}

func (u *VideoUpscaler) toolsDir() string {
	return filepath.Join(u.dataDir, "tools")
}

func (u *VideoUpscaler) FindFFmpeg() string {
	candidates := []string{
		filepath.Join(u.toolsDir(), "ffmpeg.exe"),
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "tools", "ffmpeg.exe"),
			filepath.Join(exeDir, "ffmpeg.exe"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Size() > 100000 {
			return p
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}

func (u *VideoUpscaler) FindRealESRGAN() string {
	candidates := []string{
		filepath.Join(u.toolsDir(), "realesrgan", "realesrgan-ncnn-vulkan.exe"),
		filepath.Join(u.toolsDir(), "realesrgan-ncnn-vulkan.exe"),
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "tools", "realesrgan", "realesrgan-ncnn-vulkan.exe"),
			filepath.Join(exeDir, "realesrgan-ncnn-vulkan.exe"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Size() > 100000 {
			return p
		}
	}
	if p, err := exec.LookPath("realesrgan-ncnn-vulkan"); err == nil {
		return p
	}
	return ""
}

func (u *VideoUpscaler) Status() UpscalerStatus {
	ff := u.FindFFmpeg()
	re := u.FindRealESRGAN()
	return UpscalerStatus{
		FFmpegReady:     ff != "",
		FFmpegPath:      ff,
		RealESRGANReady: re != "",
		RealESRGANPath:  re,
		ToolsDir:        u.toolsDir(),
	}
}

func (u *VideoUpscaler) log(level, msg string) {
	if u.emit != nil {
		u.emit("log", LogEntry{Level: level, Message: msg})
	}
}

func runHiddenCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

func (u *VideoUpscaler) downloadToFile(ctx context.Context, urls []string, destPath, label string) error {
	client := &http.Client{Timeout: 8 * time.Minute}
	var lastErr error
	for _, rawURL := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "FlowStudio/2.0")
		u.log("info", fmt.Sprintf("[UPSCALE] Mengunduh %s...", label))
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("HTTP %d dari %s", resp.StatusCode, rawURL)
			_ = resp.Body.Close()
			continue
		}
		tmpPath := destPath + ".part"
		f, err := os.Create(tmpPath)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		buf := make([]byte, 128*1024)
		var written int64
		total := resp.ContentLength
		lastLog := time.Now()
		var copyErr error
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := f.Write(buf[:n]); werr != nil {
					copyErr = werr
					break
				}
				written += int64(n)
				if time.Since(lastLog) >= 3*time.Second {
					lastLog = time.Now()
					if total > 0 {
						pct := int((written * 100) / total)
						u.log("info", fmt.Sprintf("[UPSCALE] Mengunduh %s: %d%% (%.1f / %.1f MB)...", label, pct, float64(written)/1048576, float64(total)/1048576))
					} else {
						u.log("info", fmt.Sprintf("[UPSCALE] Mengunduh %s: %.1f MB...", label, float64(written)/1048576))
					}
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				copyErr = rerr
				break
			}
		}
		_ = f.Close()
		_ = resp.Body.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			lastErr = copyErr
			continue
		}
		_ = os.Remove(destPath)
		if err := os.Rename(tmpPath, destPath); err != nil {
			return err
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("gagal mengunduh %s", label)
}

// InstallFFmpeg downloads the official Windows portable ffmpeg.exe into <DataDir>/tools/ffmpeg.exe.
func (u *VideoUpscaler) InstallFFmpeg(ctx context.Context) (UpscalerStatus, error) {
	if err := os.MkdirAll(u.toolsDir(), 0o755); err != nil {
		return u.Status(), err
	}
	zipPath := filepath.Join(u.toolsDir(), "ffmpeg-essentials.zip")
	defer os.Remove(zipPath)

	urls := []string{
		"https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip",
		"https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-win64-gpl.zip",
	}
	if err := u.downloadToFile(ctx, urls, zipPath, "FFmpeg Windows (portable)"); err != nil {
		return u.Status(), fmt.Errorf("gagal download FFmpeg: %w", err)
	}

	u.log("info", "[UPSCALE] Mengekstrak ffmpeg.exe...")
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return u.Status(), fmt.Errorf("file zip FFmpeg rusak: %w", err)
	}
	defer zr.Close()

	extracted := false
	for _, f := range zr.File {
		base := strings.ToLower(filepath.Base(f.Name))
		if base != "ffmpeg.exe" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return u.Status(), err
		}
		dst := filepath.Join(u.toolsDir(), "ffmpeg.exe")
		out, err := os.Create(dst)
		if err != nil {
			_ = rc.Close()
			return u.Status(), err
		}
		_, copyErr := io.Copy(out, rc)
		_ = out.Close()
		_ = rc.Close()
		if copyErr != nil {
			return u.Status(), copyErr
		}
		extracted = true
		break
	}
	if !extracted {
		return u.Status(), fmt.Errorf("ffmpeg.exe tidak ditemukan di dalam arsip zip")
	}
	u.log("success", "[UPSCALE] FFmpeg berhasil terpasang! Siap dipakai untuk upscale 720p & 1080p.")
	return u.Status(), nil
}

// InstallRealESRGAN downloads the official Windows Vulkan Real-ESRGAN binary + AI models into <DataDir>/tools/realesrgan/.
func (u *VideoUpscaler) InstallRealESRGAN(ctx context.Context) (UpscalerStatus, error) {
	destDir := filepath.Join(u.toolsDir(), "realesrgan")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return u.Status(), err
	}
	zipPath := filepath.Join(u.toolsDir(), "realesrgan-windows.zip")
	defer os.Remove(zipPath)

	urls := []string{
		"https://github.com/xinntao/Real-ESRGAN/releases/download/v0.2.5.0/realesrgan-ncnn-vulkan-20220424-windows.zip",
	}
	if err := u.downloadToFile(ctx, urls, zipPath, "AI Real-ESRGAN (Vulkan GPU)"); err != nil {
		return u.Status(), fmt.Errorf("gagal download Real-ESRGAN: %w", err)
	}

	u.log("info", "[UPSCALE] Mengekstrak AI Real-ESRGAN + model neural network...")
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return u.Status(), fmt.Errorf("file zip Real-ESRGAN rusak: %w", err)
	}
	defer zr.Close()

	cleanBase := filepath.Clean(destDir) + string(os.PathSeparator)
	for _, f := range zr.File {
		rel := strings.TrimPrefix(filepath.Clean(f.Name), string(os.PathSeparator))
		if rel == "" || strings.HasPrefix(rel, "..") {
			continue
		}
		target := filepath.Join(destDir, rel)
		if !strings.HasPrefix(filepath.Clean(target), cleanBase) {
			continue
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return u.Status(), err
		}
		rc, err := f.Open()
		if err != nil {
			return u.Status(), err
		}
		out, err := os.Create(target)
		if err != nil {
			_ = rc.Close()
			return u.Status(), err
		}
		_, copyErr := io.Copy(out, rc)
		_ = out.Close()
		_ = rc.Close()
		if copyErr != nil {
			return u.Status(), copyErr
		}
	}
	if u.FindRealESRGAN() == "" {
		return u.Status(), fmt.Errorf("realesrgan-ncnn-vulkan.exe tidak ditemukan setelah ekstrak")
	}
	u.log("success", "[UPSCALE] AI Real-ESRGAN berhasil terpasang! Siap dipakai untuk 1080p AI Super-Res.")
	return u.Status(), nil
}

var reFFmpegFPS = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*fps`)

func detectVideoFPS(ctx context.Context, ffmpegPath, videoPath string) string {
	out, _ := runHiddenCmd(ctx, ffmpegPath, "-hide_banner", "-i", videoPath)
	if m := reFFmpegFPS.FindSubmatch(out); len(m) >= 2 {
		return string(m[1])
	}
	return "24"
}

func scaleFilterForMode(targetHeight int, aspectRatio string) string {
	// Portrait (9:16): targetHeight is 1280 (720p) or 1920 (1080p) -> scale=-2:1920 produces 1080x1920 cleanly!
	// Landscape (16:9): targetWidth is 1280 (720p) or 1920 (1080p) -> scale=1920:-2 produces 1920x1080 cleanly!
	if aspectRatio == "16:9" {
		return fmt.Sprintf("scale=%d:-2:flags=lanczos", targetHeight)
	}
	return fmt.Sprintf("scale=-2:%d:flags=lanczos", targetHeight)
}

// UpscaleVideoFile upscales videoPath in-place (preserving filename & timestamps) using FFmpeg or Hybrid AI Real-ESRGAN + FFmpeg.
func (u *VideoUpscaler) UpscaleVideoFile(ctx context.Context, videoPath, mode, aspectRatio string, onProgress ProgressFunc) error {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" || mode == UpscaleModeOff {
		return nil
	}
	if _, err := os.Stat(videoPath); err != nil {
		return fmt.Errorf("file video tidak ditemukan: %w", err)
	}

	ffmpegPath := u.FindFFmpeg()
	if ffmpegPath == "" {
		return fmt.Errorf(`FFmpeg belum terpasang. Klik "Install FFmpeg (1 Klik)" di Pengaturan Default Flow agar upscale lokal bisa berjalan.`)
	}

	if aspectRatio != "16:9" {
		aspectRatio = "9:16"
	}

	// Preserve original timestamps so folder sequence order (01, 02, 03...) never shifts!
	origInfo, _ := os.Stat(videoPath)
	origMod := time.Now()
	if origInfo != nil {
		origMod = origInfo.ModTime()
	}

	tmpOut := videoPath + ".upscaling.mp4"
	_ = os.Remove(tmpOut)
	defer os.Remove(tmpOut)

	usedAI := false
	if mode == UpscaleModeAI1080 {
		rePath := u.FindRealESRGAN()
		if rePath != "" {
			if onProgress != nil {
				onProgress(97, "AI Real-ESRGAN sedang meningkatkan detail frame ke 1080p...")
			}
			u.log("info", fmt.Sprintf("[UPSCALE-AI] Memproses AI Super-Resolution (Real-ESRGAN) untuk %s...", filepath.Base(videoPath)))
			if errAI := u.runRealESRGANPipeline(ctx, ffmpegPath, rePath, videoPath, tmpOut, aspectRatio); errAI == nil {
				usedAI = true
			} else {
				u.log("warn", fmt.Sprintf("[UPSCALE-AI] Real-ESRGAN gagal (%v) → otomatis fallback ke FFmpeg 1080p HD Cepat...", errAI))
			}
		} else {
			u.log("warn", `[UPSCALE-AI] Real-ESRGAN belum terpasang → otomatis fallback ke FFmpeg 1080p HD Cepat (klik "Install AI" di Pengaturan untuk aktifkan AI).`)
		}
	}

	if !usedAI {
		targetDim := 1920
		label := "1080p Full HD"
		unsharp := "unsharp=5:5:0.80:5:5:0.0"
		if mode == UpscaleModeFFmpeg720 {
			targetDim = 1280
			label = "720p HD"
			unsharp = "unsharp=5:5:0.65:5:5:0.0"
		}
		if onProgress != nil {
			onProgress(98, fmt.Sprintf("FFmpeg upscale lokal ke %s...", label))
		}
		u.log("info", fmt.Sprintf("[UPSCALE] Memoles video via FFmpeg ke %s (%s)...", label, filepath.Base(videoPath)))

		vf := fmt.Sprintf("hqdn3d=1.1:1.1:3.5:3.5,%s,%s,eq=contrast=1.03:saturation=1.04", scaleFilterForMode(targetDim, aspectRatio), unsharp)
		out, err := runHiddenCmd(ctx, ffmpegPath,
			"-y", "-hide_banner", "-loglevel", "error",
			"-i", videoPath,
			"-vf", vf,
			"-c:v", "libx264", "-preset", "fast", "-crf", "18",
			"-pix_fmt", "yuv420p", "-movflags", "+faststart",
			"-c:a", "copy",
			tmpOut,
		)
		if err != nil {
			return fmt.Errorf("FFmpeg upscale gagal: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}

	st, err := os.Stat(tmpOut)
	if err != nil || st.Size() < 10000 {
		return fmt.Errorf("hasil upscale kosong/rusak")
	}

	// Atomically swap into original path & restore ordered timestamp
	backup := videoPath + ".orig.tmp"
	_ = os.Remove(backup)
	if err := os.Rename(videoPath, backup); err != nil {
		return fmt.Errorf("gagal mengganti file video (mungkin sedang diputar): %w", err)
	}
	if err := os.Rename(tmpOut, videoPath); err != nil {
		_ = os.Rename(backup, videoPath)
		return fmt.Errorf("gagal menyimpan hasil upscale: %w", err)
	}
	_ = os.Remove(backup)
	SetFileOrderedTimes(videoPath, origMod)

	tag := "FFmpeg 1080p HD"
	if usedAI {
		tag = "AI Real-ESRGAN 1080p"
	} else if mode == UpscaleModeFFmpeg720 {
		tag = "FFmpeg 720p HD"
	}
	u.log("success", fmt.Sprintf("[UPSCALE] Selesai (%s, %.2f MB): %s", tag, float64(st.Size())/1048576, filepath.Base(videoPath)))
	return nil
}

func (u *VideoUpscaler) runRealESRGANPipeline(ctx context.Context, ffmpegPath, rePath, inputPath, outputPath, aspectRatio string) error {
	workDir, err := os.MkdirTemp("", "flow-ai-upscale-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	inDir := filepath.Join(workDir, "in")
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	fps := detectVideoFPS(ctx, ffmpegPath, inputPath)

	// 1) Extract frames
	if out, err := runHiddenCmd(ctx, ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-i", inputPath,
		"-qscale:v", "2",
		filepath.Join(inDir, "frame_%06d.jpg"),
	); err != nil {
		return fmt.Errorf("ekstrak frame gagal: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	// 2) Pick fastest high-quality video model present in models/ folder
	modelsDir := filepath.Join(filepath.Dir(rePath), "models")
	modelName := "realesr-animevideov3"
	scaleArg := "2"
	if _, err := os.Stat(filepath.Join(modelsDir, "realesr-animevideov3-x2.bin")); err != nil {
		modelName = "realesrgan-x4plus"
		scaleArg = "4"
	}

	reCmd := exec.CommandContext(ctx, rePath,
		"-i", inDir,
		"-o", outDir,
		"-n", modelName,
		"-s", scaleArg,
		"-f", "jpg",
	)
	reCmd.Dir = filepath.Dir(rePath)
	reCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var reOut bytes.Buffer
	reCmd.Stdout = &reOut
	reCmd.Stderr = &reOut
	if err := reCmd.Run(); err != nil {
		return fmt.Errorf("Real-ESRGAN gagal: %v (%s)", err, strings.TrimSpace(reOut.String()))
	}

	// 3) Reassemble frames + copy original audio + cleanly fit to 1080p
	if out, err := runHiddenCmd(ctx, ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-framerate", fps,
		"-i", filepath.Join(outDir, "frame_%06d.jpg"),
		"-i", inputPath,
		"-map", "0:v:0", "-map", "1:a?",
		"-vf", scaleFilterForMode(1920, aspectRatio),
		"-c:v", "libx264", "-preset", "fast", "-crf", "18",
		"-pix_fmt", "yuv420p", "-movflags", "+faststart",
		"-c:a", "copy",
		outputPath,
	); err != nil {
		return fmt.Errorf("gabung frame AI gagal: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}
