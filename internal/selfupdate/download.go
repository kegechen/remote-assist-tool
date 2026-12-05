package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// MaxBinarySize 是下载产物的大小上限：超过它一律视为异常，不写入候选。
// 与 GUI 通道内升级的上限保持一致，避免两端对「合理包大小」给出不同判据。
const MaxBinarySize = 256 << 20

// ErrChecksumMismatch 表示下载内容与公告的 sha256 不符。这类失败是**永久性**的：
// 网络重试不会改变校验和，最可能的原因是这台机器的平台与该产物不匹配（relay 只给了
// 一个平台的 --sha256，下载模板却按 {os}/{arch} 分发）。runner 据此直接放弃该版本，
// 而不是每小时重新下载整个安装包再失败一遍。
var ErrChecksumMismatch = errors.New("下载产物与公告的 sha256 不符")

// downloadClient 是下载专用 HTTP 客户端：只走 https（URL 已由 Plan 校验），跟随最多 5 次跳转。
// 不设超时在 Client 上、而是每个请求带 ctx 超时——弱网下大文件可能超过单次请求的 30 分钟。
var downloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 30 * time.Second,
	},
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

// Download 把 url 下载到 dst（先写 dst+".part"，校验通过后 rename），并校验 sha256。
//
// 校验不通过时删除半成品并返回错误；进度通过 onProgress（可为 nil）按百分比回调。
// onProgress 在拷贝过程中可能被高频调用，调用方应自行节流。
func Download(ctx context.Context, url, sha string, dir, version string, onProgress func(received, total int64)) (string, error) {
	want := NormalizeSHA256(sha)
	if want == "" {
		return "", errors.New("无效的 sha256")
	}
	part := PartPath(dir, version)
	final := CandidatePath(dir, version)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxBinarySize {
		return "", fmt.Errorf("下载产物过大: %d 字节", resp.ContentLength)
	}

	out, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("创建暂存文件失败: %w", err)
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(part)
		}
	}()

	hasher := sha256.New()
	buf := make([]byte, 128<<10)
	var received int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > MaxBinarySize {
				return "", errors.New("下载产物超过大小上限")
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				return "", fmt.Errorf("写入暂存文件失败: %w", werr)
			}
			_, _ = hasher.Write(buf[:n])
			if onProgress != nil {
				onProgress(received, resp.ContentLength)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", fmt.Errorf("读取下载数据失败: %w", rerr)
		}
	}
	if err := out.Sync(); err != nil {
		return "", fmt.Errorf("同步暂存文件失败: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", fmt.Errorf("关闭暂存文件失败: %w", err)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(got, want) {
		// 下载到的是网页（企业代理 / 门户认证页 / 杀软拦截页常回 200 + HTML）属于瞬时
		// 错误：按普通失败重试，不能按校验和不符一次打死。
		if looksLikeMarkup(resp.Header.Get("Content-Type"), received) {
			return "", fmt.Errorf("下载地址返回的像是网页而不是安装包（Content-Type: %s，%d 字节），请检查代理或门户认证后重试", resp.Header.Get("Content-Type"), received)
		}
		return "", fmt.Errorf("%w: 期望 %s，实际 %s", ErrChecksumMismatch, want, got)
	}
	if err := os.Chmod(part, execMode()); err != nil {
		return "", fmt.Errorf("设置执行权限失败: %w", err)
	}
	if err := os.Rename(part, final); err != nil {
		return "", fmt.Errorf("落盘候选失败: %w", err)
	}
	ok = true
	if err := WriteMeta(dir, version, stagedMeta{Version: version, SHA256: want, StagedAt: time.Now().UTC()}); err != nil {
		// 没有元数据的候选永远不会被 FindStaged 采纳（判据见 ReadMeta），留着只会
		// 占着目录；删掉让它下次干净地重下。
		_ = os.Remove(final)
		return "", fmt.Errorf("写候选元数据失败: %w", err)
	}
	return final, nil
}

// markupSniffLimit 是「小到不可能是安装包」的阈值。
const markupSniffLimit = 64 << 10

// looksLikeMarkup 判断响应明显是网页/文档而不是二进制产物。只在两条线索同时成立时
// 下结论：Content-Type 是 HTML/XML/JSON 这类文档类型，且长度很小（真实安装包动辄几十
// MiB）。刻意不认 text/plain——二进制托管误标成它的情况不少，宁可走「校验和不符」。
// 认不出来的仍按校验和不符处理，与旧行为一致。
func looksLikeMarkup(contentType string, size int64) bool {
	if size <= 0 || size > markupSniffLimit {
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "text/html", "application/xhtml+xml", "application/json", "text/xml", "application/xml":
		return true
	}
	return false
}
