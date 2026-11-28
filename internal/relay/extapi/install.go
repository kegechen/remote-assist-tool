package extapi

import (
	"fmt"

	"github.com/remote-assist/tool/internal/relay"
)

// cmd/relay 的 --ext-* 参数与 Windows 服务配置的 ext_* 字段共用的默认值与取值范围
// （方案 §4.1）。范围外的值属于配置错误：relay 启动时报错退出，不同于运行期问题的
// 「不致命、降级继续」。
const (
	// DefaultKeyFileName 是没有显式给出密钥文件路径时，密钥文件在状态目录里的文件名。
	DefaultKeyFileName = "ext-api.key"

	// DefaultBufferMB 是事件内存缓冲上限的默认值（MiB）。
	DefaultBufferMB = 8
	// MinBufferMB / MaxBufferMB 是事件内存缓冲上限的取值范围（MiB，含两端）。
	MinBufferMB = 1
	MaxBufferMB = 256

	// DefaultSpillMB 是事件落盘上限的默认值（MiB）。
	DefaultSpillMB = 256
	// MinSpillMB / MaxSpillMB 是开启落盘时的取值范围（MiB，含两端）；0 表示不落盘。
	MinSpillMB = 16
	MaxSpillMB = 65536
)

// CheckBufferMB 校验事件内存缓冲上限（MiB）：MinBufferMB–MaxBufferMB。
func CheckBufferMB(mb int) error {
	if mb < MinBufferMB || mb > MaxBufferMB {
		return fmt.Errorf("event buffer must be between %d and %d MiB, got %d", MinBufferMB, MaxBufferMB, mb)
	}
	return nil
}

// CheckSpillMB 校验事件落盘上限（MiB）：0（不落盘）或 MinSpillMB–MaxSpillMB。
func CheckSpillMB(mb int) error {
	if mb != 0 && (mb < MinSpillMB || mb > MaxSpillMB) {
		return fmt.Errorf("event spill must be 0 (memory only) or between %d and %d MiB, got %d", MinSpillMB, MaxSpillMB, mb)
	}
	return nil
}

// Install 构造扩展接口宿主并登记到 srv（方案 §4.6.3 的装配）：先开启每会话中转流量计数
// （分钟流量样本与会话快照里的 relay_bytes 都依赖它，只在扩展接口开启时才分配计数器），
// 再 SetExtHost。必须在 srv 开始服务之前调用；之后 relay 在全部监听建立后 Open 宿主，
// 关停收尾时 Shutdown。
//
// 错误只来自 NewHost（监听地址、密钥文件路径不合格等）：此时 srv 不做任何改动，行为与
// 没有扩展接口时完全相同。
func Install(srv *relay.Server, cfg HostConfig) (*Host, error) {
	h, err := NewHost(srv, cfg)
	if err != nil {
		return nil, err
	}
	srv.EnableTrafficCounters()
	srv.SetExtHost(h)
	return h, nil
}
