//go:build windows

package main

import (
	"io"
	"path/filepath"
	"testing"
)

// Windows 服务配置的监听默认值必须等于 relayext 常量；默认配置转成 relay 命令行后，
// 解析出的监听设置也必须相同（服务方式与直接运行方式的默认行为一致）。
func TestWindowsServiceListenDefaultsMatchRelayext(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	paths := windowsServicePaths{
		dataDir:       dataDir,
		configFile:    filepath.Join(dataDir, "config.json"),
		certsDir:      filepath.Join(dataDir, "certs"),
		auditFile:     filepath.Join(dataDir, "logs", "audit.jsonl"),
		blocklistFile: filepath.Join(dataDir, "blocklist.json"),
	}
	cfg := defaultWindowsServiceConfig(paths)
	want := relayextListenDefaults()
	got := listenSettings{listen: cfg.ListenAddr, quic: cfg.QUICAddr, stun: cfg.STUNAddr, plain: cfg.Plain}
	if got != want {
		t.Fatalf("service config listen defaults = %+v, want relayext constants %+v", got, want)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("default service config must validate: %v", err)
	}
	opts, err := parseRelayOptions(cfg.relayArgs(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := optionsListenSettings(opts); got != want {
		t.Fatalf("service relay args listen settings = %+v, want relayext constants %+v", got, want)
	}
}
