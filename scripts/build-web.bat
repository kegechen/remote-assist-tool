@echo off
setlocal
cd /d "%~dp0.."

rem Build Go WASM and export static site to dist-web/ for Cloudflare Pages.
rem Extra flags are forwarded to cmd/webexport (e.g. -default-relay wss://relay.example.com:8443/ws).

if not exist bin mkdir bin
for /f "delims=" %%v in ('git describe --tags --always --dirty 2^>nul') do set VERSION=%%v
if "%VERSION%"=="" set VERSION=dev
set LDFLAGS=-s -w -X github.com/remote-assist/tool/internal/version.Version=%VERSION%

echo [1/2] Building bin\remote_help.wasm (version: %VERSION%)...
setlocal
set GOOS=js
set GOARCH=wasm
go build -trimpath -ldflags "%LDFLAGS%" -o "bin/remote_help.wasm" ./cmd/webwasm
if errorlevel 1 (
    endlocal
    echo Failed to build remote_help.wasm
    exit /b 1
)
if exist "bin\remote_help.wasm.gz" del /q "bin\remote_help.wasm.gz"
endlocal

echo [2/2] Exporting static site to dist-web\...
go run ./cmd/webexport -out dist-web -wasm bin/remote_help.wasm %*
if errorlevel 1 (
    echo Failed to export dist-web
    exit /b 1
)

echo Done! Deploy dist-web\ to Cloudflare Pages (e.g. wrangler pages deploy dist-web).
exit /b 0
