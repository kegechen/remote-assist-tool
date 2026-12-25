package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseNodesFlag(t *testing.T) {
	got, err := parseNodesFlag("a=wss://a.example.com/ws, B = wss://b.example.com:8443/ws ")
	if err != nil {
		t.Fatalf("parseNodesFlag failed: %v", err)
	}
	if len(got) != 2 || got["A"] != "wss://a.example.com/ws" || got["B"] != "wss://b.example.com:8443/ws" {
		t.Fatalf("unexpected nodes map: %+v", got)
	}

	for _, bad := range []string{"AB=wss://a.example.com/ws", "A=", "=wss://a.example.com/ws", "invalid"} {
		if _, err := parseNodesFlag(bad); err == nil {
			t.Fatalf("expected error for invalid -nodes %q", bad)
		}
	}
}

func TestWebExportRunAndPreserveConfig(t *testing.T) {
	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "dist-web")
	wasmFile := filepath.Join(tmp, "remote_help.wasm")
	dummyWasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if err := os.WriteFile(wasmFile, dummyWasm, 0o644); err != nil {
		t.Fatalf("write dummy wasm: %v", err)
	}

	err := run(
		outDir,
		wasmFile,
		"wss://relay.example.com:8443/ws",
		"https://relay-list.ifly.qzz.io/v1/directory",
		"A=wss://a.example.com:8443/ws,B=wss://b.example.com:8443/ws",
	)
	if err != nil {
		t.Fatalf("run() failed: %v", err)
	}

	// 1. index.html 注入 web_i18n.js（必须位于 web_shim.js 之前）与 web_shim.js
	indexHTML, err := os.ReadFile(filepath.Join(outDir, "index.html"))
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	i18nIdx := bytes.Index(indexHTML, []byte(`<script src="/assets/web/web_i18n.js"></script>`))
	shimIdx := bytes.Index(indexHTML, []byte(`<script src="/assets/web/web_shim.js"></script>`))
	if i18nIdx < 0 {
		t.Fatalf("index.html missing web_i18n.js injection")
	}
	if shimIdx < 0 {
		t.Fatalf("index.html missing web_shim.js injection")
	}
	if i18nIdx >= shimIdx {
		t.Fatalf("expected web_i18n.js (%d) before web_shim.js (%d)", i18nIdx, shimIdx)
	}

	// 1b. share/index.html 正确导出（含 web_i18n.js 且位于 share_app.js 之前），且不会重复暴露在 assets/web/share.html
	shareHTML, err := os.ReadFile(filepath.Join(outDir, "share", "index.html"))
	if err != nil {
		t.Fatalf("read share/index.html: %v", err)
	}
	shareI18nIdx := bytes.Index(shareHTML, []byte(`/assets/web/web_i18n.js`))
	shareAppIdx := bytes.Index(shareHTML, []byte(`/assets/web/share_app.js`))
	if shareI18nIdx < 0 || shareAppIdx < 0 || shareI18nIdx >= shareAppIdx {
		t.Fatalf("share/index.html invalid script order: web_i18n=%d share_app=%d", shareI18nIdx, shareAppIdx)
	}
	if _, err := os.Stat(filepath.Join(outDir, "assets", "web", "share.html")); err == nil {
		t.Fatalf("assets/web/share.html should not be exported directly")
	}

	// 2. 关键静态资源已解压导出（非 gzip 头）
	for _, rel := range []string{
		"assets/xterm/xterm.js",
		"assets/xterm/xterm.css",
		"assets/pty/pty_term.js",
		"assets/web/web_i18n.js",
		"assets/web/web_shim.js",
		"assets/web/web_worker.js",
		"assets/web/share_app.js",
		"assets/web/share_worker.js",
		"assets/web/share.css",
		"assets/web/wasm_exec.js",
	} {
		b, err := os.ReadFile(filepath.Join(outDir, filepath.FromSlash(rel)))
		if err != nil || len(b) == 0 {
			t.Fatalf("exported asset %s missing or empty: err=%v", rel, err)
		}
		if len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b {
			t.Fatalf("exported asset %s should be gunzipped plain text, got gzip bytes", rel)
		}
	}

	// 3. remote_help.wasm 正确拷贝
	gotWasm, err := os.ReadFile(filepath.Join(outDir, "assets", "web", "remote_help.wasm"))
	if err != nil || !bytes.Equal(gotWasm, dummyWasm) {
		t.Fatalf("exported wasm mismatch: err=%v len=%d", err, len(gotWasm))
	}

	// 4. _headers 正确生成
	headers, err := os.ReadFile(filepath.Join(outDir, "_headers"))
	if err != nil || !strings.Contains(string(headers), "application/wasm") {
		t.Fatalf("_headers missing wasm content-type: err=%v", err)
	}

	// 5. web_config.json 内容正确
	cfgRaw, err := os.ReadFile(filepath.Join(outDir, "web_config.json"))
	if err != nil {
		t.Fatalf("read web_config.json: %v", err)
	}
	var cfg webConfigFile
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatalf("unmarshal web_config.json: %v", err)
	}
	if cfg.DefaultRelay != "wss://relay.example.com:8443/ws" ||
		cfg.DirectoryURL != "https://relay-list.ifly.qzz.io/v1/directory" ||
		cfg.Nodes["A"] != "wss://a.example.com:8443/ws" ||
		cfg.Nodes["B"] != "wss://b.example.com:8443/ws" {
		t.Fatalf("unexpected web_config.json: %+v", cfg)
	}

	// 6. 不带配置参数重跑时，应保留已有的自定义 web_config.json
	if err := run(outDir, wasmFile, "", "", ""); err != nil {
		t.Fatalf("second run() failed: %v", err)
	}
	cfgRaw2, _ := os.ReadFile(filepath.Join(outDir, "web_config.json"))
	if !bytes.Equal(cfgRaw, cfgRaw2) {
		t.Fatalf("expected existing web_config.json to be preserved when no config flags given")
	}
}
