// Package selfupdate 实现客户端的自升级：发现新版本后从 relay 下发的链接下载候选二进制、
// 校验 sha256、暂存到本地，并在没有协助会话时切换到新版本。
//
// 本包只放纯逻辑（判断、命名、目录布局、下载与校验），真正替换可执行文件与重启服务的
// 平台动作在 apply_*.go / exec_*.go 里，由调用方（share / help / service）在空闲窗口触发。
//
// 设计约束（见 docs/design/specs/2026-12-04-self-update-design.md）：
//   - 默认关闭，显式开启才下载；
//   - 下载产物必须先通过 sha256 校验，校验不过绝不落盘为可执行文件；
//   - 只在没有协助会话时切换，绝不影响正在进行的会话；
//   - 旧 relay 不传新字段时行为与现在完全一致（只提示）。
package selfupdate

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
)

// Mode 是自升级的开关档位。
type Mode string

const (
	// ModeOff 关闭自升级（默认）：只按现有逻辑提示新版本，从不下载。
	ModeOff Mode = "off"
	// ModeStage 只下载并暂存，不自动切换：下次启动时天然使用新版。
	ModeStage Mode = "stage"
	// ModeAuto 下载暂存并在空闲时自动切换。
	ModeAuto Mode = "auto"
)

// ParseMode 解析命令行取值。空串按 off 处理；非法取值返回错误（调用方应直接退出）。
func ParseMode(v string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", string(ModeOff):
		return ModeOff, nil
	case string(ModeStage):
		return ModeStage, nil
	case string(ModeAuto):
		return ModeAuto, nil
	default:
		return ModeOff, fmt.Errorf("invalid self-update mode %q (want off, stage or auto)", v)
	}
}

// Version 报告需要下载并切换到的目标版本。
type Version struct {
	Latest  string // relay 下发的最新版本（vX.Y.Z）
	SHA256  string // 下载产物的小写十六进制 sha256
	URL     string // 按本机平台展开后的下载地址
	Current string // 本机当前版本
}

// sha256RE 只接受 64 位十六进制（大小写不敏感，统一转小写）。
var sha256RE = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// NormalizeSHA256 校验并规范化十六进制校验和；非法返回空串。
func NormalizeSHA256(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !sha256RE.MatchString(s) {
		return ""
	}
	return s
}

// Plan 判断是否应按 info 升级到 current 的更新版本。
//
// 返回的 Version 是「可以下载」的目标；ok 为 false 时 reason 说明为什么不做自升级
// （只用于日志，不展示给最终用户）。平台、https、版本比较全部沿用 internal/update
// 的既有规则，避免与「只提示」路径产生两套判据。
func Plan(current string, info proto.UpdateInfo) (Version, bool, string) {
	return PlanWith(current, info, runtime.GOOS, runtime.GOARCH)
}

// PlanWith 与 Plan 相同，但把平台显式传入，便于单测与按远端平台判断。
//
// 校验和的取得顺序：先查 SHA256ByPlatform[os/arch]，没有按平台条目时才退回单值 SHA256。
// 只有单值校验和时照用，即便下载模板里带平台占位：各平台的产物必然不同，单值最多
// 只对其中一个平台成立，校验和会对不上就只是这次下载失败（Download 先校验 sha256
// 再落盘，见 download.go），绝不会安装未校验的产物。这样运维只给一个 --sha256
// 也能在同产物的一批机器上生效，不必为不存在的平台编造校验和。
func PlanWith(current string, info proto.UpdateInfo, goos, goarch string) (Version, bool, string) {
	if !info.AutoUpdate {
		return Version{}, false, "relay 未声明允许自升级"
	}
	if !update.IsRelease(info.LatestVersion) {
		return Version{}, false, "最新版本不是正式版本号"
	}
	sha, reason := shaForPlatform(info, goos, goarch)
	if sha == "" {
		return Version{}, false, reason
	}
	url := update.ExpandURL(info.DownloadURL, info.LatestVersion, goos, goarch)
	if url == "" {
		return Version{}, false, "目标平台没有发布产物"
	}
	if !update.SafeURL(url) {
		return Version{}, false, "下载地址不是安全的 https 链接"
	}
	if !update.Newer(info.LatestVersion, current) {
		return Version{}, false, "已经是最新版本"
	}
	return Version{Latest: info.LatestVersion, SHA256: sha, URL: url, Current: current}, true, ""
}

// shaForPlatform 返回本平台可用的校验和；为空时第二个返回值说明原因。
//
// 有按平台的条目时严格按平台取：缺本平台就不升级（拿别人的校验和去验只会白下载）。
// 键的写法两种都认：发布产物用的 Go 架构名（amd64/arm64）优先，uname 风格的别名
// （x86_64/aarch64，运维手抄 uname 输出最常见的写法）次之——relay 侧解析时会归一化
// 键名（见 internal/relay），但旧 relay 原样转发别名键，两端都兼容才不出现静默失配。
// 只有单值 SHA256 时照用，即便下载模板含平台占位：校验和会对不上就只是这次下载失败，
// 绝不会安装未校验的产物（Download 先校验 sha256 再落盘，见 download.go）。这样运维
// 只给一个 --sha256 也能在自己那批同产物的机器上生效，不必为不存在的平台编造校验和。
func shaForPlatform(info proto.UpdateInfo, goos, goarch string) (sha, reason string) {
	if len(info.SHA256ByPlatform) > 0 {
		canon := update.NormalizeArch(goarch)
		for _, key := range platformKeyCandidates(goos, canon) {
			if s := NormalizeSHA256(info.SHA256ByPlatform[key]); s != "" {
				return s, ""
			}
		}
		return "", "relay 未提供 " + goos + "/" + canon + " 的 sha256"
	}
	sha = NormalizeSHA256(info.SHA256)
	if sha == "" {
		return "", "relay 未提供有效的 sha256"
	}
	return sha, ""
}

// platformKeyCandidates 返回本平台在 sha256_by_platform 里可能的键名：
// 规范的 Go 架构名在前（两种写法并存时优先），uname 风格别名在后。
func platformKeyCandidates(goos, canonArch string) []string {
	keys := []string{goos + "/" + canonArch}
	switch canonArch {
	case "amd64":
		keys = append(keys, goos+"/x86_64")
	case "arm64":
		keys = append(keys, goos+"/aarch64")
	}
	return keys
}
