#!/bin/bash
set -euo pipefail

# 编译 Go WASM 并导出可直接部署到 Cloudflare Pages 的静态站点目录 dist-web/。
# 额外参数原样透传给 cmd/webexport，例如：
#   ./scripts/build-web.sh -default-relay wss://relay.example.com:8443/ws
#   ./scripts/build-web.sh -nodes "A=wss://a.example.com:8443/ws,B=wss://b.example.com:8443/ws"

cd "$(dirname "$0")/.."

mkdir -p bin
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS="-s -w -X github.com/remote-assist/tool/internal/version.Version=${VERSION}"

echo "[1/2] Building bin/remote_help.wasm (version: ${VERSION})..."
GOOS=js GOARCH=wasm go build -trimpath -ldflags "${LDFLAGS}" -o "bin/remote_help.wasm" ./cmd/webwasm

echo "[2/2] Exporting static site to dist-web/..."
go run ./cmd/webexport -out dist-web -wasm bin/remote_help.wasm "$@"

echo "Done! Deploy dist-web/ to Cloudflare Pages (e.g. npx wrangler pages deploy dist-web)."
