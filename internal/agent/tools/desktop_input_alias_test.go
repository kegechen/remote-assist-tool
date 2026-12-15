package tools

import (
	"sort"
	"strings"
	"testing"
)

// 归一的唯一安全前提：归一目标必须是**所有平台**都能解析的写法。
// 平台解析函数带 build tag，这里用三份"平台认得的名字"清单做静态比对，
// 任何平台上都跑得起来，也覆盖了 Linux 这张最小的表。

// linuxNamedKeys 拷自 desktop_linux.go 的 x11NamedKeys（去掉别名，只留作为 target 合法的名字）。
// 若那边新增/删除键名，本清单要同步——两边不一致时测试会立刻变红，这正是它存在的意义。
var linuxNamedKeys = []string{
	"backspace", "tab", "enter", "escape", "esc",
	"delete", "insert", "home", "end", "pageup", "pagedown",
	"arrowleft", "arrowup", "arrowright", "arrowdown",
	"shift", "control", "alt", "meta", "os", "capslock",
	"contextmenu", "pause", "printscreen", "space", " ", "scrolllock",
	"shiftleft", "shiftright", "controlleft", "controlright",
	"altleft", "altright", "metaleft", "superleft", "metaright", "superright",
}

// windowsNamedKeys 从 desktop_windows.go 的 namedKeys 取（同样只用于比对名字，不比对码值）。
var windowsNamedKeys = []string{
	"backspace", "tab", "enter", "shift", "control", "alt",
	"pause", "capslock", "escape", "esc", " ", "space",
	"pageup", "pagedown", "end", "home",
	"arrowleft", "arrowup", "arrowright", "arrowdown",
	"printscreen", "insert", "delete",
	"meta", "os", "contextmenu", "scrolllock",
	"shiftleft", "shiftright", "controlleft", "controlright",
	"altleft", "altright", "metaleft", "metaright", "winleft", "winright",
	"super", "superleft", "superright",
}

var platformKeySets = map[string][]string{
	"linux":   linuxNamedKeys,
	"windows": windowsNamedKeys,
}

func inSet(set []string, name string) bool {
	for _, s := range set {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return false
}

// TestAliasTargetsResolvableEverywhere 归一目标必须在所有平台的名字表里。
// 只检查当前测试平台是不够的：Linux 的键名表最小，漏了它就会在 Linux 上留下抬不起来的键。
func TestAliasTargetsResolvableEverywhere(t *testing.T) {
	names := make([]string, 0, len(keyAlias))
	for a := range keyAlias {
		names = append(names, a)
	}
	sort.Strings(names)

	for _, alias := range names {
		target := keyAlias[alias]
		if next, ok := keyAlias[strings.ToLower(target)]; ok {
			t.Errorf("别名 %q → %q 又被映射到 %q，归一必须一步到位", alias, target, next)
		}
		if got := canonKey(target); got != target {
			t.Errorf("归一目标 %q 不幂等：canonKey(%q)=%q", target, target, got)
		}
		for platform, set := range platformKeySets {
			// 只需保证归一目标可注入。别名本身在别的平台上能否注入由前端决定（见下）：
			// 但它们绝不能在没有归一目标的平台上被记成"按着"，否则收尾时抬不起来。
			if !inSet(set, target) {
				t.Errorf("%s 无法注入归一目标 %q（别名 %q 的），该平台上的键将永远抬不起来", platform, target, alias)
			}
		}
		if _, _, ok := macKeyCode(target); !ok {
			t.Errorf("macOS macKeyCode 无法解析归一目标 %q（别名 %q 的）", target, alias)
		}
		if _, ok := evdevKeycodeForKey(target); !ok {
			t.Errorf("Linux Wayland evdevKeycodeForKey 无法解析归一目标 %q（别名 %q 的）", target, alias)
		}
	}
}

// 每个被当作修饰键处理的写法，归一后必须仍是修饰键，且在各平台可注入。
func TestModifierKeysResolvableAndStable(t *testing.T) {
	for _, k := range []string{
		"Control", "ControlLeft", "ControlRight", "Ctrl", "CtrlRight",
		"Shift", "ShiftLeft", "ShiftRight",
		"Alt", "AltLeft", "AltRight", "Option", "OptionRight", "AltGraph",
		"Meta", "MetaLeft", "MetaRight", "Command", "CommandRight",
		"WinLeft", "WinRight", "OS", "Super", "SuperLeft", "SuperRight",
	} {
		if !isModifierKey(k) {
			t.Errorf("%q 应被识别为修饰键", k)
		}
		c := canonKey(k)
		if !isModifierKey(c) {
			t.Errorf("%q 归一成 %q 后不再是修饰键", k, c)
		}
		for platform, set := range platformKeySets {
			if !inSet(set, c) {
				t.Errorf("%s 无法注入归一后的修饰键 %q（来自 %q）", platform, c, k)
			}
		}
		if _, _, ok := macKeyCode(c); !ok {
			t.Errorf("macOS macKeyCode 无法解析归一后的修饰键 %q（来自 %q）", c, k)
		}
		if _, ok := evdevKeycodeForKey(c); !ok {
			t.Errorf("Linux Wayland evdevKeycodeForKey 无法解析归一后的修饰键 %q（来自 %q）", c, k)
		}
	}
}

// 旧版 v1 端可能发全小写键名（control/shift/ctrl）。必须大小写不敏感地归一到规范名，
// 否则 key_down "Control" 与 key_up "control" 配不上对，账上留下抬不掉的残余。
func TestCanonKeyCaseInsensitive(t *testing.T) {
	pairs := []struct{ down, up string }{
		{"Control", "control"},
		{"Shift", "shift"},
		{"Alt", "alt"},
		{"Meta", "meta"},
		{"ControlLeft", "controlleft"},
	}
	for _, p := range pairs {
		a, b := canonKey(p.down), canonKey(p.up)
		if a != b {
			t.Errorf("%q 与 %q 归一到不同名字（%q vs %q），pair 会失败", p.down, p.up, a, b)
		}
		if !isModifierKey(p.up) {
			t.Errorf("小写修饰键 %q 必须被识别为修饰键", p.up)
		}
	}
	// 全小写写法也要落到各平台都认的规范名，且左右侧修饰键保持独立不折叠。
	for in, want := range map[string]string{
		"control": "Control", "ctrl": "Control", "controlleft": "Control",
		"controlright": "ControlRight", "ctrlright": "ControlRight",
		"shift": "Shift", "shiftright": "ShiftRight",
		"alt": "Alt", "altright": "AltRight", "optionright": "AltRight",
		"meta": "Meta", "super": "Meta", "winleft": "Meta", "superleft": "Meta",
		"metaright": "MetaRight", "commandright": "MetaRight", "winright": "MetaRight", "superright": "MetaRight",
	} {
		if got := canonKey(in); got != want {
			t.Errorf("canonKey(%q)=%q, want %q", in, got, want)
		}
		if !inSet(linuxNamedKeys, want) {
			t.Errorf("归一目标 %q 在 Linux 上不可注入", want)
		}
	}
}

// 修饰键集合与别名表不能互相矛盾：别名的目标若本身不是修饰键，会把修饰键降级成普通键。
func TestAliasTargetsKeepModifierClass(t *testing.T) {
	for alias, target := range keyAlias {
		if isModifierKey(alias) && !isModifierKey(target) {
			t.Errorf("别名 %q 是修饰键，但归一目标 %q 不是", alias, target)
		}
	}
}
