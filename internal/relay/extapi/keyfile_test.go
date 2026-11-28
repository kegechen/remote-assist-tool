package extapi

import (
	"bytes"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 测试基础设施 ----

// logBuffer 是并发安全的日志缓冲：替换标准 log 的输出，测试结束时恢复。
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// count 返回日志里含 substr 的行数。
func (b *logBuffer) count(substr string) int {
	n := 0
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(b)
	t.Cleanup(func() {
		log.SetOutput(prev)
		log.SetFlags(flags)
	})
	return b
}

func mustKey(t *testing.T) relayext.Key {
	t.Helper()
	k, err := relayext.NewKey()
	if err != nil {
		t.Fatalf("new key: %v", err)
	}
	return k
}

// writeKeyFile 写密钥文件（0600，Unix 上的权限校验要求）。
func writeKeyFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod key file: %v", err)
	}
}

func newTestKeyStore(path string) (*keyStore, *fakeClock) {
	fc := newFakeClock()
	return newKeyStore(path, fc.Now, DefaultKeyReload), fc
}

// ---- 加载与格式 ----

// TestKeyStoreLoadsValidKey 合法密钥文件（64 个十六进制 + 换行）读成同一把密钥。
func TestKeyStoreLoadsValidKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	k := mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k))
	ks, _ := newTestKeyStore(path)
	got, ok := ks.snapshot()
	if !ok || got != k {
		t.Fatalf("snapshot = (%v, %v)，应读到写入的密钥", got == k, ok)
	}
}

// TestKeyStoreRejectsInvalidContent 空、短、长、非十六进制、全零、结尾多余空白一律无效：
// 从未读到有效密钥时 snapshot 报告不可用（所有请求 401）。
func TestKeyStoreRejectsInvalidContent(t *testing.T) {
	valid := string(relayext.EncodeKeyFile(mustKey(t)))
	cases := map[string]string{
		"empty":     "",
		"newline":   "\n",
		"short":     valid[:62] + "\n",
		"long":      strings.TrimSuffix(valid, "\n") + "00\n",
		"not hex":   "zz" + valid[2:],
		"all zero":  strings.Repeat("0", 64) + "\n",
		"two lines": valid + "\n",
		"spaces":    strings.TrimSuffix(valid, "\n") + " \n",
		"oversize":  strings.Repeat("a", 4096),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ext-api.key")
			writeKeyFile(t, path, []byte(content))
			ks, _ := newTestKeyStore(path)
			if _, ok := ks.snapshot(); ok {
				t.Fatalf("内容 %q 不应被当作有效密钥", name)
			}
		})
	}
}

// TestKeyStoreMissingFileThenFixed 密钥文件不存在时所有请求不可用；文件补上后在重读
// 间隔之后热换生效，不用重启。
func TestKeyStoreMissingFileThenFixed(t *testing.T) {
	logs := captureLog(t)
	path := filepath.Join(t.TempDir(), "ext-api.key")
	ks, fc := newTestKeyStore(path)
	if _, ok := ks.snapshot(); ok {
		t.Fatal("文件不存在时不应有可用密钥")
	}
	if logs.count("ext api: key file") != 1 {
		t.Fatalf("不可用应记一条日志，实际：\n%s", logs.String())
	}
	k := mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k))
	fc.Advance(DefaultKeyReload + time.Millisecond)
	got, ok := ks.snapshot()
	if !ok || got != k {
		t.Fatal("补上文件后应热换到新密钥")
	}
}

// ---- 热换 ----

// TestKeyStoreReloadsOnlyAfterInterval 距上次读取不超过重读间隔时不读文件；超过后读到
// 新内容。
func TestKeyStoreReloadsOnlyAfterInterval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	k1, k2 := mustKey(t), mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k1))
	ks, fc := newTestKeyStore(path)
	if got, _ := ks.snapshot(); got != k1 {
		t.Fatal("应先读到 k1")
	}
	writeKeyFile(t, path, relayext.EncodeKeyFile(k2))
	fc.Advance(DefaultKeyReload / 2)
	if got, _ := ks.snapshot(); got != k1 {
		t.Fatal("重读间隔内不应重读文件")
	}
	fc.Advance(DefaultKeyReload)
	if got, ok := ks.snapshot(); !ok || got != k2 {
		t.Fatal("超过重读间隔后应换成 k2")
	}
}

// TestKeyStoreComparesContentNotMetadata 换密钥后把 mtime 改回原值（大小也相同）：
// 仍然热换——按内容比较，不依赖 mtime / size。
func TestKeyStoreComparesContentNotMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	k1, k2 := mustKey(t), mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k1))
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ks, fc := newTestKeyStore(path)
	if got, _ := ks.snapshot(); got != k1 {
		t.Fatal("应先读到 k1")
	}
	writeKeyFile(t, path, relayext.EncodeKeyFile(k2))
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	fc.Advance(DefaultKeyReload + time.Millisecond)
	if got, ok := ks.snapshot(); !ok || got != k2 {
		t.Fatal("内容变了（mtime、大小不变）也应热换")
	}
}

// TestKeyStoreInvalidReplacementKeepsPreviousKey 新内容无效时继续用上一份有效密钥，同一
// 问题只记一次日志；之后换成新的有效密钥照常生效。
func TestKeyStoreInvalidReplacementKeepsPreviousKey(t *testing.T) {
	logs := captureLog(t)
	path := filepath.Join(t.TempDir(), "ext-api.key")
	k1, k2 := mustKey(t), mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k1))
	ks, fc := newTestKeyStore(path)
	if got, _ := ks.snapshot(); got != k1 {
		t.Fatal("应先读到 k1")
	}
	writeKeyFile(t, path, []byte("not a key\n"))
	for i := 0; i < 3; i++ {
		fc.Advance(DefaultKeyReload + time.Millisecond)
		if got, ok := ks.snapshot(); !ok || got != k1 {
			t.Fatalf("第 %d 次重读：新内容无效时应继续用 k1", i+1)
		}
	}
	if n := logs.count("unusable"); n != 1 {
		t.Fatalf("同一问题应只记一次日志，实际 %d 次：\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "not a key") {
		t.Fatal("日志不应带出密钥文件内容")
	}
	writeKeyFile(t, path, relayext.EncodeKeyFile(k2))
	fc.Advance(DefaultKeyReload + time.Millisecond)
	if got, ok := ks.snapshot(); !ok || got != k2 {
		t.Fatal("换成有效的 k2 后应生效")
	}
}

// TestKeyStoreRejectsDirectory 路径是目录（不是普通文件）时按无效处理。
func TestKeyStoreRejectsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	ks, _ := newTestKeyStore(path)
	if _, ok := ks.snapshot(); ok {
		t.Fatal("目录不能当作密钥文件")
	}
}

// ---- 生成 ----

// listOthers 列出目录里除 keep 以外的文件（检查临时文件是否清理干净）。
func listOthers(t *testing.T, dir, keep string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if e.Name() != keep {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestEnsureKeyFileGenerates 文件不存在时生成：64 个小写十六进制 + 换行，可解析；Unix 上
// 权限 0600；不留临时文件。
func TestEnsureKeyFileGenerates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ext-api.key")
	generated, err := ensureKeyFile(path)
	if err != nil || !generated {
		t.Fatalf("ensureKeyFile = (%v, %v)，应生成新文件", generated, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 65 || data[64] != '\n' || strings.ToLower(string(data)) != string(data) {
		t.Fatalf("生成的内容格式不对：%d 字节", len(data))
	}
	if _, err := relayext.ParseKeyFile(data); err != nil {
		t.Fatalf("生成的密钥应可解析: %v", err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("生成的密钥文件权限 = %#o，应为 0600", perm)
		}
	}
	if others := listOthers(t, dir, "ext-api.key"); len(others) != 0 {
		t.Fatalf("不应留下临时文件: %v", others)
	}
}

// TestEnsureKeyFileKeepsExisting 文件已存在（不论内容是否有效）时不覆盖。
func TestEnsureKeyFileKeepsExisting(t *testing.T) {
	for name, content := range map[string][]byte{
		"valid":   relayext.EncodeKeyFile(mustKey(t)),
		"invalid": []byte("garbage"),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ext-api.key")
			writeKeyFile(t, path, content)
			generated, err := ensureKeyFile(path)
			if err != nil || generated {
				t.Fatalf("ensureKeyFile = (%v, %v)，已存在时不应生成", generated, err)
			}
			got, _ := os.ReadFile(path)
			if !bytes.Equal(got, content) {
				t.Fatal("已存在的密钥文件不应被覆盖")
			}
		})
	}
}

// stubRename 替换「不覆盖改名」的实现，测试结束时恢复。
func stubRename(t *testing.T, fn func(oldpath, newpath string) error) {
	t.Helper()
	prev := renameNoReplaceFn
	renameNoReplaceFn = fn
	t.Cleanup(func() { renameNoReplaceFn = prev })
}

// TestEnsureKeyFileLosesRaceToExisting 改名前别人已经生成了目标：用别人的，不覆盖，
// 删掉自己的临时文件。
func TestEnsureKeyFileLosesRaceToExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ext-api.key")
	theirs := relayext.EncodeKeyFile(mustKey(t))
	stubRename(t, func(oldpath, newpath string) error {
		writeKeyFile(t, newpath, theirs) // 另一个进程抢先生成
		return renameNoReplace(oldpath, newpath)
	})
	generated, err := ensureKeyFile(path)
	if err != nil || generated {
		t.Fatalf("ensureKeyFile = (%v, %v)，目标已被别人生成时应直接用它", generated, err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, theirs) {
		t.Fatal("不应覆盖别人生成的密钥文件")
	}
	if others := listOthers(t, dir, "ext-api.key"); len(others) != 0 {
		t.Fatalf("应删掉自己的临时文件: %v", others)
	}
}

// TestEnsureKeyFileFallsBackWithoutHardLinks 文件系统不支持硬链接时退回 O_CREAT|O_EXCL
// 直接创建目标。
func TestEnsureKeyFileFallsBackWithoutHardLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ext-api.key")
	stubRename(t, func(oldpath, newpath string) error { return unsupportedLinkErr(oldpath, newpath) })
	generated, err := ensureKeyFile(path)
	if err != nil || !generated {
		t.Fatalf("ensureKeyFile = (%v, %v)，应退回直接创建", generated, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relayext.ParseKeyFile(data); err != nil {
		t.Fatalf("退回路径生成的密钥应可解析: %v", err)
	}
	if others := listOthers(t, dir, "ext-api.key"); len(others) != 0 {
		t.Fatalf("应删掉临时文件: %v", others)
	}
}

// TestEnsureKeyFileOtherErrorFails 其他改名错误按生成失败返回，不留目标与临时文件。
func TestEnsureKeyFileOtherErrorFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ext-api.key")
	boom := errors.New("boom")
	stubRename(t, func(oldpath, newpath string) error {
		return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: boom}
	})
	generated, err := ensureKeyFile(path)
	if !errors.Is(err, boom) || generated {
		t.Fatalf("ensureKeyFile = (%v, %v)，应返回改名错误", generated, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("失败时不应留下目标文件: %v", err)
	}
	if others := listOthers(t, dir, "ext-api.key"); len(others) != 0 {
		t.Fatalf("应删掉临时文件: %v", others)
	}
}

// TestRenameNoReplaceRefusesExisting 平台实现：目标已存在时失败（fs.ErrExist）且目标不变；
// 目标不存在时改名到位、源文件消失。
func TestRenameNoReplaceRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	src, dst, fresh := filepath.Join(dir, "src"), filepath.Join(dir, "dst"), filepath.Join(dir, "fresh")
	writeKeyFile(t, src, []byte("source"))
	writeKeyFile(t, dst, []byte("target"))
	err := renameNoReplace(src, dst)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("目标已存在时应返回 fs.ErrExist，实际 %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "target" {
		t.Fatal("目标不应被覆盖")
	}
	if err := renameNoReplace(src, fresh); err != nil {
		t.Fatalf("目标不存在时应成功: %v", err)
	}
	if got, _ := os.ReadFile(fresh); string(got) != "source" {
		t.Fatal("改名后内容不对")
	}
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("改名后源文件应消失")
	}
}
