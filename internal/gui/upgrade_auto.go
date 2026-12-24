package gui

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/update"
)

const (
	defaultUpgradeReleaseBase = "https://github.com/kegechen/remote-assist-tool/releases"
	maxChecksumsSize          = 1 << 20
)

type upgradeMeterPayload struct {
	Phase   string  `json:"phase"`
	Message string  `json:"message"`
	Percent float64 `json:"percent"` // 0..100；<0 表示不定进度
	Done    int64   `json:"done,omitempty"`
	Total   int64   `json:"total,omitempty"`
}

func (s *Server) upgradeMeter(phase string, percent float64, done, total int64, message string) {
	message = strings.ReplaceAll(strings.ReplaceAll(message, "\r", " "), "\n", " ")
	b, err := json.Marshal(upgradeMeterPayload{
		Phase:   phase,
		Message: message,
		Percent: percent,
		Done:    done,
		Total:   total,
	})
	if err == nil {
		s.broadcast("event: upgrade-meter\ndata: " + string(b) + "\n")
	}
	// done 阶段不再补发 upgrade-progress，避免 SSE 晚于 HTTP 响应到达时覆写前端的成功样式、新版本号与 warning。
	if phase != "done" {
		s.broadcast("event: upgrade-progress\ndata: " + message + "\n")
	}
}

// uploadProgressLineRE 匹配 CLI help_bootstrap.go 的 logTransferProgress 输出：
// "[upload] <remotePath> 42.5% (5.8/13.7 MiB)"。
// 从末尾锚定数字与单位，避免 Windows 路径含空格时切错字段。
var uploadProgressLineRE = regexp.MustCompile(`^\[upload\] (.+?) ([0-9]+(?:\.[0-9]+)?)% \(([0-9]+(?:\.[0-9]+)?)/([0-9]+(?:\.[0-9]+)?) MiB\)$`)

func parseUploadProgressLine(line string) (remotePath string, pct, doneMiB, totalMiB float64, ok bool) {
	m := uploadProgressLineRE.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", 0, 0, 0, false
	}
	pct, err1 := strconv.ParseFloat(m[2], 64)
	doneMiB, err2 := strconv.ParseFloat(m[3], 64)
	totalMiB, err3 := strconv.ParseFloat(m[4], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return "", 0, 0, 0, false
	}
	return m[1], pct, doneMiB, totalMiB, true
}

func (s *Server) beginUpgradeUploadTrack(remotePath, filename string, size int64) {
	s.uploadTrackMu.Lock()
	s.uploadTrackPath = remotePath
	s.uploadTrackName = filename
	s.uploadTrackSize = size
	s.uploadTrackMu.Unlock()
}

func (s *Server) endUpgradeUploadTrack() {
	s.uploadTrackMu.Lock()
	s.uploadTrackPath = ""
	s.uploadTrackName = ""
	s.uploadTrackSize = 0
	s.uploadTrackMu.Unlock()
}

// handleCLILogLine 接收 help 子进程 stderr 的每一行：
//  1. 命中当前正在进行的升级上传进度行时，转换为结构化 upgrade-meter 实时推送给 Web 进度条（不刷爆日志区）；
//  2. 其余所有行写入 WebUI 日志中心并实时推送到底部日志面板。
func (s *Server) handleCLILogLine(line string) {
	if remotePath, pct, doneMiB, totalMiB, ok := parseUploadProgressLine(line); ok {
		s.uploadTrackMu.Lock()
		trackPath := s.uploadTrackPath
		trackName := s.uploadTrackName
		trackSize := s.uploadTrackSize
		s.uploadTrackMu.Unlock()
		if trackPath != "" && remotePath == trackPath {
			if pct > 100 {
				pct = 100
			}
			total := trackSize
			if total <= 0 {
				total = int64(totalMiB * (1 << 20))
			}
			done := int64(doneMiB * (1 << 20))
			if total > 0 && done > total {
				done = total
			}
			msg := fmt.Sprintf("正在上传 %s %.1f%% (%.1f/%.1f MiB)", trackName, pct, doneMiB, totalMiB)
			s.upgradeMeter("upload", pct, done, total, msg)
			return
		}
	}
	s.AppendLog("cli", line)
}

func defaultUpgradeCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "remote-assist-tool", "upgrade-cache")
}

func (s *Server) effectiveUpgradeReleaseBase() string {
	if strings.TrimSpace(s.upgradeReleaseBase) != "" {
		return strings.TrimRight(strings.TrimSpace(s.upgradeReleaseBase), "/")
	}
	if env := strings.TrimSpace(os.Getenv("REMOTE_UPGRADE_BASE_URL")); env != "" {
		return strings.TrimRight(env, "/")
	}
	return defaultUpgradeReleaseBase
}

func (s *Server) effectiveUpgradeCacheDir() string {
	if strings.TrimSpace(s.upgradeCacheDir) != "" {
		return s.upgradeCacheDir
	}
	return defaultUpgradeCacheDir()
}

func (s *Server) effectiveUpgradeHTTPClient() *http.Client {
	if s.upgradeHTTPClient != nil {
		return s.upgradeHTTPClient
	}
	return upgradeDownloadHTTPClient
}

var upgradeDownloadHTTPClient = newUpgradeDownloadHTTPClient()

func newUpgradeDownloadHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyFromEnvironment
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("下载跳转次数过多")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("下载跳转到了非 https 地址: %s", req.URL.Scheme)
			}
			return nil
		},
	}
}

func cloneNoRedirectClient(base *http.Client) *http.Client {
	c := *base
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func ensureHTTPSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("无效的下载地址: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("仅允许 https 下载地址，实际为 %q", u.Scheme)
	}
	return nil
}

// resolveLatestReleaseTag 通过 <releaseBase>/latest 的 302 跳转解析最新正式 Release tag，
// 与 install.sh 同款逻辑，不消耗 GitHub REST API 匿名限额。
func resolveLatestReleaseTag(ctx context.Context, client *http.Client, releaseBase string) (string, error) {
	latestURL := strings.TrimRight(releaseBase, "/") + "/latest"
	if err := ensureHTTPSURL(latestURL); err != nil {
		return "", err
	}
	noRedirect := cloneNoRedirectClient(client)
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// 先发 HEAD 省流量，部分反代或静态服务不支持 HEAD 时再回退 GET。
	var resp *http.Response
	var err error
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		req, rerr := http.NewRequestWithContext(reqCtx, method, latestURL, nil)
		if rerr != nil {
			return "", rerr
		}
		resp, err = noRedirect.Do(req)
		if err != nil {
			return "", fmt.Errorf("查询最新版本失败: %w", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			break
		}
		if method == http.MethodHead && (resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusForbidden) {
			continue
		}
		return "", fmt.Errorf("查询最新版本失败: HTTP %d（未返回跳转地址）", resp.StatusCode)
	}

	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return "", errors.New("查询最新版本失败: 响应缺少 Location 头")
	}
	tag := extractTagFromReleaseLocation(loc)
	if tag == "" || !update.IsRelease(tag) {
		return "", fmt.Errorf("无法从跳转地址解析正式版本号: %q", loc)
	}
	return tag, nil
}

func extractTagFromReleaseLocation(loc string) string {
	const marker = "/releases/tag/"
	idx := strings.LastIndex(loc, marker)
	if idx < 0 {
		return ""
	}
	tag := loc[idx+len(marker):]
	if q := strings.IndexAny(tag, "?#/"); q >= 0 {
		tag = tag[:q]
	}
	return strings.TrimSpace(tag)
}

// parseSHA256SUMS 解析标准 sha256sum 输出（"<64hex>  <name>" 或 "<64hex> *<name>"），
// 返回指定资产名对应的规范小写 sha256。
func parseSHA256SUMS(r io.Reader, assetName string) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 8<<10), 256<<10)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := selfupdate.NormalizeSHA256(fields[0])
		if hash == "" {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == assetName {
			return hash, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("SHA256SUMS 中未找到 %s 的校验和", assetName)
}

func fetchReleaseSHA256(ctx context.Context, client *http.Client, releaseBase, tag, assetName string) (string, error) {
	sumsURL := fmt.Sprintf("%s/download/%s/SHA256SUMS", strings.TrimRight(releaseBase, "/"), url.PathEscape(tag))
	if err := ensureHTTPSURL(sumsURL); err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载 SHA256SUMS 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 SHA256SUMS 失败: HTTP %d", resp.StatusCode)
	}
	return parseSHA256SUMS(io.LimitReader(resp.Body, maxChecksumsSize), assetName)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func looksLikeHTMLResponse(contentType string, size int64) bool {
	if size <= 0 || size > 64<<10 {
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "text/html", "application/xhtml+xml", "application/json", "text/xml", "application/xml":
		return true
	}
	return false
}

// downloadAndVerifyReleaseAsset 下载目标版本资产到本地缓存并严格校验 SHA256。
// 命中缓存时同样重算文件 SHA256 与期望值比对，校验不过自动删除并重下。
func downloadAndVerifyReleaseAsset(ctx context.Context, client *http.Client, releaseBase, cacheDir, tag, assetName, expectedSHA string,
	onProgress func(received, total int64)) (localPath string, fromCache bool, err error) {
	want := selfupdate.NormalizeSHA256(expectedSHA)
	if want == "" {
		return "", false, errors.New("无效的期望 SHA256")
	}
	tagDir := filepath.Join(cacheDir, tag)
	if err := os.MkdirAll(tagDir, 0o700); err != nil {
		return "", false, fmt.Errorf("创建本地升级缓存目录失败: %w", err)
	}
	finalPath := filepath.Join(tagDir, assetName)
	if st, statErr := os.Stat(finalPath); statErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
		if got, herr := fileSHA256(finalPath); herr == nil && strings.EqualFold(got, want) {
			return finalPath, true, nil
		}
		_ = os.Remove(finalPath)
	}

	assetURL := fmt.Sprintf("%s/download/%s/%s", strings.TrimRight(releaseBase, "/"), url.PathEscape(tag), url.PathEscape(assetName))
	if err := ensureHTTPSURL(assetURL); err != nil {
		return "", false, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, assetURL, nil)
	if err != nil {
		return "", false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("下载升级包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("下载升级包失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxUpgradeBinarySize {
		return "", false, fmt.Errorf("升级包大小超限: %d 字节", resp.ContentLength)
	}

	partFile, err := os.CreateTemp(tagDir, ".dl-*.part")
	if err != nil {
		return "", false, fmt.Errorf("创建下载临时文件失败: %w", err)
	}
	partPath := partFile.Name()
	committed := false
	defer func() {
		_ = partFile.Close()
		if !committed {
			_ = os.Remove(partPath)
		}
	}()

	hasher := sha256.New()
	buf := make([]byte, 128<<10)
	var received int64
	lastReport := time.Time{}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > maxUpgradeBinarySize {
				return "", false, errors.New("下载产物超过大小上限")
			}
			if _, werr := partFile.Write(buf[:n]); werr != nil {
				return "", false, fmt.Errorf("写入下载文件失败: %w", werr)
			}
			_, _ = hasher.Write(buf[:n])
			if onProgress != nil && (lastReport.IsZero() || time.Since(lastReport) >= 200*time.Millisecond) {
				lastReport = time.Now()
				onProgress(received, resp.ContentLength)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", false, fmt.Errorf("读取下载数据失败: %w", rerr)
		}
	}
	if onProgress != nil {
		onProgress(received, resp.ContentLength)
	}
	if err := partFile.Close(); err != nil {
		return "", false, fmt.Errorf("关闭下载临时文件失败: %w", err)
	}

	got := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(got, want) {
		if looksLikeHTMLResponse(resp.Header.Get("Content-Type"), received) {
			return "", false, fmt.Errorf("下载地址返回了网页而非二进制安装包（Content-Type: %s，%d 字节），请检查网络代理或改用「选择升级包」", resp.Header.Get("Content-Type"), received)
		}
		return "", false, fmt.Errorf("升级包 SHA256 校验失败：期望 %s，实际 %s", want, got)
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		// Windows 下多实例并发下载同一版本或目标缓存正被读取时 Rename 可能报占用错误；
		// 若目标缓存已落盘且 SHA256 与预期一致，直接复用，临时 part 文件由 defer 清理。
		if existing, hErr := fileSHA256(finalPath); hErr == nil && strings.EqualFold(existing, want) {
			return finalPath, true, nil
		}
		return "", false, fmt.Errorf("落盘升级缓存失败: %w", err)
	}
	committed = true
	return finalPath, false, nil
}

func releaseAssetName(remoteOS, remoteArch string) (string, error) {
	switch remoteOS {
	case "linux", "windows":
	default:
		return "", fmt.Errorf("一键升级暂不支持远端系统 %q", remoteOS)
	}
	arch := normalizeArch(remoteArch)
	if arch == "" {
		return "", fmt.Errorf("一键升级暂不支持远端架构 %q", remoteArch)
	}
	if remoteOS == "windows" && arch == "arm64" {
		return "", fmt.Errorf("一键升级暂不支持远端平台 windows/arm64（Release 未提供该架构产物）")
	}
	return fmt.Sprintf("remote-assist-cli-%s-%s%s", remoteOS, arch, exeSuffix(remoteOS)), nil
}

// handleUpgradeAuto 一键升级：探测对端系统与架构 → 解析最新 Release 与 SHA256SUMS →
// 在本机（协助端）下载并严格校验 SHA256（支持缓存复用）→ 分块上传并复用现有热升级流程。
//
// 为什么选「协助端下载校验 + 上传」而不是让对端直下或流式重定向：
//  1. 被控端常位于无外网/受限内网，无法访问 GitHub；协助端通常具备代理与外网；
//  2. 流式重定向无法在落盘/传输前完成全量 SHA256 校验，遇代理拦截页或篡改时会污染对端；
//  3. 本地缓存可跨多台同架构被控端复用，且每次复用仍重算 SHA256 与 SHA256SUMS 核对。
func (s *Server) handleUpgradeAuto(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.upgradeMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "另一个升级任务正在运行"})
		return
	}
	defer s.upgradeMu.Unlock()

	var req struct {
		Version string `json:"version"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求参数 JSON 格式错误: " + err.Error()})
			return
		}
	}

	client, oldCode, oldServer, oldNoAuth, oldMinProto, peerVersion, peerHost, effectiveServer, defaultServer, ok := s.snapshotUpgradeConn(w)
	if !ok {
		return
	}

	// 准备阶段（探测、查最新版、下载与 SHA256 校验）尚未触碰远端 share：绑定 r.Context() 允许随时取消，
	// 且不置位全局 s.upgrading，避免外网下载缓慢时锁死终端/桌面/文件等正常操作。
	prepCtx, prepCancel := context.WithTimeout(r.Context(), 16*time.Minute)
	defer prepCancel()

	s.upgradeMeter("probe", -1, 0, 0, "正在探测远端系统与架构…")
	probe, err := probeRemoteShare(prepCtx, client, peerVersion, peerHost)
	if err != nil {
		s.AppendLog("upgrade", "一键升级探测远端失败: "+err.Error())
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	assetName, err := releaseAssetName(probe.OS, probe.Arch)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	releaseBase := s.effectiveUpgradeReleaseBase()
	httpClient := s.effectiveUpgradeHTTPClient()
	targetTag := strings.TrimSpace(req.Version)
	if targetTag != "" {
		if norm, ok := update.NormalizeRelease(targetTag); ok {
			targetTag = norm
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("非法的目标版本号: %q", targetTag)})
			return
		}
	} else {
		s.upgradeMeter("probe", -1, 0, 0, fmt.Sprintf("已识别远端 %s/%s（当前 %s），正在查询最新正式版…", probe.OS, probe.Arch, probe.Version))
		targetTag, err = resolveLatestReleaseTag(prepCtx, httpClient, releaseBase)
		if err != nil {
			s.AppendLog("upgrade", "查询最新 Release 失败: "+err.Error())
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error() + "（请检查本机网络/代理，或改用「选择升级包」）"})
			return
		}
	}

	if newer, known := newerBuild(targetTag, probe.Version); known && !newer {
		writeUpgradeNotNeeded(w, probe.Version, targetTag)
		return
	}

	s.upgradeMeter("verify", -1, 0, 0, fmt.Sprintf("正在获取 %s 的 SHA256SUMS 校验清单…", targetTag))
	s.AppendLog("upgrade", fmt.Sprintf("一键升级目标：%s %s（远端当前 %s）", targetTag, assetName, probe.Version))
	expectedSHA, err := fetchReleaseSHA256(prepCtx, httpClient, releaseBase, targetTag, assetName)
	if err != nil {
		s.AppendLog("upgrade", "获取 SHA256SUMS 失败: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.upgradeMeter("download", 0, 0, 0, fmt.Sprintf("正在下载 %s (%s)…", assetName, targetTag))
	localPath, fromCache, err := downloadAndVerifyReleaseAsset(prepCtx, httpClient, releaseBase, s.effectiveUpgradeCacheDir(), targetTag, assetName, expectedSHA,
		func(received, total int64) {
			const mib = float64(1 << 20)
			if total > 0 {
				pct := float64(received) * 100 / float64(total)
				if pct > 100 {
					pct = 100
				}
				s.upgradeMeter("download", pct, received, total,
					fmt.Sprintf("正在下载 %s %.1f%% (%.1f/%.1f MiB)", assetName, pct, float64(received)/mib, float64(total)/mib))
			} else {
				s.upgradeMeter("download", -1, received, 0,
					fmt.Sprintf("正在下载 %s (%.1f MiB)", assetName, float64(received)/mib))
			}
		})
	if err != nil {
		s.AppendLog("upgrade", "一键升级下载/校验失败: "+err.Error())
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if fromCache {
		s.AppendLog("upgrade", fmt.Sprintf("命中本地缓存 %s，SHA256 校验通过（%s…）", assetName, expectedSHA[:12]))
		s.upgradeMeter("verify", 100, 0, 0, fmt.Sprintf("已命中本地缓存并通过 SHA256 校验（%s…）", expectedSHA[:12]))
	} else {
		s.AppendLog("upgrade", fmt.Sprintf("下载完成 %s，SHA256 校验通过（%s…）", assetName, expectedSHA[:12]))
		s.upgradeMeter("verify", 100, 0, 0, fmt.Sprintf("SHA256 校验通过（%s…），准备上传到远端", expectedSHA[:12]))
	}

	if r.Context().Err() != nil {
		s.AppendLog("upgrade", "一键升级在下载完成后被客户端取消，未改动远端")
		return
	}
	// 先原子抢占 upgrading 标志再在 s.mu 锁内复核连接一致性，避免解锁到 CAS 之间的 TOCTOU 窗口
	// （防止并发 /api/connect 或 /api/disconnect 在空隙中关闭/顶替 s.client）。
	if !s.upgrading.CompareAndSwap(false, true) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "另一个升级任务正在运行"})
		return
	}
	defer s.upgrading.Store(false)

	s.mu.Lock()
	stillSame := s.connected && s.client == client && s.connectCancel == nil
	s.mu.Unlock()
	if !stillSame {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "下载期间连接已变化或断开，请重新发起升级"})
		return
	}

	// 真正开始向远端推送与切换 share 后脱离 r.Context()，保证原子提交或完整回滚不被浏览器刷新截断。
	execCtx, execCancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer execCancel()
	s.executeProbedUpgrade(execCtx, w, client, localPath, assetName, probe, oldCode, oldServer, oldNoAuth, oldMinProto, effectiveServer, defaultServer, expectedSHA)
}
