//go:build windows

package tools

import (
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Ctrl+Alt+Del（SAS）注入。
//
// 普通键盘事件到不了「安全注意序列」：这是 Windows 设计上把登录/锁屏/任务管理器
// 与用户态输入隔开的边界，SendInput 无法伪造 Ctrl+Alt+Del。唯一受支持的入口是
// sas.dll 的 SendSAS(FALSE)，它把请求交给 winlogon，由系统自己合成 SAS。
//
// 调用 SendSAS 的门槛（缺一不可）：
//  1. 调用进程令牌里要启用 SeTcbPrivilege——通常只有 LocalSystem 拥有；
//  2. 组策略「交互式登录: 在不登录的情况下发送安全注意序列」要允许：注册表
//     HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System\SoftwareSASGeneration
//     的取值决定允许哪种进程发送（2 = 服务可发送，3 = 服务与普通应用都可发送；
//     缺省/0 表示禁止）。
//
// 因此 share 以 `remote service` 方式（LocalSystem）运行时能真正生效；普通用户前台
// 运行时会被系统拒绝。我们不去改组策略，也不假装成功——失败时把上述两条原因与
// 可操作的提示一并返回，让协助端知道为什么没反应。

var (
	sasOnce sync.Once
	sasCtor *windows.LazyDLL
	sasErr  error
)

const (
	// softwareSASGeneration 策略允许“服务”发送 SAS。
	softwareSASGenServices = 2
	// softwareSASGenApps 同时允许服务与普通应用发送 SAS。
	softwareSASGenApps = 3
)

func sasDLL() (*windows.LazyDLL, error) {
	sasOnce.Do(func() {
		d := windows.NewLazySystemDLL("sas.dll")
		if err := d.Load(); err != nil {
			sasErr = err
			return
		}
		sasCtor = d
	})
	return sasCtor, sasErr
}

// winSendSAS 请求 winlogon 合成一次 Ctrl+Alt+Del。
func winSendSAS() error {
	policy, policyErr := softwareSASGeneration()
	if policyErr == nil && policy < softwareSASGenServices {
		return fmt.Errorf("SendSAS 被系统策略禁止：组策略「交互式登录: 在不登录的情况下发送安全注意序列」未允许服务发送 SAS"+
			"（SoftwareSASGeneration=%d，需为 2 或 3）", policy)
	}
	d, err := sasDLL()
	if err != nil {
		return fmt.Errorf("加载 sas.dll 失败: %w", err)
	}
	proc := d.NewProc("SendSAS")
	// SendSAS(AsUser=FALSE)：按 SYSTEM 身份发送，锁定/登录界面（Winlogon 桌面）都能收到。
	if r, _, e := proc.Call(0); r == 0 {
		if !enableTcbPrivilege() {
			return fmt.Errorf("SendSAS 失败：%v（需要 SeTcbPrivilege；share 以 `remote service` 方式运行才能发送 Ctrl+Alt+Del）", e)
		}
		return fmt.Errorf("SendSAS 失败：%v（进程已具备 SeTcbPrivilege，请确认组策略允许发送安全注意序列）", e)
	}
	return nil
}

// enableTcbPrivilege 尝试在当前进程令牌上启用 SeTcbPrivilege（已是 LocalSystem 时
// 该权限默认存在但未启用）。返回是否成功，仅用于拼错误提示，不影响成功路径。
func enableTcbPrivilege() bool {
	tok, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer tok.Close()
	luid, err := tokenLUID(tok, "SeTcbPrivilege")
	if err != nil {
		return false
	}
	tp := windows.Tokenprivileges{
		PrivilegeCount: 1,
		Privileges: [1]windows.LUIDAndAttributes{{
			Luid:       luid,
			Attributes: windows.SE_PRIVILEGE_ENABLED,
		}},
	}
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil) == nil
}

// tokenLUID 查询指定权限名对应的 LUID；未持有该权限时返回错误。
func tokenLUID(tok windows.Token, name string) (windows.LUID, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windows.LUID{}, err
	}
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, p, &luid); err != nil {
		return windows.LUID{}, err
	}
	return luid, nil
}

// softwareSASGeneration 读取 SoftwareSASGeneration 策略值。策略不存在返回 0（禁止）。
func softwareSASGeneration() (uint64, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return 0, nil
		}
		return 0, err
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("SoftwareSASGeneration")
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return 0, nil
		}
		return 0, err
	}
	return v, nil
}
