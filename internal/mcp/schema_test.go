package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSchemasAreValidJSON InputSchema 是手写的 json.RawMessage，写错一个转义，
// tools/list 整个响应都会序列化失败——宿主看到的是 MCP server 没有任何工具。
func TestSchemasAreValidJSON(t *testing.T) {
	for _, s := range AllSchemas() {
		if !json.Valid(s.InputSchema) {
			t.Fatalf("%s 的 inputSchema 不是合法 JSON: %s", s.Name, s.InputSchema)
		}
	}
}

// TestConnectSchemaDeclaresMinProto connect 的 schema 设了 additionalProperties:false，
// 不声明 min_proto 的话，严格校验参数的宿主会在发出调用前就把它拦下。
func TestConnectSchemaDeclaresMinProto(t *testing.T) {
	for _, s := range AllSchemas() {
		if s.Name != "connect" {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(s.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		p, ok := schema.Properties["min_proto"]
		if !ok {
			t.Fatal("connect schema 缺少 min_proto")
		}
		if len(p.Enum) != 2 || p.Enum[0] != "1" || p.Enum[1] != "2" {
			t.Fatalf("min_proto 的 enum 应为 [1 2]，实际 %v", p.Enum)
		}
		return
	}
	t.Fatal("没有 connect 工具")
}

// TestEveryToolHasAnnotations 新增工具时必须显式登记注解：漏了不会报错，但宿主的
// 自动放行/确认逻辑会静默退回"有副作用、非只读"的默认，等于白做。
func TestEveryToolHasAnnotations(t *testing.T) {
	for _, s := range AllSchemas() {
		if toolAnnotations[s.Name] == nil {
			t.Errorf("%s 没有登记注解", s.Name)
		}
		if s.Annotations == nil {
			t.Errorf("%s 的 Schema 没有带上注解", s.Name)
		}
	}
}

// TestAnnotationHints 钉住几个必须成立的判断：只读工具必须 readOnlyHint 且不得
// destructive；破坏性工具必须 destructive。
func TestAnnotationHints(t *testing.T) {
	byName := map[string]*Annotations{}
	for _, s := range AllSchemas() {
		byName[s.Name] = s.Annotations
	}
	readOnly := []string{"read_file", "list_dir", "stat", "glob", "grep", "process_list", "tail_log"}
	for _, n := range readOnly {
		a := byName[n]
		if a == nil || a.ReadOnlyHint == nil || !*a.ReadOnlyHint {
			t.Errorf("%s 应为 readOnlyHint=true", n)
		}
		if a.DestructiveHint != nil && *a.DestructiveHint {
			t.Errorf("%s 只读却标了 destructiveHint", n)
		}
	}
	destructive := []string{"exec", "write_file", "process_kill", "input", "pty_open", "pty_write", "pty_close", "upload_file"}
	for _, n := range destructive {
		a := byName[n]
		if a == nil || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s 应为 destructiveHint=true", n)
		}
		if a.ReadOnlyHint != nil && *a.ReadOnlyHint {
			t.Errorf("%s 破坏性却标了 readOnlyHint", n)
		}
	}

	// screen_capture 必须是"不标只读"的：截图确实不改远端状态，但会把屏幕全部内容
	// （可能含密码/私信）读走。标 readOnlyHint 会让宿主免确认、反复截屏，隐私上不可接受。
	// destructiveHint 也不显式写：规范缺省即 true，宿主会要求确认，正是想要的；
	// 显式写 true 只是重复缺省，写 false 会让宿主放行。这里钉住"两位都不声明"。
	if a := byName["screen_capture"]; a == nil || a.ReadOnlyHint != nil || a.DestructiveHint != nil {
		t.Errorf("screen_capture 不应声明 readOnlyHint/destructiveHint（前者会免确认截屏，后者无用）")
	}
}

// TestAnnotationsDeepCopied 确认 AllSchemas 返回的是注解的独立副本：改动其中一份
// 的字段（含全部 *bool 指向的值）不影响下一次调用，避免调用方无意间污染全局注解表。
func TestAnnotationsDeepCopied(t *testing.T) {
	type snap struct {
		title       string
		readOnly    *bool
		destructive *bool
		idempotent  *bool
		openWorld   *bool
	}
	copyBool := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	before := map[string]snap{}
	for _, s := range AllSchemas() {
		if s.Annotations == nil {
			continue
		}
		before[s.Name] = snap{
			title:       s.Annotations.Title,
			readOnly:    copyBool(s.Annotations.ReadOnlyHint),
			destructive: copyBool(s.Annotations.DestructiveHint),
			idempotent:  copyBool(s.Annotations.IdempotentHint),
			openWorld:   copyBool(s.Annotations.OpenWorldHint),
		}
		if s.Annotations.ReadOnlyHint != nil {
			*s.Annotations.ReadOnlyHint = !*s.Annotations.ReadOnlyHint
		}
		if s.Annotations.DestructiveHint != nil {
			*s.Annotations.DestructiveHint = !*s.Annotations.DestructiveHint
		}
		if s.Annotations.IdempotentHint != nil {
			*s.Annotations.IdempotentHint = !*s.Annotations.IdempotentHint
		}
		if s.Annotations.OpenWorldHint != nil {
			*s.Annotations.OpenWorldHint = !*s.Annotations.OpenWorldHint
		}
		s.Annotations.Title = "MUTATED"
	}
	sameBoolPtr := func(a, b *bool) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		return *a == *b
	}
	for _, s := range AllSchemas() {
		want, ok := before[s.Name]
		if !ok {
			continue
		}
		if s.Annotations == nil {
			t.Fatalf("%s 注解意外变为 nil", s.Name)
		}
		if s.Annotations.Title != want.title {
			t.Errorf("%s 的 Title 被污染: got %q want %q", s.Name, s.Annotations.Title, want.title)
		}
		if !sameBoolPtr(s.Annotations.ReadOnlyHint, want.readOnly) {
			t.Errorf("%s 的 ReadOnlyHint 被污染", s.Name)
		}
		if !sameBoolPtr(s.Annotations.DestructiveHint, want.destructive) {
			t.Errorf("%s 的 DestructiveHint 被污染", s.Name)
		}
		if !sameBoolPtr(s.Annotations.IdempotentHint, want.idempotent) {
			t.Errorf("%s 的 IdempotentHint 被污染", s.Name)
		}
		if !sameBoolPtr(s.Annotations.OpenWorldHint, want.openWorld) {
			t.Errorf("%s 的 OpenWorldHint 被污染", s.Name)
		}
	}
}

// TestReceiptNoteAttached 确认回执语义确实拼进了描述（而不是只存在于注释里）。
func TestReceiptNoteAttached(t *testing.T) {
	want := map[string]string{
		"input":        "does NOT mean the remote application reacted",
		"process_kill": "Confirm with process_list",
		"exec":         "not what it changed on disk",
	}
	for _, s := range AllSchemas() {
		sub, ok := want[s.Name]
		if !ok {
			continue
		}
		if !strings.Contains(s.Description, sub) {
			t.Errorf("%s 的描述缺少回执语义尾注（找不到 %q）", s.Name, sub)
		}
	}
}

// TestAnnotationsMarshalOmitted 没声明的位必须真的从 JSON 里消失，而不是写成 false：
// 写成 false 与"没声明"在规范里语义不同（destructiveHint 缺省 true）。
func TestAnnotationsMarshalOmitted(t *testing.T) {
	b, err := json.Marshal(Schema{Name: "x", Description: "d", InputSchema: json.RawMessage(`{}`), Annotations: &Annotations{ReadOnlyHint: boolPtr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "destructiveHint") {
		t.Fatalf("未声明 destructiveHint 却出现了: %s", b)
	}
	if !strings.Contains(string(b), `"readOnlyHint":true`) {
		t.Fatalf("readOnlyHint 丢失: %s", b)
	}
	// 整个 annotations 为 nil 时字段必须消失。
	b, _ = json.Marshal(Schema{Name: "x"})
	if strings.Contains(string(b), "annotations") {
		t.Fatalf("nil 注解不应出现: %s", b)
	}
}
