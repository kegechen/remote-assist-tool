// cmd/webexport 导出可独立部署到 Cloudflare Pages / Nginx / 任意静态托管服务的应急 Web 目录。
//
// 生成目录布局：
//
//	<out>/
//	  index.html                     （基于 internal/gui/assets.IndexHTML 自动注入 web_shim.js）
//	  _headers                       （Cloudflare Pages 安全响应头与 WASM MIME 配置）
//	  web_config.json                （默认中继 / 前缀节点映射 / 节点目录配置）
//	  assets/
//	    xterm/*                      （自动解压 .gz，由 CDN 自动 Brotli/Gzip 压缩）
//	    pty/*
//	    web/web_shim.js
//	    web_worker.js
//	    web/wasm_exec.js             （自动解压 .gz）
//	    web/remote_help.wasm         （从 -wasm 拷贝）
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/remote-assist/tool/internal/gui/assets"
)

type webConfigFile struct {
	DefaultRelay string            `json:"defaultRelay,omitempty"`
	DirectoryURL string            `json:"directoryUrl,omitempty"`
	Nodes        map[string]string `json:"nodes,omitempty"`
}

func main() {
	outDir := flag.String("out", "dist-web", "输出静态站点目录（可直接部署到 Cloudflare Pages）")
	wasmPath := flag.String("wasm", filepath.Join("bin", "remote_help.wasm"), "已编译的 remote_help.wasm 文件路径")
	defaultRelay := flag.String("default-relay", "", "web_config.json 中的默认中继 WSS 地址（如 wss://relay.example.com:8443/ws）")
	directoryURL := flag.String("directory-url", "", "可选：节点列表 URL（如 https://relay-list.ifly.qzz.io/v1/directory）")
	nodesRaw := flag.String("nodes", "", "可选：按协助码首字符映射的节点列表，逗号分隔，如 A=wss://a.example.com/ws,B=wss://b.example.com/ws")
	flag.Parse()

	if err := run(*outDir, *wasmPath, *defaultRelay, *directoryURL, *nodesRaw); err != nil {
		fmt.Fprintf(os.Stderr, "webexport failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Static emergency web site exported to %s\n", *outDir)
}

func run(outDir, wasmPath, defaultRelay, directoryURL, nodesRaw string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	// 1. 写出注入了 web_shim.js 的 index.html 与浏览器共享页 share/index.html
	html := injectWebShim(assets.IndexHTML)
	if err := os.WriteFile(filepath.Join(outDir, "index.html"), html, 0o644); err != nil {
		return err
	}
	if shareHTML, err := fs.ReadFile(assets.StaticFS, "web/share.html"); err == nil {
		shareDir := filepath.Join(outDir, "share")
		if err := os.MkdirAll(shareDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(shareDir, "index.html"), shareHTML, 0o644); err != nil {
			return err
		}
	}

	// 2. 导出所有内嵌静态资源（xterm / pty / web），.gz 文件自动还原为明文交由 CF/CDN 自动 Brotli 压缩
	err := fs.WalkDir(assets.StaticFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || p == "web/share.html" {
			return nil
		}
		raw, err := fs.ReadFile(assets.StaticFS, p)
		if err != nil {
			return err
		}
		rel := p
		if strings.HasSuffix(p, ".gz") {
			gr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				return fmt.Errorf("gunzip %s: %w", p, err)
			}
			plain, err := io.ReadAll(gr)
			_ = gr.Close()
			if err != nil {
				return fmt.Errorf("read gunzip %s: %w", p, err)
			}
			raw = plain
			rel = strings.TrimSuffix(p, ".gz")
		}
		dst := filepath.Join(outDir, "assets", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o644)
	})
	if err != nil {
		return err
	}

	// 3. 拷贝编译好的 remote_help.wasm
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return fmt.Errorf("read wasm %q (请先用 GOOS=js GOARCH=wasm go build -o %s ./cmd/webwasm 编译): %w", wasmPath, wasmPath, err)
	}
	wasmDst := filepath.Join(outDir, "assets", "web", "remote_help.wasm")
	if err := os.MkdirAll(filepath.Dir(wasmDst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(wasmDst, wasmBytes, 0o644); err != nil {
		return err
	}

	// 4. 写出 Cloudflare Pages _headers 文件（安全头 + WASM MIME + 缓存策略）
	headersContent := `/*
  X-Frame-Options: DENY
  X-Content-Type-Options: nosniff
  Referrer-Policy: no-referrer

/
  Cache-Control: no-cache

/index.html
  Cache-Control: no-cache

/share
  Cache-Control: no-cache

/share/
  Cache-Control: no-cache

/share/index.html
  Cache-Control: no-cache

/assets/web/remote_help.wasm
  Content-Type: application/wasm
  Cache-Control: no-cache

/assets/web/*.js
  Cache-Control: no-cache

/assets/web/*.css
  Cache-Control: no-cache

/web_config.json
  Cache-Control: no-cache
`
	if err := os.WriteFile(filepath.Join(outDir, "_headers"), []byte(headersContent), 0o644); err != nil {
		return err
	}

	// 5. 写出 web_config.json（支持参数指定；若无参数且已存在则保留用户手改的配置）
	cfgPath := filepath.Join(outDir, "web_config.json")
	defaultRelay = strings.TrimSpace(defaultRelay)
	if defaultRelay != "" {
		if err := validateWSURL(defaultRelay); err != nil {
			return fmt.Errorf("invalid -default-relay %q: %w", defaultRelay, err)
		}
	}
	directoryURL = strings.TrimSpace(directoryURL)
	if directoryURL != "" {
		if err := validateHTTPSURL(directoryURL); err != nil {
			return fmt.Errorf("invalid -directory-url %q: %w", directoryURL, err)
		}
	}
	nodes, err := parseNodesFlag(nodesRaw)
	if err != nil {
		return err
	}
	hasExplicit := defaultRelay != "" || directoryURL != "" || len(nodes) > 0
	if hasExplicit || !fileExists(cfgPath) {
		cfg := webConfigFile{
			DefaultRelay: defaultRelay,
			DirectoryURL: directoryURL,
			Nodes:        nodes,
		}
		b, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		b = append(b, '\n')
		if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func injectWebShim(raw []byte) []byte {
	inject := []byte(`<script src="/assets/web/web_i18n.js"></script>` + "\n" + `<script src="/assets/web/web_shim.js"></script>` + "\n")
	marker := []byte("<head>")
	if idx := bytes.Index(raw, marker); idx >= 0 {
		pos := idx + len(marker)
		out := make([]byte, 0, len(raw)+len(inject)+1)
		out = append(out, raw[:pos]...)
		out = append(out, '\n')
		out = append(out, inject...)
		out = append(out, raw[pos:]...)
		return out
	}
	return append(inject, raw...)
}

func parseNodesFlag(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		k = strings.ToUpper(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if !ok || len(k) != 1 || v == "" {
			return nil, fmt.Errorf("invalid -nodes entry %q (expected PREFIX=wss://host/ws, e.g. A=wss://a.example.com/ws)", entry)
		}
		if err := validateWSURL(v); err != nil {
			return nil, fmt.Errorf("invalid -nodes entry %q: %w", entry, err)
		}
		out[k] = v
	}
	return out, nil
}

func validateWSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("expected ws:// or wss:// URL with host")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return fmt.Errorf("unsupported scheme %q (expected ws or wss)", u.Scheme)
	}
	return nil
}

func validateHTTPSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("expected https:// URL with host")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("unsupported scheme %q (expected https)", u.Scheme)
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
