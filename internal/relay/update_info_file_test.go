package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

func writeUpdateInfoTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
}

func TestUpdateInfoFileLoadsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"1.1.0"}`)
	srv, err := NewServer(&Config{Update: proto.UpdateInfo{LatestVersion: "v1.0.0", DownloadURL: "https://mirror.example/{version}/{os}-{arch}{ext}", ReleasePage: "https://mirror.example/releases/{version}"}, UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "1.1.0" {
		t.Fatalf("initial update info = %+v", got)
	}
	if got := srv.updateInfo(); got.DownloadURL != "https://mirror.example/{version}/{os}-{arch}{ext}" || got.ReleasePage != "https://mirror.example/releases/{version}" {
		t.Fatalf("file reload discarded base URLs: %+v", got)
	}

	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.2.0","release_page":"https://example.test/releases/{version}"}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.2.0" || got.ReleasePage == "" {
		t.Fatalf("reloaded update info = %+v", got)
	}
}

func TestUpdateInfoFileNormalizesLiteralTemplateVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"1.1.0","download_url":"https://mirror.example/v1.1.0/remote-assist-cli-{os}-{arch}{ext}","release_page":"https://mirror.example/releases/v1.1.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.1.0" || got.DownloadURL != "https://mirror.example/v1.1.0/remote-assist-cli-{os}-{arch}{ext}" {
		t.Fatalf("literal template was not preserved with canonical version: %+v", got)
	}
}

func TestUpdateInfoFileEmptyVersionInheritsBaseAndKeepsURLOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"download_url":"https://mirror.example/v1.1.0/remote-assist-cli-{os}-{arch}{ext}"}`)
	srv, err := NewServer(&Config{
		Update: proto.UpdateInfo{
			LatestVersion: "v1.1.0",
			DownloadURL:   "https://old.example/{version}/{os}-{arch}{ext}",
			ReleasePage:   "https://old.example/releases/{version}",
		},
		UpdateInfoFile: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := srv.updateInfo()
	if got.LatestVersion != "v1.1.0" || got.DownloadURL != "https://mirror.example/v1.1.0/remote-assist-cli-{os}-{arch}{ext}" || got.ReleasePage != "https://old.example/releases/{version}" {
		t.Fatalf("empty file version did not inherit base or preserve URL overrides: %+v", got)
	}
}

func TestUpdateInfoFileEmptyVersionRejectsUnsafeURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{Update: proto.UpdateInfo{LatestVersion: "v1.1.0"}, UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	writeUpdateInfoTestFile(t, path, `{"download_url":"http://intranet/{os}-{arch}{ext}"}`)
	if err := srv.reloadUpdateInfoFile(); err == nil {
		t.Fatal("unsafe URL with empty version was accepted")
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.1.0" || got.DownloadURL != "" {
		t.Fatalf("unsafe reload replaced previous announcement: %+v", got)
	}
}

func TestUpdateInfoFileInvalidChangeKeepsPrevious(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	writeUpdateInfoTestFile(t, path, `{"latest_version":"dev"}`)
	if err := srv.reloadUpdateInfoFile(); err == nil {
		t.Fatal("invalid announcement accepted")
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.1.0" {
		t.Fatalf("invalid reload replaced previous info: %+v", got)
	}
}

func TestUpdateInfoFileRetriesInvalidContentAfterItBecomesValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	writeUpdateInfoTestFile(t, path, `{"latest_version":`)
	if err := srv.reloadUpdateInfoFile(); err == nil {
		t.Fatal("invalid announcement accepted")
	}
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.2.0"}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.2.0" {
		t.Fatalf("valid retry did not replace previous info: %+v", got)
	}
}

func TestUpdateInfoFileDoesNotRetryUnchangedInvalidContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	state := srv.updateInfoFileState
	if !state.initialized || !state.exists {
		t.Fatalf("invalid file metadata was not remembered: %+v", state)
	}
	if _, changed, err := srv.readUpdateInfoFile(); err != nil || changed {
		t.Fatalf("unchanged invalid file retried: changed=%v err=%v", changed, err)
	}
}

func TestUpdateInfoFileNoneDisablesNotice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"none"}`)
	srv, err := NewServer(&Config{Update: proto.UpdateInfo{LatestVersion: "v1.1.0"}, UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "" || got.DownloadURL != "" || got.SHA256 != "" || len(got.SHA256ByPlatform) != 0 || got.AutoUpdate {
		t.Fatalf("none did not disable announcement: %+v", got)
	}
}

func TestUpdateInfoFileDeletionRestoresBase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{Update: proto.UpdateInfo{LatestVersion: "v1.0.0"}, UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.0.0" {
		t.Fatalf("file deletion did not restore base announcement: %+v", got)
	}
}

// TestUpdateInfoFileSelfUpdateFields 覆盖热更新文件里的 sha256 / auto_update：
// 合法值生效；auto_update 缺校验和或校验和非法时保持旧公告不变。
func TestUpdateInfoFileSelfUpdateFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	sha := strings.Repeat("ab", 32)
	write := func(body string) {
		t.Helper()
		writeUpdateInfoTestFile(t, path, body)
	}
	write(`{"latest_version":"v1.2.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}

	write(`{"latest_version":"v1.3.0","sha256":"` + sha + `","auto_update":true}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatalf("valid change reload: %v", err)
	}
	if got := srv.updateInfo(); !got.AutoUpdate || got.SHA256 != sha || got.LatestVersion != "v1.3.0" {
		t.Fatalf("announcement = %+v", got)
	}

	// auto_update 没有校验和：非法，保留上一份。
	write(`{"latest_version":"v1.4.0","auto_update":true}`)
	if _, _, err := srv.readUpdateInfoFile(); err == nil {
		t.Fatal("auto_update without sha256 should be rejected")
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.3.0" || !got.AutoUpdate {
		t.Fatalf("invalid change must keep previous announcement: %+v", got)
	}

	// 校验和非法：同样拒绝。
	write(`{"latest_version":"v1.5.0","sha256":"nothex"}`)
	if _, _, err := srv.readUpdateInfoFile(); err == nil {
		t.Fatal("invalid sha256 should be rejected")
	}
}

func BenchmarkUpdateInfoUnchangedStat(b *testing.B) {
	path := filepath.Join(b.TempDir(), "update-info.json")
	if err := os.WriteFile(path, []byte(`{"latest_version":"v1.1.0"}`), 0600); err != nil {
		b.Fatal(err)
	}
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, changed, err := srv.readUpdateInfoFile(); err != nil || changed {
			b.Fatalf("unchanged read: changed=%v err=%v", changed, err)
		}
	}
}

// TestUpdateInfoFileSHA256ByPlatform 覆盖按平台给校验和：合法项统一小写并生效；
// auto_update 只要有按平台的条目就允许；键或值非法时整份拒绝、保留旧公告。
func TestUpdateInfoFileSHA256ByPlatform(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	sha := strings.Repeat("ab", 32)
	write := func(body string) { writeUpdateInfoTestFile(t, path, body) }

	write(`{"latest_version":"v1.2.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}

	write(`{"latest_version":"v1.3.0","auto_update":true,"sha256_by_platform":{"linux/amd64":"` + strings.ToUpper(sha) + `"}}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatalf("valid platform map rejected: %v", err)
	}
	if got := srv.updateInfo(); !got.AutoUpdate || got.SHA256ByPlatform["linux/amd64"] != sha || got.SHA256 != "" {
		t.Fatalf("announcement = %+v", got)
	}

	for _, bad := range []string{
		`{"latest_version":"1.4.0","sha256_by_platform":{"not-a-platform":"` + sha + `"}}`,
		`{"latest_version":"1.5.0","sha256_by_platform":{"linux/amd64":"nothex"}}`,
		`{"latest_version":"1.6.0","sha256_by_platform":{"linux/amd64":""}}`,
	} {
		write(bad)
		if _, _, err := srv.readUpdateInfoFile(); err == nil {
			t.Fatalf("invalid platform map accepted: %s", bad)
		}
		if got := srv.updateInfo(); got.LatestVersion != "v1.3.0" {
			t.Fatalf("invalid change must keep previous announcement: %+v", got)
		}
	}
}

// TestUpdateInfoFileInheritsChecksumOnlyForSameVersion：文件没改版本时沿用启动参数的校验和
// （只换链接的常见用法）；文件改了版本必须自己带校验和，不能沿用旧版本的。
func TestUpdateInfoFileInheritsChecksumOnlyForSameVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	sha := strings.Repeat("ab", 32)
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{
		Update:         proto.UpdateInfo{LatestVersion: "v1.1.0", SHA256: sha, AutoUpdate: true},
		UpdateInfoFile: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.SHA256 != sha || !got.AutoUpdate {
		t.Fatalf("same-version file entry should inherit the startup checksum: %+v", got)
	}

	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.2.0"}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.2.0" || got.SHA256 != "" || got.AutoUpdate {
		t.Fatalf("a new version must not inherit the previous checksum: %+v", got)
	}
}

// TestUpdateInfoFileExplicitAutoUpdateFalseDisables：启动参数开了 --auto-update 后，
// 热更新文件在不换版本号的情况下写 "auto_update": false 必须真的关掉自升级。
// bool 的「未写」与「写了 false」解析出来都是 false，不区分的话这里永远关不掉。
func TestUpdateInfoFileExplicitAutoUpdateFalseDisables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	sha := strings.Repeat("ab", 32)
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0"}`)
	srv, err := NewServer(&Config{
		Update:         proto.UpdateInfo{LatestVersion: "v1.1.0", SHA256: sha, AutoUpdate: true},
		UpdateInfoFile: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); !got.AutoUpdate {
		t.Fatalf("startup announcement should have auto-update on: %+v", got)
	}

	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0","auto_update":false}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); got.AutoUpdate {
		t.Fatalf("explicit auto_update=false in the file must disable self-update: %+v", got)
	}
	// 关掉自升级不该顺手丢掉校验和：版本没变时照常沿用启动参数那一份。
	if got := srv.updateInfo(); got.SHA256 != sha {
		t.Fatalf("explicit auto_update=false must keep the inherited sha256: %+v", got)
	}

	// 反向：文件没写 auto_update 时沿用启动参数（校验和同理）。
	writeUpdateInfoTestFile(t, path, `{"latest_version":"v1.1.0","download_url":"https://example.test/new.exe"}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatal(err)
	}
	if got := srv.updateInfo(); !got.AutoUpdate || got.SHA256 != sha {
		t.Fatalf("absent auto_update should inherit the startup setting: %+v", got)
	}
}

// TestUpdateInfoFileNormalizesPlatformKeys：sha256_by_platform 的键允许 uname 风格
// （x86_64/aarch64，运维手抄 uname 输出最常见的写法），解析时归一化成发布产物用的
// Go 架构名存储——公告里始终是规范键，按规范键查找的客户端（含旧版）都能命中。
// 别名与规范名各给一个不同校验和视为配置冲突，宁可不发也不能发歧义公告。
func TestUpdateInfoFileNormalizesPlatformKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-info.json")
	shaA := strings.Repeat("ab", 32)
	shaB := strings.Repeat("cd", 32)
	write := func(body string) { writeUpdateInfoTestFile(t, path, body) }

	write(`{"latest_version":"v1.2.0"}`)
	srv, err := NewServer(&Config{UpdateInfoFile: path})
	if err != nil {
		t.Fatal(err)
	}

	write(`{"latest_version":"v1.3.0","auto_update":true,"sha256_by_platform":{"linux/x86_64":"` + shaA + `","linux/aarch64":"` + shaB + `"}}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatalf("alias keys must parse: %v", err)
	}
	got := srv.updateInfo()
	if got.SHA256ByPlatform["linux/amd64"] != shaA || got.SHA256ByPlatform["linux/arm64"] != shaB {
		t.Fatalf("keys should be normalized to goarch names: %v", got.SHA256ByPlatform)
	}
	if _, still := got.SHA256ByPlatform["linux/x86_64"]; still {
		t.Fatal("alias keys must be normalized away")
	}

	// 同一规范键两个不同校验和：配置冲突，整份拒绝并保留旧公告。
	write(`{"latest_version":"v1.4.0","auto_update":true,"sha256_by_platform":{"linux/x86_64":"` + shaA + `","linux/amd64":"` + shaB + `"}}`)
	if _, _, err := srv.readUpdateInfoFile(); err == nil {
		t.Fatal("conflicting entries for the same canonical key must be rejected")
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.3.0" {
		t.Fatalf("conflicting change must keep previous announcement: %+v", got)
	}

	// 同键同校验和（别名只是重复写法）：不冲突。
	write(`{"latest_version":"v1.5.0","auto_update":true,"sha256_by_platform":{"linux/x86_64":"` + shaA + `","linux/amd64":"` + shaA + `"}}`)
	if err := srv.reloadUpdateInfoFile(); err != nil {
		t.Fatalf("duplicate-but-identical entries must not conflict: %v", err)
	}
}
