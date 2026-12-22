package gui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseUploadProgressLine(t *testing.T) {
	cases := []struct {
		line     string
		wantPath string
		wantPct  float64
		wantOK   bool
	}{
		{
			line:     "[upload] /tmp/.remote-assist-upgrade-abc/remote-assist-new 42.5% (5.8/13.7 MiB)",
			wantPath: "/tmp/.remote-assist-upgrade-abc/remote-assist-new",
			wantPct:  42.5,
			wantOK:   true,
		},
		{
			line:     `[upload] C:\Users\Test User\AppData\Local\Temp\.remote-assist-upgrade-1\remote-assist-new.exe 100.0% (14.2/14.2 MiB)`,
			wantPath: `C:\Users\Test User\AppData\Local\Temp\.remote-assist-upgrade-1\remote-assist-new.exe`,
			wantPct:  100.0,
			wantOK:   true,
		},
		{
			line:   "MCP: 已连接到 relay",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		p, pct, _, _, ok := parseUploadProgressLine(tc.line)
		if ok != tc.wantOK {
			t.Fatalf("line=%q ok=%v want=%v", tc.line, ok, tc.wantOK)
		}
		if ok && (p != tc.wantPath || pct != tc.wantPct) {
			t.Fatalf("line=%q got (%q, %.1f) want (%q, %.1f)", tc.line, p, pct, tc.wantPath, tc.wantPct)
		}
	}
}

func TestLogsHubAndStatusVersions(t *testing.T) {
	s := NewServer("nonexistent-remote-bin", "relay.example.test:8443")
	s.SetCLIVersion("v1.5.0")

	events := make(chan string, 32)
	s.sseMu.Lock()
	s.sseSubs[events] = struct{}{}
	s.sseMu.Unlock()

	var mirror bytes.Buffer
	w := s.LogWriter("webui", &mirror)
	_, _ = w.Write([]byte("服务启动成功\n警告: 证书即将过期\n连接失败: timeout\n"))
	if !strings.Contains(mirror.String(), "服务启动成功") {
		t.Fatalf("LogWriter 未镜像到 mirror: %q", mirror.String())
	}

	routes := s.Routes()

	// 校验 /api/status 返回 webui_version 与 cli_version
	req := httptest.NewRequest(http.MethodGet, "/api/status?probe=0", nil)
	req.Host = "127.0.0.1:8731"
	req.Header.Set("X-Auth-Token", s.Token())
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["webui_version"] == "" || st["cli_version"] != "v1.5.0" {
		t.Fatalf("版本字段异常: %+v", st)
	}

	// 校验 /api/logs GET
	lreq := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	lreq.Host = "127.0.0.1:8731"
	lreq.Header.Set("X-Auth-Token", s.Token())
	lrec := httptest.NewRecorder()
	routes.ServeHTTP(lrec, lreq)
	if lrec.Code != http.StatusOK {
		t.Fatalf("logs HTTP %d: %s", lrec.Code, lrec.Body.String())
	}
	var lr struct {
		OK   bool       `json:"ok"`
		Logs []LogEntry `json:"logs"`
	}
	if err := json.Unmarshal(lrec.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	}
	if !lr.OK || len(lr.Logs) != 3 {
		t.Fatalf("日志条数异常: %+v", lr)
	}
	if lr.Logs[0].Level != "info" || lr.Logs[1].Level != "warn" || lr.Logs[2].Level != "error" {
		t.Fatalf("日志分级异常: %+v", lr.Logs)
	}

	// 校验 CLI stderr 上传进度行转为 upgrade-meter，不混入普通日志
	s.beginUpgradeUploadTrack("/tmp/up/remote-assist-new", "remote-assist-cli-linux-amd64", 10<<20)
	s.handleCLILogLine("[upload] /tmp/up/remote-assist-new 50.0% (5.0/10.0 MiB)")
	s.endUpgradeUploadTrack()
	if got := len(s.logs.Snapshot()); got != 3 {
		t.Fatalf("上传进度行不应刷入普通日志区，实际 %d 条", got)
	}
	sawMeter := false
	for drained := false; !drained; {
		select {
		case ev := <-events:
			if strings.HasPrefix(ev, "event: upgrade-meter\n") && strings.Contains(ev, `"percent":50`) {
				sawMeter = true
			}
		default:
			drained = true
		}
	}
	if !sawMeter {
		t.Fatalf("未收到 upgrade-meter 上传进度事件")
	}

	// 校验 DELETE /api/logs 清空日志
	dreq := httptest.NewRequest(http.MethodDelete, "/api/logs", nil)
	dreq.Host = "127.0.0.1:8731"
	dreq.Header.Set("X-Auth-Token", s.Token())
	drec := httptest.NewRecorder()
	routes.ServeHTTP(drec, dreq)
	if drec.Code != http.StatusOK || len(s.logs.Snapshot()) != 0 {
		t.Fatalf("清空日志失败: code=%d remain=%d", drec.Code, len(s.logs.Snapshot()))
	}
}

func TestHandleUpgradeAutoFlowAndSHA256(t *testing.T) {
	candidatePath := buildCandidate(t, "linux", "v1.9.0")
	candidateBytes, err := os.ReadFile(candidatePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(candidateBytes)
	goodSHA := hex.EncodeToString(sum[:])
	badSHA := strings.Repeat("a", 64)

	var dlCount atomic.Int32
	serveSHA := goodSHA
	serveBody := candidateBytes
	serveCT := "application/octet-stream"

	releaseSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v1.9.0", http.StatusFound)
		case "/releases/download/v1.9.0/SHA256SUMS":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(serveSHA + "  remote-assist-cli-linux-amd64\n"))
		case "/releases/download/v1.9.0/remote-assist-cli-linux-amd64":
			dlCount.Add(1)
			w.Header().Set("Content-Type", serveCT)
			_, _ = w.Write(serveBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer releaseSrv.Close()

	cacheDir := filepath.Join(t.TempDir(), "cache")

	makeServer := func(peerVer string) (*Server, *fakeRemote, *MCPClient) {
		s := NewServer("nonexistent-remote-bin", "")
		s.upgradeReleaseBase = releaseSrv.URL + "/releases"
		s.upgradeCacheDir = cacheDir
		s.upgradeHTTPClient = releaseSrv.Client()

		client, srv := newFakeClient()
		t.Cleanup(func() { client.Close() })
		remote := &fakeRemote{}
		old := upgradeRemote("linux", "v1.9.0", nil)
		remote.serveCalls(srv, func(c fakeToolCall) (string, string) {
			switch c.Name {
			case "exec":
				if len(c.Argv) >= 2 && c.Argv[0] == "sha256sum" {
					return string(mustJSON(map[string]any{"exit_code": 0, "stdout": goodSHA + "  " + c.Argv[len(c.Argv)-1] + "\n"})), ""
				}
			case "read_file":
				path, _ := c.Args["path"].(string)
				switch {
				case strings.HasSuffix(path, "code.json"):
					return string(mustJSON(map[string]string{"text": `{"code":"NEW1-NEW2-NEW3","server":"relay.example.test:8443"}`})), ""
				case strings.HasSuffix(path, "new.pid"):
					return string(mustJSON(map[string]string{"text": "6262\n"})), ""
				}
			case "connect":
				return string(mustJSON(connectMetadata{Connected: true, Server: "relay.example.test:8443", PeerVersion: "v1.9.0"})), ""
			}
			return old(c.Name, c.Argv)
		})
		s.mu.Lock()
		s.client = client
		s.connected = true
		s.peerVersion = peerVer
		s.peerHost = testLinuxHost
		s.effectiveSrv = "relay.example.test:8443"
		s.lastCode = "OLD1-OLD2-OLD3"
		s.mu.Unlock()
		return s, remote, client
	}

	postAuto := func(s *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/upgrade/auto", strings.NewReader("{}"))
		req.Host = "127.0.0.1:8731"
		req.Header.Set("X-Auth-Token", s.Token())
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, req)
		return rec
	}

	t.Run("sha256 mismatch aborts before upload", func(t *testing.T) {
		serveSHA = badSHA
		serveBody = candidateBytes
		serveCT = "application/octet-stream"
		s, remote, _ := makeServer("v1.8.0")
		rec := postAuto(s)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("期望 502，实际 %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "SHA256 校验失败") {
			t.Fatalf("错误信息应说明 SHA256 校验失败: %s", rec.Body.String())
		}
		for _, c := range remote.snapshot() {
			if c.Name == "upload_file" {
				t.Fatalf("SHA256 校验失败后绝不允许上传到远端")
			}
		}
	})

	t.Run("html proxy page detected", func(t *testing.T) {
		serveSHA = goodSHA
		serveBody = []byte("<html><body>Corporate Proxy Login</body></html>")
		serveCT = "text/html; charset=utf-8"
		s, _, _ := makeServer("v1.8.0")
		rec := postAuto(s)
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "返回了网页") {
			t.Fatalf("应识别网页拦截页，实际 %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("already latest returns 409 without downloading", func(t *testing.T) {
		serveSHA = goodSHA
		serveBody = candidateBytes
		serveCT = "application/octet-stream"
		before := dlCount.Load()
		s, _, _ := makeServer("v1.9.0")
		rec := postAuto(s)
		if rec.Code != http.StatusConflict {
			t.Fatalf("期望 409，实际 %d: %s", rec.Code, rec.Body.String())
		}
		if dlCount.Load() != before {
			t.Fatalf("无需升级时不应下载二进制")
		}
	})

	t.Run("malformed json body returns 400", func(t *testing.T) {
		s, _, _ := makeServer("v1.8.0")
		req := httptest.NewRequest(http.MethodPost, "/api/upgrade/auto", strings.NewReader("{bad-json"))
		req.Host = "127.0.0.1:8731"
		req.Header.Set("X-Auth-Token", s.Token())
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("畸形 JSON 应回 400，实际 %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("auto upgrade succeeds and caches verified binary", func(t *testing.T) {
		serveSHA = goodSHA
		serveBody = candidateBytes
		serveCT = "application/octet-stream"
		dlCount.Store(0)

		s1, _, _ := makeServer("v1.8.0")
		rec1 := postAuto(s1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("首次一键升级失败: %d %s", rec1.Code, rec1.Body.String())
		}
		var resp1 map[string]any
		if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
			t.Fatal(err)
		}
		if resp1["ok"] != true || resp1["sha256"] != goodSHA || resp1["peer_version"] != "v1.9.0" {
			t.Fatalf("升级返回异常: %+v", resp1)
		}
		if dlCount.Load() != 1 {
			t.Fatalf("首次应下载 1 次，实际 %d", dlCount.Load())
		}

		// 第二台同架构机器一键升级：应命中缓存并通过 SHA256 重校验，不再重复下载
		s2, _, _ := makeServer("v1.7.0")
		rec2 := postAuto(s2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("缓存命中一键升级失败: %d %s", rec2.Code, rec2.Body.String())
		}
		if dlCount.Load() != 1 {
			t.Fatalf("第二次应命中本地缓存，下载次数应仍为 1，实际 %d", dlCount.Load())
		}
	})
}

func TestMergeChildEnvAndBoundedLineWriter(t *testing.T) {
	base := []string{"PATH=/usr/bin", "REMOTE_RELAY_SERVER=env.example:8443", "FOO=1"}
	got := mergeChildEnv(base, []string{"REMOTE_FRONTEND_CAPS=desk_cursor", "REMOTE_RELAY_SERVER="})
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "REMOTE_RELAY_SERVER") {
		t.Fatalf("显式清空应剔除 REMOTE_RELAY_SERVER，实际: %v", got)
	}
	if !strings.Contains(joined, "REMOTE_FRONTEND_CAPS=desk_cursor") || !strings.Contains(joined, "FOO=1") {
		t.Fatalf("保留与追加变量异常: %v", got)
	}

	// 验证超长无换行输出不会无界堆积，且按 maxLogLineBytes 自动分段冲刷
	var lines []string
	var mirror bytes.Buffer
	w := newLineCallbackWriter(&mirror, func(line string) { lines = append(lines, line) })
	big := bytes.Repeat([]byte("A"), maxLogLineBytes+100)
	if _, err := w.Write(big); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || len(lines[0]) != maxLogLineBytes {
		t.Fatalf("超长无换行行应按上限分段冲刷，实际段数=%d 首段长=%d", len(lines), len(lines[0]))
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || len(lines[1]) != 100 {
		t.Fatalf("剩余尾巴换行后应产出第二段 100 字节，实际段数=%d", len(lines))
	}

	// 验证 upgradeMeter("done") 不再补发 upgrade-progress，避免覆盖前端成功文案
	s := NewServer("nonexistent-remote-bin", "")
	ch := make(chan string, 8)
	s.sseMu.Lock()
	s.sseSubs[ch] = struct{}{}
	s.sseMu.Unlock()
	s.upgradeMeter("done", 100, 0, 0, "升级完成")
	sawMeter, sawProg := false, false
	for drained := false; !drained; {
		select {
		case ev := <-ch:
			if strings.HasPrefix(ev, "event: upgrade-meter\n") {
				sawMeter = true
			}
			if strings.HasPrefix(ev, "event: upgrade-progress\n") {
				sawProg = true
			}
		default:
			drained = true
		}
	}
	if !sawMeter || sawProg {
		t.Fatalf("done 阶段应仅发 upgrade-meter 不发 upgrade-progress，实际 meter=%v progress=%v", sawMeter, sawProg)
	}
}
