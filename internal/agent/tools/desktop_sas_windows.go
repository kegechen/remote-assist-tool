//go:build windows

package tools

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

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
//  1. 组策略「交互式登录: 在不登录的情况下发送安全注意序列」允许：注册表
//     HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System\SoftwareSASGeneration
//     为位掩码（0 = 禁止，1 = 允许服务，2 = 允许具备 uiAccess 的辅助功能应用，3 = 两者均允许）；
//  2. 权限匹配：服务路径（SendSAS(FALSE)）需要令牌启用 SeTcbPrivilege（LocalSystem）；
//     应用路径（SendSAS(TRUE)）需要令牌具备 TokenUIAccess=1（已签名且 manifest 声明 uiAccess="true"）。
//
// 因此 share 以 `remote service` 方式（LocalSystem）且策略为 1 或 3 时能真正生效；
// 普通前台进程调用会被提前拦截并给出清晰指引，避免因 SendSAS 返回 VOID 而静默假成功。

var (
	sasOnce       sync.Once
	sasCtor       *windows.LazyDLL
	sasErr        error
	advapi32SAS   = windows.NewLazySystemDLL("advapi32.dll")
	pAdjustPrivs  = advapi32SAS.NewProc("AdjustTokenPrivileges")
	sasEpoch      = time.Now()
	sasLastSentNs atomic.Int64 // 相对 sasEpoch 的单调纳秒（+1 偏移使 0 表示从未发送）
)

const (
	// SoftwareSASGeneration 位掩码：bit0=服务(1)，bit1=辅助功能应用(2)，3=两者均允许。
	softwareSASMaskServices uint64 = 1
	softwareSASMaskApps     uint64 = 2
	// sasMinInterval 防止短时间重复连点 SAS 造成系统异常。
	sasMinInterval = 500 * time.Millisecond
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

// sasShouldThrottle 使用单调时钟限制连续发送 SAS 的最小间隔（500ms），避免连点风暴且不受挂钟回拨影响。
func sasShouldThrottle(now time.Time) bool {
	// 仅用 time.Since/Sub 的单调差值，+1 保证首次标记非零。
	cur := int64(now.Sub(sasEpoch)) + 1
	if cur < 1 {
		cur = 1
	}
	for {
		prev := sasLastSentNs.Load()
		if prev > 0 && cur >= prev && time.Duration(cur-prev) < sasMinInterval {
			return true
		}
		if sasLastSentNs.CompareAndSwap(prev, cur) {
			return false
		}
	}
}

// resolveSASCall 根据组策略位掩码与进程权限决定 SendSAS 的 AsUser 参数；不满足前置条件时返回明确错误。
func resolveSASCall(policy uint64, policyErr error, hasTcb, hasUIAccess bool) (uintptr, error) {
	if hasTcb {
		if policyErr == nil && (policy&softwareSASMaskServices) == 0 {
			return 0, fmt.Errorf("SendSAS 被系统策略禁止：组策略「交互式登录: 在不登录的情况下发送安全注意序列」未允许服务发送 SAS"+
				"（SoftwareSASGeneration=%d，需包含服务位 1 或 3）", policy)
		}
		return 0, nil // AsUser=FALSE：服务路径
	}
	if hasUIAccess {
		if policyErr == nil && (policy&softwareSASMaskApps) == 0 {
			return 0, fmt.Errorf("SendSAS 被系统策略禁止：组策略未允许辅助功能应用发送 SAS"+
				"（SoftwareSASGeneration=%d，需包含应用位 2 或 3）", policy)
		}
		return 1, nil // AsUser=TRUE：uiAccess 应用路径
	}
	if policyErr == nil && policy == 0 {
		return 0, fmt.Errorf("SendSAS 被系统策略禁止：SoftwareSASGeneration=0（请以 `remote service` 运行并将策略设为 1 或 3）")
	}
	return 0, errors.New("SendSAS 需要 SeTcbPrivilege（或具备 uiAccess 的签名应用）；请以 `remote service`（LocalSystem）方式运行 share")
}

// winSendSAS 请求 winlogon 合成一次 Ctrl+Alt+Del。
// 遵循最小特权原则：先只读检查是否持有 SeTcbPrivilege 与策略位掩码，仅在真正调用 SendSAS
// 的瞬间临时启用，调用结束立即在 defer 中关闭，避免进程及派生子进程永久携带最高特权。
func winSendSAS() error {
	policy, policyErr := softwareSASGeneration()
	hasTcb, wasEnabled := tokenHasTcbPrivilege()
	hasUI := false
	if !hasTcb {
		hasUI = tokenHasUIAccess()
	}
	asUser, err := resolveSASCall(policy, policyErr, hasTcb, hasUI)
	if err != nil {
		return err
	}
	d, err := sasDLL()
	if err != nil {
		return fmt.Errorf("加载 sas.dll 失败: %w", err)
	}
	proc := d.NewProc("SendSAS")
	if err := proc.Find(); err != nil {
		return fmt.Errorf("查找 SendSAS 入口失败: %w", err)
	}
	if sasShouldThrottle(time.Now()) {
		return nil
	}
	if asUser == 0 && !wasEnabled {
		if !setTcbPrivilege(true) {
			return errors.New("启用 SeTcbPrivilege 失败")
		}
		defer setTcbPrivilege(false)
	}
	// Win32 原型为 VOID WINAPI SendSAS(BOOL AsUser)，无返回值；不得拿 RAX 残留值判成败。
	_, _, _ = proc.Call(asUser)
	return nil
}

// tokenHasTcbPrivilege 只读查询当前进程令牌是否持有 SeTcbPrivilege（以及它是否本来就已启用）。
func tokenHasTcbPrivilege() (present, enabled bool) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false, false
	}
	defer tok.Close()
	luid, err := tokenLUID(tok, "SeTcbPrivilege")
	if err != nil {
		return false, false
	}
	var need uint32
	_ = windows.GetTokenInformation(tok, windows.TokenPrivileges, nil, 0, &need)
	if need == 0 {
		return false, false
	}
	buf := make([]byte, need)
	if err := windows.GetTokenInformation(tok, windows.TokenPrivileges, &buf[0], need, &need); err != nil {
		return false, false
	}
	tp := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0]))
	if tp.PrivilegeCount == 0 {
		return false, false
	}
	privs := unsafe.Slice(&tp.Privileges[0], tp.PrivilegeCount)
	for _, p := range privs {
		if p.Luid == luid {
			return true, p.Attributes&windows.SE_PRIVILEGE_ENABLED != 0
		}
	}
	return false, false
}

// setTcbPrivilege 在当前进程令牌上启用或关闭 SeTcbPrivilege。
func setTcbPrivilege(enable bool) bool {
	var tok windows.Token
	if err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY,
		&tok,
	); err != nil {
		return false
	}
	defer tok.Close()
	luid, err := tokenLUID(tok, "SeTcbPrivilege")
	if err != nil {
		return false
	}
	var attrs uint32
	if enable {
		attrs = windows.SE_PRIVILEGE_ENABLED
	}
	tp := windows.Tokenprivileges{
		PrivilegeCount: 1,
		Privileges: [1]windows.LUIDAndAttributes{{
			Luid:       luid,
			Attributes: attrs,
		}},
	}
	r1, _, e1 := pAdjustPrivs.Call(
		uintptr(tok),
		0,
		uintptr(unsafe.Pointer(&tp)),
		0,
		0,
		0,
	)
	return r1 != 0 && e1 == windows.ERROR_SUCCESS
}

// tokenHasUIAccess 查询当前进程令牌是否开启 TokenUIAccess（SendSAS(TRUE) 的硬门槛）。
func tokenHasUIAccess() bool {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false
	}
	defer tok.Close()
	var uiAccess uint32
	var retLen uint32
	if err := windows.GetTokenInformation(
		tok,
		windows.TokenUIAccess,
		(*byte)(unsafe.Pointer(&uiAccess)),
		uint32(unsafe.Sizeof(uiAccess)),
		&retLen,
	); err != nil {
		return false
	}
	return uiAccess != 0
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
