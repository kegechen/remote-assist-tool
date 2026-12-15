package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
)

const maxUpdateInfoFileBytes = 64 << 10

type updateInfoFileState struct {
	initialized bool
	exists      bool
	disabled    bool
	// autoUpdateSet 表示最近一次解析的文件里**显式写了** auto_update（无论真假）。
	// JSON 里 bool 无法区分「未写」与「写了 false」，mergeUpdateInfo 需要这个标志：
	// 文件没写时才允许沿用启动参数的 --auto-update，写了 false 就要真的关掉。
	autoUpdateSet bool
	size          int64
	modTime       time.Time
	lastError     string
}

func (s *Server) rememberUpdateInfoFileMetadata(st os.FileInfo) {
	s.updateInfoFileMu.Lock()
	s.updateInfoFileState.initialized = true
	s.updateInfoFileState.exists = true
	s.updateInfoFileState.size = st.Size()
	s.updateInfoFileState.modTime = st.ModTime()
	s.updateInfoFileMu.Unlock()
}

// updateInfoLoop watches only the small announcement file. It performs a cheap
// stat at a low frequency and parses JSON only when file metadata changes.
func (s *Server) updateInfoLoop(ctx context.Context) {
	if s.updateInfoFile == "" {
		return
	}
	ticker := time.NewTicker(s.updateInfoPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.reloadUpdateInfoFile(); err != nil {
				s.logUpdateInfoFileError(err)
			}
		}
	}
}

func (s *Server) logUpdateInfoFileError(err error) {
	s.updateInfoFileMu.Lock()
	defer s.updateInfoFileMu.Unlock()
	msg := err.Error()
	if s.updateInfoFileState.lastError == msg {
		return
	}
	s.updateInfoFileState.lastError = msg
	log.Printf("update info file reload failed: %v (keeping previous announcement)", err)
}

func (s *Server) reloadUpdateInfoFile() error {
	if s.clientUpdate != nil && s.clientUpdate.isManaged() {
		return nil
	}
	info, changed, err := s.readUpdateInfoFile()
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	s.updateInfoFileMu.Lock()
	disabled := s.updateInfoFileState.disabled
	autoUpdateSet := s.updateInfoFileState.autoUpdateSet
	exists := s.updateInfoFileState.exists
	s.updateInfoFileMu.Unlock()
	if !exists {
		info = s.updateInfoBase
	} else if !disabled {
		info = mergeUpdateInfo(s.updateInfoBase, info, autoUpdateSet)
	}
	s.updateInfoValue.Store(info)
	s.updateInfoFileMu.Lock()
	s.updateInfoFileState.lastError = ""
	s.updateInfoFileMu.Unlock()
	log.Printf("update info reloaded: latest client version %q", info.LatestVersion)
	return nil
}

func (s *Server) readUpdateInfoFile() (proto.UpdateInfo, bool, error) {
	st, err := os.Stat(s.updateInfoFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.updateInfoFileMu.Lock()
			changed := !s.updateInfoFileState.initialized || s.updateInfoFileState.exists
			s.updateInfoFileState.initialized = true
			s.updateInfoFileState.exists = false
			s.updateInfoFileState.disabled = false
			s.updateInfoFileMu.Unlock()
			return proto.UpdateInfo{}, changed, nil
		}
		return proto.UpdateInfo{}, false, fmt.Errorf("stat %s: %w", s.updateInfoFile, err)
	}
	if st.IsDir() {
		return proto.UpdateInfo{}, false, fmt.Errorf("update info path is a directory: %s", s.updateInfoFile)
	}
	s.updateInfoFileMu.Lock()
	unchanged := s.updateInfoFileState.initialized && s.updateInfoFileState.exists &&
		s.updateInfoFileState.size == st.Size() && s.updateInfoFileState.modTime.Equal(st.ModTime())
	s.updateInfoFileMu.Unlock()
	if unchanged {
		return proto.UpdateInfo{}, false, nil
	}
	file, err := os.Open(s.updateInfoFile)
	if err != nil {
		return proto.UpdateInfo{}, false, fmt.Errorf("open %s: %w", s.updateInfoFile, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUpdateInfoFileBytes+1))
	if err != nil {
		return proto.UpdateInfo{}, false, fmt.Errorf("read %s: %w", s.updateInfoFile, err)
	}
	if len(data) > maxUpdateInfoFileBytes {
		s.rememberUpdateInfoFileMetadata(st)
		return proto.UpdateInfo{}, false, fmt.Errorf("update info file exceeds %d bytes", maxUpdateInfoFileBytes)
	}
	info, err := parseUpdateInfoFile(data)
	if err != nil {
		s.rememberUpdateInfoFileMetadata(st)
		return proto.UpdateInfo{}, false, fmt.Errorf("parse %s: %w", s.updateInfoFile, err)
	}
	s.rememberUpdateInfoFileMetadata(st)
	var envelope struct {
		LatestVersion string `json:"latest_version"`
		// AutoUpdate 用 *bool 区分「文件没写」与「写了 false」：前者沿用启动参数的
		// --auto-update，后者要把自升级真的关掉（见 mergeUpdateInfo）。
		AutoUpdate *bool `json:"auto_update"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return proto.UpdateInfo{}, false, fmt.Errorf("parse %s: %w", s.updateInfoFile, err)
	}
	s.updateInfoFileMu.Lock()
	s.updateInfoFileState.disabled = strings.EqualFold(strings.TrimSpace(envelope.LatestVersion), "none")
	s.updateInfoFileState.autoUpdateSet = envelope.AutoUpdate != nil
	s.updateInfoFileMu.Unlock()
	return info, true, nil
}

func parseUpdateInfoFile(data []byte) (proto.UpdateInfo, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var info proto.UpdateInfo
	if err := dec.Decode(&info); err != nil {
		return proto.UpdateInfo{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return proto.UpdateInfo{}, errors.New("multiple JSON values")
		}
		return proto.UpdateInfo{}, err
	}
	info.LatestVersion = strings.TrimSpace(info.LatestVersion)
	if strings.EqualFold(info.LatestVersion, "none") {
		return proto.UpdateInfo{}, nil
	}
	for name, value := range map[string]string{"download_url": info.DownloadURL, "release_page": info.ReleasePage} {
		if value != "" && !update.SafeURL(value) {
			return proto.UpdateInfo{}, fmt.Errorf("%s must be an https URL without spaces or control characters", name)
		}
	}
	info.SHA256 = strings.ToLower(strings.TrimSpace(info.SHA256))
	if info.SHA256 != "" && !isHexSHA256(info.SHA256) {
		return proto.UpdateInfo{}, fmt.Errorf("sha256 must be 64 hex characters")
	}
	if len(info.SHA256ByPlatform) > 0 {
		normalized := make(map[string]string, len(info.SHA256ByPlatform))
		for platform, sha := range info.SHA256ByPlatform {
			sha = strings.ToLower(strings.TrimSpace(sha))
			if !validPlatformKey(platform) {
				return proto.UpdateInfo{}, fmt.Errorf("sha256_by_platform key %q must look like os/arch", platform)
			}
			if !isHexSHA256(sha) {
				return proto.UpdateInfo{}, fmt.Errorf("sha256_by_platform[%s] must be 64 hex characters", platform)
			}
			// 键归一化成发布产物用的 Go 架构名：客户端按 amd64/arm64 查找，运维手抄
			// uname 常写成 x86_64/aarch64，不归一化会静默失配。归一化撞到同键不同
			// 校验和（x86_64 与 amd64 各写一份且不同）视为配置错误，宁可不发也不发歧义。
			canonical := canonicalPlatformKey(platform)
			if prev, dup := normalized[canonical]; dup && prev != sha {
				return proto.UpdateInfo{}, fmt.Errorf("sha256_by_platform has conflicting entries for %s", canonical)
			}
			normalized[canonical] = sha
		}
		info.SHA256ByPlatform = normalized
	}
	// 允许自升级就必须至少给出一条校验和：单值或按平台。
	if info.AutoUpdate && info.SHA256 == "" && len(info.SHA256ByPlatform) == 0 {
		return proto.UpdateInfo{}, fmt.Errorf("auto_update requires sha256 or sha256_by_platform")
	}
	if info.LatestVersion == "" {
		// An omitted version means "keep the startup version". Keep the URL
		// overrides so operators can change the link without repeating the version.
		return info, nil
	}
	if !update.IsRelease(info.LatestVersion) {
		return proto.UpdateInfo{}, fmt.Errorf("latest_version %q must be a release version or none", info.LatestVersion)
	}
	return info, nil
}

// validPlatformKey 校验 sha256_by_platform 的键形如 os/arch。除小写字母数字外还允许
// 下划线——x86_64 这类 uname 写法的规范部分（解析时经 canonicalPlatformKey 归一化成
// 发布产物用的 goarch 名，公告里不会保留下划线键）。
func validPlatformKey(s string) bool {
	goos, goarch, ok := strings.Cut(s, "/")
	if !ok || goos == "" || goarch == "" {
		return false
	}
	for _, part := range []string{goos, goarch} {
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
				return false
			}
		}
	}
	return true
}

// canonicalPlatformKey 把 os/arch 键里的架构名归一化成发布产物用的 Go 架构名
// （x86_64 → amd64、aarch64 → arm64），映射与 internal/update.NormalizeArch 共用。
// 归一化在解析时做而不是查找时做：公告里始终携带规范键，旧客户端按规范键查找也能命中。
func canonicalPlatformKey(key string) string {
	goos, goarch, ok := strings.Cut(key, "/")
	if !ok {
		return key
	}
	return goos + "/" + update.NormalizeArch(goarch)
}

// isHexSHA256 校验 64 位小写十六进制校验和。
func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// mergeUpdateInfo 合并启动参数公告（base）与热更新文件公告（override）。autoUpdateSet 表示
// 文件里显式写了 auto_update（无论真假）。
//
// SHA256 / SHA256ByPlatform：文件里显式给了就用文件的；没给时只在「文件没有改版本」
// 的情况下沿用启动参数那一份。不同版本的校验和不同，替文件补上启动参数的校验和会让
// 客户端下载后校验失败（等于自升级静默失效）；而文件只改了下载链接、版本没变时，
// 沿用启动参数的校验和正是想要的结果。这一条与 AutoUpdate 无关：只写
// "auto_update": false 关掉自升级时，校验和仍照常沿用。
//
// AutoUpdate 是 bool，「文件没写」与「写了 false」解析出来都是 false：不区分的话，
// 启动参数 --auto-update=true 的 relay 想借热更新文件临时关掉自升级（版本号不动、
// 只写 "auto_update": false）会被当成「没写」而沿用 true，永远关不掉。因此显式写了
// 就以文件为准，没写才沿用。
func mergeUpdateInfo(base, override proto.UpdateInfo, autoUpdateSet bool) proto.UpdateInfo {
	if override.LatestVersion == "" {
		override.LatestVersion = base.LatestVersion
	}
	if override.DownloadURL == "" {
		override.DownloadURL = base.DownloadURL
	}
	if override.ReleasePage == "" {
		override.ReleasePage = base.ReleasePage
	}
	// 校验和按「版本没变就沿用」单独判断：显式写 auto_update:false 只想关掉自升级，
	// 不该顺手把校验和也丢掉（运维随后打开时不必重新抄一遍）。
	if override.LatestVersion == base.LatestVersion &&
		override.SHA256 == "" && len(override.SHA256ByPlatform) == 0 {
		override.SHA256, override.SHA256ByPlatform = base.SHA256, base.SHA256ByPlatform
	}
	// AutoUpdate 单独判断：只有文件没写这个字段时才沿用启动参数。
	if !autoUpdateSet {
		override.AutoUpdate = base.AutoUpdate
	}
	// 不论来自哪里，公告「允许自升级」就必须带本版本的校验和：文件换了版本却没给
	// 校验和时，沿用来的 AutoUpdate 不能继续为真（客户端拿错误的校验和下载只会失败，
	// 等于发了一份自相矛盾的公告）。
	if override.AutoUpdate && override.SHA256 == "" && len(override.SHA256ByPlatform) == 0 {
		override.AutoUpdate = false
	}
	override.LatestVersion = update.NormalizeDefaultURLVersion(override.LatestVersion, override.DownloadURL, override.ReleasePage)
	return override
}

func normalizeUpdateInfo(info proto.UpdateInfo) proto.UpdateInfo {
	info.LatestVersion = update.NormalizeDefaultURLVersion(info.LatestVersion, info.DownloadURL, info.ReleasePage)
	return info
}
