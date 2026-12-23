package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

func TestParseMode(t *testing.T) {
	cases := map[string]Mode{"": ModeOff, "off": ModeOff, "stage": ModeStage, "AUTO": ModeAuto}
	for in, want := range cases {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseMode("sometimes"); err == nil {
		t.Error("ParseMode(sometimes) should fail")
	}
}

func TestNormalizeSHA256(t *testing.T) {
	good := strings.Repeat("aB", 32)
	if got := NormalizeSHA256(good); got != strings.ToLower(good) {
		t.Errorf("NormalizeSHA256 = %q", got)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63)} {
		if got := NormalizeSHA256(bad); got != "" {
			t.Errorf("NormalizeSHA256(%q) = %q, want empty", bad, got)
		}
	}
}

func updateInfo() proto.UpdateInfo {
	return proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   "https://downloads.example.test/remote-assist-cli-{os}-{arch}{ext}",
		SHA256ByPlatform: map[string]string{
			"linux/amd64": strings.Repeat("ab", 32),
			"linux/arm64": strings.Repeat("cd", 32),
		},
		SHA256:     strings.Repeat("ab", 32),
		AutoUpdate: true,
	}
}

func TestPlan(t *testing.T) {
	info := updateInfo()
	v, ok, reason := PlanWith("1.5.0", info, "linux", "amd64")
	if !ok {
		t.Fatalf("PlanWith should allow upgrade: %s", reason)
	}
	if v.Latest != "v1.6.0" || v.URL != "https://downloads.example.test/remote-assist-cli-linux-amd64" {
		t.Fatalf("plan = %+v", v)
	}

	// 已经是最新：不升级。
	if _, ok, _ := PlanWith("1.6.0", info, "linux", "amd64"); ok {
		t.Error("same version should not upgrade")
	}
	// 未声明允许：不升级。
	noAuto := info
	noAuto.AutoUpdate = false
	if _, ok, _ := PlanWith("1.5.0", noAuto, "linux", "amd64"); ok {
		t.Error("AutoUpdate=false should not upgrade")
	}
	// 校验和缺失：不升级。
	noSHA := info
	noSHA.SHA256, noSHA.SHA256ByPlatform = "", nil
	if _, ok, _ := PlanWith("1.5.0", noSHA, "linux", "amd64"); ok {
		t.Error("missing sha256 should not upgrade")
	}
	// 按平台给校验和：本平台有就升级，其它平台没有就不升级（不能借用别人的校验和）。
	byPlat := info
	byPlat.SHA256 = ""
	if _, ok, _ := PlanWith("1.5.0", byPlat, "linux", "arm64"); !ok {
		t.Error("platform sha256 should allow upgrade on that platform")
	}
	if _, ok, _ := PlanWith("1.5.0", byPlat, "darwin", "amd64"); ok {
		t.Error("platform without its own sha256 must not upgrade")
	}
	// 按平台分发的模板 + 单值校验和：仍然尝试（校验和对不上只会下载失败，绝不会装上
	// 未校验的产物）；否则只配一个 --sha256 的运维永远用不了自升级。
	single := info
	single.SHA256ByPlatform = nil
	if _, ok, reason := PlanWith("1.5.0", single, "linux", "amd64"); !ok {
		t.Errorf("single sha256 should still be attempted: %s", reason)
	}
	// 非 https 链接：不升级。
	badURL := info
	badURL.DownloadURL = "http://downloads.example.test/x-{os}-{arch}{ext}"
	if _, ok, _ := PlanWith("1.5.0", badURL, "linux", "amd64"); ok {
		t.Error("non-https url should not upgrade")
	}
	// 未发布平台：不升级。
	if _, ok, _ := PlanWith("1.5.0", info, "plan9", "amd64"); ok {
		t.Error("unreleased platform should not upgrade")
	}
	// 非正式版：不升级。
	pre := info
	pre.LatestVersion = "v1.6.0-rc1"
	if _, ok, _ := PlanWith("1.5.0", pre, "linux", "amd64"); ok {
		t.Error("prerelease should not upgrade")
	}
}

func TestCandidateNameAndVersionRoundTrip(t *testing.T) {
	name := CandidateName("v1.6.0")
	if !strings.HasPrefix(name, candidatePrefix) {
		t.Fatalf("name = %q", name)
	}
	ver := versionFromCandidate(strings.TrimSuffix(name, ".exe"))
	if ver != "v1.6.0" {
		t.Fatalf("versionFromCandidate(%q) = %q", name, ver)
	}
	// 路径注入被清洗。
	if got := CandidateName("../../evil"); strings.Contains(got, "/") || strings.Contains(got, `\`) {
		t.Fatalf("version not sanitized: %q", got)
	}
}

func TestFindStagedAndCleanup(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("cd", 32)

	// 当前版本 1.5.0：暂存 1.6.0（有效）与 1.4.0（更低，应被清理）。
	for _, ver := range []string{"v1.4.0", "v1.6.0"} {
		path := CandidatePath(dir, ver)
		if err := os.WriteFile(path, []byte("binary-"+ver), execMode()); err != nil {
			t.Fatal(err)
		}
		if err := WriteMeta(dir, ver, stagedMeta{Version: ver, SHA256: sha, StagedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	// 下载残片：刚写的不清（另一个进程可能正在下载，见 Cleanup 注释），
	// 停更超过一天的才清。
	freshPart := PartPath(dir, "v1.7.0")
	if err := os.WriteFile(freshPart, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	stalePart := PartPath(dir, "v1.8.0")
	if err := os.WriteFile(stalePart, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stalePart, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}

	staged, ok := FindStaged(dir, "1.5.0")
	if !ok || staged.Version != "v1.6.0" || staged.SHA256 != sha {
		t.Fatalf("FindStaged = %+v, %v", staged, ok)
	}

	Cleanup(dir, "1.5.0")
	if _, err := os.Stat(CandidatePath(dir, "v1.4.0")); !os.IsNotExist(err) {
		t.Error("old candidate should be removed")
	}
	if _, err := os.Stat(freshPart); err != nil {
		t.Error("fresh part file must not be removed (another process may be downloading it)")
	}
	if _, err := os.Stat(stalePart); !os.IsNotExist(err) {
		t.Error("stale part file should be removed")
	}
	if _, err := os.Stat(MetaPath(dir, "v1.6.0")); err != nil {
		t.Error("newer candidate metadata should be kept")
	}
}

func TestFindStagedRejectsMetaWithoutBinary(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ef", 32)
	if err := WriteMeta(dir, "v1.6.0", stagedMeta{Version: "v1.6.0", SHA256: sha}); err != nil {
		t.Fatal(err)
	}
	if _, ok := FindStaged(dir, "1.5.0"); ok {
		t.Error("metadata without binary must not be staged")
	}
}

func TestDownloadVerifiesSHA(t *testing.T) {
	payload := []byte("hello self-update")
	sum := sha256.Sum256(payload)
	goodSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	// httptest TLS 证书不受信：临时替换 Transport 以信任它。
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	path, err := Download(context.Background(), srv.URL, goodSHA, dir, "v1.6.0", nil)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("downloaded = %q, %v", got, err)
	}
	if _, ok := ReadMeta(dir, "v1.6.0"); !ok {
		t.Error("metadata should be written")
	}
	if info, err := os.Stat(path); err != nil {
		t.Errorf("candidate missing: %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("candidate not executable: %v", info.Mode())
	}

	// 校验和不符：失败并清掉残片。
	badSHA := strings.Repeat("00", 32)
	if _, err := Download(context.Background(), srv.URL, badSHA, dir, "v1.6.1", nil); err == nil {
		t.Fatal("bad sha should fail")
	}
	if _, err := os.Stat(PartPath(dir, "v1.6.1")); !os.IsNotExist(err) {
		t.Error("part file should be cleaned on failure")
	}
	if _, err := os.Stat(CandidatePath(dir, "v1.6.1")); !os.IsNotExist(err) {
		t.Error("candidate should not exist on failure")
	}
}

// TestDownloadTreatsMarkupAsTransient：代理/门户/杀软拦截页常回 200 + 小段 HTML。
// 这类响应必须按普通失败处理（runner 会重试，而不是一次判永久），否则一次瞬时拦截
// 就让该版本在本进程内再也升不上去。
func TestDownloadTreatsMarkupAsTransient(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>Access denied by proxy</body></html>")
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	_, err := Download(context.Background(), srv.URL, strings.Repeat("aa", 32), t.TempDir(), "v9.9.9", nil)
	if err == nil {
		t.Fatal("markup response should fail")
	}
	if errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("markup response must be a transient failure, not ErrChecksumMismatch: %v", err)
	}
}

func TestDownloadRejectsOversize(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "9999999999")
		_, _ = io.WriteString(w, "x")
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	if _, err := Download(context.Background(), srv.URL, strings.Repeat("aa", 32), t.TempDir(), "v9.9.9", nil); err == nil {
		t.Fatal("oversize download should fail")
	}
}

// stage 模式：下载校验后把候选装好，但不让位（不调 OnExit），本进程继续跑旧版。
func TestRunnerStageModeInstallsWithoutExit(t *testing.T) {
	payload := []byte("stage-mode")
	sum := sha256.Sum256(payload)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "remote")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	applied := make(chan string, 4)
	exitCalls := make(chan struct{}, 1)
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply: func(_ context.Context, c Staged) error {
			applied <- c.Version
			return nil
		},
		OnExit: func() { exitCalls <- struct{}{} },
	})
	r.tick = 10 * time.Millisecond
	r.Offered(proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        hex.EncodeToString(sum[:]),
		AutoUpdate:    true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go r.Run(ctx)
	select {
	case v := <-applied:
		if v != "v1.6.0" {
			t.Fatalf("applied %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stage mode should install the downloaded candidate")
	}
	select {
	case <-exitCalls:
		t.Fatal("stage mode must not exit the process")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestRunnerAutoModeWaitsForIdle(t *testing.T) {
	payload := []byte("auto-mode")
	sum := sha256.Sum256(payload)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	var idle atomic.Bool // 初始忙（零值即忙）
	applied := make(chan string, 4)
	r := New(Options{
		Mode:    ModeAuto,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return idle.Load() },
		Apply: func(_ context.Context, c Staged) error {
			applied <- c.Version
			return nil
		},
	})
	r.tick = 10 * time.Millisecond
	r.quietChecks = 1
	r.Offered(proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        hex.EncodeToString(sum[:]),
		AutoUpdate:    true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go r.Run(ctx)

	// 忙的时候不能被切换。
	time.Sleep(300 * time.Millisecond)
	select {
	case v := <-applied:
		t.Fatalf("must not apply while busy, got %s", v)
	default:
	}
	idle.Store(true)
	select {
	case v := <-applied:
		if v != "v1.6.0" {
			t.Fatalf("applied %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("should apply when idle")
	}
}

func TestWriteMetaAtomic(t *testing.T) {
	dir := t.TempDir()
	if err := WriteMeta(dir, "v1.6.0", stagedMeta{Version: "v1.6.0", SHA256: strings.Repeat("12", 32)}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(MetaPath(dir, "v1.6.0"))
	if err != nil {
		t.Fatal(err)
	}
	var meta stagedMeta
	if json.Unmarshal(data, &meta) != nil || meta.Version != "v1.6.0" {
		t.Fatalf("meta = %s", data)
	}
	if _, err := os.Stat(MetaPath(dir, "v1.6.0") + ".tmp"); !os.IsNotExist(err) {
		t.Error("tmp file should be renamed away")
	}
}

// fakeCandidateContent 生成能通过 VerifyCandidate 的假二进制内容：Windows 只要合法 PE 头，
// Unix 要可执行且 --version 输出包含版本号。
func fakeCandidateContent(version string) []byte {
	if runtime.GOOS == "windows" {
		hdr := make([]byte, 0x80)
		copy(hdr, "MZ")
		binary.LittleEndian.PutUint32(hdr[0x3c:], 0x40)
		copy(hdr[0x40:], "PE\x00\x00")
		if machine, ok := peMachine[runtime.GOARCH]; ok {
			binary.LittleEndian.PutUint16(hdr[0x44:], machine) // PE 头里的 Machine 字段
		}
		return hdr
	}
	return []byte("#!/bin/sh\necho remote-assist " + version + "\n")
}

// stageStaged 在 dir 里放一个可用的暂存候选，返回其路径。
func stageStaged(t *testing.T, dir, version string) string {
	t.Helper()
	path := CandidatePath(dir, version)
	if err := os.WriteFile(path, fakeCandidateContent(version), execMode()); err != nil {
		t.Fatal(err)
	}
	if err := WriteMeta(dir, version, stagedMeta{Version: version, SHA256: strings.Repeat("ab", 32), StagedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSwitchApplyStageInstallsWithoutExit：stage 模式把候选装到目标路径、清掉暂存，
// 但不返回 ExitSentinel——当前进程继续跑旧版，下次启动自然用新版。
func TestSwitchApplyStageInstallsWithoutExit(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "remote")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	cand := stageStaged(t, dir, "v1.6.0")

	applied := false
	apply := switchApplyForTest(ModeStage, target, nil)
	if err := apply(context.Background(), Staged{Path: cand, Version: "v1.6.0"}); err != nil && !errors.Is(err, ExitSentinel) {
		t.Fatalf("stage apply: %v", err)
	} else if errors.Is(err, ExitSentinel) {
		t.Fatal("stage must not signal exit")
	}
	if got, want := readTarget(t, target), fakeCandidateContent("v1.6.0"); !bytes.Equal(got, want) {
		t.Fatalf("target not replaced: %q", got)
	}
	if _, err := os.Stat(cand); !os.IsNotExist(err) {
		t.Error("staged candidate should be removed after install")
	}
	_ = applied
}

// TestRunnerTreatsExitSentinelAsApplied：Apply 返回哨兵后版本必须记为已应用，
// 不能当失败反复重试（否则进程永远不退出、服务监管永远拉不起新版）。
func TestRunnerTreatsExitSentinelAsApplied(t *testing.T) {
	dir := t.TempDir()
	stageStaged(t, dir, "v1.6.0")
	calls := 0
	exitCalls := 0
	r := New(Options{
		Mode:    ModeAuto,
		Current: "1.5.0",
		Dir:     dir,
		Apply:   func(context.Context, Staged) error { calls++; return ExitSentinel },
		OnExit:  func() { exitCalls++ },
	})
	r.tick = 10 * time.Millisecond
	r.quietChecks = 1
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r.Run(ctx) // 空闲检查发现暂存 → 应用 → 让位，应直接返回
	if calls != 1 || exitCalls != 1 {
		t.Fatalf("apply calls=%d exit calls=%d; want 1 and 1", calls, exitCalls)
	}
	if !r.hasApplied("v1.6.0") {
		t.Fatal("ExitSentinel must mark the version as applied")
	}
}

// TestRunnerStageInstallsStagedOnStart：stage 模式启动时应把已暂存的候选装好，
// 但不调用 OnExit（用户无感，下次重启生效）。
func TestRunnerStageInstallsStagedOnStart(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "remote")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	cand := stageStaged(t, dir, "v1.6.0")
	exitCalls := 0
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		Apply:   switchApplyForTest(ModeStage, target, nil),
		OnExit:  func() { exitCalls++ },
	})
	r.tick = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r.Run(ctx)
	if got, want := readTarget(t, target), fakeCandidateContent("v1.6.0"); !bytes.Equal(got, want) {
		t.Fatalf("target not replaced: %q", got)
	}
	if _, err := os.Stat(cand); !os.IsNotExist(err) {
		t.Error("candidate should be removed after install")
	}
	if exitCalls != 0 {
		t.Fatalf("stage must not exit, got %d calls", exitCalls)
	}
}

// TestInstallSwappingKeepsBackupNamesUnique：连续两次升级不能因为上次的备份还在而失败
// （Windows 上运行中的旧 exe 删不掉，固定备份名会永久卡住之后的升级）。
func TestInstallSwappingKeepsBackupNamesUnique(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "remote")
	if err := os.WriteFile(target, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"v2", "v3"} {
		cand := filepath.Join(dir, fmt.Sprintf("cand-%d", i))
		if err := os.WriteFile(cand, []byte(want), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := InstallSwapping(cand, target); err != nil {
			t.Fatalf("install %d: %v", i, err)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != want {
			t.Fatalf("after install %d target = %q, %v", i, data, err)
		}
	}
}

// switchApplyForTest 复刻 cmd/remote 里 switchApply 的流程：自检 → 换文件 →
// （auto 先拉继任者）→ 让位成定局才清暂存。cmd 层无法单测，这里覆盖同一组语义。
func switchApplyForTest(mode Mode, target string, beforeExit func() error) func(context.Context, Staged) error {
	return func(ctx context.Context, cand Staged) error {
		if _, err := VerifyCandidate(ctx, cand.Path, cand.Version); err != nil {
			return err
		}
		if err := InstallSwapping(cand.Path, target); err != nil {
			return err
		}
		if mode != ModeAuto {
			RemoveStaged(filepath.Dir(cand.Path), cand.Version)
			return nil
		}
		if beforeExit != nil {
			if err := beforeExit(); err != nil {
				return fmt.Errorf("已换上新版本文件，但拉起继任进程失败: %w", err)
			}
		}
		RemoveStaged(filepath.Dir(cand.Path), cand.Version)
		return ExitSentinel
	}
}

func readTarget(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// TestRunnerRedownloadsWhenCandidateMissing：候选二进制被安全软件隔离/误删但元数据还在时，
// 「已下载」判据（元数据+文件都在）应发现文件丢失并重新下载，而不是永远停在
// 「日志显示已下载完成、实际什么都没装」。
func TestRunnerRedownloadsWhenCandidateMissing(t *testing.T) {
	payload := []byte("redownload-me")
	sum := sha256.Sum256(payload)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	// 元数据在、候选丢失（模拟杀软只动了可执行体）。
	cand := stageStaged(t, dir, "v1.6.0")
	if err := os.Remove(cand); err != nil {
		t.Fatal(err)
	}

	applied := make(chan string, 4)
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply:   func(_ context.Context, c Staged) error { applied <- c.Version; return nil },
	})
	r.tick = 10 * time.Millisecond
	r.Offered(proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        hex.EncodeToString(sum[:]),
		AutoUpdate:    true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go r.Run(ctx)
	select {
	case v := <-applied:
		if v != "v1.6.0" {
			t.Fatalf("applied %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("candidate went missing but runner never re-downloaded it")
	}
	if _, err := os.Stat(CandidatePath(dir, "v1.6.0")); os.IsNotExist(err) {
		// 装好后 RemoveStaged 会清掉；只要不是「从未下载」即可。
		t.Log("candidate installed and cleaned up")
	}
}

// TestDownloadGivesUpThenCoolsDown：同一版本连续 3 次下载失败后放弃并进入冷却；
// 冷却到期后自动重新尝试（服务无人值守时不能让几次网络抖动变成永不升级）。
// 重复的同校验和公告不重置冷却（否则冷却退化为每 30 秒重试）。
func TestDownloadGivesUpThenCoolsDown(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply:   func(context.Context, Staged) error { return nil },
	})
	r.tick = 10 * time.Millisecond
	r.retryCooldown = 2 * time.Second
	info := proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        strings.Repeat("cd", 32),
		AutoUpdate:    true,
	}
	r.Offered(info)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	go r.Run(ctx)

	// 冷却期内：重复公告不会重置失败计数。
	time.Sleep(200 * time.Millisecond)
	r.Offered(info)
	time.Sleep(300 * time.Millisecond)
	r.mu.Lock()
	target := r.target
	attempts := r.attempts["v1.6.0"]
	gaveUp, gave := r.gaveUp["v1.6.0"]
	r.mu.Unlock()
	if target != nil {
		t.Fatalf("target should be dropped after giving up, got %+v", target)
	}
	if attempts != 3 || !gave {
		t.Fatalf("attempts=%d gave=%v; want 3 and true", attempts, gave)
	}

	// 冷却到期：把放弃时间拨回过去，下个 tick 应重新尝试（下载仍失败，但计数重新开始）。
	r.mu.Lock()
	r.gaveUp["v1.6.0"] = gaveUp.Add(-r.retryCooldown).Add(-time.Second)
	r.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		attempts = r.attempts["v1.6.0"]
		r.mu.Unlock()
		if attempts > 0 {
			// 重新开始计数说明冷却逻辑放行了新一轮尝试。
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("cooldown expired but download was never retried")
}

// TestRunnerAbandonsApplyAfterFailures：切换连续失败 3 次后放弃该版本，
// 不再每个 tick 重试刷日志；relay 公告新校验和后重新开始。
func TestRunnerAbandonsApplyAfterFailures(t *testing.T) {
	dir := t.TempDir()
	stageStaged(t, dir, "v1.6.0")
	var calls int32
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply: func(_ context.Context, _ Staged) error {
			atomic.AddInt32(&calls, 1)
			return errors.New("boom")
		},
	})
	r.tick = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	go r.Run(ctx)
	// 跑足够多个 tick：放弃后调用数应停在 3。
	time.Sleep(500 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("apply calls = %d; want exactly 3 (give up after repeated failures)", got)
	}
	r.mu.Lock()
	abandoned := r.abandoned["v1.6.0"]
	r.mu.Unlock()
	if !abandoned {
		t.Fatal("version should be marked abandoned after 3 failures")
	}
}

// TestOfferedDedupesRepeatedAnnouncements：同一份公告在重连时反复下发，
// 「发现新版本」与「跳过」日志各只打一次。
func TestOfferedDedupesRepeatedAnnouncements(t *testing.T) {
	var logs []string
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     t.TempDir(),
		Logf: func(f string, args ...any) {
			logs = append(logs, fmt.Sprintf(f, args...))
		},
	})
	info := proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   "https://example.test/remote-{os}-{arch}{ext}",
		SHA256:        strings.Repeat("ab", 32),
		AutoUpdate:    true,
	}
	r.Offered(info)
	r.Offered(info)
	r.Offered(info)
	discovered := 0
	for _, l := range logs {
		if strings.Contains(l, "发现新版本") {
			discovered++
		}
	}
	if discovered != 1 {
		t.Fatalf("discovery logged %d times; want 1", discovered)
	}

	skip := proto.UpdateInfo{LatestVersion: "v1.6.0"} // 无校验和：跳过
	logs = nil
	r.Offered(skip)
	r.Offered(skip)
	skips := 0
	for _, l := range logs {
		if strings.Contains(l, "自升级跳过") {
			skips++
		}
	}
	if skips != 1 {
		t.Fatalf("skip logged %d times; want 1", skips)
	}
}

// TestOfferedTreatsChangedURLAsNew：同版本同校验和但下载地址变了（relay 换镜像）应视为
// 新公告——换上新目标、重置失败计数，而不是被「同一产物」的判重挡掉，否则换镜像后
// 下载失败进入冷却的客户端永远不会再试新地址。
func TestOfferedTreatsChangedURLAsNew(t *testing.T) {
	r := New(Options{Mode: ModeStage, Current: "1.5.0", Dir: t.TempDir()})
	info := proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   "https://a.example.test/remote-{os}-{arch}{ext}",
		SHA256:        strings.Repeat("ab", 32),
		AutoUpdate:    true,
	}
	r.Offered(info)
	r.mu.Lock()
	firstURL := ""
	if r.target != nil {
		firstURL = r.target.URL
	}
	r.mu.Unlock()
	if firstURL == "" {
		t.Fatal("首次公告应设置目标")
	}
	// 模拟该版本下载失败 3 次后放弃（冷却中、目标已清空）。
	r.mu.Lock()
	r.attempts["v1.6.0"] = 3
	r.gaveUp["v1.6.0"] = time.Now()
	r.target = nil
	r.mu.Unlock()

	info.DownloadURL = "https://b.example.test/remote-{os}-{arch}{ext}"
	r.Offered(info)
	r.mu.Lock()
	target := r.target
	attempts := r.attempts["v1.6.0"]
	_, gave := r.gaveUp["v1.6.0"]
	r.mu.Unlock()
	if target == nil || target.URL == firstURL || !strings.Contains(target.URL, "b.example.test") {
		t.Fatalf("换镜像的公告应重设目标: %+v（首次 %q）", target, firstURL)
	}
	if attempts != 0 || gave {
		t.Fatalf("新公告应重置失败计数: attempts=%d gave=%v", attempts, gave)
	}
}

// TestDownloadPendingKeepsTargetReplacedMidDownload：下载进行中 Offered 换上了更新的版本
// 时，本次下载完成后不能把新目标一并清掉——否则新版本永远不会被下载。
func TestDownloadPendingKeepsTargetReplacedMidDownload(t *testing.T) {
	payload := []byte("mid-download-target")
	sum := sha256.Sum256(payload)
	dir := t.TempDir()
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply:   func(context.Context, Staged) error { return nil },
	})
	// 服务器在响应 v1.6.0 下载请求的处理函数里公告 v1.7.0：Offered 严格发生在
	// downloadPending 阻塞于 Download 期间。
	var announced bool
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !announced {
			announced = true
			r.Offered(proto.UpdateInfo{
				LatestVersion: "v1.7.0",
				DownloadURL:   srv.URL,
				SHA256:        hex.EncodeToString(sum[:]),
				AutoUpdate:    true,
			})
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	r.Offered(proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        hex.EncodeToString(sum[:]),
		AutoUpdate:    true,
	})
	r.downloadPending(context.Background()) // v1.6.0 下载完成；期间 Offered 已换上 v1.7.0
	r.mu.Lock()
	target := r.target
	r.mu.Unlock()
	if target == nil || target.Latest != "v1.7.0" {
		t.Fatalf("下载期间换上的新目标不能被清掉: %+v", target)
	}
	if _, err := os.Stat(CandidatePath(dir, "v1.6.0")); err != nil {
		t.Fatalf("v1.6.0 应已完成暂存: %v", err)
	}

	// 下一轮应接着下载 v1.7.0，完成后目标才清空。
	r.downloadPending(context.Background())
	r.mu.Lock()
	target = r.target
	r.mu.Unlock()
	if target != nil {
		t.Fatalf("v1.7.0 下载完成后目标应清掉: %+v", target)
	}
	if _, err := os.Stat(CandidatePath(dir, "v1.7.0")); err != nil {
		t.Fatalf("v1.7.0 应已暂存: %v", err)
	}
}

// TestDownloadPendingReplacesRevokedArtifact：同版本但暂存校验和与公告不符（relay 撤回过
// 产物）时，旧暂存必须作废重下——旧产物可能是运维废弃的坏构建，不能照装。
func TestDownloadPendingReplacesRevokedArtifact(t *testing.T) {
	payload := []byte("fresh-artifact")
	sum := sha256.Sum256(payload)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	// 旧产物已暂存（元数据校验和是公告前的一份）。
	stageStaged(t, dir, "v1.6.0")
	if err := os.WriteFile(CandidatePath(dir, "v1.6.0"), []byte("revoked-build"), execMode()); err != nil {
		t.Fatal(err)
	}
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply:   func(context.Context, Staged) error { return nil },
	})
	r.Offered(proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        hex.EncodeToString(sum[:]),
		AutoUpdate:    true,
	})
	r.downloadPending(context.Background())

	got, err := os.ReadFile(CandidatePath(dir, "v1.6.0"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("候选应换成本次公告的产物: %q, %v", got, err)
	}
	meta, ok := ReadMeta(dir, "v1.6.0")
	if !ok || meta.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("元数据应记录新校验和: %+v, %v", meta, ok)
	}
}

// TestRunnerAutoDefersStagedUntilIdle：auto 模式启动时发现已暂存的候选不能立即让位
// ——此刻 relay 可能还没接上、普通 share 的实例锁可能还没拿到，让位动作（拉继任者、
// 交接实例锁）依赖这些就位后的状态。候选要等本进程就位、连续空闲 tick 后才切换。
func TestRunnerAutoDefersStagedUntilIdle(t *testing.T) {
	dir := t.TempDir()
	stageStaged(t, dir, "v1.6.0")
	var idle atomic.Bool // 零值即忙
	applied := make(chan string, 4)
	r := New(Options{
		Mode:    ModeAuto,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return idle.Load() },
		Apply: func(_ context.Context, c Staged) error {
			applied <- c.Version
			return nil
		},
	})
	r.tick = 10 * time.Millisecond
	r.quietChecks = 1
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go r.Run(ctx)

	time.Sleep(300 * time.Millisecond)
	select {
	case v := <-applied:
		t.Fatalf("启动即忙时不应切换，got %s", v)
	default:
	}
	idle.Store(true)
	select {
	case v := <-applied:
		if v != "v1.6.0" {
			t.Fatalf("applied %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("空闲后应切换已暂存的候选")
	}
}

// TestSwitchApplyKeepsStagedWhenSuccessorFails：拉继任者失败时暂存候选必须保留
// （先清掉的话 runner 想重试也没有东西可装），直到让位成功才清。
func TestSwitchApplyKeepsStagedWhenSuccessorFails(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "remote")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	cand := stageStaged(t, dir, "v1.6.0")

	var fail bool
	apply := switchApplyForTest(ModeAuto, target, func() error {
		if fail {
			return errors.New("spawn failed")
		}
		return nil
	})
	fail = true
	if err := apply(context.Background(), Staged{Path: cand, Version: "v1.6.0"}); err == nil {
		t.Fatal("拉起继任者失败应报错")
	}
	if _, err := os.Stat(cand); err != nil {
		t.Fatalf("继任者失败时暂存候选必须保留: %v", err)
	}
	// 目标文件虽已换成新版（beforeExit 前就换了），重试仍应成功。
	fail = false
	if err := apply(context.Background(), Staged{Path: cand, Version: "v1.6.0"}); !errors.Is(err, ExitSentinel) {
		t.Fatalf("重试成功应返回哨兵, got %v", err)
	}
	if _, err := os.Stat(cand); !os.IsNotExist(err) {
		t.Error("让位成功后暂存候选应清理")
	}
}

// TestTargetLockSerializesConcurrentSwaps：替换锁必须真正互斥——另一个调用方在持锁期间
// 只能排队，不能拿到第二把锁。锁是跨进程语义（LockFileEx / flock），同一进程的两个
// 句柄同样互斥，正好可以在单测里验证。
func TestTargetLockSerializesConcurrentSwaps(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "remote")
	if err := os.WriteFile(target, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	first, err := lockTarget(target)
	if err != nil {
		t.Fatal(err)
	}
	secondDone := make(chan error, 1)
	go func() {
		second, err := lockTarget(target)
		if err == nil {
			second.Close()
		}
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("持锁期间第二个 lockTarget 不应成功: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	first.Close()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("释放后第二个 lockTarget 应成功: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("释放后第二个 lockTarget 一直拿不到锁")
	}
}

// TestRemoveStaleBackupsOnlyOwnOrStale：备份清理只动「本进程自己留下的」与「停更超过
// backupStale 的」。别的进程刚 rename 好的备份可能是它失败回滚的救命文件，绝不能删。
// 外来 pid 用「本进程 pid 加一位」构造，保证既不等于本进程 pid、也不会让
// 「.selfupdate-old-<pid>-」成为其子串。
func TestRemoveStaleBackupsOnlyOwnOrStale(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "remote")
	if err := os.WriteFile(target, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreignFresh := fmt.Sprintf("%s.selfupdate-old-%d9-111", target, os.Getpid())
	foreignStale := fmt.Sprintf("%s.selfupdate-old-%d8-222", target, os.Getpid())
	own := fmt.Sprintf("%s.selfupdate-old-%d-333", target, os.Getpid())
	for _, p := range []string{foreignFresh, foreignStale, own} {
		if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * backupStale)
	if err := os.Chtimes(foreignStale, old, old); err != nil {
		t.Fatal(err)
	}

	removeStaleBackups(target)

	if _, err := os.Stat(foreignFresh); err != nil {
		t.Fatalf("别的进程的新鲜备份绝不能删（可能是它回滚的救命文件）: %v", err)
	}
	if _, err := os.Stat(foreignStale); !os.IsNotExist(err) {
		t.Error("停更超过 backupStale 的备份应清理")
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Error("本进程的备份应清理")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("目标本体绝不能被清理误删: %v", err)
	}
}

// TestPlanSHAByPlatformAliasKeys：sha256_by_platform 的键写成 uname 风格（x86_64、
// aarch64）也要能命中——运维手抄 uname 输出是最常见的写法，只认 Go 架构名会让这类
// 配置静默失配（客户端永远提示「未提供本平台 sha256」，自升级不生效）。
func TestPlanSHAByPlatformAliasKeys(t *testing.T) {
	alias := proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   "https://downloads.example.test/remote-assist-cli-{os}-{arch}{ext}",
		SHA256ByPlatform: map[string]string{
			"linux/x86_64":  strings.Repeat("ab", 32),
			"linux/aarch64": strings.Repeat("cd", 32),
		},
		AutoUpdate: true,
	}
	v, ok, reason := PlanWith("1.5.0", alias, "linux", "amd64")
	if !ok {
		t.Fatalf("x86_64 键应命中 amd64 查找: %s", reason)
	}
	if v.SHA256 != strings.Repeat("ab", 32) {
		t.Fatalf("sha = %q", v.SHA256)
	}
	v, ok, _ = PlanWith("1.5.0", alias, "linux", "arm64")
	if !ok || v.SHA256 != strings.Repeat("cd", 32) {
		t.Fatalf("aarch64 键应命中 arm64 查找: %+v, %v", v, ok)
	}
	// 规范名与别名并存时规范名优先。
	both := alias
	both.SHA256ByPlatform = map[string]string{
		"linux/amd64":  strings.Repeat("ef", 32),
		"linux/x86_64": strings.Repeat("ab", 32),
	}
	v, ok, _ = PlanWith("1.5.0", both, "linux", "amd64")
	if !ok || v.SHA256 != strings.Repeat("ef", 32) {
		t.Fatalf("规范键应优先于别名: %+v, %v", v, ok)
	}
}

// TestRunnerAbandonsChecksumMismatchImmediately：下载内容与公告 sha256 不符是永久失败
// （最常见原因是 relay 只给了一个平台的 --sha256、下载模板却按平台分发），必须一次就
// 放弃，不能进「三次失败 + 一小时冷却」的循环——那会让每台不匹配的机器每小时重下整个
// 安装包。校验和变了（relay 换产物）才重新开始。
func TestRunnerAbandonsChecksumMismatchImmediately(t *testing.T) {
	payload := []byte("some other platform's build")
	var hits int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	oldClient := downloadClient
	defer func() { downloadClient = oldClient }()
	downloadClient = srv.Client()

	dir := t.TempDir()
	r := New(Options{
		Mode:    ModeStage,
		Current: "1.5.0",
		Dir:     dir,
		IsIdle:  func() bool { return true },
		Apply:   func(context.Context, Staged) error { return nil },
	})
	r.tick = 10 * time.Millisecond
	info := proto.UpdateInfo{
		LatestVersion: "v1.6.0",
		DownloadURL:   srv.URL,
		SHA256:        strings.Repeat("cd", 32), // 必然不符
		AutoUpdate:    true,
	}
	r.Offered(info)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	r.Run(ctx)

	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("checksum mismatch should be tried exactly once, got %d downloads", got)
	}
	r.mu.Lock()
	abandoned := r.abandoned["v1.6.0"]
	gaveUp := !r.gaveUp["v1.6.0"].IsZero()
	target := r.target
	r.mu.Unlock()
	if !abandoned {
		t.Fatal("version with mismatched checksum should be abandoned")
	}
	if gaveUp {
		t.Fatal("checksum mismatch must not use the network-retry cooldown")
	}
	if target != nil {
		t.Fatal("target should be cleared after permanent failure")
	}

	// relay 换了产物（新校验和）：视为新公告，重新尝试。
	changed := info
	changed.SHA256 = strings.Repeat("ef", 32)
	r.Offered(changed)
	if got := atomic.LoadInt32(&hits); got < 2 {
		// Offered 只登记目标，下一次 tick 才会下载；这里只断言目标已恢复。
		r.mu.Lock()
		restored := r.target != nil && !r.abandoned["v1.6.0"]
		r.mu.Unlock()
		if !restored {
			t.Fatal("changed checksum should reset the abandoned version")
		}
	}
}

// TestInstallSwappingLeavesNoLockFileBesideTarget 验证替换完成后可执行文件同目录
// 不再残留 .selfupdate.lock 垃圾文件，且 CleanupOldBackups：
//   - 清理历史遗留的 .selfupdate.lock、.selfupdate-old-* 与超过 backupStale 的 .old-*；
//   - 绝不抢删新鲜的 .old-*（可能是进行中 WebUI 服务升级的回滚救命备份）；
//   - 支持含 `[` / `]` glob 元字符的安装路径。
func TestInstallSwappingLeavesNoLockFileBesideTarget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app[1]")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "remote.exe")
	cand := filepath.Join(t.TempDir(), "cand.exe")
	if err := os.WriteFile(target, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cand, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	backup, err := InstallSwappingWithBackup(cand, target)
	if err != nil {
		t.Fatalf("InstallSwappingWithBackup: %v", err)
	}
	if backup != "" {
		t.Fatalf("未运行目标替换后应已当场删除备份，实际返回 %q", backup)
	}
	if _, err := os.Stat(target + ".selfupdate.lock"); !os.IsNotExist(err) {
		t.Fatalf("目标目录不应再生成 .selfupdate.lock 文件")
	}

	legacyLock := target + ".selfupdate.lock"
	selfOld := target + ".selfupdate-old-99999-1"
	freshWebOld := target + ".old-fresh123"
	staleWebOld := target + ".old-stale456"
	for _, p := range []string{legacyLock, selfOld, freshWebOld, staleWebOld} {
		if err := os.WriteFile(p, []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-2 * backupStale)
	if err := os.Chtimes(staleWebOld, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if rem := CleanupOldBackups(target); rem != 0 {
		t.Fatalf("CleanupOldBackups remaining=%d, want 0", rem)
	}
	for _, p := range []string{legacyLock, selfOld, staleWebOld} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("历史残留 %s 应被清理", p)
		}
	}
	if _, err := os.Stat(freshWebOld); err != nil {
		t.Fatalf("新鲜 WebUI 升级回滚备份 %s 绝不能被启动清理抢删: %v", freshWebOld, err)
	}
}
