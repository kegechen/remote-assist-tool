package tools

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ffmpeg 智能搜索与按需主动下载缓存：
// 1. 搜索顺序：REMOTE_DESKTOP_FFMPEG → ~/.remote-assist/bin/ffmpeg(.exe) → PATH → 各平台常见安装目录。
// 2. 若系统未安装 ffmpeg 且开启 REMOTE_DESKTOP_FFMPEG_AUTO_DOWNLOAD=1（或显式调用 DownloadFFmpeg），
//    在后台异步下载静态构建并原子落盘到缓存目录，下载完成后自动刷新编码器探测缓存；绝不阻塞当前抓屏。

var (
	ffmpegDownloadMu       sync.Mutex
	ffmpegDownloadRunning  bool
	ffmpegDownloadLastTry  time.Time
	ffmpegDownloadRetryGap = 10 * time.Minute
)

func ffmpegExeName() string {
	if runtime.GOOS == "windows" {
		return "ffmpeg.exe"
	}
	return "ffmpeg"
}

// ffmpegCachePath 返回本应用缓存的 ffmpeg 可执行文件路径。
func ffmpegCachePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".remote-assist", "bin", ffmpegExeName())
}

// findFFmpegBinary 按优先级查找可用 ffmpeg 路径（环境变量 → 缓存目录 → PATH → 常见安装目录）。
func findFFmpegBinary() string {
	if custom := strings.TrimSpace(os.Getenv("REMOTE_DESKTOP_FFMPEG")); custom != "" {
		if isExecutableFile(custom) {
			return custom
		}
	}
	if cached := ffmpegCachePath(); cached != "" && isExecutableFile(cached) {
		return cached
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil && p != "" {
		return p
	}
	for _, cand := range commonFFmpegCandidates() {
		if isExecutableFile(cand) {
			return cand
		}
	}
	return ""
}

func isExecutableFile(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && fi.Mode()&0111 == 0 {
		return false
	}
	return true
}

func commonFFmpegCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		var out []string
		out = append(out,
			`C:\ffmpeg\bin\ffmpeg.exe`,
			`C:\Program Files\ffmpeg\bin\ffmpeg.exe`,
			`C:\ProgramData\chocolatey\bin\ffmpeg.exe`,
		)
		if pd := os.Getenv("ProgramData"); pd != "" {
			out = append(out, filepath.Join(pd, "RemoteAssist", "ffmpeg.exe"))
		}
		if exe, err := os.Executable(); err == nil && exe != "" {
			out = append(out, filepath.Join(filepath.Dir(exe), "ffmpeg.exe"))
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			out = append(out, filepath.Join(local, "Microsoft", "WinGet", "Links", "ffmpeg.exe"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			out = append(out, filepath.Join(home, "scoop", "shims", "ffmpeg.exe"))
		}
		// LocalSystem 服务下 %LOCALAPPDATA% 指向 systemprofile，扫描 C:\Users 下的 WinGet/Scoop 安装
		if entries, err := os.ReadDir(`C:\Users`); err == nil {
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				base := filepath.Join(`C:\Users`, ent.Name())
				out = append(out,
					filepath.Join(base, "AppData", "Local", "Microsoft", "WinGet", "Links", "ffmpeg.exe"),
					filepath.Join(base, "scoop", "shims", "ffmpeg.exe"),
				)
			}
		}
		return out
	case "darwin":
		return []string{
			"/opt/homebrew/bin/ffmpeg",
			"/usr/local/bin/ffmpeg",
			"/opt/local/bin/ffmpeg",
		}
	default:
		return []string{
			"/usr/bin/ffmpeg",
			"/usr/local/bin/ffmpeg",
			"/snap/bin/ffmpeg",
		}
	}
}

// defaultFFmpegDownloadURL 返回按平台匹配的公开静态构建包地址（可通过 REMOTE_DESKTOP_FFMPEG_URL 覆盖）。
func defaultFFmpegDownloadURL() string {
	if u := strings.TrimSpace(os.Getenv("REMOTE_DESKTOP_FFMPEG_URL")); u != "" {
		return u
	}
	switch runtime.GOOS {
	case "windows":
		if runtime.GOARCH == "amd64" {
			return "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-win64-gpl.zip"
		}
	case "linux":
		if runtime.GOARCH == "amd64" {
			return "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-linux64-gpl.tar.xz"
		}
		if runtime.GOARCH == "arm64" {
			return "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-linuxarm64-gpl.tar.xz"
		}
	case "darwin":
		return "https://evermeet.cx/ffmpeg/getrelease/zip"
	}
	return ""
}

// maybeAutoDownloadFFmpegAsync 当显式开启 REMOTE_DESKTOP_FFMPEG_AUTO_DOWNLOAD=1 且未找到 ffmpeg 时，
// 在后台异步下载并缓存，完成后自动刷新编码器探针（不阻塞当前推流）。
func maybeAutoDownloadFFmpegAsync() {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("REMOTE_DESKTOP_FFMPEG_AUTO_DOWNLOAD")))
	if v != "1" && v != "true" && v != "yes" {
		return
	}
	ffmpegDownloadMu.Lock()
	if ffmpegDownloadRunning || (!ffmpegDownloadLastTry.IsZero() && time.Since(ffmpegDownloadLastTry) < ffmpegDownloadRetryGap) {
		ffmpegDownloadMu.Unlock()
		return
	}
	ffmpegDownloadRunning = true
	ffmpegDownloadLastTry = time.Now()
	ffmpegDownloadMu.Unlock()

	go func() {
		defer func() {
			ffmpegDownloadMu.Lock()
			ffmpegDownloadRunning = false
			ffmpegDownloadMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if _, err := DownloadFFmpeg(ctx); err == nil {
			resetFFmpegProbeCache()
		}
	}()
}

// DownloadFFmpeg 下载并提取静态 ffmpeg 到 ~/.remote-assist/bin/ffmpeg(.exe)。
func DownloadFFmpeg(ctx context.Context) (string, error) {
	dst := ffmpegCachePath()
	if dst == "" {
		return "", errors.New("cannot determine ffmpeg cache path")
	}
	if isExecutableFile(dst) {
		return dst, nil
	}
	url := defaultFFmpegDownloadURL()
	if url == "" {
		return "", fmt.Errorf("no default ffmpeg download url for %s/%s (set REMOTE_DESKTOP_FFMPEG_URL)", runtime.GOOS, runtime.GOARCH)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", err
	}
	tmpArchive, err := os.CreateTemp(filepath.Dir(dst), "ffmpeg-dl-*")
	if err != nil {
		return "", err
	}
	archivePath := tmpArchive.Name()
	defer os.Remove(archivePath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		_ = tmpArchive.Close()
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		_ = tmpArchive.Close()
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = tmpArchive.Close()
		return "", fmt.Errorf("download ffmpeg HTTP %d", resp.StatusCode)
	}
	// 上限 256MB，防止异常响应占满磁盘
	if _, err := io.Copy(tmpArchive, io.LimitReader(resp.Body, 256<<20)); err != nil {
		_ = tmpArchive.Close()
		return "", err
	}
	if err := tmpArchive.Close(); err != nil {
		return "", err
	}

	tmpBin := dst + ".tmp"
	defer os.Remove(tmpBin)
	lowerURL := strings.ToLower(url)
	switch {
	case strings.HasSuffix(lowerURL, ".zip") || strings.Contains(lowerURL, "/zip"):
		if err := extractFFmpegFromZip(archivePath, tmpBin); err != nil {
			return "", err
		}
	case strings.HasSuffix(lowerURL, ".tar.gz") || strings.HasSuffix(lowerURL, ".tgz"):
		if err := extractFFmpegFromTarGz(archivePath, tmpBin); err != nil {
			return "", err
		}
	case strings.HasSuffix(lowerURL, ".tar.xz"):
		if err := extractFFmpegFromTarXZ(ctx, archivePath, tmpBin); err != nil {
			return "", err
		}
	default:
		// 视为直接下载的可执行文件
		if err := os.Rename(archivePath, tmpBin); err != nil {
			return "", err
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpBin, 0755); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmpBin, dst); err != nil {
		return "", err
	}
	resetFFmpegProbeCache()
	return dst, nil
}

func extractFFmpegFromZip(archivePath, dstPath string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	want := ffmpegExeName()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Base(f.Name), want) {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, rc)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
	}
	return fmt.Errorf("%s not found in zip archive", want)
}

func extractFFmpegFromTarGz(archivePath, dstPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	want := ffmpegExeName()
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg && strings.EqualFold(filepath.Base(hdr.Name), want) {
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
	}
	return fmt.Errorf("%s not found in tar.gz archive", want)
}

func extractFFmpegFromTarXZ(ctx context.Context, archivePath, dstPath string) error {
	tmpDir, err := os.MkdirTemp(filepath.Dir(dstPath), "ffmpeg-xz-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	cmd := exec.CommandContext(ctx, "tar", "-xJf", archivePath, "-C", tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tar -xJf failed: %w (%s)", err, string(out))
	}
	want := ffmpegExeName()
	var found string
	_ = filepath.Walk(tmpDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.EqualFold(filepath.Base(p), want) {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return fmt.Errorf("%s not found in tar.xz archive", want)
	}
	in, err := os.Open(found)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
