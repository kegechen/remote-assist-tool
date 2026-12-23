package assets

import "embed"

// StaticFS 离线内嵌的前端静态资源，由 gui 路由 /assets/ 及 relay 应急 Web 入口提供，不依赖外网 CDN：
//   - xterm/：@xterm/xterm 5.5.0（xterm.js.gz 预压缩内嵌以减小二进制体积）与 @xterm/addon-fit 0.10.0（MIT，许可证文件随包保留）
//   - pty/：真终端页脚本与样式（pty_term.js / pty_term.css）
//   - web/：纯浏览器应急 Web 入口的 WASM Worker 与前端适配层（web_shim.js / web_worker.js / wasm_exec.js.gz）
//
//go:embed xterm pty web
var StaticFS embed.FS
