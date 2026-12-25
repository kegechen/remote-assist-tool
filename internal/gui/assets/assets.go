package assets

var IndexHTML = []byte(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Remote Assist GUI</title>
<style>
/* ===== 设计 token：VS Code Modern 一体式工作台 + 三套主题（浅色/灰色/深色），由 html[data-theme] 切换 ===== */
:root{
  --ui:"Segoe UI Variable Text","Segoe UI","Microsoft YaHei UI","Microsoft YaHei","PingFang SC","Noto Sans CJK SC",system-ui,sans-serif;
  --mono:"Cascadia Mono","JetBrains Mono",Consolas,"Microsoft YaHei UI","Microsoft YaHei",monospace;
  --r-lg:6px;--r-md:5px;--r-sm:4px;--gap:0px;
  /* 深色（Dark Modern，默认） */
  color-scheme:dark;
  --bg:#181818;--bar-bg:#181818;--side-bg:#181818;--tab-bg:#181818;--editor-bg:#1f1f1f;--panel-bg:#181818;
  --text:#d4d4d4;--text-hi:#ffffff;--muted:#9d9d9d;--dim:#7d7d7d;
  --accent:#0078d4;--accent-hi:#3794ff;--accent-ink:#ffffff;--accent-rgb:55,148,255;
  --ok:#4ec970;--ok-rgb:78,201,112;--err:#f14c4c;--err-rgb:241,76,76;--warn:#cca700;--warn-rgb:204,167,0;--ok-ink:#0b1a10;
  --glass:#1f1f1f;--pop:#252526;--glass-solid:#252526;--pop-solid:#252526;
  --fill:rgba(255,255,255,.055);--fill-hover:rgba(255,255,255,.11);--field:#252526;--well:#141414;
  --line:#2b2b2b;--line-hi:#3e3e42;--hl:transparent;
  --shadow:0 6px 20px rgba(0,0,0,.42);
  --brand1:#4ea1ff;--brand2:#0078d4;--drv:#b180d7;--toast-bg:#2a1d1f;
  --term-bg:#181818;--term-fg:#cccccc;--term-dim:#7d7d7d;--term-green:#4ec970;--term-red:#f14c4c;--term-yellow:#cca700;--term-blue:#3794ff;
}
:root[data-theme=gray]{
  color-scheme:dark;
  --bg:#222428;--bar-bg:#222428;--side-bg:#222428;--tab-bg:#222428;--editor-bg:#282a2e;--panel-bg:#222428;
  --text:#dcdfe4;--text-hi:#ffffff;--muted:#a4a9b2;--dim:#838892;
  --accent:#3b8eea;--accent-hi:#58a6ff;--accent-ink:#ffffff;--accent-rgb:88,166,255;
  --ok:#57c978;--ok-rgb:87,201,120;--err:#f46666;--err-rgb:244,102,102;--warn:#ddb93a;--warn-rgb:221,185,58;--ok-ink:#0b1a10;
  --glass:#282a2e;--pop:#2d3036;--glass-solid:#2d3036;--pop-solid:#2d3036;
  --fill:rgba(255,255,255,.06);--fill-hover:rgba(255,255,255,.12);--field:#1e2024;--well:#1a1c20;
  --line:#34373e;--line-hi:#4a4e58;--hl:transparent;
  --shadow:0 6px 20px rgba(0,0,0,.36);
  --brand1:#6cb6ff;--brand2:#3b8eea;--drv:#c09ce6;--toast-bg:#36262a;
  --term-bg:#212327;--term-fg:#dcdfe4;--term-dim:#838892;--term-green:#57c978;--term-red:#f46666;--term-yellow:#ddb93a;--term-blue:#58a6ff;
}
:root[data-theme=light]{
  color-scheme:light;
  --bg:#f8f8f8;--bar-bg:#f8f8f8;--side-bg:#f8f8f8;--tab-bg:#f3f3f3;--editor-bg:#ffffff;--panel-bg:#f8f8f8;
  --text:#333333;--text-hi:#111111;--muted:#616161;--dim:#767676;
  --accent:#005fb8;--accent-hi:#005fb8;--accent-ink:#ffffff;--accent-rgb:0,95,184;
  --ok:#16823c;--ok-rgb:22,130,60;--err:#c72e2e;--err-rgb:199,46,46;--warn:#9a6700;--warn-rgb:154,103,0;--ok-ink:#ffffff;
  --glass:#ffffff;--pop:#ffffff;--glass-solid:#f3f3f3;--pop-solid:#ffffff;
  --fill:rgba(0,0,0,.045);--fill-hover:rgba(0,0,0,.085);--field:#ffffff;--well:#e8eaed;
  --line:#e5e5e5;--line-hi:#cecece;--hl:transparent;
  --shadow:0 6px 20px rgba(0,0,0,.12);
  --brand1:#0078d4;--brand2:#005fb8;--drv:#6b4fb0;--toast-bg:#fff2f2;
  --term-bg:#ffffff;--term-fg:#333333;--term-dim:#767676;--term-green:#16823c;--term-red:#c72e2e;--term-yellow:#9a6700;--term-blue:#005fb8;
}
:root{--accent-soft:rgba(var(--accent-rgb),.14);--accent-line:rgba(var(--accent-rgb),.45)}
/* 切换主题时短暂打开过渡，平滑变色（由 JS 加类、150ms 后移除） */
html.theme-anim *,html.theme-anim *::before,html.theme-anim *::after{transition:background-color .15s ease,color .15s ease,border-color .15s ease,box-shadow .15s ease,fill .15s ease,stroke .15s ease!important}
*{box-sizing:border-box;margin:0;padding:0}
*{scrollbar-width:thin;scrollbar-color:var(--line-hi) transparent}
::-webkit-scrollbar{width:10px;height:10px}
::-webkit-scrollbar-track{background:transparent}
::-webkit-scrollbar-thumb{background:rgba(128,128,128,.28);border-radius:0;border:2px solid transparent;background-clip:content-box}
::-webkit-scrollbar-thumb:hover{background:rgba(128,128,128,.48);background-clip:content-box}
::-webkit-scrollbar-corner{background:transparent}
/* 拖动分隔条时全局禁选：否则横向拖拽会把界面文字一路选中 */
body.resizing{user-select:none;cursor:col-resize}
html,body{height:100%;font-family:var(--ui);font-size:13px;color:var(--text);background-color:var(--bg);overflow:hidden}
#app{display:flex;flex-direction:column;height:100%;padding:0;gap:0;min-width:0;background:var(--bg)}
/* VS Code 风格一体式区域：通过 1px 细分割线与层级底色区分，无割裂圆角大卡片 */
#conn-info,#ctxmenu{background:var(--pop);border:1px solid var(--line-hi);box-shadow:var(--shadow)}
header{position:relative;z-index:5;min-height:44px;padding:6px 12px;background:var(--bar-bg);border-bottom:1px solid var(--line);display:flex;flex-wrap:wrap;gap:6px 10px;align-items:center}
.brand{display:flex;align-items:center;gap:8px;margin-right:6px;user-select:none}
.brand svg{width:24px;height:24px;flex:none}
.brand .bname{font-size:13px;font-weight:600;line-height:1.2;color:var(--text-hi);letter-spacing:.01em;white-space:nowrap}
.hgrp{display:flex;align-items:center;gap:6px}
.lbl{color:var(--muted);font-size:12px;user-select:none;white-space:nowrap}
.hacts{gap:6px}
input,select,textarea{font-family:inherit}
header input.server,#treePath,#grepPattern,#grepRoot{background:var(--field);border:1px solid var(--line-hi);color:var(--text);border-radius:var(--r-sm);height:28px;padding:0 9px;font-size:12.5px;outline:0;transition:border-color .12s,box-shadow .12s}
header input.server{width:170px}
header input.server[hidden]{display:none}
header input.server:focus,#treePath:focus,#grepPattern:focus,#grepRoot:focus{border-color:var(--accent-hi);box-shadow:0 0 0 1px var(--accent-hi)}
::placeholder{color:var(--dim);opacity:1}
.codebox{display:inline-flex;align-items:center;cursor:text;background:var(--field);border:1px solid var(--line-hi);border-radius:var(--r-sm);padding:0 9px;height:28px;transition:border-color .12s,box-shadow .12s,opacity .15s}
.codebox:focus-within{border-color:var(--accent-hi);box-shadow:0 0 0 1px var(--accent-hi)}
header .codebox input.cseg{width:calc(14*(1ch + .08em) + 6px);background:transparent;border:0;outline:0;padding:0;text-align:left;color:var(--text-hi);font-family:var(--mono);font-size:12.5px;letter-spacing:.08em}
header .codebox input.cseg::placeholder{color:var(--dim);letter-spacing:.08em}
.codebox.off,.codebox.off:focus-within{opacity:.42;border-color:var(--line);box-shadow:none}
.codebox.off input.cseg{cursor:not-allowed}
/* 复选框做成紧凑开关 */
.chk{display:inline-flex;align-items:center;gap:6px;color:var(--muted);font-size:12px;cursor:pointer;user-select:none;white-space:nowrap}
.chk input{appearance:none;-webkit-appearance:none;position:relative;width:26px;height:15px;border-radius:8px;background:var(--fill-hover);border:1px solid var(--line-hi);margin:0;cursor:pointer;flex:none;transition:background .15s,border-color .15s}
.chk input::after{content:"";position:absolute;left:2px;top:2px;width:9px;height:9px;border-radius:50%;background:var(--muted);transition:transform .15s,background .15s}
.chk input:checked{background:var(--accent);border-color:transparent}
.chk input:checked::after{transform:translateX(11px);background:var(--accent-ink)}
.chk input:focus-visible{outline:1px solid var(--accent-hi);outline-offset:2px}
/* 按钮：VS Code 扁平紧凑桌面风 */
button{font-family:inherit;background:var(--accent);color:var(--accent-ink);border:1px solid transparent;height:28px;padding:0 13px;border-radius:var(--r-sm);cursor:pointer;font-weight:500;font-size:12.5px;transition:filter .12s,background .12s,border-color .12s,transform .08s}
button:hover{filter:brightness(1.1)}
button:active{transform:translateY(1px)}
button:disabled{opacity:.55;cursor:default}
button:focus-visible{outline:1px solid var(--accent-hi);outline-offset:1px}
button.sec{background:rgba(var(--err-rgb),.15);color:var(--err);border-color:rgba(var(--err-rgb),.4)}
button.sm{background:var(--fill);color:var(--text);border-color:var(--line-hi);height:26px;padding:0 10px;font-weight:500;font-size:12px}
button.sm:hover{background:var(--fill-hover);border-color:var(--line-hi);filter:none}
button.ghost{height:28px;padding:0 11px}
#btnDesk{color:var(--accent-hi);border-color:var(--accent-line);background:var(--accent-soft)}
#themeBtn{width:30px;height:30px;padding:0;display:inline-flex;align-items:center;justify-content:center;border-radius:var(--r-md);background:transparent;color:var(--muted);border-color:transparent}
#themeBtn:hover{background:var(--fill-hover);border-color:var(--line);color:var(--text-hi);filter:none}
#themeBtn svg{width:16px;height:16px;fill:none;stroke:currentColor;stroke-width:1.6;stroke-linecap:round;stroke-linejoin:round}
#themeMenu{display:none;position:fixed;z-index:1001;min-width:140px;padding:4px;border-radius:var(--r-lg);background:var(--pop);border:1px solid var(--line-hi);box-shadow:var(--shadow)}
#themeMenu .ti{display:flex;align-items:center;gap:8px;height:28px;padding:0 10px;border-radius:var(--r-sm);font-size:12.5px;color:var(--text);cursor:pointer;white-space:nowrap;user-select:none}
#themeMenu .ti:hover,#themeMenu .ti:focus-visible{background:var(--accent);color:var(--accent-ink);outline:0}
#themeMenu .ti:hover .ck,#themeMenu .ti:focus-visible .ck{color:var(--accent-ink)}
#themeMenu .ti .ck{width:12px;color:var(--accent-hi);font-weight:700;visibility:hidden}
#themeMenu .ti[aria-checked=true]{font-weight:600}
#themeMenu .ti[aria-checked=true] .ck{visibility:visible}
#fSave{background:var(--ok);color:var(--ok-ink);border-color:transparent}
#compat{margin-left:auto;display:inline-flex;align-items:center;gap:6px;color:var(--warn);font-size:12px;font-weight:500;white-space:nowrap}
#compat[hidden]{display:none}
#compat:not([hidden])+#status{margin-left:0}
#status{margin-left:auto;display:inline-flex;align-items:center;gap:6px;height:26px;padding:0 10px;border-radius:var(--r-sm);background:var(--fill);border:1px solid var(--line-hi);color:var(--muted);font-size:12px;font-weight:500}
#status::before{content:"";width:7px;height:7px;border-radius:50%;background:var(--dim);flex:none}
#status.ok{background:rgba(var(--ok-rgb),.12);border-color:rgba(var(--ok-rgb),.36);color:var(--ok)}
#status.ok::before{background:var(--ok)}
#status.ok.relay{background:var(--fill);border-color:var(--line-hi);color:var(--text)}
#status.ok.relay::before{background:var(--text)}
#status.bad{background:rgba(var(--err-rgb),.14);border-color:rgba(var(--err-rgb),.4);color:var(--err)}
#status.bad::before{background:var(--err)}
#status:disabled{cursor:default;opacity:1}
#status:not(:disabled){cursor:pointer}
#status:not(:disabled):hover{filter:brightness(1.12)}
#conn-info{display:none;position:fixed;right:10px;top:48px;width:min(340px,calc(100vw - 20px));z-index:1000;background:var(--pop);border-radius:var(--r-lg);padding:10px 14px}
#conn-info .conn-title{display:flex;align-items:center;justify-content:space-between;padding-bottom:8px;margin-bottom:4px;border-bottom:1px solid var(--line);font-weight:600;color:var(--text-hi)}
#conn-info .conn-row{display:grid;grid-template-columns:78px minmax(0,1fr);gap:8px;padding:4px 0;font-size:12px}
#conn-info .conn-label{color:var(--dim)}
#conn-info .conn-value{color:var(--text);overflow-wrap:anywhere;text-align:right}
#conn-info .transport-p2p{color:var(--ok)}
/* 通栏升级提示条：贴合顶栏下方 */
#upgrade-notice{display:none;min-height:34px;padding:5px 12px;border-radius:0;border:0;border-bottom:1px solid rgba(var(--warn-rgb),.35);background:rgba(var(--warn-rgb),.11);color:var(--warn);align-items:center;gap:10px;flex-wrap:wrap}
#upgrade-notice .up-main{flex:1;min-width:0;display:flex;align-items:center;gap:12px;flex-wrap:wrap}
#upgrade-notice .msg{flex:1 1 220px;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-size:12.5px}
#upgrade-notice .up-prog{display:inline-flex;align-items:center;gap:8px;flex:0 1 240px;min-width:160px}
#upgrade-notice .up-prog[hidden]{display:none}
#upgrade-notice .up-track{flex:1;height:5px;border-radius:999px;background:var(--field);border:1px solid var(--line);overflow:hidden;position:relative}
#upgrade-notice .up-fill{height:100%;width:0%;border-radius:999px;background:var(--warn);transition:width .18s ease}
#upgrade-notice .up-prog.indet .up-fill{width:35%!important;animation:upIndet 1.1s ease-in-out infinite}
@keyframes upIndet{0%{transform:translateX(-110%)}100%{transform:translateX(310%)}}
#upgrade-notice .up-pct{font-family:var(--mono);font-size:11.5px;min-width:38px;text-align:right;font-variant-numeric:tabular-nums}
#upgrade-notice .up-acts{display:flex;align-items:center;gap:6px;flex:none}
#upgrade-auto{background:var(--accent);color:var(--accent-ink);border-color:transparent;font-weight:500}
#upgrade-auto:hover{filter:brightness(1.1);background:var(--accent)}
#upgrade-notice.success{background:rgba(var(--ok-rgb),.11);border-bottom-color:rgba(var(--ok-rgb),.35);color:var(--ok)}
#upgrade-notice.success .up-fill{background:var(--ok)}
main{flex:1;display:flex;min-height:0;min-width:0;background:var(--editor-bg)}
/* 左侧目录树（VS Code Explorer Sidebar） */
#tree-panel{width:260px;min-width:120px;display:flex;flex-direction:column;flex-shrink:0;border-radius:0;background:var(--side-bg);overflow:hidden}
/* VS Code Sash 分隔条：1px 视觉细线 + 5px 透明拖曳热区，悬停/拖动亮强调蓝 */
#resizer{width:1px;flex-shrink:0;cursor:col-resize;position:relative;user-select:none;touch-action:none;background:var(--line);z-index:3}
#resizer::after{content:"";position:absolute;left:-2px;top:0;bottom:0;width:5px;background:transparent;transition:background .12s}
#resizer:hover::after,#resizer.dragging::after{background:var(--accent-hi);left:-1px;width:3px}
#tree-hdr{height:35px;padding:0 10px;border-bottom:1px solid var(--line);font-size:11.5px;color:var(--dim);display:flex;align-items:center;gap:8px}
#tree-hdr span{font-weight:600;color:var(--muted);letter-spacing:.05em;text-transform:uppercase;white-space:nowrap}
#treeToggle{width:30px;height:30px;padding:0;display:inline-flex;align-items:center;justify-content:center;border-radius:var(--r-md);background:transparent;color:var(--muted);border:1px solid transparent;cursor:pointer;flex-shrink:0;transition:background .12s,border-color .12s,color .12s,box-shadow .12s,transform .08s}
#treeToggle:hover{background:var(--fill-hover);border-color:var(--line);color:var(--text-hi);filter:none}
#treeToggle:active{transform:translateY(1px) scale(.96)}
#treeToggle[aria-pressed=true]{background:var(--accent-soft);border-color:var(--accent-line);color:var(--accent-hi);box-shadow:inset 0 1px 2px rgba(0,0,0,.22)}
#treeToggle[aria-pressed=true]:hover{filter:brightness(1.06)}
#treeToggle svg{width:16px;height:16px;fill:none;stroke:currentColor;stroke-width:1.6;stroke-linecap:round;stroke-linejoin:round}
#treeToggle .sb-fill{fill:transparent;stroke:none;transition:fill-opacity .15s,fill .15s}
#treeToggle[aria-pressed=true] .sb-fill{fill:currentColor;fill-opacity:.32}
body.tree-collapsed #tree-panel,body.tree-collapsed #resizer{display:none}
/* ===== 底部可收起/展开日志面板（VS Code Panel / Status Bar） ===== */
body.log-resizing{user-select:none;cursor:row-resize}
#log-resizer{height:1px;flex:none;cursor:row-resize;position:relative;user-select:none;touch-action:none;background:var(--line);z-index:3}
#log-resizer[hidden]{display:none}
#log-resizer::after{content:"";position:absolute;top:-2px;left:0;right:0;height:5px;background:transparent;transition:background .12s}
#log-resizer:hover::after,#log-resizer.dragging::after{background:var(--accent-hi);top:-1px;height:3px}
#log-panel{flex:none;display:flex;flex-direction:column;height:190px;min-height:90px;max-height:55vh;border-radius:0;background:var(--panel-bg);border-top:1px solid var(--line);overflow:hidden}
#log-panel:not(.collapsed){border-top:0}
#log-panel.collapsed{height:auto!important;min-height:0}
#log-hdr{flex:none;height:26px;padding:0 10px;display:flex;align-items:center;gap:8px;font-size:11.5px;color:var(--muted);cursor:pointer;user-select:none}
#log-panel:not(.collapsed) #log-hdr{height:30px;border-bottom:1px solid var(--line)}
#log-toggle{display:inline-flex;align-items:center;gap:5px;height:22px;padding:0 5px;border:0;border-radius:var(--r-sm);background:transparent;color:var(--text);font-weight:600;font-size:11.5px;cursor:pointer}
#log-toggle:hover{background:var(--fill-hover);filter:none}
#log-toggle .log-arr{width:13px;height:13px;fill:none;stroke:currentColor;stroke-width:1.7;stroke-linecap:round;stroke-linejoin:round;transition:transform .15s}
#log-panel:not(.collapsed) #log-toggle .log-arr{transform:rotate(180deg)}
.log-badge{display:inline-flex;align-items:center;justify-content:center;min-width:16px;height:15px;padding:0 5px;border-radius:999px;background:var(--accent-soft);color:var(--accent-hi);font-size:10px;font-family:var(--mono);font-weight:600}
.log-badge.has-err{background:rgba(var(--err-rgb),.2);color:var(--err)}
.log-badge[hidden]{display:none}
.log-preview{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;color:var(--dim);font-family:var(--mono);font-size:11px}
.log-acts{display:flex;align-items:center;gap:6px;margin-left:auto;flex:none}
#log-panel.collapsed .log-acts{display:none}
.log-act{height:21px!important;padding:0 8px!important;font-size:11px!important}
#log-body{flex:1;min-height:0;overflow:auto;padding:6px 12px;background:var(--term-bg);color:var(--term-fg);font-family:var(--mono);font-size:12px;line-height:1.5}
#log-panel.collapsed #log-body{display:none}
.log-line{display:flex;gap:8px;align-items:baseline;white-space:pre-wrap;word-break:break-all;padding:1px 0}
.log-ts{color:var(--term-dim);flex:none;font-size:11px}
.log-src{flex:none;font-size:10px;padding:0 4px;border-radius:3px;background:var(--fill);color:var(--muted);text-transform:uppercase}
.log-src.cli{color:var(--accent-hi)}
.log-src.upgrade{color:var(--warn)}
.log-line.error .log-txt{color:var(--term-red)}
.log-line.warn .log-txt{color:var(--term-yellow)}
#treePath{flex:1;min-width:0;height:24px;font-size:12px;border-radius:var(--r-sm);padding:0 7px}
#tree{flex:1;overflow:auto;padding:4px 6px}
.tdir,.tfile{padding:0 6px;height:24px;cursor:pointer;white-space:nowrap;border-radius:var(--r-sm);font-size:12.5px;display:flex;align-items:center;gap:5px;transition:background .08s}
.tdir{user-select:none}
.tdir.tdrv{height:auto;padding:5px 6px;flex-direction:column;align-items:stretch;gap:3px}
.tdir.tdrv .drv-top{display:flex;align-items:center;gap:5px;min-width:0}
.tdir.tdrv .drv-name{overflow:hidden;text-overflow:ellipsis;white-space:nowrap;min-width:0;flex:1}
.tdir.tdrv .drv-meta{display:flex;align-items:center;gap:7px;padding-left:17px}
.tdir.tdrv .drv-bar{display:block;flex:1;height:5px;border-radius:2px;background:var(--line-hi);overflow:hidden;min-width:36px}
.tdir.tdrv .drv-fill{display:block;height:100%;border-radius:2px;background:var(--accent)}
.tdir.tdrv .drv-fill.full{background:var(--err)}
.tdir.tdrv .drv-sp{flex:none;font-size:11px;color:var(--dim);font-variant-numeric:tabular-nums}
.tdir:hover,.tfile:hover{background:var(--fill-hover)}
.tdir .arr{display:inline-block;width:12px;text-align:center;color:var(--dim);font-size:10px;flex-shrink:0}
.tdir .arr.open::after{content:"\25BE"}
.tdir .arr.closed::after{content:"\25B8"}
.ico{width:15px;height:15px;flex:none;display:inline-flex;align-items:center;justify-content:center}
.ico svg{width:15px;height:15px;fill:none;stroke:currentColor;stroke-width:1.5;stroke-linecap:round;stroke-linejoin:round}
.ico.dir{color:var(--accent-hi)}.ico.drv{color:var(--drv)}.ico.fil{color:var(--dim)}
.tfile{padding-left:22px}
.tfile .sz{color:var(--dim);font-size:11px;margin-left:auto;padding-left:8px}
.tchildren{margin-left:11px;padding-left:4px;border-left:1px solid var(--line)}
.tloading{color:var(--dim);font-size:12px;padding:4px 8px}
/* 右侧主工作区（VS Code Editor Group）：无缝衔接，无外圆角与阴影 */
#right{flex:1;display:flex;flex-direction:column;min-width:0;border-radius:0;overflow:hidden;background:var(--editor-bg);border:0;box-shadow:none}
.tabs{display:flex;gap:0;padding:0;background:var(--tab-bg);border-bottom:1px solid var(--line);overflow-x:auto;min-height:35px;align-items:stretch}
.tabs .tab{padding:0 12px;height:35px;font-size:12.5px;color:var(--muted);cursor:pointer;border-radius:0;border-right:1px solid var(--line);display:flex;align-items:center;gap:6px;white-space:nowrap;user-select:none;position:relative;transition:background .1s,color .1s}
.tabs .tab:hover{background:var(--fill);color:var(--text)}
.tabs .tab.active{color:var(--text-hi);background:var(--editor-bg);font-weight:500}
.tabs .tab.active::after{content:"";position:absolute;left:0;right:0;top:0;height:2px;border-radius:0;background:var(--accent-hi)}
.tabs .tab .close{font-size:14px;line-height:1;color:var(--dim);margin-left:2px;width:18px;height:18px;border-radius:4px;display:inline-flex;align-items:center;justify-content:center;cursor:pointer}
.tabs .tab .close:hover{color:var(--text-hi);background:var(--fill-hover)}
.tabcontent{flex:1;display:flex;flex-direction:column;min-height:0;overflow:hidden}
/* 各面板与其输出区都要 min-height:0：flex 子项默认 min-height:auto，会把自己撑高而不是滚动 */
#term-box{display:none;flex-direction:column;flex:1;min-height:0}
#term-box .input-row{display:flex;align-items:baseline;gap:6px;margin-top:2px}
#term-box .prompt{color:var(--term-green);font-weight:bold;user-select:none;font-size:12.5px;line-height:1.5}
#termInput{flex:1;min-width:0;background:transparent;border:none;color:var(--term-fg);font-family:var(--mono);font-size:12.5px;line-height:1.5;height:auto;padding:0;outline:none;caret-color:var(--term-green)}
#term-output,#search-output,#file-content{font-family:var(--mono);font-size:12.5px;line-height:1.5}
#term-output{flex:1;min-height:0;overflow:auto;padding:14px 18px;background:var(--term-bg);color:var(--term-fg);cursor:text}
#term-output .err{color:var(--term-red)}#term-output .meta{color:var(--term-dim)}#term-output .ok,#term-output .cmd{color:var(--term-green)}
#term-log{white-space:pre-wrap;word-break:break-all}
#term-status{flex:none;display:flex;align-items:center;gap:10px;padding:4px 18px;font-size:12px;border-top:1px solid var(--line);color:var(--muted)}
#term-status .spacer{flex:1}
#termStop{display:none;height:22px;padding:0 10px;font-size:12px}
#search-box{display:none;flex-direction:column;flex:1;min-height:0}
#search-box .sp{padding:10px 14px;border-bottom:1px solid var(--line);display:flex;flex-wrap:wrap;gap:8px;align-items:center}
#search-box .sp label{color:var(--dim);font-size:12px}
#grepPattern,#grepRoot{flex:1;min-width:120px;height:30px;font-size:12.5px;font-family:var(--mono)}
#search-output{flex:1;min-height:0;overflow:auto;padding:12px 18px;background:var(--field);white-space:pre-wrap}
#file-box{display:none;flex-direction:column;flex:1;min-height:0}
#file-hdr{padding:8px 14px;border-bottom:1px solid var(--line);display:flex;align-items:center;gap:8px;font-size:12px;min-height:46px}
#file-hdr .path{color:var(--accent-hi);flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-family:var(--mono)}
#file-hdr .info{color:var(--dim);white-space:nowrap}
#file-hdr .image-tool{display:none;width:30px;padding:0;align-items:center;justify-content:center;font-size:13px}
#file-hdr #fZoomFit{width:44px}
#file-content{flex:1;min-height:0;overflow:auto;padding:12px 18px;white-space:pre-wrap;word-break:break-all;background:var(--field);line-height:1.55}
#file-content.image-preview{padding:0;display:block;position:relative;white-space:normal;background:var(--well);overscroll-behavior:contain}
#file-content.image-preview .image-stage{position:relative;min-width:100%;min-height:100%}
#file-content.image-preview img{display:block;position:absolute;max-width:none;max-height:none;object-fit:contain;user-select:none;-webkit-user-drag:none}
#file-editor{display:none;flex:1;min-height:0}
#file-editor textarea{width:100%;height:100%;background:var(--field);border:none;color:var(--text);font-family:var(--mono);font-size:12.5px;padding:12px 18px;resize:none;outline:none;line-height:1.55}
/* ===== 进程页（任务管理器样式）：工具栏 + 表格 + 分页 ===== */
#proc-box{display:none;flex-direction:column;flex:1;min-height:0}
#proc-bar{display:flex;align-items:center;gap:8px;padding:9px 14px;border-bottom:1px solid var(--line);flex-wrap:wrap}
#procQ{flex:0 1 300px;min-width:160px;height:30px;font-size:12.5px}
#procSize{height:30px;font-size:12px}
#procRefresh{height:30px}
#procMeta{margin-left:auto;font-size:12px;color:var(--muted);font-variant-numeric:tabular-nums}
#proc-wrap{flex:1;min-height:0;overflow:auto;background:var(--field)}
#procTable{width:100%;table-layout:fixed;border-collapse:collapse;font-family:var(--mono);font-size:12.5px;line-height:1.5}
#procTable th{position:sticky;top:0;z-index:1;background:var(--glass-solid);text-align:left;font-weight:600;color:var(--muted);padding:7px 10px;border-bottom:1px solid var(--line-hi);white-space:nowrap;cursor:pointer;user-select:none;font-size:12px}
#procTable th:hover{color:var(--text)}
#procTable th.sort-active{color:var(--accent-hi)}
#procTable th .p-arr{margin-left:4px;font-size:10px}
#procTable td{padding:5px 10px;border-bottom:1px solid var(--line);overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
#procTable tbody tr:hover{background:var(--fill-hover)}
#procTable .p-num{text-align:right;font-variant-numeric:tabular-nums}
#procTable .p-name{color:var(--text)}
#procTable .p-badge{display:inline-block;margin-left:6px;padding:0 6px;border-radius:8px;font-size:10.5px;line-height:16px;font-family:var(--ui);background:rgba(var(--warn-rgb),.16);color:var(--warn);vertical-align:1px}
#procTable .p-cmd{color:var(--dim)}
#procTable .p-warm{color:var(--warn)}
#procTable .p-hot{color:var(--err)}
#procTable .p-empty{text-align:center;padding:24px;color:var(--muted);white-space:normal}
#procTable .p-kill{height:24px;padding:0 10px;font-size:12px}
#procTable .p-kill:hover{color:var(--err);border-color:rgba(var(--err-rgb),.5)}
#procTable .p-kill:disabled{opacity:.5}
#procPager{display:flex;align-items:center;gap:10px;padding:8px 14px;border-top:1px solid var(--line);font-size:12px}
#procPager .meta{font-variant-numeric:tabular-nums}
#procPager button{height:26px;padding:0 10px;font-size:12px}
#procPager button:disabled{opacity:.45;cursor:default}
/* 进程操作提示：复用桌面页 toast 的形态与配色，非阻塞自动消失 */
#procToast{position:fixed;left:50%;top:14px;transform:translateX(-50%);z-index:2500;display:none;max-width:min(560px,calc(100vw - 32px));padding:7px 14px;border-radius:var(--r-md);background:var(--toast-bg);border:1px solid var(--line-hi);color:var(--text);font-size:12px;box-shadow:0 8px 24px rgba(0,0,0,.4)}
#procToast.bad{border-color:rgba(var(--err-rgb),.5);color:var(--err)}
.err{color:var(--err)}.meta{color:var(--muted)}.ok{color:var(--ok)}.cmd{color:var(--ok)}
/* 右键菜单（VS Code 风格） */
#ctxmenu{display:none;position:fixed;background:var(--pop);border-radius:var(--r-lg);padding:4px;z-index:999;min-width:150px}
#ctxmenu .ci{padding:0 10px;height:27px;display:flex;align-items:center;font-size:12.5px;cursor:pointer;color:var(--text);white-space:nowrap;border-radius:var(--r-sm)}
#ctxmenu .ci:hover{background:var(--accent);color:var(--accent-ink)}
#ctxmenu .ci.danger{color:var(--err)}
#ctxmenu .ci.danger:hover{background:rgba(var(--err-rgb),.18);color:var(--err)}
/* ===== 远程桌面页 ===== */
#desk-box{display:none;flex-direction:column;flex:1;min-height:0}
#desk-bar{flex:none;display:flex;gap:8px 12px;align-items:center;padding:8px 14px;border-bottom:1px solid var(--line);font-size:12px;color:var(--muted);flex-wrap:wrap}
#desk-bar .dk-grp{display:flex;align-items:center;gap:8px;flex-wrap:wrap}
#desk-bar .dk-sep{width:1px;height:16px;background:var(--line-hi)}
#desk-bar .dk-lbl{color:var(--dim);font-size:12px;user-select:none}
#deskWho{color:var(--accent-hi);font-size:12px;font-weight:600;max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
#desk-box:fullscreen{background:#000}
#desk-box:fullscreen #desk-view{padding:0;background:#000}
#desk-box:fullscreen #deskCv{border-radius:0;box-shadow:none}
#desk-box:fullscreen #deskCurCv{border-radius:0}
#desk-box:fullscreen #desk-bar{--text:#e8edf5;--muted:#a4b0c2;--dim:#8490a3;--fill:rgba(255,255,255,.09);--fill-hover:rgba(255,255,255,.16);--field:rgba(0,0,0,.35);--line:rgba(255,255,255,.14);--line-hi:rgba(255,255,255,.24);position:fixed;top:0;left:50%;transform:translateX(-50%);z-index:40;max-width:96vw;padding:6px 12px;gap:6px 10px;border:1px solid rgba(255,255,255,.16);border-top:0;border-radius:0 0 12px 12px;background:rgba(22,24,30,.92);color:var(--text);backdrop-filter:blur(8px);box-shadow:0 8px 28px rgba(0,0,0,.55);transition:transform .2s ease;flex-wrap:nowrap}
#desk-box:fullscreen #desk-bar #deskWho,#desk-box:fullscreen #desk-bar .dk-ctrls .dk-lbl,#desk-box:fullscreen #desk-bar #deskGo,#desk-box:fullscreen #desk-bar #deskFit,#desk-box:fullscreen #desk-bar #deskKeys,#desk-box:fullscreen #desk-bar #deskMore,#desk-box:fullscreen #desk-bar .dk-more{display:none}
#desk-box:fullscreen #desk-bar .dk-ctrls{gap:6px;flex-wrap:nowrap}
#desk-box:fullscreen #desk-bar select{height:26px;padding:0 24px 0 9px;background-color:rgba(28,31,40,.92);color:#e8edf5}
#desk-box:fullscreen #desk-bar select option{background:#1c1f28;color:#e8edf5}
#desk-box:fullscreen #deskHud{top:12px;right:14px}
#desk-box:fullscreen #deskInfo{--text:#e8edf5;--muted:#a4b0c2;--dim:#8490a3;--line:rgba(255,255,255,.14);--pop-solid:rgba(22,24,30,.96);border-color:rgba(255,255,255,.18)}
#desk-box:fullscreen #desk-bar.fs-hide{transform:translate(-50%,-100%)}
#desk-box:fullscreen #desk-bar.fs-hide::after{content:"";position:absolute;left:50%;bottom:-6px;transform:translateX(-50%);width:52px;height:4px;border-radius:2px;background:rgba(255,255,255,.35)}
#desk-view.dragover::after{content:"松开鼠标上传文件到远端桌面";position:absolute;inset:12px;z-index:35;display:flex;align-items:center;justify-content:center;border:3px dashed var(--accent);border-radius:12px;background:rgba(20,50,95,.72);color:#fff;font-size:20px;font-weight:600;pointer-events:none}
.dk-num{display:inline-block;text-align:right;font-variant-numeric:tabular-nums}
.dk-dot{width:7px;height:7px;border-radius:50%;background:var(--dim);flex:none}
@keyframes dkPulse{0%,100%{opacity:1}50%{opacity:.35}}
.dk-seg{display:inline-flex;background:var(--field);border:1px solid var(--line);border-radius:var(--r-md);padding:2px;gap:2px}
#desk-bar .dk-seg button{background:transparent;color:var(--muted);border:0;border-radius:8px;height:24px;min-width:30px;padding:0 10px;font-size:12px;font-weight:500;transition:background .15s,color .15s}
#desk-bar .dk-seg button:hover{background:var(--fill-hover);color:var(--text);filter:none}
#desk-bar .dk-seg button[aria-pressed=true]{background:var(--accent-soft);color:var(--accent-hi);font-weight:600;box-shadow:inset 0 0 0 1px var(--accent-line)}
#desk-bar .dk-btn{display:inline-flex;align-items:center;gap:6px;height:30px;padding:0 12px;background:var(--fill);color:var(--text);border:1px solid var(--line);border-radius:var(--r-md);font-size:12px;font-weight:500}
#desk-bar .dk-btn:hover{background:var(--fill-hover);border-color:var(--line-hi);filter:none}
#desk-bar .dk-btn:disabled{opacity:.45;cursor:default;background:var(--fill);border-color:var(--line)}
#desk-bar .dk-btn[aria-pressed=true]{color:var(--accent-hi);border-color:var(--accent-line);background:var(--accent-soft)}
#desk-bar .dk-btn svg,.dk-ov button svg{width:14px;height:14px;flex:none;fill:none;stroke:currentColor;stroke-width:1.6;stroke-linecap:round;stroke-linejoin:round}
#desk-bar select{appearance:none;-webkit-appearance:none;background:var(--field) url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='10' height='6'%3E%3Cpath d='M1 1l4 4 4-4' fill='none' stroke='%238a9099' stroke-width='1.4' stroke-linecap='round' stroke-linejoin='round'/%3E%3C/svg%3E") no-repeat right 10px center;color:var(--text);border:1px solid var(--line);border-radius:var(--r-md);height:30px;padding:0 28px 0 11px;font-size:12px;cursor:pointer;transition:border-color .15s}
#desk-bar select:hover{border-color:var(--line-hi)}
#desk-bar .dk-hide{display:none}
#desk-bar button:focus-visible,#desk-bar select:focus-visible,#deskCtl:focus-visible,.dk-ov button:focus-visible{outline:2px solid var(--accent);outline-offset:1px}
/* 第二排：默认收起，点「更多」展开；收起后第一排尽量保持单行 */
#desk-bar .dk-more{display:none;flex-basis:100%;align-items:center;padding-top:8px;border-top:1px solid var(--line);gap:8px}
#desk-bar.more-open .dk-more{display:flex}
#desk-bar .dk-more-btn svg{transition:transform .15s}
#desk-bar.more-open .dk-more-btn{color:var(--accent-hi);border-color:var(--accent-line);background:var(--accent-soft)}
#desk-bar.more-open .dk-more-btn svg{transform:rotate(180deg)}
/* 合并后的连接状态 + 信号 + 连接时长胶囊：未连/加载/错误显示状态点与文案；live 显示信号格+已连接+时长，颜色随链路质量变化 */
.dk-sig{display:inline-flex;align-items:center;gap:6px;height:26px;padding:0 10px;border-radius:13px;background:var(--fill);border:1px solid var(--line);color:var(--muted);font-size:12px;font-variant-numeric:tabular-nums;white-space:nowrap;cursor:pointer}
.dk-sig:hover{background:var(--fill-hover);border-color:var(--line-hi);filter:none}
.dk-sig svg.dk-sig-ico{width:13px;height:13px;fill:none;stroke:currentColor;stroke-width:1.6;stroke-linecap:round;flex:none}
.dk-sig .dk-sig-sep{opacity:.55}
.dk-sig[data-state=live] .dk-dot{display:none}
.dk-sig:not([data-state=live]) .dk-sig-ico,.dk-sig:not([data-state=live]) .dk-sig-sep,.dk-sig:not([data-state=live]) #deskClock{display:none}
.dk-sig[data-state=loading] .dk-dot,.dk-sig[data-state=resume] .dk-dot{background:var(--warn);animation:dkPulse 1.2s ease-in-out infinite}
.dk-sig[data-state=loading],.dk-sig[data-state=resume]{color:var(--warn)}
.dk-sig[data-state=error] .dk-dot{background:var(--err)}
.dk-sig[data-state=error]{color:var(--err)}
.dk-sig[data-state=live][data-s=ok]{color:var(--ok);background:rgba(var(--ok-rgb),.11);border-color:rgba(var(--ok-rgb),.3)}
.dk-sig[data-state=live][data-s=warn]{color:var(--warn);background:rgba(var(--warn-rgb),.11);border-color:rgba(var(--warn-rgb),.3)}
.dk-sig[data-state=live][data-s=bad]{color:var(--err);background:rgba(var(--err-rgb),.11);border-color:rgba(var(--err-rgb),.3)}
/* 连接状态浮层 */
.dk-pop{position:fixed;z-index:80;width:350px;max-width:92vw;padding:11px 13px;border:1px solid var(--line);border-radius:var(--r-lg);background:var(--pop-solid);box-shadow:var(--shadow);font-size:12px;color:var(--text)}
.dk-pop[hidden]{display:none}
.dk-pop .hd{display:flex;align-items:center;justify-content:space-between;margin-bottom:7px;font-weight:600;color:var(--muted)}
.dk-pop .hd .x{border:0;background:transparent;color:var(--dim);font-size:15px;line-height:1;cursor:pointer;padding:2px 4px}
.dk-pop .row{display:flex;justify-content:space-between;align-items:baseline;gap:14px;padding:3px 0;line-height:1.5}
.dk-pop .row>.k{color:var(--dim);flex:none}
.dk-pop .row>.v{font-weight:500;text-align:right;word-break:break-all}
.dk-pop .sep{height:1px;background:var(--line);margin:6px 0}
.dk-pop .v.good{color:var(--ok)}.dk-pop .v.warn{color:var(--warn)}.dk-pop .v.bad{color:var(--err)}
.dk-sw{display:inline-flex;align-items:center;gap:8px;cursor:pointer;color:var(--muted);user-select:none}

/* 快捷键区：按钮 + 编辑入口。编辑面板内嵌在工具栏下方，样式复用主题变量。 */
#deskKeys .dk-keys-edit{display:inline-flex;align-items:center;gap:5px}
#deskKeys .dk-keys-empty{color:var(--dim);font-size:12px;padding:0 4px}
.dk-keys-panel{position:fixed;z-index:85;left:50%;top:50%;transform:translate(-50%,-50%);width:min(780px,94vw);max-height:min(80vh,760px);overflow:auto;padding:12px 14px;border:1px solid var(--line);border-radius:var(--r-lg);background:var(--pop-solid);box-shadow:var(--shadow);font-size:12px;color:var(--text)}
.dk-keys-panel[hidden]{display:none}
.dk-keys-panel .hd{display:flex;align-items:center;justify-content:space-between;gap:10px;margin-bottom:8px;font-weight:600;color:var(--muted)}
.dk-keys-panel .hd .x{border:0;background:transparent;color:var(--dim);font-size:16px;line-height:1;cursor:pointer;padding:2px 6px}
.dk-keys-panel .hint{color:var(--dim);font-weight:400;margin-bottom:10px;line-height:1.6}
.dk-kl{display:flex;flex-wrap:wrap;gap:6px;margin-bottom:12px}
.dk-kl .row{display:inline-flex;align-items:center;gap:4px;padding:3px 4px 3px 9px;border:1px solid var(--line);border-radius:var(--r-md);background:var(--fill)}
.dk-kl .row .nm{font-weight:600;font-family:var(--mono)}
.dk-kl .row .lb{color:var(--dim);max-width:150px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.dk-kl .row button{border:0;background:transparent;color:var(--dim);cursor:pointer;padding:1px 4px;font-size:12px;border-radius:6px}
.dk-kl .row button:hover{background:var(--fill-hover);color:var(--text)}
.dk-kl .row button.del:hover{color:var(--err)}
.dk-kl .empty{color:var(--dim)}
.dk-capture{display:flex;align-items:center;gap:8px;margin-bottom:10px;padding:9px 12px;border:1px dashed var(--line-hi);border-radius:var(--r-md);background:var(--field);color:var(--text);cursor:pointer;user-select:none}
.dk-capture.on{border-color:var(--accent-line);background:var(--accent-soft);color:var(--accent-hi)}
.dk-capture .kbd{font-family:var(--mono);font-weight:600;padding:1px 7px;border:1px solid var(--line-hi);border-radius:5px;background:var(--fill)}
.dk-capture .msg{margin-left:auto;color:var(--dim);font-size:11.5px}
.dk-capture.on .msg{color:var(--accent-hi)}
/* 软键盘：全尺寸键盘排列，点击按键加入组合键 */
.dk-kb{display:flex;flex-direction:column;gap:4px;padding:8px;border:1px solid var(--line);border-radius:var(--r-md);background:var(--field);overflow-x:auto}
/* 74 列网格（1 列 = 1/4 键位）：每行共用同一组列轨道，键与空隙都落在固定列边界上，
   主键区右缘、导航区、方向键列才能逐行严格对齐；键间缝由键自身 2px 外边距拼出。 */
.dk-kb .krow{display:grid;grid-template-columns:repeat(74,minmax(0,1fr))}
.dk-kb .kcell{grid-column:span var(--t,4);min-width:0;display:inline-flex}
.dk-kb .k{flex:1 1 auto;min-width:0;height:30px;margin:0 2px;padding:0 2px;display:inline-flex;align-items:center;justify-content:center;border:1px solid var(--line);border-radius:5px;background:var(--fill);color:var(--text);font-size:11.5px;font-family:var(--mono);cursor:pointer;white-space:nowrap;overflow:hidden;user-select:none}
.dk-kb .k:hover{background:var(--fill-hover);border-color:var(--line-hi)}
.dk-kb .k.mod.pressed{background:var(--accent-soft);border-color:var(--accent-line);color:var(--accent-hi)}
.dk-kb .k.taken{opacity:.72}
.dk-keys-panel .ft{display:flex;align-items:center;gap:8px;margin-top:10px;justify-content:flex-end}
.dk-keys-panel .ft .err{color:var(--err);margin-right:auto;min-height:1em}
.dk-keys-panel .dk-btn{height:28px}
#deskCtl{appearance:none;-webkit-appearance:none;position:relative;width:30px;height:17px;border-radius:9px;background:var(--fill-hover);border:1px solid var(--line);margin:0;cursor:pointer;transition:background .15s;flex:none}
#deskCtl::after{content:"";position:absolute;left:2px;top:2px;width:11px;height:11px;border-radius:50%;background:var(--muted);transition:transform .15s,background .15s}
#deskCtl:checked{background:var(--accent);border-color:transparent}
#deskCtl:checked::after{transform:translateX(13px);background:var(--accent-ink)}
#deskCtl:disabled{opacity:.45;cursor:not-allowed}
.dk-sw:has(#deskCtl:disabled){opacity:.65;cursor:not-allowed}
/* 画面区：纯色底，不叠任何 blur，无内边距与圆角，最大化展示远端桌面空间 */
#desk-view{position:relative;flex:1;min-height:0;overflow:auto;background:var(--well);display:flex;padding:0}
#deskStage{position:relative;margin:auto;flex:none;line-height:0}
#deskCv{display:block;border-radius:0;background:#000;box-shadow:none;cursor:default}
#deskCurCv{position:absolute;inset:0;width:100%;height:100%;pointer-events:none;border-radius:0}
#desk-view:not([data-s=live]) #deskCurCv{opacity:0}
#desk-view.ro #deskCv{cursor:default}
#desk-view:focus-within #deskCv{outline:1px solid var(--accent);outline-offset:-1px}
#desk-view.ro:focus-within #deskCv{outline:1px solid var(--dim);outline-offset:-1px}
#desk-view:not([data-s=live]) #deskCv{opacity:0;pointer-events:none}
#desk-view[data-s=loading] #deskCv{opacity:.3}
#deskKb{position:absolute;left:0;top:0;width:1px;height:1px;opacity:0;border:0;padding:0;outline:none}
.dk-chip{position:absolute;display:inline-flex;align-items:center;gap:6px;height:22px;padding:0 10px;border-radius:11px;background:rgba(18,19,22,.78);border:1px solid rgba(255,255,255,.12);color:#d3d6dc;font-size:11px;pointer-events:none;white-space:nowrap;z-index:1;transition:opacity .25s}
#deskHint{left:12px;top:12px}
#deskHint.auto-hide{opacity:0}
#deskHint span{display:none;align-items:center;gap:6px}
#desk-view .h-off{display:inline-flex}
#desk-view:focus-within .h-off{display:none}
#desk-view:focus-within .h-on{display:inline-flex;color:#a6e3a1}
#desk-view.ro .h-off,#desk-view.ro .h-on{display:none}
#desk-view.ro .h-ro{display:inline-flex;color:#f0d58a}
#desk-view:not([data-s=live]) #deskHint{display:none}
/* 右上角实时信息浮层：半透明毛玻璃，完全穿透鼠标操作（pointer-events:none），显示延迟/帧率/码率/分辨率 */
#deskHud{position:absolute;top:10px;right:12px;z-index:2;display:flex;flex-direction:column;gap:3px;padding:6px 10px;border-radius:10px;background:rgba(18,20,26,.58);border:1px solid rgba(255,255,255,.14);color:#e8edf5;font-size:11px;line-height:1.35;font-variant-numeric:tabular-nums;backdrop-filter:blur(10px) saturate(140%);-webkit-backdrop-filter:blur(10px) saturate(140%);box-shadow:0 4px 16px rgba(0,0,0,.28);pointer-events:none;user-select:none;white-space:nowrap}
#deskHud .hd-row{display:flex;align-items:center;gap:6px}
#deskHud .hd-dot{width:6px;height:6px;border-radius:50%;background:#8490a3;flex:none}
#deskHud[data-s=ok] .hd-dot{background:#52d17a}
#deskHud[data-s=warn] .hd-dot{background:#f0b84c}
#deskHud[data-s=bad] .hd-dot{background:#f06a6a}
#deskHud .hd-mode{font-weight:600;color:#fff}
#deskHud .hd-res{color:#c6d0e0;margin-left:auto}
#deskHud .hd-sep{opacity:.42}
#deskHud .hd-rtt.good{color:#7ee09b}#deskHud .hd-rtt.warn{color:#f5c969}#deskHud .hd-rtt.bad{color:#ff8484}
#desk-view:not([data-s=live]) #deskHud{display:none}
.dk-stat{display:inline-flex;align-items:center;gap:4px;font-size:12px;color:var(--dim);font-variant-numeric:tabular-nums;white-space:nowrap;padding:0 4px}
.dk-stat:empty{display:none}
.dk-ov{position:absolute;left:0;top:0;right:0;bottom:0;display:none;flex-direction:column;align-items:center;justify-content:center;gap:12px;padding:24px;text-align:center;z-index:2;color:var(--text)}
#desk-view:not([data-s=live]) .dk-ov{display:flex}
/* resume：切走再切回时先显示最后一帧，后台重连；不铺遮罩、不清画布 */
#desk-view[data-s=resume] #deskCv{opacity:.92;cursor:default}
#desk-view[data-s=resume] .dk-ov{display:none}
.dk-ic{width:52px;height:52px;border-radius:16px;background:var(--fill);border:1px solid var(--line);box-shadow:inset 0 1px 0 var(--hl);display:flex;align-items:center;justify-content:center;color:var(--muted)}
.dk-ic svg{display:none;width:22px;height:22px;fill:none;stroke:currentColor;stroke-width:1.5;stroke-linecap:round;stroke-linejoin:round}
#desk-view[data-s=idle] .ic-n,#desk-view[data-s=error] .ic-e{display:block}
#desk-view[data-s=loading] .sp{display:block;animation:dkSpin 1s linear infinite}
#desk-view[data-s=error] .dk-ic{color:var(--err);border-color:rgba(var(--err-rgb),.4)}
#deskMsg{max-width:420px;line-height:1.6;font-size:13px;color:var(--muted)}
#deskMsg.err{color:var(--err)}
.dk-ov button{display:none;align-items:center;gap:6px;height:32px;padding:0 16px;font-size:12px;font-weight:500;background:var(--fill);color:var(--text);border:1px solid var(--line);border-radius:var(--r-md)}
.dk-ov button:hover{background:var(--fill-hover);filter:none}
#desk-view[data-s=error] .dk-ov button{display:inline-flex}
#deskToast{position:absolute;left:50%;top:16px;transform:translateX(-50%);max-width:80%;padding:7px 14px;border-radius:var(--r-md);background:var(--toast-bg);border:1px solid rgba(var(--err-rgb),.5);color:var(--err);font-size:12px;white-space:pre-line;display:none;z-index:3;box-shadow:0 8px 24px rgba(0,0,0,.4)}
@keyframes dkSpin{to{transform:rotate(360deg)}}
/* ===== 连接中提示（屏幕中央）+ 选项「?」气泡；全部走主题变量 ===== */
.spin{display:inline-block;width:16px;height:16px;flex:none;border:2px solid var(--line-hi);border-top-color:var(--accent);border-radius:50%;animation:dkSpin .8s linear infinite;vertical-align:-3px}
#connect.loading{display:inline-flex;align-items:center;gap:7px;opacity:1;cursor:progress}
#connect.loading .spin{width:12px;height:12px;border-color:rgba(var(--accent-rgb),.35);border-top-color:var(--accent-ink)}
#connToast{position:fixed;left:50%;top:50%;transform:translate(-50%,-50%);z-index:2000;display:none;max-width:min(440px,calc(100vw - 32px));min-width:240px;padding:14px 18px;border-radius:14px;background:var(--pop-solid);color:var(--text);border:1px solid var(--line-hi);box-shadow:var(--shadow),0 18px 48px rgba(0,0,0,.28);font-size:13px;line-height:1.55}
#connToast .ct-row{display:flex;align-items:flex-start;gap:10px}
#connToast .ct-msg{font-weight:600;overflow-wrap:anywhere}
#connToast .ct-sub{color:var(--muted);font-size:12px;font-weight:400;margin-top:2px;overflow-wrap:anywhere}
#connToast .ct-ico{flex:none;width:16px;height:16px;margin-top:2px;display:none;font-weight:700;text-align:center;line-height:16px}
#connToast .ct-act{display:none;justify-content:flex-end;gap:8px;margin-top:12px}
#connToast .ct-act button{height:28px;padding:0 12px;font-size:12px}
#connToast.connecting .ct-act.c,#connToast.retry .ct-act.c,#connToast.confirm .ct-act.f{display:flex}
#connToast.error{background:var(--toast-bg);border-color:rgba(var(--err-rgb),.55)}
#connToast.error .ct-msg,#connToast.error .ct-ico{color:var(--err)}
#connToast.warn{border-color:rgba(var(--warn-rgb),.6)}
#connToast.warn .ct-msg,#connToast.warn .ct-ico{color:var(--warn)}
#connToast.confirm{border-color:rgba(var(--warn-rgb),.6)}
#connToast.confirm .ct-msg{color:var(--warn)}
#connToast.error .ct-ico,#connToast.warn .ct-ico,#connToast.confirm .ct-ico{display:block}
#connToast.error .spin,#connToast.warn .spin,#connToast.confirm .spin{display:none}
.qm{flex:none;width:16px;height:16px;min-width:16px;padding:0;margin:0 0 0 -3px;border-radius:50%;background:var(--fill);color:var(--muted);border:1px solid var(--line-hi);font-size:11px;font-weight:700;line-height:14px;text-align:center;cursor:help}
.qm:hover,.qm.on{background:var(--fill-hover);color:var(--text);border-color:var(--accent);filter:none}
.qm:focus-visible{outline:2px solid var(--accent);outline-offset:2px}
.tip{position:fixed;z-index:3000;display:none;width:min(320px,calc(100vw - 24px));padding:10px 12px;border-radius:var(--r-md);background:var(--pop-solid);color:var(--text);border:1px solid var(--line-hi);box-shadow:var(--shadow);font-size:12px;line-height:1.6;font-weight:400}
.tip b{color:var(--warn)}
@media (max-width:900px){#connToast{padding:12px 14px}}
/* 窄窗口：头部换行、工具栏紧凑，不出现横向溢出 */
@media (max-width:960px){.brand .bname{display:none}}
@media (max-width:900px){
  header{padding:6px 8px}
  header input.server{width:130px}
  #tree-panel{width:180px}
  #conn-info{top:46px}
}
@media (prefers-reduced-motion:reduce){*,*::before,*::after,html.theme-anim *,html.theme-anim *::before,html.theme-anim *::after{animation:none!important;transition:none!important}}
</style>
<script>
// 主题：偏好 auto/light/gray/dark 存 localStorage；auto 跟随系统（亮→浅色，暗→深色，灰色仅手动选）。
(function(){
  var K='ra-theme',R=document.documentElement,mq=window.matchMedia?matchMedia('(prefers-color-scheme: dark)'):null,rm=window.matchMedia?matchMedia('(prefers-reduced-motion: reduce)'):null,pref='auto',timer=0,ls=[];
  try{var v=localStorage.getItem(K);if(v==='light'||v==='gray'||v==='dark')pref=v}catch(e){}
  function eff(){return pref==='auto'?(mq&&mq.matches?'dark':'light'):pref}
  function apply(anim){
    if(anim&&!(rm&&rm.matches)){R.classList.add('theme-anim');clearTimeout(timer);timer=setTimeout(function(){R.classList.remove('theme-anim')},260)}
    R.setAttribute('data-theme',eff());R.setAttribute('data-pref',pref);
    for(var i=0;i<ls.length;i++){try{ls[i](pref,eff())}catch(e){}}
  }
  function set(p){pref=p;try{if(p==='auto')localStorage.removeItem(K);else localStorage.setItem(K,p)}catch(e){}apply(true)}
  if(mq){var f=function(){if(pref==='auto')apply(true)};if(mq.addEventListener)mq.addEventListener('change',f);else if(mq.addListener)mq.addListener(f)}
  window.RATheme={get:function(){return pref},eff:eff,set:set,on:function(fn){ls.push(fn)}};
  apply(false);
})();
</script>
</head>
<body>
<div id="app">
  <header>
    <div class="brand" id="brand"><svg viewBox="0 0 28 28" aria-hidden="true"><defs><linearGradient id="lg" x1="0" y1="0" x2="1" y2="1"><stop offset="0" style="stop-color:var(--brand1)"/><stop offset="1" style="stop-color:var(--brand2)"/></linearGradient></defs><rect x="1" y="1" width="26" height="26" rx="6" fill="url(#lg)" fill-opacity=".18" stroke="url(#lg)" stroke-width="1.4"/><path d="M8 10.5h12v7H8z" fill="none" stroke="url(#lg)" stroke-width="1.6" stroke-linejoin="round"/><path d="M11.5 20.5h5" stroke="url(#lg)" stroke-width="1.6" stroke-linecap="round"/></svg><span class="bname">Remote Assist</span></div>
    <div class="hgrp"><span class="lbl">协助码</span><span class="codebox" id="codeBox" title="协助码：直接输入或粘贴整串，自动按 4 位加“-”（也可粘贴 协助码@host:port）"><input class="cseg" id="codeInput" inputmode="text" autocomplete="off" autocapitalize="off" spellcheck="false" aria-label="协助码" placeholder="XXXX-XXXX-XXXX"></span><input type="hidden" id="code"></div>
    <div class="hgrp" id="relayGrp"><label class="chk" title="默认关闭（按协助码自动选择中转）；开启后可输入自定义中转地址"><input type="checkbox" id="customRelay"><span>自定义中转</span></label><input class="server" id="server" hidden placeholder="host:port" title="自定义中转服务地址，如 127.0.0.1:28443；关闭左侧开关时将按协助码自动找中转"></div>
    <label class="chk"><input type="checkbox" id="noauth" aria-describedby="tipNoauth"><span>NoAuth</span></label><button type="button" class="qm" id="qmNoauth" data-tip="tipNoauth" aria-label="NoAuth 说明" aria-describedby="tipNoauth" aria-expanded="false">?</button>
    <div class="hgrp hacts"><button id="connect">连接</button><button class="sm ghost" id="btnProc">进程</button><button class="sm ghost" id="btnDesk" title="查看并操控对端桌面（对端需 share --enable-desktop，且在已登录的图形会话中运行）">远程桌面</button></div>
    <span id="compat" hidden><span class="cm-txt">当前为兼容模式连接</span><button type="button" class="qm" id="qmCompat" data-tip="tipCompat" aria-label="兼容模式说明" aria-describedby="tipCompat" aria-expanded="false">?</button></span>
    <button id="status" title="连接状态与版本信息">未连接</button>
    <button class="sm" id="treeToggle" title="收起远端目录树" aria-label="收起远端目录树" aria-pressed="true"><svg viewBox="0 0 16 16" aria-hidden="true"><rect x="1.5" y="2.5" width="13" height="11" rx="2"/><rect class="sb-fill" x="2.2" y="3.2" width="3.6" height="9.6" rx="1"/><path d="M6 2.5v11"/></svg></button>
    <button class="sm" id="themeBtn" title="主题" aria-label="切换主题" aria-haspopup="menu" aria-expanded="false"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="5.5"/><path d="M8 2.5a5.5 5.5 0 0 1 0 11z" fill="currentColor"/></svg></button>
  </header>
  <div id="upgrade-notice"><div class="up-main"><span class="msg" id="upgrade-msg"></span><div class="up-prog" id="upgrade-prog" hidden><div class="up-track"><div class="up-fill" id="upgrade-prog-fill"></div></div><span class="up-pct" id="upgrade-prog-pct">0%</span></div></div><div class="up-acts"><button class="sm" id="upgrade-auto" title="自动下载对端系统架构对应的最新官方版本、校验 SHA256 后升级">一键升级</button><button class="sm" id="upgrade-select">选择升级包</button><input type="file" id="upgrade-file" style="display:none"></div></div>
  <main>
    <div id="tree-panel">
      <div id="tree-hdr"><span>远端</span><input id="treePath" placeholder="路径回车跳转"></div>
      <div id="tree"></div>
    </div>
    <div id="resizer" title="拖动调整目录树宽度"></div>
    <div id="right">
      <div class="tabs" id="tabbar"></div>
      <div class="tabcontent">
        <div id="term-box"><div id="pty-keys" role="toolbar" aria-label="终端快捷键"><button type="button" id="ptyK-ctrl-c" data-b="3" title="发送 Ctrl+C（中断）">Ctrl+C</button><button type="button" id="ptyK-ctrl-d" data-b="4" title="发送 Ctrl+D（EOF）">Ctrl+D</button><button type="button" id="ptyK-ctrl-z" data-b="26" title="发送 Ctrl+Z（挂起）">Ctrl+Z</button><button type="button" id="ptyK-esc" data-b="27" title="发送 Esc">Esc</button><button type="button" id="ptyK-tab" data-b="9" title="发送 Tab">Tab</button><span class="pk-msg" id="ptyKeyMsg" role="status" aria-live="polite"></span></div><div id="term-output"><div id="term-log"></div><div class="input-row"><span class="prompt" id="termPrompt">$</span><input id="termInput" autocomplete="off" autocapitalize="off" spellcheck="false" aria-label="命令输入"></div></div><div id="term-status"><span id="term-state" class="meta">未连接</span><button id="termStop" class="sec" type="button">中断 (Ctrl+C)</button><span class="spacer"></span><span class="meta" id="termNote"></span></div></div>
        <div id="search-box"><div class="sp"><label>正则:</label><input id="grepPattern" placeholder="TODO"><label>目录:</label><input id="grepRoot" placeholder="C:\\"><button class="sm" id="grepRun">搜索</button></div><div id="search-output"></div></div>
        <div id="proc-box"><div id="proc-bar"><input id="procQ" placeholder="搜索名称 / 命令行 / 用户 / PID" aria-label="搜索进程"><select id="procSize" aria-label="每页条数"><option value="20">每页 20</option><option value="50">每页 50</option><option value="100">每页 100</option></select><button class="sm" id="procRefresh" type="button">刷新</button><span class="meta" id="procMeta"></span></div><div id="proc-wrap"><table id="procTable"><colgroup id="procCols"></colgroup><thead id="procHead"></thead><tbody id="procBody"></tbody></table></div><div id="procPager"><button class="sm" id="procPrev" type="button">‹ 上一页</button><span class="meta" id="procPage"></span><button class="sm" id="procNext" type="button">下一页 ›</button></div></div>
        <div id="desk-box"><div id="desk-bar"><div class="dk-grp dk-status-grp"><button type="button" class="dk-sig" id="deskSig" data-s="idle" data-state="idle" aria-haspopup="true" aria-expanded="false" aria-controls="deskInfo" title="连接状态与信号详情"><i class="dk-dot"></i><svg class="dk-sig-ico" viewBox="0 0 16 16" aria-hidden="true"><path d="M2.5 13v-2.6M5.9 13V8.4M9.3 13V5.6M12.7 13V2.8"/></svg><span id="deskPillTxt">未连接</span><span class="dk-sig-sep" aria-hidden="true">·</span><span id="deskClock">00:00:00</span></button><span id="deskWho" title="远端主机"></span></div><div class="dk-grp dk-ctrls"><span class="dk-lbl">清晰度</span><select id="deskW" aria-label="清晰度" title="清晰度"><option value="0" selected>自动</option><option value="1280">流畅</option><option value="1920">高清</option><option value="2560">超清</option><option value="3840">原画</option></select><span class="dk-lbl">帧率</span><select id="deskFps" aria-label="帧率" title="帧率"><option value="0" selected>自动</option><option value="5">5</option><option value="10">10</option><option value="15">15</option><option value="30">30</option><option value="60">60</option></select><span class="dk-stat dk-hide" id="deskStat" aria-live="off"></span></div><div class="dk-grp dk-acts"><button class="dk-btn" id="deskGo" title="刷新 / 重新连接"><svg viewBox="0 0 16 16"><path d="M13.5 8a5.5 5.5 0 1 1-1.7-4"/><path d="M13 2v3h-3"/></svg>刷新</button><button class="dk-btn" id="deskShot" title="截取当前画面并保存为 PNG">截屏</button><button class="dk-btn" id="deskRec" title="录屏（H.264/H.265 零重编码导出 MP4，JPEG 模式用 WebM）">录屏</button><button class="dk-btn" id="deskUpload" title="上传文件到远端桌面（也可直接把文件拖进画面）">传文件</button><input type="file" id="deskFileIn" multiple hidden><button class="dk-btn" id="deskFull" title="全屏（顶部悬停唤出工具栏，支持拦截系统键）"><svg viewBox="0 0 16 16"><path d="M2 6V2h4M14 6V2h-4M2 10v4h4M14 10v4h-4"/></svg>全屏</button><label class="dk-sw" title="关闭后只看画面，不向对端发送鼠标键盘"><input type="checkbox" id="deskCtl" checked><span>允许操控</span></label><button type="button" class="dk-btn dk-more-btn" id="deskMore" data-open="false" aria-expanded="false" aria-controls="deskMoreRow" title="展开更多工具"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3.5 6L8 10.5L12.5 6"/></svg><span id="deskMoreTxt">更多</span></button></div><div class="dk-grp dk-more" id="deskMoreRow"><span class="dk-lbl dk-hide" id="deskDispLbl">显示器</span><select id="deskDisp" class="dk-hide" aria-label="显示器"><option value="0">显示器 1（主）</option></select><button class="dk-btn" id="deskFit" aria-pressed="false" title="切换适应窗口 / 原始大小"><svg viewBox="0 0 16 16"><rect x="2" y="3" width="12" height="10" rx="1.5"/><path d="M5.5 8h5"/></svg><span id="deskFitTxt">适应窗口</span></button><span class="dk-sep"></span><div class="dk-grp dk-keys" id="deskKeys" role="group" aria-label="发送快捷键"><span class="dk-lbl">快捷键</span><span id="deskKeyBtns" class="dk-keys-edit" role="group" aria-label="快捷键按钮"></span><button type="button" class="dk-btn" id="deskKeysEdit" title="编辑快捷键：增删快捷键，或点软键盘挑选按键" aria-haspopup="dialog" aria-expanded="false" aria-controls="deskKeysPanel"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2.5 11.5l8-8 2 2-8 8H2.5z"/><path d="M10 3.5l2 2"/></svg>编辑</button></div></div><select id="deskQ" class="dk-hide" aria-label="画质"><option value="0" selected>自动</option><option value="40">低</option><option value="60">中</option><option value="80">高</option></select></div><div id="deskInfo" class="dk-pop" role="dialog" aria-label="连接状态" hidden></div><div id="deskKeysPanel" class="dk-keys-panel" role="dialog" aria-label="编辑快捷键" hidden><div class="hd"><span>编辑快捷键</span><button type="button" class="x" id="deskKeysClose" aria-label="关闭">×</button></div><div class="hint">点「录制」后按下一个组合键，或直接在下方软键盘上点按键（可连续点单键，再点「添加」）。组合键必须至少含一个修饰键（Ctrl / Alt / Shift / Win，含右侧键），单键只允许 Esc、Tab、F1–F24 等系统键；Ctrl+Alt+Del 由系统安全桌面独占、普通注入伪造不了，因此不作为快捷键提供。配置保存在本机浏览器。</div><div class="dk-capture" id="deskKeyCapture" role="button" tabindex="0" aria-label="录制快捷键"><span class="kbd" id="deskKeyCaptureTxt">录制</span><span class="msg" id="deskKeyCaptureMsg">点此并按下组合键</span></div><div class="dk-kl" id="deskKeyList"></div><div class="dk-kb" id="deskKbSoft"></div><div class="ft"><span class="err" id="deskKeysErr"></span><button type="button" class="dk-btn" id="deskKeysClear">清空组合</button><button type="button" class="dk-btn" id="deskKeysAdd">添加</button><button type="button" class="dk-btn" id="deskKeysReset">恢复默认</button></div></div><div id="desk-view" data-s="idle"><div id="deskStage"><canvas id="deskCv" width="640" height="360"></canvas><canvas id="deskCurCv" width="640" height="360"></canvas></div><div id="deskKb" tabindex="0" role="application" aria-label="remote keyboard input"></div><div class="dk-chip" id="deskHint"><span class="h-off"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 2l8 6-3.5.8L7 12.5z"/></svg>点击画面开始操控</span><span class="h-on"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><rect x="1.5" y="4" width="13" height="8" rx="1.5"/><path d="M4.5 9.5h7"/></svg>键盘已捕获</span><span class="h-ro"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M1.5 8S4 3.5 8 3.5 14.5 8 14.5 8 12 12.5 8 12.5 1.5 8 1.5 8z"/><circle cx="8" cy="8" r="1.8"/></svg>只看不控</span></div><div id="deskHud" data-s="idle" aria-live="off"><div class="hd-row"><i class="hd-dot"></i><span class="hd-mode" id="deskHudMode">—</span><span class="hd-res" id="deskHudRes">—</span></div><div class="hd-row"><span class="hd-rtt" id="deskHudRtt">—</span><span class="hd-sep">·</span><span id="deskHudFps">—</span><span class="hd-sep">·</span><span id="deskHudBit">—</span></div></div><div id="deskToast"></div><div class="dk-ov" id="deskOv"><div class="dk-ic"><svg class="ic-n" viewBox="0 0 16 16"><rect x="1.5" y="2.5" width="13" height="8.5" rx="1.5"/><path d="M5.5 14h5M8 11v3"/></svg><svg class="ic-e" viewBox="0 0 16 16"><path d="M8 1.8l6.6 11.4H1.4z"/><path d="M8 6.5v3M8 11.3v.2"/></svg><svg class="sp" viewBox="0 0 16 16"><path d="M8 1.8a6.2 6.2 0 1 1-6.2 6.2"/></svg></div><div id="deskMsg"></div><button id="deskRetry"><svg viewBox="0 0 16 16"><path d="M13.5 8a5.5 5.5 0 1 1-1.7-4"/><path d="M13 2v3h-3"/></svg>重试</button></div></div></div>
        <div id="file-box"><div id="file-hdr"><span class="path" id="fpath"></span><span class="info" id="finfo"></span><button class="sm image-tool" id="fZoomOut" title="缩小" aria-label="缩小">−</button><button class="sm image-tool" id="fZoomFit" title="适合窗口">适配</button><button class="sm image-tool" id="fZoomIn" title="放大" aria-label="放大">+</button><button class="sm image-tool" id="fDownload" title="另存为" aria-label="另存为">⇩</button><button class="sm" id="fEdit" style="display:none">编辑</button><button class="sm" id="fSave" style="display:none">保存</button><button class="sm" id="fCancel" style="display:none">取消</button></div><div id="file-content"></div><div id="file-editor"><textarea id="fEditor"></textarea></div></div>
      </div>
    </div>
  </main>
  <div id="log-resizer" hidden title="拖动调整日志区域高度"></div>
  <section id="log-panel" class="collapsed" aria-label="运行日志">
    <div id="log-hdr">
      <button type="button" id="log-toggle" aria-expanded="false" aria-controls="log-body" title="展开 / 收起运行日志"><svg class="log-arr" viewBox="0 0 16 16" aria-hidden="true"><path d="M4.5 10L8 6.5L11.5 10"/></svg><span>运行日志</span></button>
      <span id="log-badge" class="log-badge" hidden>0</span>
      <span id="log-preview" class="log-preview">点击展开查看 WebUI 与 CLI 日志</span>
      <div class="log-acts"><button type="button" class="sm log-act" id="log-copy" title="复制全部日志">复制</button><button type="button" class="sm log-act" id="log-clear" title="清空日志">清空</button></div>
    </div>
    <div id="log-body" role="log" aria-live="off"></div>
  </section>
</div>
<div id="connToast" role="status" aria-live="polite" data-state=""><div class="ct-row"><span class="spin" aria-hidden="true"></span><span class="ct-ico" aria-hidden="true">!</span><div><div class="ct-msg" id="connToastMsg"></div><div class="ct-sub" id="connToastSub"></div></div></div><div class="ct-act c"><button type="button" class="sm" id="connCancel">取消连接 (Esc)</button></div><div class="ct-act f"><button type="button" class="sm" id="connLegacyNo">取消</button><button type="button" id="connLegacyOk">以兼容模式继续</button></div></div>
<div id="procToast" role="status" aria-live="polite"></div>
<div class="tip" id="tipNoauth" role="tooltip"><b>NoAuth（免协助码）</b><br>不输入协助码直接连接。仅当被控端以 share --standalone --no-auth 启动、且网络完全可信（内网）时使用：任何能连到该中继的设备都能控制被控端。</div>
<div class="tip" id="tipCompat" role="tooltip"><b>兼容模式（协议 v1）</b><br>对端是 0.0.x 旧版，已自动用 v1 兼容模式连接。该模式关闭了 AAD 绑定、强制密文参数与抗重放，仅限可信网络使用。建议升级被控端到新版。</div>
<div id="conn-info"></div>
<div id="ctxmenu"></div>
<div id="themeMenu" role="menu" aria-label="主题"></div>
<script>
const $=s=>document.querySelector(s),status=$('#status');
// 访问令牌从启动 URL 的 query 里取，之后每次调 API 都带 X-Auth-Token 头。
// 用自定义头是刻意的：自定义头必然触发 CORS 预检，跨站页面连预检都过不去，
// 从根上挡掉「任意网页偷偷调本地 GUI 去操控远端机器」。EventSource 和下载用的 <a>
// 设不了头，只能退回 query 参数（令牌本身即凭据，跨站方拿不到，同样安全）。
const _urlToken=new URLSearchParams(location.search).get('token')||'';
let _storedToken='';
try{if(typeof sessionStorage!=='undefined'&&sessionStorage)_storedToken=sessionStorage.getItem('rat_auth_token')||''}catch{}
const TOKEN=_urlToken||_storedToken;
// 读取令牌后存入 sessionStorage（保障按 F5 刷新后仍可鉴权）并暂存给随后加载的 pty_term.js
// （其读完即删除），再立即从地址栏/历史中擦除 ?token=，避免令牌长期暴露在地址栏与截图中。
if(TOKEN){
  try{if(_urlToken&&typeof sessionStorage!=='undefined'&&sessionStorage)sessionStorage.setItem('rat_auth_token',TOKEN)}catch{}
  try{window.__RAT_AUTH_TOKEN__=TOKEN}catch{}
  try{
    if(typeof history!=='undefined'&&history&&history.replaceState){
      const sp=new URLSearchParams(location.search);
      if(sp.has('token')){sp.delete('token');const qs=sp.toString();history.replaceState(null,'',(location.pathname||'/')+(qs?'?'+qs:'')+(location.hash||''))}
    }
  }catch{}
}
function withToken(path){return path+(path.includes('?')?'&':'?')+'token='+encodeURIComponent(TOKEN)}
let connecting=null,protoLegacy=false,protoDatagram=false;
let connected=false,cmdHistory=[],histIdx=-1,currentFilePath='',peerVersion='',helpVersion='',peerHost='',webuiVersion='',cliVersion='',defaultServerFromBackend='';
let tabs=[],activeTab=null;
function renderVersionBadge(w,c){
  if(w!==undefined&&w!=='')webuiVersion=String(w);
  if(c!==undefined&&c!=='')cliVersion=String(c);
  const brand=$('#brand');
  if(!brand)return;
  const parts=[];
  if(webuiVersion)parts.push('WebUI 版本: '+webuiVersion);
  if(cliVersion)parts.push('Help CLI 版本: '+cliVersion);
  brand.title=parts.join('\n');
}
const ICO={dir:'<svg viewBox="0 0 16 16"><path d="M1.8 4.2c0-.7.5-1.2 1.2-1.2h3l1.5 1.7H13c.7 0 1.2.5 1.2 1.2v6c0 .7-.5 1.2-1.2 1.2H3c-.7 0-1.2-.5-1.2-1.2z"/></svg>',drv:'<svg viewBox="0 0 16 16"><rect x="1.8" y="8" width="12.4" height="5" rx="1.4"/><path d="M3 8l1.6-4.5c.2-.5.6-.8 1.1-.8h4.6c.5 0 .9.3 1.1.8L13 8"/><path d="M11 10.5h.01"/></svg>',fil:'<svg viewBox="0 0 16 16"><path d="M4 1.8h5.2L12.6 5.2V13c0 .7-.5 1.2-1.2 1.2H4.6c-.7 0-1.2-.5-1.2-1.2V3c0-.7.5-1.2 1.2-1.2z"/><path d="M9 1.9v3.4h3.4"/></svg>'};
function mkIco(k){const e=document.createElement('span');e.className='ico '+k;e.innerHTML=ICO[k];return e}

function setCompat(on){const c=$('#compat');if(!c)return;if(!on){const q=$('#qmCompat'),t=$('#tipCompat');t.style.display='none';q.classList.remove('on');q.setAttribute('aria-expanded','false');q._pin=false}c.hidden=!on}
function setStatus(ok,text){connected=ok;setCompat(ok&&protoLegacy);status.textContent=text;status.className=ok?'ok':(text==='未连接'?'':'bad');status.disabled=false;renderConnBtn()}
// 连接与断开共用一个按钮：连上了它就是「断开」，没连就是「连接」。
function renderConnBtn(){const b=$('#connect');if(!b)return;
  if(connecting){b.disabled=true;b.className='loading';b.innerHTML='<span class="spin" aria-hidden="true"></span>连接中…';b.setAttribute('aria-busy','true');return}
  b.removeAttribute('aria-busy');b.disabled=false;b.textContent=connected?'断开':'连接';b.className=connected?'sec':''}

const es=new EventSource(withToken('/api/events')); // EventSource 设不了自定义头，只能走 query
// 后端广播的全是具名事件（event: xxx，不带 data 字段），而 onmessage 只对带 data 的帧
// 触发——所以原先那条 onmessage→底部日志框的线永远不会有内容，日志框一直是空的。
// 日志框已移除：状态归右上角状态灯，值得留痕的（重连/丢失）直接说给终端。
// 断线原因：后端在 reconnecting/reconnect-fail/lost 事件的 data 里带 JSON {reason,text,hint,retry,max}，
// 区分被控端断开 / 被控端重启 / 中继隧道断开 / 网络不可达 等，给出不同文案与建议动作。
let dropInfo=null;
function parseDrop(e){try{const d=JSON.parse(e&&e.data);if(d&&d.reason)return d}catch(_){}return null}
// 工具调用错误文本（含 peer_gone / tunnel_lost / not_connected）转成同一套中文文案
function dropFromErr(s){
  s=String(s||'');
  if(/peer_gone/.test(s))return /连接已更新/.test(s)?'被控端已重启或热升级，正在重新连接':'被控端已断开，请确认对方程序仍在运行';
  if(/tunnel_lost/.test(s))return '中继或隧道已断开，请检查网络与中继服务';
  if(/not_connected/.test(s))return dropInfo?dropInfo.text+'：'+dropInfo.hint:'连接已断开，请重新连接';
  return '';
}
es.addEventListener('connected',async ()=>{
  dropInfo=null;setStatus(true,'已连接');await refreshProto();
  if(!connected)return;
  loadDrives();termOnConnected();scheduleTransportPoll();
  if(peerWebShare&&(!activeTab||activeTab==='term')){
    openDesk();
  }else if(activeTab==='desk'){
    if(document.hidden===true){desk.pausedByHidden=true}
    else{
      if(desk.running){if(desk.ac){desk.ac.abort();desk.ac=null}desk.loopId++;desk.running=false}
      deskStart();
    }
  }
  if(peerWebShare&&!rtcDirect.open&&!rtcDirect.pc){
    rtcDirectStart();
  }
});
function applyTransportBadge(r){
  if(!connected)return;
  if(rtcDirect&&rtcDirect.open){
    status.textContent=rtcDirect.pathType==='lan'?'已连接 · WebRTC局域网直连':'已连接 · WebRTC直连';
    status.className='ok';
    return;
  }
  if(!r||!r.connected)return;
  const direct=!!(r.p2p&&r.p2p_path!=='udp_relay');
  const udpRelay=!!(r.p2p&&r.p2p_path==='udp_relay');
  status.textContent=direct?'已连接 · P2P':(udpRelay?'已连接 · UDP中转':'已连接 · 中转');
  status.className=direct?'ok':'ok relay';
}
let transportPollTimer=null;
function scheduleTransportPoll(){
  if(transportPollTimer){clearInterval(transportPollTimer);transportPollTimer=null}
  if(!connected)return;
  transportPollTimer=setInterval(()=>{if(!connected){clearInterval(transportPollTimer);transportPollTimer=null;return}refreshProto()},3000);
}
// 自动重连或后台 P2P 升级后刷新协议版本与传输路径（P2P 绿色 / 中转 黑色）；probe=0 仅读本地状态不发远端探针。
async function refreshProto(){
  const r=await api('/api/status?probe=0',{});
  if(!connected||!r||!r.connected)return;
  if(r.peer_host){peerHost=r.peer_host;const w=$('#deskWho');if(w)w.textContent=peerHost.split(' ')[0]}
  if(r.peer_version)peerVersion=r.peer_version;
  updatePeerWebShare(isWebSharePeer(peerHost,peerVersion));
  if(typeof r.desktop_readonly==='boolean')setPeerHandshakeReadOnly(r.desktop_readonly);
  if(r.webui_version||r.help_version||r.cli_version)renderVersionBadge(r.webui_version,r.help_version||r.cli_version);
  if(typeof r.latency_ms==='number'&&!(rtcDirect&&rtcDirect.open&&rtcDirect.rttMs>0))desk.rtt=r.latency_ms;
  if(r.proto_version){protoLegacy=String(r.proto_version)==='1';setCompat(protoLegacy)}
  protoDatagram=!!r.datagram;
  applyTransportBadge(r);
}
es.addEventListener('disconnected',()=>{peerRuntimeReadOnly=false;peerRuntimeReadOnlyReason='';rtcDirectClose(true);setStatus(false,'已断开');termOnDisconnected()});
es.addEventListener('reconnecting',e=>{
  peerRuntimeReadOnly=false;peerRuntimeReadOnlyReason='';
  rtcDirectClose(true);
  const d=parseDrop(e);dropInfo=d;
  setStatus(false,d?'重连中（'+d.text+'）':'重连中...');
  termLog('<span class="meta">连接断开'+(d?'：'+esc(d.text)+'。'+esc(d.hint):'')+'；正在自动重连...</span>');
});
es.addEventListener('reconnect-fail',e=>{
  const d=parseDrop(e);if(!d)return;
  const changed=!dropInfo||dropInfo.reason!==d.reason;dropInfo=d;
  setStatus(false,'重连中（'+d.text+'，第 '+d.retry+'/'+d.max+' 次失败）');
  if(changed)termLog('<span class="meta">重连失败：'+esc(d.text)+'。'+esc(d.hint)+'</span>');
});
es.addEventListener('lost',e=>{
  peerRuntimeReadOnly=false;peerRuntimeReadOnlyReason='';
  rtcDirectClose(true);
  const d=parseDrop(e);if(d)dropInfo=d;
  setStatus(false,d?'丢失（'+d.text+'）':'丢失');
  // 被 relay 封禁：只说那一句，不附重试建议——重试只会继续被拒
  if(d&&d.reason==='blocked'){termLog('<span class="err">'+esc(d.hint)+'</span>');return}
  termLog('<span class="err">自动重连失败'+(d?'：'+esc(d.text)+'。'+esc(d.hint):'')+'；请处理后重新点击连接</span>');
});
es.addEventListener('upgrade-progress',e=>{const n=$('#upgrade-notice');if(n.className==='success')return;n.style.display='flex';n.className='';const m=$('#upgrade-msg');m.textContent=e.data;m.title=e.data||''});
es.addEventListener('upgrade-meter',e=>{
  try{
    const m=JSON.parse(e.data||'{}');
    if(m.phase==='done'){setUpgradeMeter(100,false);return}
    const n=$('#upgrade-notice');
    if(n.className==='success')return;
    n.style.display='flex';
    n.className='';
    if(m.message){const el=$('#upgrade-msg');el.textContent=m.message;el.title=m.message}
    setUpgradeMeter(m.percent,true);
  }catch(_){}
});
es.onerror=()=>{};

// ===== 主题菜单 =====
(function(){
  const btn=$('#themeBtn'),menu=$('#themeMenu'),T=window.RATheme;
  const OPTS=[['auto','跟随系统'],['light','浅色'],['gray','灰色'],['dark','深色']];
  menu.innerHTML=OPTS.map(o=>'<div class="ti" role="menuitemradio" tabindex="0" data-v="'+o[0]+'"><span class="ck">✓</span>'+o[1]+'</div>').join('');
  const NAMES={auto:'跟随系统',light:'浅色',gray:'灰色',dark:'深色'};
  function sync(){const p=T.get();btn.title='主题：'+NAMES[p]+(p==='auto'?'（当前'+NAMES[T.eff()]+'）':'');menu.querySelectorAll('.ti').forEach(e=>e.setAttribute('aria-checked',e.dataset.v===p?'true':'false'))}
  function close(){menu.style.display='none';btn.setAttribute('aria-expanded','false')}
  function open(){const ci=$('#conn-info');if(ci)ci.style.display='none';const r=btn.getBoundingClientRect();menu.style.display='block';menu.style.top=(r.bottom+6)+'px';menu.style.right=Math.max(8,innerWidth-r.right)+'px';btn.setAttribute('aria-expanded','true');sync();const c=menu.querySelector('[aria-checked=true]');if(c)c.focus()}
  btn.addEventListener('click',e=>{e.stopPropagation();menu.style.display==='block'?close():open()});
  menu.addEventListener('click',e=>{e.stopPropagation();const t=e.target.closest('.ti');if(!t)return;T.set(t.dataset.v);close();btn.focus()});
  menu.addEventListener('keydown',e=>{
    const items=[...menu.querySelectorAll('.ti')],i=items.indexOf(document.activeElement);
    if(e.key==='ArrowDown'){e.preventDefault();items[(i+1)%items.length].focus()}
    else if(e.key==='ArrowUp'){e.preventDefault();items[(i+items.length-1)%items.length].focus()}
    else if(e.key==='Enter'||e.key===' '){e.preventDefault();if(i>=0)items[i].click()}
  });
  document.addEventListener('click',close);
  document.addEventListener('keydown',e=>{if(e.key==='Escape'&&menu.style.display==='block'){close();btn.focus()}});
  window.addEventListener('resize',close);
  T.on(sync);sync();
})();

async function api(path,body,sig){const ctrl=new AbortController();if(sig){if(sig.aborted)ctrl.abort();else sig.addEventListener('abort',()=>ctrl.abort(),{once:true})}const t=setTimeout(()=>ctrl.abort(),30000);try{const r=await fetch(path,{method:'POST',headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},body:JSON.stringify(body||{}),signal:ctrl.signal});return await r.json()}catch(e){return{ok:false,error:String(e)}}finally{clearTimeout(t)}}

function formatConnectedTime(seconds){
  seconds=Math.max(0,Number(seconds)||0);if(seconds<60)return seconds+' 秒';if(seconds<3600)return Math.floor(seconds/60)+' 分钟';return Math.floor(seconds/3600)+' 小时 '+Math.floor(seconds%3600/60)+' 分钟';
}
function connectionRow(label,value,cls){return'<div class="conn-row"><span class="conn-label">'+esc(label)+'</span><span class="conn-value '+(cls||'')+'">'+esc(value||'—')+'</span></div>'}
let connInfoSeq=0;
function placeConnectionInfo(){
  const panel=$('#conn-info');
  if(!panel||!status||typeof status.getBoundingClientRect!=='function')return;
  const r=status.getBoundingClientRect();
  if(r&&r.bottom>0){
    panel.style.top=Math.round(r.bottom+6)+'px';
    panel.style.right=Math.max(8,Math.round((window.innerWidth||0)-r.right))+'px';
  }
}
async function showConnectionInfo(){
  const panel=$('#conn-info'),tm=$('#themeMenu');
  if(tm){tm.style.display='none';const tb=$('#themeBtn');if(tb)tb.setAttribute('aria-expanded','false')}
  const seq=++connInfoSeq;
  panel.style.display='block';
  placeConnectionInfo();
  panel.innerHTML='<div class="conn-title"><span>连接状态</span><span class="meta">'+(connected?'测量中...':'读取中...')+'</span></div>';
  const r=await api(connected?'/api/status':'/api/status?probe=0',{});
  if(seq!==connInfoSeq||panel.style.display!=='block')return;
  if(r&&(r.webui_version||r.help_version||r.cli_version))renderVersionBadge(r.webui_version,r.help_version||r.cli_version);
  if(!r||!r.connected){
    const wv=(r&&r.webui_version)||webuiVersion,hv=(r&&(r.help_version||r.cli_version))||cliVersion;
    const srv=(r&&(r.server||r.default_server))||defaultServerFromBackend||'';
    const stLabel=(status&&status.textContent)||'未连接';
    panel.innerHTML='<div class="conn-title"><span>连接状态</span><span class="meta">'+esc(stLabel)+'</span></div>'+
      connectionRow('服务器',srv)+connectionRow('传输','')+connectionRow('往返延迟','')+
      connectionRow('远端主机','')+connectionRow('远端版本','')+connectionRow('工具协议','')+
      connectionRow('Help 版本',hv)+connectionRow('WebUI 版本',wv)+
      connectionRow('会话 ID','')+connectionRow('已连接','');
    return;
  }
  applyTransportBadge(r);
  const rtcOn=!!(rtcDirect&&rtcDirect.open);
  const mode=rtcOn?(rtcDirect.pathType==='lan'?'WebRTC 局域网直连':'WebRTC P2P 直连'):(r.p2p?(r.p2p_path==='udp_relay'?'UDP 中继':'P2P 直连'):'中继转发');
  const isDirect=rtcOn||(r.p2p&&r.p2p_path!=='udp_relay');
  const latency=(rtcOn&&rtcDirect.rttMs>0)?(rtcDirect.rttMs+' ms'):(r.latency_ms!==undefined?r.latency_ms+' ms':'不可用');
  const deskChan=rtcOn?'WebRTC DataChannel（直连）':(r.datagram?'数据报（QUIC）':'可靠流');
  panel.innerHTML='<div class="conn-title"><span>连接状态</span><span class="ok">'+esc(mode)+'</span></div>'+
    connectionRow('服务器',r.server)+connectionRow('传输',mode,isDirect?'transport-p2p':'')+connectionRow('往返延迟',latency)+
    connectionRow('远端主机',r.peer_host)+connectionRow('远端版本',r.peer_version)+connectionRow('工具协议',r.proto_version?('v'+r.proto_version+(r.proto_version==='1'?'（兼容模式，安全防护已降级）':'')):'')+connectionRow('桌面通道',deskChan)+connectionRow('Help 版本',r.help_version||r.cli_version||cliVersion)+
    connectionRow('WebUI 版本',r.webui_version||webuiVersion)+
    connectionRow('会话 ID',r.session_id)+connectionRow('已连接',formatConnectedTime(r.connected_seconds));
}
status.onclick=e=>{e.stopPropagation();const panel=$('#conn-info');if(panel.style.display==='block'){connInfoSeq++;panel.style.display='none'}else showConnectionInfo()};
$('#conn-info').onclick=e=>e.stopPropagation();
document.addEventListener('click',()=>{connInfoSeq++;$('#conn-info').style.display='none'});
document.addEventListener('keydown',e=>{if(e.key==='Escape'&&$('#conn-info').style.display==='block'){connInfoSeq++;$('#conn-info').style.display='none'}});
window.addEventListener('resize',()=>{if($('#conn-info').style.display==='block')placeConnectionInfo()});

// ========== 协助码输入 ==========
// 一个输入框：输入/粘贴时自动按 4 位加“-”显示（XXXX-XXXX-XXXX）。隐藏的 #code 始终是数据源：
// 无分隔的码（12 位全大写；旧版公网中转的 10 位大小写混合码保持原样），或粘贴的 code@host:port 原串。
// 支持 Ctrl+A 全选、点输入框任意处聚焦（点框内空白处光标落在末尾，继续填写）、中间插入/删除后光标位置保持。
(function(){
  const inp=$('#codeInput'),hid=$('#code'),box=$('#codeBox');
  const clean=s=>String(s||'').replace(/[^A-Za-z0-9]/g,'');
  // 12 位码全大写（本版中转）；其他长度（旧版中转的 10 位混合码）保持用户输入的大小写
  const norm=s=>s.length===12?s.toUpperCase():s;
  const group=s=>s.replace(/(.{4})(?=.)/g,'$1-');
  let raw=''; // 非空表示 #code 保留粘贴的原串（含 @host:port）
  function sync(){hid.value=raw||norm(clean(inp.value))}
  inp.addEventListener('input',()=>{
    const v=inp.value;
    if(v.indexOf('@')>=0){raw=v.trim();hid.value=raw;return} // 带 @host:port 的原串：不重排
    raw='';
    const pos=inp.selectionStart==null?v.length:inp.selectionStart;
    const before=clean(v.slice(0,pos)).length; // 光标之前的有效字符数
    const c=norm(clean(v).slice(0,12));
    const out=group(c);
    let p=0,n=0;
    while(p<out.length&&n<Math.min(before,c.length)){if(out[p]!=='-')n++;p++}
    if(out!==v)inp.value=out;
    inp.setSelectionRange(p,p);
    sync();
  });
  inp.addEventListener('keydown',e=>{
    if(e.isComposing)return;
    if(e.key==='Enter'){e.preventDefault();if(!connected)$('#connect').click()}
  });
  // 点输入框以外的框内区域（内边距）也聚焦，并把光标放到末尾：空则从头填，有内容则继续填
  box.addEventListener('mousedown',e=>{
    if(e.target===inp||inp.disabled)return;
    e.preventDefault();inp.focus();inp.setSelectionRange(inp.value.length,inp.value.length);
  });
  // 外部直接改 #code.value 后可派发 input 事件让输入框跟随
  hid.addEventListener('input',()=>{
    const t=hid.value;
    if(t.indexOf('@')>=0){raw=t;inp.value=t}
    else{raw='';inp.value=group(norm(clean(t).slice(0,12)))}
  });
  const na=$('#noauth');
  function syncNA(){const off=na.checked;inp.disabled=off;box.classList.toggle('off',off)}
  na.addEventListener('change',syncNA);syncNA();
})();

// ========== 连接流程：中央提示 + 取消 + 旧版自动降级 ==========
// 状态机：idle → connecting →（对端是旧版则 retry，由后端 SSE 通知）→ 成功 / 失败 / 需确认降级。
// connecting 非空期间连接按钮禁用，重复点击、回车都不会并发发起第二次。
let toastTimer=0;
const CONNECT_ABORT_MS=50000; // 略长于后端总时限（45s），让后端先给出归一化原因
function connToastHide(){clearTimeout(toastTimer);const t=$('#connToast');t.style.display='none';t.className='';t.setAttribute('data-state','')}
function connToastShow(state,msg,sub,autoHideMs){
  clearTimeout(toastTimer);
  const t=$('#connToast');t.className=state;t.setAttribute('data-state',state);
  $('#connToastMsg').textContent=msg;$('#connToastSub').textContent=sub||'';
  $('#connToastSub').style.display=sub?'block':'none';
  t.querySelector('.ct-ico').textContent=state==='error'?'×':'!';
  t.style.display='block';
  if(autoHideMs)toastTimer=setTimeout(connToastHide,autoHideMs);
}
function connectLabel(server,code){
  if(server)return server;
  const at=String(code||'').indexOf('@');
  return at>=0?code.slice(at+1).trim():'被协助端';
}
function cancelConnect(){if(connecting)connecting.ctrl.abort()}
$('#connCancel').onclick=cancelConnect;
$('#connLegacyNo').onclick=()=>{connToastHide();setStatus(false,'未连接')};
$('#connLegacyOk').onclick=()=>{connToastHide();doConnect(true)};
es.addEventListener('connect-fallback',()=>{if(connecting)connToastShow('retry','对端是旧版，正在以兼容模式重试…','仅限可信网络；兼容模式安全性较低')});

// 中转地址开关：默认收起（按协助码自动找中转），打开后显示输入框；若启动时通过 --server / REMOTE_RELAY_SERVER 指定了中转，则自动展开并填充。
function loadServerMemo(){try{return localStorage.getItem('ra-relay')||''}catch(_){return ''}}
function saveServerMemo(v){try{if(v)localStorage.setItem('ra-relay',v);else localStorage.removeItem('ra-relay')}catch(_){}}
let relayUserTouched=false;
function syncCustomRelayUI(focusInput){
  const chk=$('#customRelay'),inp=$('#server');
  if(!chk||!inp)return;
  const on=!!chk.checked;
  inp.hidden=!on;
  if(on){
    if(!inp.value){const memo=defaultServerFromBackend||loadServerMemo();if(memo)inp.value=memo}
    if(focusInput){inp.focus();if(inp.select)inp.select()}
  }
}
if($('#customRelay')){$('#customRelay').addEventListener('change',()=>{relayUserTouched=true;syncCustomRelayUI(true)});syncCustomRelayUI(false)}
if($('#server')){$('#server').addEventListener('input',()=>{relayUserTouched=true});$('#server').addEventListener('keydown',e=>{if(!e.isComposing&&e.key==='Enter'){e.preventDefault();if(!connected)$('#connect').click()}})}
// 同步后端版本与默认中转地址（--server / REMOTE_RELAY_SERVER）到界面。
if(TOKEN&&typeof fetch==='function'){
  fetch('/api/status?probe=0',{headers:{'X-Auth-Token':TOKEN}}).then(r=>r.ok?r.json():null).then(d=>{
    if(!d)return;
    renderVersionBadge(d.webui_version,d.help_version||d.cli_version);
    if(d.default_server){
      defaultServerFromBackend=d.default_server;
      const e=$('#server'),chk=$('#customRelay');
      if(e)e.placeholder='默认: '+d.default_server;
      if(!relayUserTouched){
        if(e&&!e.value)e.value=d.default_server;
        if(chk){chk.checked=true;syncCustomRelayUI(false)}
      }
    }
  }).catch(()=>{});
}
async function doConnect(allowLegacy){
  if(connecting)return;
  const code=$('#code').value.trim(),customOn=$('#customRelay')?!!$('#customRelay').checked:true,server=customOn?$('#server').value.trim():'',noauth=$('#noauth').checked;
  const ignoreDefault=!customOn&&(!!defaultServerFromBackend||relayUserTouched);
  const label=connectLabel(server,code);
  const ctrl=new AbortController();connecting={ctrl};
  // 发起新连接时后端会先关掉旧连接：同样先停终端会话，避免取消/失败后残留红色中断字样
  if(connected&&window.PtyTerm)PtyTerm.disconnected();
  resetRemoteState(); // 可能换了一台远端，旧缓存一律作废
  setStatus(false,'连接中...');
  connToastShow('connecting','正在连接 '+label+'…','按 Esc 或点「取消连接」可中止');
  let timedOut=false; // 区分“前端兜底超时 abort”与“用户取消 abort”
  const timer=setTimeout(()=>{timedOut=true;ctrl.abort()},CONNECT_ABORT_MS);
  let r;
  try{
    const reqBody={code,server,no_auth:noauth,allow_legacy:!!allowLegacy};
    if(ignoreDefault)reqBody.ignore_default_server=true;
    const resp=await fetch('/api/connect',{method:'POST',headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},
      body:JSON.stringify(reqBody),signal:ctrl.signal});
    r=await resp.json();
  }catch(e){r=ctrl.signal.aborted?(timedOut?{ok:false,code:'timeout',reason:'连接超时'}:{ok:false,code:'canceled'}):{ok:false,code:'other',reason:'请求失败',error:String(e)}}
  clearTimeout(timer);connecting=null;renderConnBtn();
  if(r.ok){
    if(customOn&&server)saveServerMemo(server);
    const d=parseMCP(r.result);
    protoLegacy=String(d.proto_version||'')==='1';
    protoDatagram=!!d.datagram;
    peerRuntimeReadOnly=false;
    peerRuntimeReadOnlyReason='';
    peerHandshakeReadOnly=!!d.desktop_readonly;
    updatePeerWebShare(isWebSharePeer(d.peer_host,d.peer_version));
    syncDeskCtlGate();
    setStatus(true,'已连接');setUpgradeInfo(d);loadDrives();
    if(peerWebShare){
      openDesk();
      if(!rtcDirect.open&&!rtcDirect.pc)rtcDirectStart();
    }else{
      rtcDirectClose(true);
      window.PtyTerm&&PtyTerm.connected();openTerm();
    }
    termOnConnected();refreshProto();scheduleTransportPoll();
    if(protoLegacy||r.fallback){
      const m='对端是旧版，已用兼容模式连接：安全性较低，仅限可信网络';
      connToastShow('warn',m,'协议版本 v1（AAD 绑定、强制密文参数、抗重放已关闭）',9000);
      termLog('<span class="err">[警告] '+esc(m)+'</span>');
    }else{
      connToastHide();
      if(d.warning)termLog('<span class="err">[警告] '+esc(d.warning)+'</span>');
    }
    return;
  }
  if(r.code==='canceled'){
    connToastHide();setStatus(false,'未连接');termLog('<span class="meta">已取消连接</span>');return;
  }
  setStatus(false,'失败');
  if(r.error&&r.code!=='blocked')termLog('<span class="err">'+esc(r.error)+'</span>');
  if(r.code==='peer_legacy'&&r.needs_confirm){
    // 公网中继上不自动降级：中继是不可信第三方，可伪造「旧版」应答诱导降级，必须由用户确认
    connToastShow('confirm','对端似乎是旧版，需用户确认才能用兼容模式连接',
      '当前中继 '+label+' 不在内网/本机。兼容模式会关闭 AAD 绑定与抗重放，中继可能借此诱导降级或篡改。仅当确认对端确为旧版、且信任该中继时继续。');
    return;
  }
  let msg=r.reason||'连接失败';
  let sub='';
  if(r.code==='peer_legacy')sub='对端协议版本不兼容，请升级对端到新版。';
  else if(r.code==='already_connected')sub='同一协助码同时只允许一个协助端，请先在已连接的协助端（另一个 webui/CLI）断开后重试。';
  else if(r.code==='bad_code')sub='请核对协助码，确认被协助端已启动 share；也可能已有另一个协助端在连接。';
  else if(r.code==='relay_unavailable')sub='中转服务暂时不接受新的连接，请稍后重试。';
  else if(r.code==='timeout'||r.code==='unreachable'||r.code==='refused')sub='请检查中继地址「'+label+'」与网络。';
  connToastShow('error',msg,sub,6000);
}
async function doDisconnect(){
  // 先停终端会话再断：否则后端关掉子进程时，PTY 流先收到“mcp process exited”会残留一行红字
  window.PtyTerm&&PtyTerm.disconnected();
  await api('/api/disconnect',{});
  setStatus(false,'未连接');
  resetRemoteState();
  $('#tree').innerHTML='';closeAllTabs();openTerm(); // 终端是常驻页，断开后仍留着
}
// resetRemoteState 丢掉上一台远端的一切缓存。必须清：目录树缓存会让「连 A→断→连 B」
// 显示成 A 的目录；而 remoteOS 更要命——它决定 joinRemote 用 '\' 还是 '/'，残留下来会
// 让新远端的路径全拼错。
function resetRemoteState(){
  driveLoadGeneration++;
  for(const k in treeCache)delete treeCache[k];
  remoteOS='';protoLegacy=false;protoDatagram=false;
  rtcDirectClose(true);
  peerHandshakeReadOnly=false;peerRuntimeReadOnly=false;peerRuntimeReadOnlyReason='';
  updatePeerWebShare(false);
  $('#treePath').value='';
  peerVersion='';helpVersion='';peerHost='';deskLockUnavailable=false;$('#upgrade-notice').style.display='none';$('#upgrade-notice').className='';
  // 进程页缓存一并作废：连到另一台机器后，旧列表/旧 self_pid 都是错的
  // procState 声明在本文件后段，首次 doConnect 前可能还没初始化，判空再动。
  if(window.procState){
    window.procState.rows=[];window.procState.stats=false;window.procState.gpu=false;window.procState.selfPid=0;
    window.procState.q='';window.procState.sortKey=null;window.procState.page=1;
    $('#procQ').value='';
  }
  // 远程桌面的“最后一帧”也只属于上一台远端：换机器后必须丢弃，否则会把旧画面当恢复帧显示
  desk.hasFrame=false;
  const dcv=$('#deskCv');
  if(dcv&&typeof dcv.getContext==='function'){const c=dcv.getContext('2d');if(c&&typeof c.clearRect==='function')c.clearRect(0,0,dcv.width,dcv.height)}
  const ccv=$('#deskCurCv');
  if(ccv&&typeof ccv.getContext==='function'){const c=ccv.getContext('2d');if(c&&typeof c.clearRect==='function')c.clearRect(0,0,ccv.width,ccv.height)}
  desk.cursor=null;desk.curSeq=-1;desk.cursorSw=0;desk.cursorSh=0;desk.cursorShape=null;desk.cursorOffReady=false;
  // 连接状态面板的会话指标一并清零：换远端/断开后不能继续显示上一台的统计
  desk.sessStart=0;desk.lastSeq=0;desk.seqGap=0;desk.seqGot=0;desk.procMs=0;desk.bps=0;desk.fps='';desk.res='';
  desk.encId=0;desk.capId=0;desk.mode='';desk.dec={h265:'',h264:''};desk.rtt=0;desk.h265Codec='';desk.h264Codec='';
  desk.pausedByHidden=false;desk.lastPos=null;desk.pressed.clear();if(desk.downBtns)desk.downBtns.clear();
  if(desk.flushRetryTimer){clearTimeout(desk.flushRetryTimer);desk.flushRetryTimer=0}
  desk.flushRetries=0;desk.lastReleaseEvs=null;desk.lastReleaseAt=0;
  if(deskRec.active)deskRecToggle();
  const clk=$('#deskClock');if(clk)clk.textContent='00:00:00';
  const sig=$('#deskSig');if(sig){sig.dataset.s='idle';sig.dataset.state='idle';sig.title='连接状态与信号详情'}
  const ptxt=$('#deskPillTxt');if(ptxt)ptxt.textContent='未连接';
  const inf=$('#deskInfo');if(inf)inf.hidden=true;
  procAutoStop();
}
$('#connect').onclick=async()=>{
  if(connecting)return;
  const b=$('#connect');b.disabled=true;
  try{connected?await doDisconnect():await doConnect(false)}finally{if(!connecting){b.disabled=false;renderConnBtn()}}
};

// ========== 「?」气泡说明：悬停/聚焦显示，点击固定（窄屏/触屏靠点击开合），Esc 关闭 ==========
(function(){
  const btns=Array.from(document.querySelectorAll('.qm'));
  function tipOf(b){return document.getElementById(b.getAttribute('data-tip'))}
  function place(b){
    const t=tipOf(b),r=b.getBoundingClientRect();
    t.style.display='block';
    const w=t.offsetWidth,vw=document.documentElement.clientWidth;
    let x=Math.min(Math.max(8,r.left+r.width/2-w/2),vw-w-8);
    let y=r.bottom+8;
    if(y+t.offsetHeight>window.innerHeight-8)y=Math.max(8,r.top-t.offsetHeight-8);
    t.style.left=x+'px';t.style.top=y+'px';
  }
  function show(b){place(b);b.setAttribute('aria-expanded','true')}
  function hide(b){tipOf(b).style.display='none';b.classList.remove('on');b.setAttribute('aria-expanded','false');b._pin=false}
  function hideAll(except){btns.forEach(x=>{if(x!==except)hide(x)})}
  btns.forEach(b=>{
    b.addEventListener('mouseenter',()=>{hideAll(b);show(b)});
    b.addEventListener('mouseleave',()=>{if(!b._pin)hide(b)});
    b.addEventListener('focus',()=>{hideAll(b);show(b)});
    b.addEventListener('blur',()=>{if(!b._pin)hide(b)});
    b.addEventListener('click',e=>{
      e.preventDefault();e.stopPropagation();
      if(b._pin){hide(b);return}
      hideAll(b);show(b);b._pin=true;b.classList.add('on');
    });
  });
  document.addEventListener('click',()=>hideAll(null));
  window.addEventListener('resize',()=>hideAll(null));
  document.addEventListener('keydown',e=>{
    if(e.key!=='Escape')return;
    if(btns.some(b=>tipOf(b).style.display==='block')){hideAll(null);e._tipClosed=true}
  },true);
})();
// Esc 取消连接 / 关掉连接提示（气泡优先，见上方捕获阶段处理）
document.addEventListener('keydown',e=>{
  if(e.key!=='Escape'||e._tipClosed)return;
  if(connecting){e.preventDefault();cancelConnect();return}
  if($('#connToast').style.display==='block'&&$('#connToast').className!=='confirm')connToastHide();
});

function versionParts(s){
  const m=String(s||'').match(/(?:^|\s)v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?/i);
  return m?[Number(m[1]),Number(m[2]),Number(m[3]),Number(m[4]||0)]:null;
}
// 本次连接内一旦对端报 unknown event type "sas"（旧 share），就不再重复发送。
// 刻意不按版本号预判：share 的版本号来自 git describe，新功能可能还没升 tag，
// 按版本卡会把同一分支编出来的 share 也误禁，只在真实失败后禁用最准。

function isVersionOlder(current,latest){
  const a=versionParts(current),b=versionParts(latest);if(!a||!b)return false;
  for(let i=0;i<a.length;i++){if(a[i]!==b[i])return a[i]<b[i]}
  return false;
}
// peerHostIsWindows 与后端 update.PlatformFromHost 同规则：只看末尾的系统字段（末字段是架构），
// 不看开头的 user@host，叫 windows-box 的 Linux 不算 Windows。
function peerHostIsWindows(h){
  const f=String(h||'').trim().split(/\s+/);if(f.length<2)return false;
  const sys=f.slice(0,-1),w=x=>String(x||'').toLowerCase()==='windows';
  return w(sys[sys.length-1])||(sys.length>=2&&w(sys[sys.length-2]));
}
function setUpgradeMeter(percent,show){
  const p=$('#upgrade-prog'),f=$('#upgrade-prog-fill'),t=$('#upgrade-prog-pct');
  if(!p||!f||!t)return;
  if(!show){p.hidden=true;p.classList.remove('indet');f.style.width='0%';t.textContent='';return}
  p.hidden=false;
  if(typeof percent!=='number'||percent<0||!Number.isFinite(percent)){
    p.classList.add('indet');t.textContent='…';return;
  }
  const v=Math.max(0,Math.min(100,percent));
  p.classList.remove('indet');
  f.style.width=v.toFixed(1)+'%';
  t.textContent=Math.round(v)+'%';
}
function setUpgradeInfo(meta){
  peerVersion=meta.peer_version||'';helpVersion=meta.help_version||'';peerHost=meta.peer_host||'';
  if(helpVersion)renderVersionBadge(undefined,helpVersion);
  // 对端系统影响快捷键显示（macOS 用 Cmd），连上后按新 peerHost 重渲染按钮。
  if(typeof deskKeysRender==='function')deskKeysRender();
  const n=$('#upgrade-notice');n.className='';setUpgradeMeter(0,false);
  if(!isVersionOlder(peerVersion,helpVersion)){n.style.display='none';return}
  $('#upgrade-msg').textContent='远端 share '+peerVersion+'，当前 help '+helpVersion;
  n.style.display='flex';
  const sel=$('#upgrade-select'),auto=$('#upgrade-auto');
  if(sel){sel.disabled=false;sel.style.display='inline-block'}
  if(auto){auto.disabled=false;auto.style.display='inline-block'}
}
function finishUpgradeUI(r,statusCode){
  const sel=$('#upgrade-select'),auto=$('#upgrade-auto');
  if(!r||!r.ok){
    setUpgradeMeter(0,false);
    const em=(r&&r.error)||('升级失败: HTTP '+statusCode);
    $('#upgrade-msg').textContent=em;$('#upgrade-msg').title=em;
    if(sel)sel.disabled=false;
    if(auto)auto.disabled=false;
    return;
  }
  const newVersion=r.peer_version||r.new_version||peerVersion;
  if(sel)sel.style.display='none';
  if(auto)auto.style.display='none';
  resetRemoteState();
  $('#upgrade-notice').style.display='flex';$('#upgrade-notice').className='success';
  setUpgradeMeter(100,false);
  peerVersion=newVersion;
  const shaNote=r.sha256?'（SHA256 已校验）':'';
  const okMsg='share 已升级到 '+newVersion+shaNote+(r.warning?'；'+r.warning:'');
  $('#upgrade-msg').textContent=okMsg;$('#upgrade-msg').title=okMsg;
  loadDrives();
}
function uploadUpgradeXHR(file){
  return new Promise((resolve,reject)=>{
    const form=new FormData();form.append('binary',file,file.name);
    if(typeof XMLHttpRequest!=='function'){
      fetch('/api/upgrade',{method:'POST',headers:{'X-Auth-Token':TOKEN},body:form})
        .then(async resp=>resolve({status:resp.status,data:await resp.json()})).catch(reject);
      return;
    }
    const xhr=new XMLHttpRequest();
    xhr.open('POST','/api/upgrade');
    xhr.setRequestHeader('X-Auth-Token',TOKEN);
    if(xhr.upload){
      xhr.upload.onprogress=e=>{
        if(e.lengthComputable&&e.total>0){
          const pct=e.loaded*100/e.total;
          $('#upgrade-msg').textContent='正在提交本地升级包 '+file.name+' ('+Math.round(pct)+'%)';
          setUpgradeMeter(pct,true);
        }
      };
    }
    xhr.onload=()=>{
      let data={ok:false,error:'HTTP '+xhr.status};
      try{data=JSON.parse(xhr.responseText)}catch(_){}
      resolve({status:xhr.status,data});
    };
    xhr.onerror=()=>reject(new Error('网络错误'));
    xhr.send(form);
  });
}
if($('#upgrade-auto'))$('#upgrade-auto').onclick=async()=>{
  const defenderNote=peerHostIsWindows(peerHost)?'\n\n注意：Windows Defender 可能把 share 误报为威胁，结束进程并隔离文件，导致升级中断。建议先为 share 所在目录添加排除项。':'';
  if(!confirm('将自动下载对端系统架构对应的最新官方版本、校验 SHA256 后上传并热升级远端 share。继续吗？'+defenderNote))return;
  const sel=$('#upgrade-select'),auto=$('#upgrade-auto'),connBtn=$('#connect');
  if(sel)sel.disabled=true;if(auto)auto.disabled=true;connBtn.disabled=true;
  $('#upgrade-notice').className='';$('#upgrade-notice').style.display='flex';
  $('#upgrade-msg').textContent='正在准备一键升级…';setUpgradeMeter(-1,true);
  try{
    const resp=await fetch('/api/upgrade/auto',{method:'POST',headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},body:'{}'});
    const raw=await resp.text();
    let r={ok:false,error:raw.trim()||('HTTP '+resp.status)};
    try{const parsed=JSON.parse(raw);if(parsed&&typeof parsed==='object')r=parsed}catch(_){}
    finishUpgradeUI(r,resp.status);
  }catch(e){
    setUpgradeMeter(0,false);
    const em='一键升级请求失败: '+String(e);
    $('#upgrade-msg').textContent=em;$('#upgrade-msg').title=em;
    if(sel)sel.disabled=false;if(auto)auto.disabled=false;
  }finally{connBtn.disabled=false;renderConnBtn()}
};
$('#upgrade-select').onclick=()=>$('#upgrade-file').click();
$('#upgrade-file').onchange=async()=>{
  const input=$('#upgrade-file'),file=input.files&&input.files[0];if(!file)return;
  input.value='';
  // Windows 上 Defender 可能把 share 当威胁结束进程并隔离文件，升级会停在半途；先提醒加排除项。
  const defenderNote=peerHostIsWindows(peerHost)?'\n\n注意：Windows Defender 可能把 share 误报为威胁，结束进程并隔离文件，导致升级中断。建议先为 share 所在目录添加排除项。':'';
  if(!confirm('将 '+file.name+' 传到远端，验证后以先建后断方式升级 share。继续吗？'+defenderNote))return;
  const sel=$('#upgrade-select'),auto=$('#upgrade-auto'),connBtn=$('#connect');
  if(sel)sel.disabled=true;if(auto)auto.disabled=true;connBtn.disabled=true;
  $('#upgrade-notice').className='';$('#upgrade-notice').style.display='flex';
  $('#upgrade-msg').textContent='正在准备上传升级包…';setUpgradeMeter(0,true);
  try{
    const {status:st,data:r}=await uploadUpgradeXHR(file);
    finishUpgradeUI(r,st);
  }catch(e){
    setUpgradeMeter(0,false);
    $('#upgrade-msg').textContent='升级请求失败: '+String(e);
    if(sel)sel.disabled=false;if(auto)auto.disabled=false;
  }finally{connBtn.disabled=false;renderConnBtn()}
};

// ========== Tabs ==========
// tab \u7684 id \u53ea\u662f\u5185\u90e8\u6807\u8bc6\uff08\u53ef\u80fd\u542b\u8def\u5f84\u91cc\u7684 : \ /\uff09\uff0c\u4e0d\u662f DOM \u5143\u7d20 id\u2014\u2014
// \u6bcf\u4e2a tab \u663e\u5f0f\u8bb0\u5f55\u81ea\u5df1\u8be5\u663e\u793a\u54ea\u4e2a box\uff0c\u5426\u5219 $('#'+id) \u4f1a\u62ff\u8def\u5f84\u53bb\u5f53\u9009\u62e9\u5668\u7528\u3002
const BOXES=['term-box','search-box','proc-box','file-box','desk-box'];
// 进程页自动刷新的计时器；声明在 tab 逻辑之前，activateTab 首次调用时即可安全引用
let procTimer=0;
// fixed=true 的页常驻、不给关闭叉。终端就是这种：顶部的「终端」按钮已移除，
// 若还能把它关掉就再也开不出来了。
function openTab(id,title,boxId,showFn,fixed){
  let t=tabs.find(x=>x.id===id);
  if(!t){t={id,title,boxId,showFn,fixed};tabs.push(t)}
  else{t.title=title;t.boxId=boxId;t.showFn=showFn}
  activateTab(id);
}
function activateTab(id){
  const t=tabs.find(x=>x.id===id);
  if(!t)return;
  activeTab=id;
  if(id!=='desk'){desk.pausedByHidden=false;deskAbort()}
  BOXES.forEach(x=>$('#'+x).style.display='none');
  $('#'+t.boxId).style.display='flex';
  renderTabs();
  if(t.showFn)t.showFn(t);
  procAutoSync();
}
function closeTab(id){
  const t=tabs.find(x=>x.id===id);
  if(t&&t.fixed)return; // 常驻页（终端）关不掉
  if(t&&t.imageObjectURL)URL.revokeObjectURL(t.imageObjectURL);
  if(t&&t.imageRequest)t.imageRequest.abort();
  tabs=tabs.filter(x=>x.id!==id);
  if(activeTab===id){activeTab=tabs.length?tabs[tabs.length-1].id:null;if(activeTab)activateTab(activeTab);else openTerm()}
  renderTabs();
}
function closeAllTabs(){for(const t of tabs){if(t.imageObjectURL)URL.revokeObjectURL(t.imageObjectURL);if(t.imageRequest)t.imageRequest.abort()}tabs=[];activeTab=null;$('#tabbar').innerHTML='';BOXES.forEach(x=>$('#'+x).style.display='none')}
function renderTabs(){
  const bar=$('#tabbar');bar.innerHTML='';
  for(const t of tabs){
    const d=document.createElement('div');d.className='tab'+(t.id===activeTab?' active':'');
    const label=document.createElement('span');label.textContent=t.title;d.appendChild(label);
    if(!t.fixed){
      const x=document.createElement('span');x.className='close';x.textContent='\u00d7';
      x.onclick=e=>{e.stopPropagation();closeTab(t.id)};
      d.appendChild(x);
    }
    d.onclick=()=>activateTab(t.id);
    bar.appendChild(d);
  }
}

// ========== exec 终端 ==========
function termScroll(){const o=$('#term-output');o.scrollTop=o.scrollHeight}
// termLines 近似记录 #term-log 里的行数；超过上限就从头删，长输出（tail -f、编译日志）不会拖垮 DOM。
const TERM_MAX_LINES=5000;
let termLines=0,termAtLineStart=true;
function termTrim(){
  if(termLines<=TERM_MAX_LINES+500)return; // 留 500 行滞后量，避免每次追加都删
  const out=$('#term-log');
  while(termLines>TERM_MAX_LINES&&out.firstChild){
    const n=out.firstChild,t=n.textContent||'';
    for(let i=t.indexOf('\n');i>=0;i=t.indexOf('\n',i+1))termLines--;
    out.removeChild(n);
  }
}
function termClear(){$('#term-log').innerHTML='';termLines=0;termAtLineStart=true}
function termLog(s){
  if(!termAtLineStart){$('#term-log').insertAdjacentHTML('beforeend','\n');termLines++} // 上一条命令的半行输出后先换行
  $('#term-log').insertAdjacentHTML('beforeend',s+'\n');termAtLineStart=true;termLines++;termTrim();termScroll();
}
// termAppend 追加一段流式输出。用文本节点而不是 termLog 的 innerHTML 拼接：命令可以吐
// 半行（进度条、没换行的提示符），按行拼会把半行强行变成整行；textContent 也天然免转义。
function termAppend(text,cls){
  if(!text)return;
  const out=$('#term-log'),n=document.createElement('span');
  if(cls)n.className=cls;
  n.textContent=text;
  out.appendChild(n);
  for(let i=text.indexOf('\n');i>=0;i=text.indexOf('\n',i+1))termLines++;
  termAtLineStart=text.charAt(text.length-1)==='\n';
  termTrim();termScroll();
}
function b64bytes(b64){const s=atob(b64),a=new Uint8Array(s.length);for(let i=0;i<s.length;i++)a[i]=s.charCodeAt(i);return a}
// scanUTF8 扫一段字节：complete = 合法且完整的前缀长度；ok=false 表示撞到了非法字节。
// 末尾"被块边界切断的多字节字符"不算非法（ok 仍为 true），它只是没走完，留给下一块拼。
// 这是区分"这不是 UTF-8"与"UTF-8 还没读完"的关键，也是不能直接用 fatal TextDecoder 的
// 原因：它会把切断的半个字符吞进内部缓冲，等下一块抛错时那几个字节已经找不回来了。
function scanUTF8(b){
  let i=0;
  while(i<b.length){
    const c=b[i];
    let need;
    if(c<0x80)need=1;
    else if(c>=0xC2&&c<=0xDF)need=2;
    else if(c>=0xE0&&c<=0xEF)need=3;
    else if(c>=0xF0&&c<=0xF4)need=4;
    else return {ok:false,complete:i};
    if(i+need>b.length)return {ok:true,complete:i}; // 尾巴被切断，下一块再说
    for(let j=1;j<need;j++)if((b[i+j]&0xC0)!==0x80)return {ok:false,complete:i};
    i+=need;
  }
  return {ok:true,complete:i};
}
// makeDecoder 造一个"先 UTF-8、不行就 GBK"的流式解码器。
// 远端控制台不一定说 UTF-8：中文 Windows 上 ping/dir 这些内置命令吐的是 GBK(CP936)，
// 硬按 UTF-8 解就是"���� Ping"。这里自己攒未解完的字节并用 scanUTF8 判断，一旦确认有
// 非法字节就把整条流改判 GBK 并保持（一条流的编码不会中途变）。
// 自己攒而不是让 fatal 解码器攒，是为了在改判 GBK 时把之前"被切断的半个字符"原样补回去
// ——否则那几个字节会被 UTF-8 解码器吞掉，中文首字直接丢。
// 局限：只覆盖 UTF-8 与 GBK；日文 CP932、俄文 CP1251 之类仍会乱码。
function makeDecoder(){
  const utf8=new TextDecoder('utf-8'),gbk=new TextDecoder('gbk');
  let gbkMode=false,pending=new Uint8Array(0);
  return (bytes,final=false)=>{
    let buf;
    if(pending.length){buf=new Uint8Array(pending.length+bytes.length);buf.set(pending);buf.set(bytes,pending.length)}
    else buf=bytes;
    if(!gbkMode&&!scanUTF8(buf).ok)gbkMode=true;
    if(gbkMode){
      pending=new Uint8Array(0); // 交给 gbk 解码器自己处理跨块的半个字符
      return gbk.decode(buf,{stream:!final});
    }
    const {complete}=scanUTF8(buf);
    pending=buf.slice(complete);
    const text=utf8.decode(buf.subarray(0,complete));
    if(!final)return text;
    const tail=utf8.decode(pending);pending=new Uint8Array(0);
    return text+tail;
  };
}
// 文件试读与终端输出共用 UTF-8/GBK 回退；文件额外识别 UTF-16 BOM。这只在用户主动点击
// "按文本查看" 后使用，默认预览仍拒绝非 UTF-8 内容，避免误编辑二进制文件。
function makeFileDecoder(){
  const fallback=makeDecoder();let decoder=null;
  return (bytes,final=false)=>{
    if(decoder)return decoder.decode(bytes,{stream:!final});
    if(bytes.length>=2&&bytes[0]===0xFF&&bytes[1]===0xFE){decoder=new TextDecoder('utf-16le');return decoder.decode(bytes.subarray(2),{stream:!final})}
    if(bytes.length>=2&&bytes[0]===0xFE&&bytes[1]===0xFF){decoder=new TextDecoder('utf-16be');return decoder.decode(bytes.subarray(2),{stream:!final})}
    return fallback(bytes,final);
  };
}
// 点击终端空白处（不是在选文字）就聚焦输入框，和真实终端一致
$('#term-output').addEventListener('mouseup',e=>{if(!String(window.getSelection()).length&&e.target!==$('#termInput'))$('#termInput').focus()});
function openTerm(){openTab('term','终端','term-box',()=>{if(window.PtyTerm&&PtyTerm.show())return;$('#termInput').focus()},true)}
function termHasSelection(){return String(window.getSelection()).length>0}
// 命令行模式 Tab 路径补全：从光标前提取当前参数 token（支持未闭合与紧贴的已闭合引号）、
// 解析目录与前缀，调远端 list_dir 完成唯一匹配补全 / 最长公共前缀补全 / 候选列表展示。
function termParseTabToken(line,cursor){
  const pos=typeof cursor==='number'?Math.max(0,Math.min(cursor,line.length)):line.length;
  const before=line.slice(0,pos);
  let quote='',qStart=-1,lastClosed=null;
  for(let i=0;i<before.length;i++){
    const ch=before[i];
    if(quote){if(ch===quote){lastClosed={start:qStart,end:i,quote};quote=''}}
    else if(ch==='"'||ch==="'"){quote=ch;qStart=i;lastClosed=null}
  }
  if(quote)return{start:qStart,token:before.slice(qStart+1),quote,pos};
  // 光标紧贴在刚闭合的引号之后（例如 ls "app"|）：按该引号内 token 继续补全，避免把引号本身当文件名。
  if(lastClosed&&lastClosed.end===pos-1&&(lastClosed.start===0||/\s/.test(before[lastClosed.start-1]))){
    return{start:lastClosed.start,token:before.slice(lastClosed.start+1,lastClosed.end),quote:lastClosed.quote,pos};
  }
  let start=pos;
  while(start>0&&!/\s/.test(before[start-1]))start--;
  return{start,token:before.slice(start),quote:'',pos};
}
function termSplitPathPrefix(token,cwd,home,isWin){
  let lastSep=-1;
  for(let i=token.length-1;i>=0;i--){
    const ch=token[i];
    if(ch==='/'||(isWin&&ch==='\\')){lastSep=i;break}
  }
  const dirPart=lastSep>=0?token.slice(0,lastSep+1):'';
  const namePrefix=lastSep>=0?token.slice(lastSep+1):token;
  const sep=isWin?(dirPart.indexOf('/')>=0&&dirPart.indexOf('\\')<0?'/':'\\'):'/';
  const baseCwd=cwd||(isWin?'.':'/');
  let remoteDir=baseCwd;
  if(dirPart){
    if(dirPart.indexOf('~/')===0||(isWin&&dirPart.indexOf('~\\')===0)){
      if(home){
        const h=home.replace(/[\\\/]+$/,'');
        remoteDir=h+dirPart.slice(1);
      }else{
        remoteDir=dirPart;
      }
    }else if(isWin?(/^[A-Za-z]:[\\\/]|^\\\\/.test(dirPart)):dirPart.startsWith('/')){
      remoteDir=dirPart;
    }else if(isWin&&/^[\\\/]/.test(dirPart)){
      const dm=/^[A-Za-z]:/.exec(baseCwd);
      remoteDir=(dm?dm[0]:'')+dirPart;
    }else{
      const base=baseCwd.replace(/[\\\/]+$/,'');
      remoteDir=base+(isWin?'\\':'/')+dirPart;
    }
  }
  return{dirPart,namePrefix,remoteDir,sep};
}
function termCommonPrefix(names,ci){
  if(!names.length)return '';
  let pref=names[0];
  for(let i=1;i<names.length&&pref;i++){
    const cur=names[i];
    let j=0,lim=Math.min(pref.length,cur.length);
    while(j<lim){
      const a=ci?pref[j].toLowerCase():pref[j];
      const b=ci?cur[j].toLowerCase():cur[j];
      if(a!==b)break;
      j++;
    }
    pref=pref.slice(0,j);
  }
  return pref;
}
let termTabGen=0,termTabCtl=null;
function termAbortTab(){termTabGen++;if(termTabCtl){try{termTabCtl.abort()}catch(_){}termTabCtl=null}}
async function termTabComplete(){
  if(!connected||termRunning)return;
  const inp=$('#termInput');
  if(!inp)return;
  const snapVal=inp.value;
  const snapPos=typeof inp.selectionStart==='number'?inp.selectionStart:snapVal.length;
  const snapEnd=typeof inp.selectionEnd==='number'?inp.selectionEnd:snapPos;
  const parsed=termParseTabToken(snapVal,snapPos);
  const isWin=remoteOS?remoteOS==='windows':peerHostIsWindows(peerHost);
  const sp=termSplitPathPrefix(parsed.token,termCwd,termHome,isWin);
  termAbortTab();
  const myGen=termTabGen;
  const ctl=new AbortController();
  termTabCtl=ctl;
  const timer=setTimeout(()=>ctl.abort(),5000);
  try{
    const r=await api('/api/call',{tool:'list_dir',args:{path:sp.remoteDir,max_entries:500}},ctl.signal);
    if(myGen!==termTabGen||!r.ok||!connected||termRunning)return;
    const curPos=typeof inp.selectionStart==='number'?inp.selectionStart:inp.value.length;
    const curEnd=typeof inp.selectionEnd==='number'?inp.selectionEnd:curPos;
    if(inp.value!==snapVal||curPos!==snapPos||curEnd!==snapEnd)return; // 查询期间用户继续键入了，不覆盖输入
    const d=parseMCP(r.result);
    if(!d||!Array.isArray(d.entries))return;
    const wantLow=sp.namePrefix.toLowerCase();
    const matches=d.entries.filter(e=>{
      if(!e||!e.name||e.name==='.'||e.name==='..')return false;
      if(!sp.namePrefix&&e.name.startsWith('.'))return false; // 空前缀默认不刷隐藏文件，输入 "." 后再显示
      return isWin?e.name.toLowerCase().startsWith(wantLow):e.name.startsWith(sp.namePrefix);
    }).sort((a,b)=>a.name.localeCompare(b.name));
    if(!matches.length)return;
    const beforeStart=snapVal.slice(0,parsed.start);
    let after=snapVal.slice(parsed.pos);
    // 若光标位于已闭合引号内部，补全时消费掉原右引号，避免出现重复引号。
    if(parsed.quote&&after.startsWith(parsed.quote))after=after.slice(1);
    // quoteInside=true（目录或公共前缀）时仍保持引号成对闭合，但把光标放在右引号之前：
    // 这样用户直接按回车可合法执行，继续按 Tab/打字也仍在引号内部。
    const applyReplace=(text,isDir,quoteInside)=>{
      let q=parsed.quote;
      if(!q&&(/\s/.test(text)||text.indexOf('"')>=0||text.indexOf("'")>=0)){
        q=(!isWin&&text.indexOf('"')>=0&&text.indexOf("'")<0)?"'":'"';
      }
      let rep=text,cursorOffset=text.length;
      if(q){
        const body=(q==='"'&&!isWin)?text.replace(/"/g,'\\"'):text;
        rep=q+body+q;
        cursorOffset=quoteInside?(rep.length-1):rep.length;
      }
      if(!isDir&&!quoteInside&&!(after&&/^\s/.test(after))){rep+=' ';cursorOffset=rep.length}
      inp.value=beforeStart+rep+after;
      const np=beforeStart.length+cursorOffset;
      if(inp.setSelectionRange)inp.setSelectionRange(np,np);
    };
    if(matches.length===1){
      const m=matches[0],isDir=m.kind==='dir';
      applyReplace(sp.dirPart+m.name+(isDir?sp.sep:''),isDir,isDir);
      return;
    }
    const lcp=termCommonPrefix(matches.map(m=>m.name),isWin);
    if(lcp.length>sp.namePrefix.length){
      applyReplace(sp.dirPart+lcp,true,true);
      return;
    }
    const MAX_SHOW=60;
    const shown=matches.slice(0,MAX_SHOW).map(m=>esc(m.name+(m.kind==='dir'?sp.sep:''))).join('  ');
    const more=matches.length>MAX_SHOW?('  ...（共 '+matches.length+' 项）'):'';
    termLog('<span class="cmd">'+esc(termPromptText()+' '+snapVal)+'</span>');
    termLog('<span class="meta">'+shown+more+'</span>');
  }finally{clearTimeout(timer);if(termTabCtl===ctl)termTabCtl=null}
}
$('#termInput').addEventListener('keydown',e=>{
  const inp=$('#termInput');
  if(e.ctrlKey&&!e.altKey&&!e.metaKey&&(e.key==='c'||e.key==='C')){
    if(termHasSelection())return; // 有选中文字：保持浏览器默认的复制
    e.preventDefault();
    if(termRunning){termInterrupt();return}
    // 空闲时和 bash 一样：回显当前输入加 ^C，换新行
    termLog('<span class="cmd">'+esc(termPromptText()+' '+inp.value)+'</span><span class="meta">^C</span>');
    inp.value='';histIdx=-1;return;
  }
  if(e.ctrlKey&&!e.altKey&&!e.metaKey&&(e.key==='l'||e.key==='L')){e.preventDefault();termClear();return}
  if(e.key==='Tab'&&!e.ctrlKey&&!e.altKey&&!e.metaKey){if(e.isComposing)return;e.preventDefault();if(!e.shiftKey)termTabComplete();return}
  if(e.key==='Enter'){e.preventDefault();if(termRunning)return;const v=inp.value;inp.value='';if(v.trim())execCmd(v);else termLog('<span class="cmd">'+esc(termPromptText())+'</span>')}
  else if(e.key==='ArrowUp'){e.preventDefault();if(cmdHistory.length){histIdx=Math.min(cmdHistory.length-1,histIdx+1);inp.value=cmdHistory[cmdHistory.length-1-histIdx]||''}}
  else if(e.key==='ArrowDown'){e.preventDefault();histIdx=Math.max(-1,histIdx-1);inp.value=histIdx<0?'':cmdHistory[cmdHistory.length-1-histIdx]||''}
});
// 点击终端的“中断”按钮等同 Ctrl+C
$('#termStop').addEventListener('click',()=>{termInterrupt();$('#termInput').focus()});
// remote 的 exec 不走 shell，直接敲 pwd/ls/dir/cd/管道 会因“找不到可执行文件”失败。
// 终端是给人用的，所以整行交给远端 shell 执行。远端是 Windows 还是 Unix 探测一次即知。
let remoteOS=''; // 'windows' | 'unix' | ''(未探测)
async function detectOS(){
  if(remoteOS)return remoteOS;
  const r=await api('/api/call',{tool:'exec',args:{argv:['cmd','/c','ver'],timeout_ms:8000}});
  if(!r.ok)return 'unix'; // 探测本身失败（网络抖动/超时）：这次先按 unix 猜，但**不缓存**
  const d=parseMCP(r.result);
  // 只有拿到确定答案才落缓存。否则 Windows 远端上偶发失败一次，就会把 remoteOS 永久
  // 钉死成 unix：之后所有命令都用 sh -c 发给 Windows，全部失败且不会自愈（只能刷页面）。
  remoteOS=/Windows/i.test(d.stdout||'')?'windows':'unix';
  return remoteOS;
}
function shellArgv(os,line){
  return os==='windows'?['powershell','-NoProfile','-Command',line]:['sh','-c',line];
}
// ---- 终端会话状态：像真 shell 一样记住用户/主机/工作目录 ----
let termCwd='',termPrevCwd='',termUser='',termHostName='',termHome='',termRunning=false,termAbort=null,termProbeBusy=false,termProbeAt=0;
function termShortCwd(){
  let c=termCwd;if(!c)return '~';
  const h=termHome.replace(/[\\\/]$/,'');
  if(h&&(c===h||c.indexOf(h+'/')===0))c='~'+c.slice(h.length);
  return c;
}
function termPromptText(){
  if(remoteOS==='windows')return (termCwd||'PS')+'>';
  return (termUser?termUser+'@'+(termHostName||'remote')+':':'')+termShortCwd()+'$';
}
function termRenderPrompt(){
  $('#termPrompt').textContent=termRunning?'':termPromptText();
  $('#termStop').style.display=termRunning?'inline-block':'none';
  $('#term-state').textContent=termRunning?'运行中… 按 Ctrl+C 中断':(connected?'就绪':'未连接');
  $('#term-state').className=termRunning?'ok':'meta';
}
function termInterrupt(){
  if(!termRunning||!termAbort)return;
  termAbort.abort(); // 断开 /api/exec/stream：GUI 侧取消 → MCP cancelled → 隧道 ToolCancel → 远端杀进程树
}
let peerWebShare=false;
let peerHandshakeReadOnly=false;
let peerRuntimeReadOnly=false;
let peerRuntimeReadOnlyReason='';
function isWebSharePeer(host,ver){
  const h=String(host||'').toLowerCase(),v=String(ver||'').toLowerCase();
  return v.includes('webshare')||h.startsWith('webshare@');
}
function isDeskReadOnlyErr(e){
  const s=String(e||'');
  return s.indexOf('desktop_readonly')>=0||s.indexOf('a11y_disabled')>=0;
}
function syncDeskCtlGate(){
  const ctl=$('#deskCtl');
  if(!ctl)return;
  const locked=peerWebShare||peerHandshakeReadOnly||peerRuntimeReadOnly;
  if(locked){
    const changed=ctl.checked||!ctl.disabled;
    ctl.checked=false;
    ctl.disabled=true;
    if(ctl.parentElement){
      ctl.parentElement.title=peerWebShare
        ?'浏览器共享模式仅支持查看屏幕，不支持远程键鼠操控'
        :(peerRuntimeReadOnlyReason||'对端未开启操控权限（如手机未开启无障碍），当前仅支持看屏');
    }
    if(changed&&typeof ctl.dispatchEvent==='function')ctl.dispatchEvent(new Event('change'));
  }else if(ctl.disabled){
    ctl.disabled=false;
    ctl.checked=true;
    if(ctl.parentElement)ctl.parentElement.title='关闭后只看画面，不向对端发送鼠标键盘';
    if(typeof ctl.dispatchEvent==='function')ctl.dispatchEvent(new Event('change'));
  }
}
function setPeerHandshakeReadOnly(on){
  peerHandshakeReadOnly=!!on;
  syncDeskCtlGate();
}
function lockDeskControlReadOnly(reason){
  peerRuntimeReadOnly=true;
  if(reason)peerRuntimeReadOnlyReason=String(reason);
  syncDeskCtlGate();
}
function updatePeerWebShare(on){
  peerWebShare=!!on;
  const inp=$('#termInput'),st=$('#term-state'),bp=$('#btnProc');
  if(inp){
    inp.disabled=peerWebShare;
    inp.placeholder=peerWebShare?'当前为浏览器共享模式，不支持终端命令':'';
  }
  document.querySelectorAll('#pty-keys button').forEach(b=>{b.disabled=peerWebShare});
  if(st&&peerWebShare)st.textContent='当前模式不支持终端命令';
  if(bp){
    bp.disabled=peerWebShare;
    bp.title=peerWebShare?'当前为浏览器共享模式，不支持进程管理':'';
  }
  syncDeskCtlGate();
}
const RTC_ICE_SERVERS=[{urls:'stun:stun.cloudflare.com:3478'},{urls:'stun:stun.l.google.com:19302'}];
const RTC_CHUNK_MAGIC=0x52,RTC_CHUNK_HDR=13,RTC_MAX_CHUNKS=2048,RTC_MAX_FRAME_BYTES=16*1024*1024;
const rtcDirect={pc:null,dc:null,gen:0,sidSeq:0,activeSid:0,open:false,pathType:'',rttMs:0,pingTimer:0,connTimer:0,discTimer:0,sigAbort:null,sink:null,reasm:null};
if(typeof window!=='undefined'&&typeof window.addEventListener==='function'){
  window.addEventListener('pagehide',()=>rtcDirectClose(true));
  window.addEventListener('beforeunload',()=>rtcDirectClose(true));
}
function rtcWaitIceGathering(pc,maxMs){
  if(pc.iceGatheringState==='complete'||pc.signalingState==='closed')return Promise.resolve();
  return new Promise(resolve=>{
    let done=false,graceTimer=0,sawHost=false,sawSrflx=false;
    const finish=()=>{
      if(done)return;done=true;
      clearTimeout(hardTimer);if(graceTimer)clearTimeout(graceTimer);
      pc.removeEventListener('icegatheringstatechange',onState);
      pc.removeEventListener('signalingstatechange',onSig);
      pc.removeEventListener('icecandidate',onCand);
      resolve();
    };
    const onState=()=>{if(pc.iceGatheringState==='complete')finish()};
    const onSig=()=>{if(pc.signalingState==='closed')finish()};
    const onCand=ev=>{
      if(!ev.candidate){finish();return}
      const s=String(ev.candidate.candidate||'');
      if(!sawSrflx&&/\btyp srflx\b/.test(s)){
        sawSrflx=true;
        if(graceTimer)clearTimeout(graceTimer);
        graceTimer=setTimeout(finish,200);
      }else if(!sawHost&&!sawSrflx&&/\btyp host\b/.test(s)){
        sawHost=true;
        if(!graceTimer)graceTimer=setTimeout(finish,800);
      }
    };
    const hardTimer=setTimeout(finish,maxMs||1500);
    pc.addEventListener('icegatheringstatechange',onState);
    pc.addEventListener('signalingstatechange',onSig);
    pc.addEventListener('icecandidate',onCand);
  });
}
function rtcDirectSendCtrl(obj){
  if(!rtcDirect.dc||rtcDirect.dc.readyState!=='open')return false;
  try{rtcDirect.dc.send(JSON.stringify(obj));return true}catch{return false}
}
function rtcDirectClose(silent){
  rtcDirect.gen++;
  rtcDirect.activeSid=0;
  if(rtcDirect.sigAbort){try{rtcDirect.sigAbort.abort()}catch{}rtcDirect.sigAbort=null}
  if(rtcDirect.pingTimer){clearInterval(rtcDirect.pingTimer);rtcDirect.pingTimer=0}
  if(rtcDirect.connTimer){clearTimeout(rtcDirect.connTimer);rtcDirect.connTimer=0}
  if(rtcDirect.discTimer){clearTimeout(rtcDirect.discTimer);rtcDirect.discTimer=0}
  const wasOpen=rtcDirect.open;
  rtcDirect.open=false;
  rtcDirect.pathType='';
  rtcDirect.rttMs=0;
  rtcDirect.reasm=null;
  // 先置 open=false 并触发 onTransportSwap（置 restart=true），再关闭旧 sink，实现 0ms 无缝回退中继。
  if(wasOpen&&connected&&typeof desk!=='undefined'&&desk&&typeof desk.onTransportSwap==='function'){
    desk.onTransportSwap();
  }
  if(rtcDirect.sink){
    const s=rtcDirect.sink;rtcDirect.sink=null;
    try{s.close()}catch{}
  }
  if(rtcDirect.dc){
    const dc=rtcDirect.dc;rtcDirect.dc=null;
    dc.onopen=dc.onmessage=dc.onclose=dc.onerror=null;
    try{dc.close()}catch{}
  }
  if(rtcDirect.pc){
    const pc=rtcDirect.pc;rtcDirect.pc=null;
    pc.onconnectionstatechange=null;
    try{pc.close()}catch{}
  }
  if(wasOpen&&connected){
    status.textContent='已连接 · 中转';status.className='ok relay';
    const dv=$('#desk-view'),pt=$('#deskPillTxt');
    if(dv&&dv.dataset.s==='live'&&pt)pt.textContent='已连接';
    if(typeof deskRenderHud==='function')deskRenderHud();
    if(typeof refreshProto==='function')refreshProto();
    if(!silent)termLog('<span class="meta">WebRTC 直连已断开，已自动回退至中继通道。</span>');
  }
}
function rtcHandleBinaryChunk(buf){
  const u=new Uint8Array(buf);
  if(u.byteLength<=RTC_CHUNK_HDR||u[0]!==RTC_CHUNK_MAGIC)return;
  const dv=new DataView(u.buffer,u.byteOffset,u.byteLength);
  const sid=dv.getUint32(1,false);
  if(!sid||sid!==rtcDirect.activeSid)return;
  const fid=dv.getUint32(5,false);
  const idx=dv.getUint16(9,false);
  const total=dv.getUint16(11,false);
  if(total===0||idx>=total||total>RTC_MAX_CHUNKS)return;
  const payload=u.subarray(RTC_CHUNK_HDR);
  if(!rtcDirect.reasm||rtcDirect.reasm.sid!==sid||rtcDirect.reasm.fid!==fid||rtcDirect.reasm.total!==total){
    rtcDirect.reasm={sid,fid,total,parts:new Array(total),got:0,bytes:0};
  }
  const r=rtcDirect.reasm;
  if(!r.parts[idx]){
    r.parts[idx]=payload;
    r.got++;
    r.bytes+=payload.byteLength;
  }
  if(r.bytes>RTC_MAX_FRAME_BYTES){rtcDirect.reasm=null;return}
  if(r.got===r.total){
    const out=new Uint8Array(4+r.bytes);
    const odv=new DataView(out.buffer);
    odv.setUint32(0,r.bytes,false);
    let off=4;
    for(let i=0;i<r.total;i++){out.set(r.parts[i],off);off+=r.parts[i].byteLength}
    rtcDirect.reasm=null;
    if(rtcDirect.sink)rtcDirect.sink.push(out);
  }
}
async function rtcDirectStart(){
  if(!connected||!peerWebShare||typeof RTCPeerConnection!=='function')return;
  rtcDirectClose(true);
  const myGen=rtcDirect.gen;
  let pc,dc;
  try{
    pc=new RTCPeerConnection({iceServers:RTC_ICE_SERVERS});
    dc=pc.createDataChannel('rat-direct',{ordered:true});
    dc.binaryType='arraybuffer';
  }catch{return}
  rtcDirect.pc=pc;
  rtcDirect.dc=dc;
  pc.onconnectionstatechange=()=>{
    if(myGen!==rtcDirect.gen||rtcDirect.pc!==pc)return;
    const st=pc.connectionState;
    if(st==='connected'){
      if(rtcDirect.discTimer){clearTimeout(rtcDirect.discTimer);rtcDirect.discTimer=0}
    }else if(st==='failed'||st==='closed'){
      rtcDirectClose(false);
    }else if(st==='disconnected'){
      if(!rtcDirect.discTimer){
        rtcDirect.discTimer=setTimeout(()=>{
          rtcDirect.discTimer=0;
          if(myGen===rtcDirect.gen&&rtcDirect.pc===pc&&pc.connectionState==='disconnected')rtcDirectClose(false);
        },2500);
      }
    }
  };
  dc.onopen=async()=>{
    if(myGen!==rtcDirect.gen||rtcDirect.dc!==dc)return;
    if(rtcDirect.connTimer){clearTimeout(rtcDirect.connTimer);rtcDirect.connTimer=0}
    rtcDirect.open=true;
    rtcDirect.pathType='p2p';
    try{
      const stats=await pc.getStats();
      let selectedPairId='';let pair=null;const cands=new Map();const pairs=new Map();
      stats.forEach(s=>{
        if(s.type==='local-candidate'||s.type==='remote-candidate')cands.set(s.id,s);
        else if(s.type==='transport'&&s.selectedCandidatePairId)selectedPairId=s.selectedCandidatePairId;
        else if(s.type==='candidate-pair'){
          pairs.set(s.id,s);
          if(s.nominated||s.selected||s.state==='succeeded'){if(!pair||s.nominated||s.selected)pair=s}
        }
      });
      if(selectedPairId&&pairs.has(selectedPairId))pair=pairs.get(selectedPairId);
      if(pair){
        const lc=cands.get(pair.localCandidateId),rc=cands.get(pair.remoteCandidateId);
        if(lc&&rc&&lc.candidateType==='host'&&(rc.candidateType==='host'||rc.candidateType==='prflx'))rtcDirect.pathType='lan';
      }
    }catch{}
    if(myGen!==rtcDirect.gen||!rtcDirect.open)return;
    applyTransportBadge({connected:true});
    termLog('<span class="ok">已建立 '+(rtcDirect.pathType==='lan'?'WebRTC 局域网直连':'WebRTC P2P 直连')+'（跳过中继服务器，低延迟桌面通道已激活）</span>');
    rtcDirectSendCtrl({type:'ping',t:performance.now()});
    rtcDirect.pingTimer=setInterval(()=>{
      if(myGen!==rtcDirect.gen||!rtcDirect.open)return;
      rtcDirectSendCtrl({type:'ping',t:performance.now()});
    },2000);
    if(typeof desk!=='undefined'&&desk&&activeTab==='desk'&&desk.running&&!rtcDirect.sink&&typeof desk.onTransportSwap==='function'){
      desk.onTransportSwap();
    }
  };
  dc.onmessage=ev=>{
    if(myGen!==rtcDirect.gen||rtcDirect.dc!==dc)return;
    if(typeof ev.data==='string'){
      let m;try{m=JSON.parse(ev.data)}catch{return}
      if(!m||!m.type)return;
      if(m.type==='pong'&&connected&&Number.isFinite(m.t)){
        const rtt=Math.max(1,Math.round(performance.now()-m.t));
        if(Number.isFinite(rtt)&&rtt<60000){
          rtcDirect.rttMs=rtt;desk.rtt=rtt;desk.rttKnown=true;
          const dv=$('#desk-view'),pt=$('#deskPillTxt');
          if(dv&&dv.dataset.s==='live'&&pt)pt.innerHTML='WebRTC直连 · <span class="dk-num" style="min-width:3ch">'+rtt+'</span> ms';
          if(typeof deskRenderHud==='function')deskRenderHud();
        }
      }else if(m.type==='desk_err'){
        if(!m.sid||m.sid!==rtcDirect.activeSid)return;
        if(rtcDirect.sink)rtcDirect.sink.fail(m.error||'WebRTC 桌面流失败');
      }else if(m.type==='desk_end'){
        if(!m.sid||m.sid!==rtcDirect.activeSid)return;
        if(m.reason==='webrtc_closed'){
          rtcDirectClose(false);
          return;
        }
        if(rtcDirect.sink){
          if(m.reason&&m.reason.indexOf('desktop_disabled')>=0)rtcDirect.sink.fail(m.reason);
          else rtcDirect.sink.close();
        }
      }else if(m.type==='desk_ready'){
        if(connected&&activeTab==='desk'&&!desk.running&&$('#desk-view').dataset.s==='error'){
          deskStart();
        }
      }
    }else if(ev.data instanceof ArrayBuffer){
      rtcHandleBinaryChunk(ev.data);
    }
  };
  dc.onclose=()=>{if(myGen===rtcDirect.gen)rtcDirectClose(false)};
  dc.onerror=()=>{if(myGen===rtcDirect.gen)rtcDirectClose(false)};
  try{
    const offer=await pc.createOffer();
    await pc.setLocalDescription(offer);
    await rtcWaitIceGathering(pc,1500);
    if(myGen!==rtcDirect.gen||!connected||!pc.localDescription)return;
    const sigCtrl=new AbortController();
    rtcDirect.sigAbort=sigCtrl;
    const sigTimer=setTimeout(()=>{try{sigCtrl.abort()}catch{}},8000);
    let r;
    try{
      r=await api('/api/call',{tool:'webrtc_signal',args:{action:'offer',sdp:pc.localDescription.sdp}},sigCtrl.signal);
    }finally{
      clearTimeout(sigTimer);
      if(rtcDirect.sigAbort===sigCtrl)rtcDirect.sigAbort=null;
    }
    if(myGen!==rtcDirect.gen||!connected)return;
    const d=r&&r.ok?parseMCP(r.result):null;
    if(!d||!d.sdp){
      termLog('<span class="meta">WebRTC 直连协商未就绪（'+esc((r&&r.error)||'对端未返回应答')+'），继续使用中继通道。</span>');
      rtcDirectClose(true);return;
    }
    await pc.setRemoteDescription({type:'answer',sdp:d.sdp});
    if(myGen!==rtcDirect.gen||rtcDirect.open)return;
    // 在 Answer 就绪后启动 8.5s 建连看门狗，避免慢中继信令往返挤占 ICE 建连窗口
    rtcDirect.connTimer=setTimeout(()=>{
      rtcDirect.connTimer=0;
      if(myGen===rtcDirect.gen&&!rtcDirect.open){
        termLog('<span class="meta">WebRTC 直连握手超时（ice='+esc(pc.iceConnectionState)+' / conn='+esc(pc.connectionState)+'），继续使用中继通道。</span>');
        rtcDirectClose(true);
      }
    },8500);
  }catch(e){
    if(myGen===rtcDirect.gen){
      termLog('<span class="meta">WebRTC 直连尝试失败（'+esc((e&&e.message)||String(e))+'），继续使用中继通道。</span>');
      rtcDirectClose(true);
    }
  }
}
function rtcDirectOpenDesktopStream(params,signal){
  if(!rtcDirect.open||!rtcDirect.dc||rtcDirect.dc.readyState!=='open'){
    return Promise.resolve({ok:false,status:503,json:async()=>({error:'webrtc not open'})});
  }
  if(rtcDirect.sink){try{rtcDirect.sink.close()}catch{}rtcDirect.sink=null}
  rtcDirect.reasm=null;
  const sid=++rtcDirect.sidSeq;
  rtcDirect.activeSid=sid;
  let closed=false,ctrl=null,dropUntilKey=false;
  const finish=()=>{
    if(closed)return;closed=true;
    if(signal)signal.removeEventListener('abort',onAbort);
    if(rtcDirect.sink===sinkObj)rtcDirect.sink=null;
    if(rtcDirect.activeSid===sid)rtcDirect.activeSid=0;
    rtcDirectSendCtrl({type:'desk_stop',sid});
  };
  const onAbort=()=>{
    finish();
    if(ctrl){try{ctrl.close()}catch{}}
  };
  const sinkObj={
    push(chunk){
      if(closed||!ctrl)return;
      // 消费侧背压保护：仅校验 RATF 魔数确认关键帧（防 RATC 光标帧误清），超水位丢弃 P 帧并守护参考链。
      const isRatf=chunk.byteLength>=11&&chunk[4]===0x52&&chunk[5]===0x41&&chunk[6]===0x54&&chunk[7]===0x46;
      const isKey=isRatf&&(chunk[10]&2)!==0;
      const ds=ctrl.desiredSize;
      if(dropUntilKey&&isRatf&&!isKey)return;
      if(typeof ds==='number'&&ds<=0){
        if(!isKey||ds<-12*1024*1024){if(isRatf)dropUntilKey=true;return}
      }
      if(isKey)dropUntilKey=false;
      try{ctrl.enqueue(chunk)}catch{}
    },
    close(){if(!closed){finish();if(ctrl){try{ctrl.close()}catch{}}}},
    fail(err){if(!closed){finish();if(ctrl){try{ctrl.error(new Error(String(err||'webrtc stream error')))}catch{}}}}
  };
  const qStrat=typeof ByteLengthQueuingStrategy==='function'?new ByteLengthQueuingStrategy({highWaterMark:12*1024*1024}):undefined;
  const body=new ReadableStream({
    start(c){
      ctrl=c;
      rtcDirect.sink=sinkObj;
      if(signal){
        if(signal.aborted){onAbort();return}
        signal.addEventListener('abort',onAbort,{once:true});
      }
      if(!rtcDirectSendCtrl(Object.assign({type:'desk_start',sid},params))){
        sinkObj.fail('webrtc send failed');
      }
    },
    cancel(){finish()}
  },qStrat);
  return Promise.resolve({ok:true,status:200,body});
}
function deskRefreshHzCap(){return (protoDatagram||(rtcDirect&&rtcDirect.open))?60:30}
// 连接成功后自动“进入 shell”：探测远端 OS/用户/主机/目录并打印欢迎信息
async function termOnConnected(){
  const now=Date.now();
  if(termProbeBusy||now-termProbeAt<3000)return; // doConnect 与 SSE 'connected' 会各触发一次，只探测一次
  if(peerWebShare){
    remoteOS='unix';
    termProbeAt=now;
    updatePeerWebShare(true);
    termLog('<span class="meta">当前对端为浏览器共享模式（Web·Share）：受浏览器沙箱限制，不支持终端命令与进程管理；已自动打开「远程桌面」（只看不控），左侧可浏览对端授权的目录文件。</span>');
    return;
  }
  termProbeBusy=true;
  try{
    remoteOS='';termCwd='';termPrevCwd='';termUser='';termHostName='';termHome='';
    const os=await detectOS();
    const argv=os==='windows'
      ?['powershell','-NoProfile','-Command','[Console]::OutputEncoding=[Text.Encoding]::UTF8;$env:USERNAME;$env:COMPUTERNAME;("Windows "+[System.Environment]::OSVersion.Version.ToString()+" "+$env:PROCESSOR_ARCHITECTURE);(Get-Location).Path;$env:USERPROFILE']
      :['sh','-c','id -un 2>/dev/null||whoami;hostname 2>/dev/null||uname -n;uname -sm;pwd;echo "$HOME"'];
    const r=await api('/api/call',{tool:'exec',args:{argv,timeout_ms:10000}});
    const d=r.ok?parseMCP(r.result):{};
    const L=String(d.stdout||'').split(/\r?\n/).map(s=>s.trim());
    if(r.ok&&L[0]){
      termUser=L[0];termHostName=L[1]||'';termCwd=L[3]||'';termHome=L[4]||'';
      termLog('<span class="ok">已连接 '+esc(termUser+'@'+termHostName)+' ('+esc(L[2]||os)+') — 工作目录 '+esc(termCwd)+'</span>');
    }else{
      termLog('<span class="ok">已连接对端</span><span class="meta">（未能探测系统信息：'+esc((d&&d.error)||r.error||'无输出')+'）</span>');
    }
    termLog('<span class="meta">提示：Tab 补全路径，Ctrl+C 中断命令，Ctrl+L 清屏，上下键翻历史。</span>');
    termProbeAt=Date.now();
  }catch(e){termLog('<span class="err">探测远端失败: '+esc(String(e))+'</span>')}
  finally{termProbeBusy=false;termRenderPrompt()}
}
function termOnDisconnected(){
  termProbeAt=0;
  termAbortTab();
  if(termRunning)termInterrupt();
  termRenderPrompt();
}
// 单独的 cd 在本地解析：每条命令都是新进程，cd 没法靠远端 shell 保留，所以前端维护 cwd。
// 先在远端实测目录是否存在、取规范化后的绝对路径，成功才更新。
async function termCd(line){
  let arg=line.trim().replace(/^cd\b/i,'').trim();
  if(remoteOS==='windows')arg=arg.replace(/^\/d\s+/i,'');
  if((arg[0]==='"'&&arg.slice(-1)==='"')||(arg[0]==="'"&&arg.slice(-1)==="'"))arg=arg.slice(1,-1);
  if(arg==='-'){arg=termPrevCwd;if(!arg){termLog('<span class="err">cd: 没有上一个目录</span>');return}}
  if(!arg||arg==='~'){
    if(!arg&&remoteOS==='windows'){termLog(esc(termCwd));return}
    arg=termHome||'';
  }else if(arg.slice(0,2)==='~/'||arg.slice(0,2)==='~\\'){arg=termHome+arg.slice(1)}
  let argv;
  if(remoteOS==='windows')argv=['powershell','-NoProfile','-Command',"[Console]::OutputEncoding=[Text.Encoding]::UTF8;Set-Location -LiteralPath '"+arg.replace(/'/g,"''")+"' -ErrorAction Stop; (Get-Location).Path"];
  else argv=['sh','-c','cd -- "$1" && pwd','sh',arg||'/'];
  const args={argv,timeout_ms:10000};if(termCwd)args.cwd=termCwd;
  const r=await api('/api/call',{tool:'exec',args});
  if(!r.ok){termLog('<span class="err">'+esc(r.error)+'</span>');return}
  const d=parseMCP(r.result);
  const out=String(d.stdout||'').trim().split(/\r?\n/).pop();
  if(d.exit_code||d.error||!out){
    termLog('<span class="err">'+esc(remoteOS==='windows'?('cd: 找不到目录 '+arg):String(d.stderr||d.error||('cd: '+arg+': 没有那个目录')).trim())+'</span>');return;
  }
  termPrevCwd=termCwd;termCwd=out;
}
async function execCmd(line){
  if(!connected||!line.trim()||termRunning)return;
  if(peerWebShare){
    termLog('<span class="meta">当前为浏览器共享模式，不支持执行终端命令。</span>');
    return;
  }
  if(!cmdHistory.length||cmdHistory[cmdHistory.length-1]!==line)cmdHistory.push(line);histIdx=-1;
  termLog('<span class="cmd">'+esc(termPromptText()+' '+line)+'</span>');
  // clear/cls 是清「本地终端显示」，远端 shell 的 clear 清的是远端屏幕、传不回来，
  // 所以在前端直接拦截清空 DOM，不发给远端。
  const lc=line.trim().toLowerCase();
  if(lc==='clear'||lc==='cls'){termClear();return}
  termRunning=true;termRenderPrompt();
  try{
    const os=await detectOS();
    if(/^cd(\s|$)/i.test(line.trim()))await termCd(line);
    else await execStream(shellArgv(os,line));
  }catch(e){
    if(!(e&&e.name==='AbortError'))termLog('<span class="err">'+esc(String(e))+'</span>');
  }finally{
    termRunning=false;termAbort=null;termRenderPrompt();
    if(activeTab==='term')$('#termInput').focus();
  }
}

// execStream 边跑边渲染一条命令的输出：构建、tail、跑测试这类长命令不必等跑完才出字。
// 不走 api()——它有 30s abort，长命令必被腰斩；这里读 NDJSON 流直到远端收尾。
// 用户 Ctrl+C 时 abort 这次 fetch，由 GUI 把取消一路传到远端杀掉进程树。
async function execStream(argv){
  termAbort=new AbortController();
  const body={argv};if(termCwd)body.cwd=termCwd;
  try{
    const resp=await fetch('/api/exec/stream',{
      method:'POST',headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},body:JSON.stringify(body),signal:termAbort.signal
    });
    if(!resp.ok||!resp.body){
      let msg='HTTP '+resp.status;
      try{const j=await resp.json();if(j&&j.error)msg=j.error}catch{}
      termLog('<span class="err">'+esc(msg)+'</span>');return;
    }
    // stdout / stderr 各一个 decoder：块边界可能切断多字节字符（中文日志里很常见），
    // 两条流交错共用一个 decoder 会互相污染那半个字符的状态。
    const decs={stdout:makeDecoder(),stderr:makeDecoder()};
    const reader=resp.body.getReader(),td=new TextDecoder();
    let buf='';
    for(;;){
      const {done,value}=await reader.read();
      if(done)break;
      buf+=td.decode(value,{stream:true});
      let i;
      while((i=buf.indexOf('\n'))>=0){
        const line=buf.slice(0,i);buf=buf.slice(i+1);
        if(line.trim())execEvent(JSON.parse(line),decs);
      }
    }
  }catch(e){
    if(e&&e.name==='AbortError'){termLog('<span class="meta">^C 已中断（已通知远端终止进程）</span>');return}
    throw e;
  }
}

function isSudoNoTTYText(s){
  return /sudo:\s*(no tty present|a terminal is required|a password is required)/i.test(String(s||''));
}
function trackSudoNoTTY(decs,stream,txt){
  if(!decs||!txt)return;
  const k=stream==='stderr'?'stderr':'stdout';
  if(!decs._tail)decs._tail={};
  const next=((decs._tail[k]||'')+txt).slice(-160);
  decs._tail[k]=next;
  if(isSudoNoTTYText(next))decs._sudoNoTTY=true;
}
function execEvent(ev,decs){
  if(ev.type==='chunk'){
    const dec=decs[ev.stream]||decs.stdout;
    const txt=dec(b64bytes(ev.data||''));
    trackSudoNoTTY(decs,ev.stream,txt);
    termAppend(txt,ev.stream==='stderr'?'err':'');
    return;
  }
  if(ev.type==='error'){
    const m=String(ev.error||'');
    if(/deadline_exceeded/.test(m))termLog('<span class="err">命令已超时被终止（远端单条命令最长运行 5 分钟）；持续输出的命令请改用有限输出，如 tail -n 200。</span>');
    else termLog('<span class="err">'+esc(m)+'</span>');
    return;
  }
  if(ev.type==='result'){
    // 0.0.5 不会发流式块，而是把输出放在最终响应里；新版流式结果不带这两项，故兼容
    // 渲染不会重复输出。
    const d=parseMCP(ev.result);
    if(d.stdout)termAppend(d.stdout);
    if(d.stderr){trackSudoNoTTY(decs,'stderr',d.stderr);termAppend(d.stderr,'err')}
    if(d.error)termLog('<span class="err">无法执行: '+esc(d.error)+'</span>'); // 命令没能启动的原因
    if(d.exit_code){
      termLog('<span class="err">[退出码 '+esc(d.exit_code)+']</span>');
      if(decs&&decs._sudoNoTTY){
        termLog('<span class="meta">提示：当前为非交互命令行模式（无 TTY），请改用 echo &lt;密码&gt; | sudo -S &lt;命令&gt;（或在被控端加 --allow-pty 启用真终端）。</span>');
      }
    }
  }
}

// ========== grep 搜索 ==========
function openSearch(root){
  if(root!==undefined)$('#grepRoot').value=root;
  openTab('search','搜索','search-box',()=>{$('#grepPattern').focus()});
}
$('#grepRun').onclick=async()=>{
  if(!connected)return;const pattern=$('#grepPattern').value.trim(),root=$('#grepRoot').value.trim();
  if(!pattern)return;
  const out=$('#search-output');out.innerHTML='<span class="meta">搜索中...</span>';
  const r=await api('/api/call',{tool:'grep',args:{pattern,root:root||undefined,max_matches:200}});
  if(!r.ok){out.innerHTML='<span class="err">'+esc(r.error)+'</span>';return}
  const d=parseMCP(r.result);
  let h='';
  if(d&&Array.isArray(d.matches)){h='<span class="meta">'+d.matches.length+' 条匹配'+(d.truncated?' (已截断)':'')+'</span>\n';for(const m of d.matches){h+=esc(m.file||'')+':'+esc(String(m.line||''))+'\n'}}
  else h=esc(JSON.stringify(d,null,2));
  out.innerHTML=h;out.scrollTop=out.scrollHeight;
};

// ========== 进程（任务管理器样式）==========
// 数据分两层到位：process_list（常驻工具）一次来回先渲染第一帧（PID/名称/用户/命令行，
// 新版 share 的行里还带内存）；CPU/内存/GPU/（仅 Windows 的）命令行再由 exec 并行采样，
// 每路各自到货就合并重渲、互不阻塞——命令行的 CIM 在被安全软件拖慢的机器上可能十几秒，
// 不能挡住 CPU/内存显示。分平台脚本：
//   1) CPU/内存：Windows 用 Get-Process 双采样，Linux 读 /proc 双扫描，macOS 用 ps
//   2) 命令行：仅 Windows 需要（CIM Win32_Process；POSIX 基础列表已含 args）
//   3) GPU 显存：nvidia-smi（无 N 卡时静默跳过）
// 搜索/排序/分页全在本地做，键入与翻页才有任务管理器的手感；「刷新」按钮重新采样。
var procState={rows:[],stats:false,gpu:false,selfPid:0,q:'',sortKey:null,sortDir:-1,page:1,size:20,truncated:false,total:0,loading:false,mode:'exec'};
try{const s=parseInt(localStorage.getItem('ra-proc-size'),10);if(s===20||s===50||s===100)procState.size=s}catch(e){}
const PROC_COLS=[
  {k:'pid',label:'PID',num:1},
  {k:'name',label:'名称'},
  {k:'user',label:'用户',opt:'user'},
  {k:'cpu',label:'CPU',num:1},
  {k:'mem',label:'内存',num:1},
  {k:'gpu',label:'GPU 显存',num:1,opt:'gpu'},
  {k:'cmdline',label:'命令行'},
  {k:'act',label:'',act:1}
];
const PROC_W={pid:76,name:172,user:100,cpu:110,mem:96,gpu:104,act:60};
function procAutoSort(){return {k:'pid',d:1}}
function procVisibleCols(){
  // CPU/内存始终显示：老版被控端没有 stats 字段时也要显示列，值拿不到就显示破折号。
  return PROC_COLS.filter(c=>c.act||((c.opt!=='user'||procState.rows.some(r=>r.user))&&(c.opt!=='gpu'||procState.gpu)));
}
function fmtMem(b){
  b=Number(b)||0;if(b<=0)return '0 B';
  const u=['B','KiB','MiB','GiB','TiB'];let i=0;
  while(b>=1024&&i<u.length-1){b/=1024;i++}
  return (i===0?b:b.toFixed(1))+' '+u[i];
}
function procFiltered(){
  const q=procState.q.trim().toLowerCase();
  if(!q)return procState.rows;
  return procState.rows.filter(r=>(r.name||'').toLowerCase().indexOf(q)>=0||(r.cmdline||'').toLowerCase().indexOf(q)>=0||(r.user||'').toLowerCase().indexOf(q)>=0||String(r.pid||'').indexOf(q)>=0);
}
function procSorted(list){
  const s=procState.sortKey?{k:procState.sortKey,d:procState.sortDir}:procAutoSort();
  const num=s.k==='pid'||s.k==='cpu'||s.k==='mem'||s.k==='gpu';
  const coll=num?null:new Intl.Collator();
  const get=r=>num?(s.k==='pid'?(r.pid||0):s.k==='cpu'?(r.cpu==null?0:r.cpu):s.k==='mem'?(r.mem||0):(r.gpu||0)):String(r[s.k]||'');
  return list.slice().sort((x,y)=>{
    const vx=get(x),vy=get(y);
    let d=num?vx-vy:coll.compare(vx,vy);
    if(!d)d=(x.pid||0)-(y.pid||0);
    return d*s.d;
  });
}
let procHeadSig='';
function renderProc(){
  const cols=procVisibleCols();
  const eff=procState.sortKey?{k:procState.sortKey,d:procState.sortDir}:procAutoSort();
  // 列/排序变化时才重建表头，自动刷新只更新单元格内容
  const sig=cols.map(c=>c.k).join(',')+'|'+eff.k+(eff.d<0?'v':'^');
  if(sig!==procHeadSig){
    procHeadSig=sig;
    $('#procCols').innerHTML=cols.map(c=>'<col'+(PROC_W[c.k]?' style="width:'+PROC_W[c.k]+'px"':'')+'>').join('');
    $('#procHead').innerHTML='<tr>'+cols.map(c=>{
      if(c.act)return '<th style="cursor:default"></th>';
      const on=eff.k===c.k,d=on?eff.d:0;
      return '<th class="p-th'+(c.num?' p-num':'')+(on?' sort-active':'')+'" data-k="'+c.k+'">'+c.label+(on?'<span class="p-arr">'+(d<0?'▼':'▲')+'</span>':'')+'</th>';
    }).join('')+'</tr>';
  }
  const list=procSorted(procFiltered());
  const pages=Math.max(1,Math.ceil(list.length/procState.size));
  if(procState.page>pages)procState.page=pages;
  if(procState.page<1)procState.page=1;
  const slice=list.slice((procState.page-1)*procState.size,(procState.page-1)*procState.size+procState.size);
  procSyncRows(slice,cols);
  $('#procMeta').textContent='共 '+procState.total+' 个进程'+(procState.q.trim()?'，匹配 '+list.length:'')+(procState.truncated?'（超出采样上限，列表不完整）':'');
  $('#procPage').textContent='第 '+procState.page+' / '+pages+' 页';
  $('#procPrev').disabled=procState.page<=1;
  $('#procNext').disabled=procState.page>=pages;
}
// 按 PID 复用 <tr>：自动刷新只改单元格，不重建整张表，避免闪烁并保留滚动位置。
function procSyncRows(slice,cols){
  const body=$('#procBody'),colKey=cols.map(c=>c.k).join(',');
  const emptyHTML='<tr><td class="p-empty" colspan="'+cols.length+'">无匹配进程</td></tr>';
  if(!slice.length){body.innerHTML=emptyHTML;return}
  const kids=body.children;
  const realDom=typeof HTMLCollection!=='undefined'&&kids instanceof HTMLCollection;
  if(!realDom||typeof body.insertBefore!=='function'){
    // 非完整 DOM（页面级测试桩）：退回整体替换，行为保持一致
    body.innerHTML=slice.map(r=>procRowHTML(r,cols)).join('');
    return;
  }
  const keep=new Set(slice.map(r=>String(r.pid)));
  const byPid=new Map();
  for(const tr of Array.from(kids)){
    const pid=tr.dataset&&tr.dataset.pid;
    if(!pid||!keep.has(pid)){tr.remove();continue}
    byPid.set(pid,tr);
  }
  let prev=null;
  for(const r of slice){
    const pid=String(r.pid);
    let tr=byPid.get(pid);
    if(!tr||tr.dataset.cols!==colKey){
      if(!tr){tr=document.createElement('tr');tr.dataset.pid=pid;byPid.set(pid,tr)}
      tr.dataset.cols=colKey;
      tr.innerHTML=cols.map(()=>'<td></td>').join('');
    }
    tr.dataset.name=r.name||'';
    procFillRow(tr,r,cols);
    const want=prev?prev.nextSibling:body.firstChild;
    if(want!==tr)body.insertBefore(tr,want);
    prev=tr;
  }
}
function procRowHTML(r,cols){
  const self=r.pid===procState.selfPid&&procState.selfPid>0;
  let tds='';
  for(const c of cols){
    if(c.act){tds+='<td class="p-act"></td>';continue}
    if(c.k==='pid'){tds+='<td class="p-num">'+(r.pid||0)+'</td>';continue}
    if(c.k==='name'){tds+='<td class="p-name">'+esc(r.name||'—')+(self?'<span class="p-badge">被控端</span>':'')+'</td>';continue}
    if(c.k==='cpu'){
      const v=r.cpu==null?null:Math.max(0,r.cpu);
      const cls=v==null?'':(v>=70?' p-hot':(v>=30?' p-warm':''));
      const pct=v==null?0:Math.min(100,v);
      tds+='<td class="p-num'+cls+'"'+(v!=null?' style="background:linear-gradient(90deg,rgba(var(--accent-rgb),.16) '+pct+'%,transparent '+pct+'%)"':'')+'>'+(v==null?'—':v.toFixed(1)+'%')+'</td>';continue}
    if(c.k==='mem'){tds+='<td class="p-num">'+(r.mem?fmtMem(r.mem):'—')+'</td>';continue}
    if(c.k==='gpu'){tds+='<td class="p-num">'+fmtMem(r.gpu)+'</td>';continue}
    if(c.k==='cmdline'){tds+='<td class="p-cmd" title="'+esc(r.cmdline||'')+'">'+esc(r.cmdline||'')+'</td>';continue}
    tds+='<td>'+esc(r[c.k]||'—')+'</td>';
  }
  return '<tr data-pid="'+r.pid+'"'+(r.name?' data-name="'+esc(r.name)+'"':'')+'>'+tds+'</tr>';
}
function procFillRow(tr,r,cols){
  const self=r.pid===procState.selfPid&&procState.selfPid>0;
  const setTxt=(td,cls,txt,ttl)=>{
    if(td.className!==cls)td.className=cls;
    if(td.textContent!==txt)td.textContent=txt;
    if(ttl){if(td.title!==ttl)td.title=ttl}else if(td.title)td.removeAttribute('title');
    if(td.dataset&&td.dataset.bg){td.style.background='';td.dataset.bg=''}
  };
  for(let i=0;i<cols.length;i++){
    const c=cols[i],td=tr.children[i];if(!td)continue;
    if(c.act){setTxt(td,'p-act','','');continue}
    if(c.k==='pid'){setTxt(td,'p-num',String(r.pid||0),'');continue}
    if(c.k==='name'){
      if(td.className!=='p-name')td.className='p-name';
      const key=(self?'1:':'0:')+(r.name||'—');
      if(!td.dataset||td.dataset.v!==key){
        if(td.dataset)td.dataset.v=key;
        td.innerHTML=esc(r.name||'—')+(self?'<span class="p-badge">被控端</span>':'');
      }
      if(td.title)td.removeAttribute('title');
      if(td.dataset&&td.dataset.bg){td.style.background='';td.dataset.bg=''}
      continue;
    }
    if(c.k==='cpu'){
      const v=r.cpu==null?null:Math.max(0,r.cpu);
      const cls='p-num'+(v==null?'':(v>=70?' p-hot':(v>=30?' p-warm':'')));
      const txt=v==null?'—':v.toFixed(1)+'%';
      const bg=v!=null?('linear-gradient(90deg,rgba(var(--accent-rgb),.16) '+Math.min(100,v)+'%,transparent '+Math.min(100,v)+'%)'):'';
      if(td.className!==cls)td.className=cls;
      if(td.textContent!==txt)td.textContent=txt;
      if(!td.dataset||td.dataset.bg!==bg){if(td.dataset)td.dataset.bg=bg;td.style.background=bg}
      if(td.title)td.removeAttribute('title');
      continue;
    }
    if(c.k==='mem'){setTxt(td,'p-num',r.mem?fmtMem(r.mem):'—','');continue}
    if(c.k==='gpu'){setTxt(td,'p-num',fmtMem(r.gpu),'');continue}
    if(c.k==='cmdline'){const cmd=r.cmdline||'';setTxt(td,'p-cmd',cmd,cmd);continue}
    setTxt(td,'',String(r[c.k]||'—'),'');
  }
}
// 进程操作提示：复用桌面页 toast 的形态与配色，非阻塞自动消失。
function procToast(msg,bad){
  const t=$('#procToast');t.textContent=msg;t.className=bad?'bad':'';t.style.display='block';
  clearTimeout(procToast._t);
  procToast._t=setTimeout(()=>{t.style.display='none'},bad?6000:3000);
}
function openProc(){
  if(peerWebShare){procToast('当前为浏览器共享模式，不支持进程管理',false);return}
  openTab('proc','进程','proc-box',async()=>{renderProc();if(!procState.rows.length&&!procState.loading)await loadProc(false)})
}
$('#btnProc').onclick=()=>openProc();
// 进程页自动刷新：仅在该标签处于活动状态时每 2s 静默刷新一次；手动刷新会重置计时；
// 正在加载时忽略触发（loadProc 内部也有同样的互斥），避免请求叠加。
function procAutoStop(){if(procTimer){clearTimeout(procTimer);procTimer=0}}
function procAutoSync(){
  procAutoStop();
  if(!connected||activeTab!=='proc')return;
  procTimer=setTimeout(async()=>{
    procTimer=0;
    if(!connected||activeTab!=='proc')return;
    await loadProc(true);
    procAutoSync();
  },2000);
}
$('#procRefresh').onclick=()=>{if(procState.loading){procState.refreshAfterLoad=true;return}loadProc(false);procAutoSync()};
// ---- exec 读取脚本 ----
// Windows：Get-Process 双采样 CPU 秒数（差/实测间隔/核数），拿 PID/名称/内存；命令行另取。
// 分母必须用实测的采样窗口（$dt），不能按 sleep 时长算：两次枚举本身在被安全软件拖慢的
// 机器上就要几百 ms 甚至更久，按固定 300ms 算会把 CPU% 系统性虚高。窗口内新起的进程没有
// 基线（累计 CPU 会被当成窗口增量），跳过不报——那行的 CPU 显示为 '—'。
const PROC_WIN_CPU=[
  "$ErrorActionPreference='SilentlyContinue'",
  "[Console]::OutputEncoding=[Text.Encoding]::UTF8",
  "$cores=[int]$env:NUMBER_OF_PROCESSORS; if($cores -le 0){$cores=1}",
  "$s1=@{}; Get-Process -ErrorAction SilentlyContinue | ForEach-Object { $s1[[int]$_.Id]=[double]$_.CPU }",
  "$t0=[DateTime]::Now",
  "Start-Sleep -Milliseconds 300",
  "$s2=@(); Get-Process -ErrorAction SilentlyContinue | ForEach-Object { $s2 += @([int]$_.Id,[double]$_.CPU,[string]$_.ProcessName,[long]$_.WorkingSet64) }",
  "$t1=[DateTime]::Now",
  "$dt=($t1-$t0).TotalSeconds; if($dt -le 0){$dt=0.3}",
  "$rows=@()",
  "for($i=0;$i -lt $s2.Count;$i+=4){",
  "  $id=$s2[$i]",
  "  if(-not $s1.ContainsKey($id)){ continue }",
  "  $cpu=($s2[$i+1]-[double]$s1[$id])/$dt/$cores*100",
  "  if($cpu -lt 0){$cpu=0}; if($cpu -gt 999.9){$cpu=999.9}",
  "  $rows += [pscustomobject]@{ pid=$id; name=[string]$s2[$i+2]; cpu=[math]::Round($cpu,1); mem=$s2[$i+3] }",
  "}",
  "$rows | ConvertTo-Json -Compress -Depth 2"
].join('\n');
// Windows：命令行/用户（CIM，通常比 tasklist 慢；单独一次调用，失败不影响主列表）
const PROC_WIN_CMD=[
  "$ErrorActionPreference='SilentlyContinue'",
  "[Console]::OutputEncoding=[Text.Encoding]::UTF8",
  "$rows=@()",
  "Get-CimInstance Win32_Process -Property ProcessId,Name,CommandLine | ForEach-Object {",
  "  $id=[int]$_.ProcessId",
  "  $rows += [pscustomobject]@{ pid=$id; cmd=[string]$_.CommandLine }",
  "}",
  "$rows | ConvertTo-Json -Compress -Depth 2"
].join('\n');
// Linux：一次 shell 双扫描 /proc，输出 JSON 数组。用 mktemp 放在 /tmp，脚本结束即删。
// CPU 分母用 /proc/uptime 实测的采样窗口（/proc 双扫描本身可能耗时数百 ms，按固定 0.4s
// 算会系统性虚高）；窗口内新起的进程没有基线（累计 CPU 会被当成窗口增量），跳过不报。
const PROC_LINUX=[
  "CLK=$(getconf CLK_TCK 2>/dev/null || echo 100); [ -z \"$CLK\" ] && CLK=100",
  "CORES=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1); [ -z \"$CORES\" ] && CORES=1",
  "PAGE=$(getconf PAGESIZE 2>/dev/null || echo 4096)",
  "A=$(mktemp); B=$(mktemp)",
  "snap() { for d in /proc/[0-9]*; do [ -r \"$d/stat\" ] || continue; line=$(cat \"$d/stat\" 2>/dev/null) || continue; rest=${line##*) }; set -- $rest; echo \"${d##*/} ${12} ${13} ${22}\"; done; }",
  "U0=$(cut -d' ' -f1 /proc/uptime 2>/dev/null); [ -z \"$U0\" ] && U0=0",
  "snap > \"$A\"; sleep 0.4; snap > \"$B\"",
  "U1=$(cut -d' ' -f1 /proc/uptime 2>/dev/null); [ -z \"$U1\" ] && U1=0",
  "DT=$(awk -v a=\"$U0\" -v b=\"$U1\" 'BEGIN{d=b-a; if(d<=0)d=0.4; printf \"%.3f\", d}')",
  "echo '['",
  "awk -v clk=\"$CLK\" -v cores=\"$CORES\" -v page=\"$PAGE\" -v dt=\"$DT\" '",
  "NR==FNR { u[$1]=$2; s[$1]=$3; next }",
  "{ if(!($1 in u)) next; id=$1; du=($2-u[id])+($3-s[id]); if(du<0)du=0; cpu=du/clk/dt/cores*100; if(cpu>999.9)cpu=999.9;",
  "  if(k++)printf \",\"; printf \"{\\\"pid\\\":%s,\\\"cpu\\\":%.1f,\\\"mem\\\":%d}\", id, cpu, $4*page }",
  "' \"$A\" \"$B\"",
  "echo ']'",
  "rm -f \"$A\" \"$B\""
].join('\n');
// macOS：BSD ps 一次拿 %cpu 与 rss
const PROC_MAC=[
  "ps -eo pid=,comm=,args=,%cpu=,rss= | awk 'BEGIN{print \"[\"; n=0} {cmd=\"\"; for(i=3;i<=NF-2;i++) cmd=cmd (i>3?\" \":\"\") $i; gsub(/\\\\/,\"\\\\\\\\\\\\\\\\\",cmd); gsub(/\\\\/,\"\\\\\\\\\\\\\\\\\",$2); gsub(/\"/,\"\\\\\\\\\\\"\",cmd); gsub(/\"/,\"\\\\\\\\\\\"\",$2); if(n++)printf \",\"; printf \"{\\\"pid\\\":%d,\\\"name\\\":\\\"%s\\\",\\\"cmd\\\":\\\"%s\\\",\\\"cpu\\\":%.1f,\\\"mem\\\":%d}\", $1,$2,cmd,$(NF-1),$NF*1024} END{print \"]\"}'"
].join('\n');
const PROC_GPU_WIN=[
  "nvidia-smi --query-compute-apps=pid,used_memory --format=csv,noheader,nounits 2>nul"
].join('\n');
const PROC_GPU_POSIX=[
  "nvidia-smi --query-compute-apps=pid,used_memory --format=csv,noheader,nounits 2>/dev/null || true"
].join('\n');

async function callTool(tool,args){
  // 注意：/api/call 只认 tool/args，顶层没有 timeout_ms（服务端按工具默认上限兜底）。
  return await api('/api/call',{tool,args});
}
function decodeToolText(v){
  // MCP humanizeExec 已把 exec 的 stdout/stderr 转为明文 UTF-8 字符串，切勿按正则猜 base64：
  // Unix 路径（如 /home/Admin/Desktop）全由 [A-Za-z0-9+/] 组成，误当 base64 解码会变成乱码。
  if(typeof v==='string')return v;
  if(Array.isArray(v))return new TextDecoder().decode(new Uint8Array(v));
  return '';
}
function execResultText(r){
  if(!r||!r.ok)return '';
  const d=parseMCP(r.result);
  if(d.error||(typeof d.exit_code==='number'&&d.exit_code!==0))return '';
  return decodeToolText(d.stdout);
}
function applyGPU(rows,text){
  const gm={};for(const line of String(text||'').split('\n')){
    const f=line.split(',');if(f.length<2)continue;
    const pid=Number(f[0].trim()),mib=Number(f[1].trim());
    if(pid>0&&mib>0)gm[pid]=(gm[pid]||0)+mib*1048576;
  }
  for(const r of rows)if(gm[r.pid])r.gpu=gm[r.pid];
}
loadProc.gen=0;
async function loadProc(silent){
  if(!connected||procState.loading)return;
  const gen=++loadProc.gen;
  const prevRows=procState.rows||[];
  const hasPrev=prevRows.length>0;
  const prevStats=procState.stats,prevGpu=procState.gpu;
  const prevByPid=new Map();
  for(const r of prevRows)prevByPid.set(r.pid,r);
  procState.loading=true;
  if(!silent){
    $('#procRefresh').disabled=true;
    if(!hasPrev)$('#procBody').innerHTML='<tr><td class="p-empty" colspan="8"><span class="meta">正在加载进程列表…</span></td></tr>';
  }
  try{
    const win=peerHostIsWindows(peerHost);
    const bail=()=>!connected||gen!==loadProc.gen;
    // 全部数据源在 t0 一次性并行发出：process_list（第一帧）+ CPU/内存采样 + GPU +
    // （Windows）命令行。列表先渲染第一帧，采样到货即合并重渲；刷新时沿用同 PID/名称
    // 的旧 CPU/命令行/GPU 占位，避免采样返回前整列消失或被清空闪烁。
    let statsMode=false;
    let base=null,baseByPid=null; // plData 就绪后才有；采样结果在它之前到货时进 pend
    const pend={cpu:null,cmds:null,gpu:null};
    const applyCpu=arr=>{
      for(const x of arr){
        const b=baseByPid&&baseByPid.get(Number(x.pid));if(!b)continue;
        if(typeof x.cpu==='number')b.cpu=x.cpu;
        if(x.mem)b.mem=Number(x.mem)||b.mem;
        if(x.name&&!b.name)b.name=String(x.name);
        if(x.cmd&&!b.cmdline)b.cmdline=String(x.cmd);
      }
      statsMode=true;procState.stats=true;renderProc();
    };
    const applyCmds=m=>{
      let n=0;
      for(const b of base){
        const v=m[b.pid];
        if(v&&b.cmdline!==v){b.cmdline=v;n++}
      }
      if(n)renderProc();
    };
    const applyGpu=text=>{
      const gm={};
      for(const line of String(text||'').split(/\r?\n/)){
        const a=line.split(',').map(s=>s.trim());if(a.length<2)continue;
        const pid=parseInt(a[0],10),mib=parseFloat(a[1]);
        if(pid>0&&mib>0)gm[pid]=(gm[pid]||0)+mib*1048576;
      }
      let changed=false;
      for(const b of base){
        const next=gm[b.pid]||0;
        if(b.gpu!==next){b.gpu=next;changed=true}
      }
      const hasGpu=base.some(x=>x.gpu>0);
      if(hasGpu&&!procState.gpu){procState.gpu=true;changed=true}
      if(changed)renderProc();
    };
    const parseJson=t=>{try{return JSON.parse(String(t).trim())}catch(e){return null}};
    const plP=callTool('process_list',{max_count:10000});
    const cpuP=callTool('exec',win
      ?{argv:['powershell','-NoProfile','-NonInteractive','-Command',PROC_WIN_CPU],timeout_ms:12000,max_output_bytes:2*1024*1024}
      :{argv:['sh','-c',/darwin|mac/i.test(peerHost)?PROC_MAC:PROC_LINUX],timeout_ms:12000,max_output_bytes:2*1024*1024}).then(r=>{
      if(bail())return;
      const v=parseJson(execResultText(r));if(!Array.isArray(v))return;
      if(base)applyCpu(v);else pend.cpu=v;
    }).catch(()=>{});
    const gpuP=callTool('exec',win
      ?{argv:['cmd.exe','/c',PROC_GPU_WIN],timeout_ms:8000,max_output_bytes:1024*1024}
      :{argv:['sh','-c',PROC_GPU_POSIX],timeout_ms:8000,max_output_bytes:1024*1024},10000).then(r=>{
      if(bail())return;
      const text=execResultText(r);
      if(base)applyGpu(text);else pend.gpu=text;
    }).catch(()=>{});
    const cmdP=win?callTool('exec',{argv:['powershell','-NoProfile','-NonInteractive','-Command',PROC_WIN_CMD],timeout_ms:12000,max_output_bytes:2*1024*1024}).then(r=>{
      if(bail())return;
      const v=parseJson(execResultText(r));if(!v)return;
      const m={};for(const c of (Array.isArray(v)?v:[]))m[c.pid]=String(c.cmd||'');
      if(base)applyCmds(m);else pend.cmds=m;
    }).catch(()=>{}):null;
    // 1) 基础列表：常驻工具（显式给足上限，避免默认只返回前 50 条）。搜索/分页在浏览器
    //    本地做，命令行里的 remote 也能搜到。
    const pl=await plP;
    if(bail())return;
    const plData=pl.ok?parseMCP(pl.result):null;
    let rows=(plData&&Array.isArray(plData.procs))?plData.procs.map(p=>({
      pid:Number(p.pid)||0,name:String(p.name||''),user:String(p.user||''),
      cmdline:String(p.cmdline||p.cmd||''),
      // Linux/macOS 新版 share 把 cpu/mem_bytes 直接放在每个 procs 行上；mem 各平台都读
      // （Windows 新版基础列表也带工作集）。在 map 阶段读，避免 filter(pid>0) 后按下标回读错位。
      cpu:(!win&&typeof p.cpu==='number')?p.cpu:null,
      mem:Number(p.mem_bytes)||0,
      gpu:0
    })).filter(x=>x.pid>0):[];
    statsMode=rows.some(r=>r.cpu!=null);
    // 2) 旧版 share 没有 process_list 时，直接从系统进程表取 PID / 名称 / 命令行。
    if(!rows.length){
      const fallback=win?await callTool('exec',{argv:['powershell','-NoProfile','-NonInteractive','-Command','Get-CimInstance Win32_Process -Property ProcessId,Name,CommandLine,WorkingSetSize | Sort-Object ProcessId | Select-Object -First 60 | ForEach-Object { [pscustomobject]@{ pid=[int]$_.ProcessId; name=[string]$_.Name; cmd=[string]$_.CommandLine; mem=[long]$_.WorkingSetSize } } | ConvertTo-Json -Compress -Depth 2'],timeout_ms:12000,max_output_bytes:2*1024*1024})
        :await callTool('exec',{argv:['sh','-c',"ps -eo pid=,comm=,rss=,args= | head -60"],timeout_ms:12000,max_output_bytes:2*1024*1024});
      if(bail())return;
      const fd=fallback.ok?parseMCP(fallback.result):null;
      const text=execResultText(fallback);
      if(fallback.ok&&(!fd||!fd.error)&&(typeof fd.exit_code!=='number'||fd.exit_code===0)&&text.trim()){
        if(win){try{for(const x of (JSON.parse(text.trim())||[]))rows.push({pid:Number(x.pid)||0,name:String(x.name||''),user:'',cmdline:String(x.cmd||''),cpu:null,mem:Number(x.mem||0),gpu:0})}catch(e){}}
        else{for(const line of text.split('\n')){const a=line.trim().split(/\s+/);if(a.length<4)continue;const pid=Number(a[0]);if(!pid)continue;rows.push({pid,name:a[1],user:'',cmdline:a.slice(3).join(' '),cpu:null,mem:(Number(a[2])||0)*1024,gpu:0})}}
      }
    }
    if(!rows.length){
      $('#procBody').innerHTML='<tr><td class="p-empty" colspan="8"><span class="err">远端未返回进程列表</span></td></tr>';return;
    }
    if(hasPrev){
      for(const r of rows){
        const old=prevByPid.get(r.pid);
        if(!old||old.name!==r.name)continue;
        if(!r.cmdline&&old.cmdline)r.cmdline=old.cmdline;
        if(r.cpu==null&&old.cpu!=null)r.cpu=old.cpu;
        if(!r.mem&&old.mem)r.mem=old.mem;
        if(!r.gpu&&old.gpu)r.gpu=old.gpu;
      }
    }
    base=rows;
    baseByPid=new Map(base.map(b=>[b.pid,b]));
    procState.rows=base;
    // 刷新期间保持已有 CPU/GPU 列稳定，不因 process_list 先于采样返回而闪退列头。
    procState.stats=statsMode||(hasPrev&&prevStats);
    procState.gpu=base.some(x=>x.gpu>0)||(hasPrev&&prevGpu);
    procState.selfPid=plData?Number(plData.self_pid||0):0;
    // 截断标志：share 明确告知优先；走了 fallback（无 process_list，First 60）也必然不完整。
    procState.truncated=!!(plData&&plData.truncated)||!plData;
    procState.total=base.length;
    procState.mode=procState.stats?'hybrid':'legacy';
    renderProc();
    // 3) 补上比列表先到货的采样结果，再等其余各路收尾。
    if(pend.gpu)applyGpu(pend.gpu);
    if(pend.cpu)applyCpu(pend.cpu);
    if(pend.cmds)applyCmds(pend.cmds);
    await Promise.allSettled(cmdP?[cpuP,gpuP,cmdP]:[cpuP,gpuP]);
    if(bail())return;
    procState.mode=statsMode?'hybrid':'legacy';
  }finally{
    if(gen===loadProc.gen){
      procState.loading=false;$('#procRefresh').disabled=false;
      if(procState.refreshAfterLoad){procState.refreshAfterLoad=false;loadProc(false)}
    }
  }
}
// 结束进程：右键菜单里触发；只负责发送 taskkill / kill，成败走非阻塞提示。
// 杀被控端进程自己（名字含 remote）会立刻断线，先弹确认。
$('#procBody').addEventListener('contextmenu',async e=>{
  e.preventDefault();
  const tr=e.target.closest('tr[data-pid]');
  if(!tr)return;
  const pid=parseInt(tr.dataset.pid,10);
  if(!pid)return;
  const pname=tr.dataset.name||((tr.querySelector('.p-name')?.textContent||'').replace('被控端','').trim());
  const items=[
    ['📋 复制 PID',()=>{navigator.clipboard?.writeText(String(pid));procToast('已复制 PID '+pid,false)}],
    ['🔎 按名称筛选',()=>{$('#procQ').value=pname;procState.q=pname;procState.page=1;renderProc()}],
    ['ℹ 进程信息',()=>showProcInfo(pid,pname)],
    ['⏹ 结束进程',()=>killProc(pid,pname)]
  ];
  showCtxMenuAt(e,items);
});
function showProcInfo(pid,pname){
  const r=procState.rows.find(x=>x.pid===pid)||{};
  const lines=[];
  const add=(k,v)=>lines.push(k+': '+(v||'—'));
  add('PID',pid);
  add('名称',pname||r.name);
  add('用户',r.user);
  add('CPU',r.cpu==null?'—':r.cpu.toFixed(1)+'%');
  add('内存',r.mem?fmtMem(r.mem):'—');
  add('GPU 显存',r.gpu?fmtMem(r.gpu):'—');
  add('完整命令行',r.cmdline);
  openTab('proc-info:'+pid,'进程信息 '+pid,'file-box',()=>{
    currentFilePath='';
    $('#fpath').textContent='进程 '+pid+'（'+(pname||r.name||'未知')+'）';
    $('#finfo').textContent='';
    resetFileView();
    $('#file-content').textContent='加载中...';
    loadProcInfo(pid,lines,r);
  });
}
async function loadProcInfo(pid,lines,row){
  const win=peerHostIsWindows(peerHost);
  const info=win
    ?"$ErrorActionPreference='SilentlyContinue'; [Console]::OutputEncoding=[Text.Encoding]::UTF8; $p=Get-CimInstance Win32_Process -Filter \"ProcessId="+pid+"\"; if(!$p){'NOT_FOUND';exit}; $exe=''; try{$exe=$p.ExecutablePath}catch{}; $par=[int]$p.ParentProcessId; $own=''; try{$o=$p.GetOwner(); $own=$o.Domain+'\\'+$o.User}catch{}; $st=Get-Process -Id "+pid+" -ErrorAction SilentlyContinue; $threads=if($st){$st.Threads.Count}else{0}; $started=''; try{$started=$p.CreationDate.ToString('yyyy-MM-dd HH:mm:ss')}catch{}; [pscustomobject]@{ executable=$exe; commandline=[string]$p.CommandLine; parent=$par; owner=$own; started=$started; threads=$threads; working=[long]$p.WorkingSetSize; private=[long]$p.PrivatePageCount } | ConvertTo-Json -Compress -Depth 2"
    :"ps -p "+pid+" -o pid=,ppid=,user=,lstart=,etime=,comm=,args= 2>/dev/null || true";
  const r=await api('/api/call',{tool:'exec',args:{argv:win?['powershell','-NoProfile','-NonInteractive','-Command',info]:['sh','-c',info],timeout_ms:12000,max_output_bytes:1024*1024}});
  const detailText=execResultText(r);
  const all=lines.slice();
  try{
    if(win){const d=JSON.parse(detailText.trim());all.push('路径: '+(d.executable||'—'),'父进程 PID: '+(d.parent||'—'),'启动用户: '+(d.owner||'—'),'创建时间: '+(d.started||'—'),'线程数: '+(d.threads||'—'),'工作集: '+(d.working?fmtMem(d.working):'—'));}
    else{for(const line of detailText.split('\n'))if(line.trim())all.push('系统信息: '+line.trim());}
  }catch(e){if(detailText.trim())all.push('系统信息: '+detailText.trim())}
  if(!win){
    const envArgv=['sh','-c',"tr '\\0' '\\n' < /proc/"+pid+"/environ 2>/dev/null | head -200"];
    const envResult=await api('/api/call',{tool:'exec',args:{argv:envArgv,timeout_ms:12000,max_output_bytes:2*1024*1024}});
    const envText=execResultText(envResult);
    if(envText.trim())all.push('', '环境变量:', envText.trim());
  }
  if(!$('#file-content').isConnected||currentFilePath)return;
  $('#file-content').textContent=all.join('\n');
}
async function killProc(pid,pname){
  const looksSelf=(pid===procState.selfPid&&procState.selfPid>0)||/^(remote|remote-assist-cli)/i.test(pname);
  if(looksSelf&&!confirm('PID '+pid+' 可能是当前协助会话的被控端进程，结束后连接会立即断开。确定要结束它吗？'))return;
  procToast('正在向 PID '+pid+' 发送结束命令…',false);
  let r;
  try{r=await api('/api/call',{tool:'process_kill',args:{pid}})}catch(err){r={ok:false,error:String(err)}}
  if(!r.ok&&/unknown_tool|not registered/i.test(r.error||'')){
    const argv=peerHostIsWindows(peerHost)?['taskkill','/PID',String(pid),'/F']:['kill','-KILL',String(pid)];
    try{r=await api('/api/call',{tool:'exec',args:{argv,timeout_ms:15000}})}catch(err){r={ok:false,error:String(err)}}
    if(r.ok){const d=parseMCP(r.result);
      r={ok:true,result:JSON.stringify({ok:Number(d.exit_code||0)===0,message:d.exit_code===0?'':decodeToolText(d.stderr)})};
    }
  }
  if(!r.ok){procToast('结束进程 '+pid+' 失败：'+(r.error||'请求失败'),true);return}
  const d=parseMCP(r.result);
  if(d.ok){
    procToast('已向进程 '+pid+' 发送结束命令'+(d.message?'：'+d.message:''),false);
    // 采样常态要跑几秒；这期间 loadProc 会因 loading 直接 return，杀掉的进程看起来还在。
    // 记下「待刷新」，本轮采样收尾后再补一次。
    if(procState.loading)procState.refreshAfterLoad=true;
    else loadProc(false);
  }
  else procToast('结束进程 '+pid+' 失败：'+(d.message||'被拒绝或权限不足'),true);
}
$('#procHead').addEventListener('click',e=>{
  const th=e.target.closest('.p-th');
  if(!th)return;
  const k=th.dataset.k;
  if(!k)return;
  if(procState.sortKey===k)procState.sortDir=-procState.sortDir;
  else{procState.sortKey=k;procState.sortDir=(k==='pid'||k==='cpu'||k==='mem'||k==='gpu')?-1:1}
  procState.page=1;renderProc();
});
let procQT=0;
$('#procQ').addEventListener('input',()=>{clearTimeout(procQT);procQT=setTimeout(()=>{procState.q=$('#procQ').value;procState.page=1;renderProc()},150)});
$('#procSize').value=String(procState.size);
$('#procSize').addEventListener('change',()=>{
  procState.size=parseInt($('#procSize').value,10)||20;procState.page=1;
  try{localStorage.setItem('ra-proc-size',String(procState.size))}catch(e){}
  renderProc();
});
$('#procPrev').onclick=()=>{if(procState.page>1){procState.page--;renderProc()}};
$('#procNext').onclick=()=>{procState.page++;renderProc()};

// ========== 文件 ==========
// read_file 单次默认只给 64 KiB 并用 bytes_len/eof 描述本次实际返回的内容，
// 所以这里必须按协议 offset += bytes_len 续读到 eof，否则大文件只能看到开头一截。
// 文件可能很大，一次性全拉会卡浏览器，所以分块“加载更多”：先给第一块，底部按钮
// 按需续读到 eof。编辑只在完整加载(eof)后开放——否则保存会用不完整内容覆盖、截断
// 远端文件。read_file 的 bytes_len/eof 描述本次实际返回的内容，据此 offset 续读。
const FILE_CHUNK=512*1024; // 每次加载的块大小（read_file 单次上限 1 MiB）
// loadMoreFile 读下一段。返回 true=本段成功，false=失败/已到底。
// 返回值不是可有可无：调用方「加载全部」要靠它决定是否继续，失败时若只看 t.eof
// （失败路径不会置位）就会变成永不退出的紧密循环——断开连接后每次请求立刻失败，
// 循环便退化成对后端的请求洪水，页面还没法停。
async function loadMoreFile(t){
  if(t.loadingMore||t.eof)return false;
  t.loadingMore=true;
  try{
    const r=await api('/api/call',{tool:'read_file',args:{path:t.path,offset:t.offset,length:FILE_CHUNK,as_text:!!t.asText}});
    if(!r.ok){$('#file-content').innerHTML='<span class="err">'+esc(r.error)+'</span>';return false}
    const d=parseMCP(r.result);
    if(d.binary){t.binary=true;t.eof=true;renderFileTab(t);return true}
    if(d.bytes_b64!==undefined){
      if(!t.decoder)t.decoder=makeFileDecoder();
      t.content+=t.decoder(b64bytes(d.bytes_b64),!!d.eof);
    }else t.content+=(d.text||'');
    const n=d.bytes_len!==undefined?d.bytes_len:new TextEncoder().encode(d.text||'').length;
    t.offset+=n;
    if(d.eof||n===0)t.eof=true;
    renderFileTab(t);
    return true;
  }finally{t.loadingMore=false}
}
async function showFile(path,entry){
  const id='file:'+path;
  openTab(id,path.split(/[\\/]/).pop()||path,'file-box',async t=>{
    currentFilePath=path;
    if(t.loaded){t.image?renderImagePreview(t):renderFileTab(t);return} // 切回已打开的文件：用缓存，不重读、不丢未保存的编辑
    t.loaded=true;t.path=path;t.image=isPreviewableImage(path);t.offset=0;t.content='';t.eof=false;t.binary=false;t.asText=false;t.decoder=null;t.editing=false;
    $('#fpath').textContent=path;
    resetFileView();
    if(t.image){renderImagePreview(t);return}
    $('#file-content').textContent='读取中...';
    await loadMoreFile(t);
  });
}
function isPreviewableImage(path){return /\.(png|jpe?g|gif|webp|bmp)$/i.test(String(path))}
function imageFitScale(t){
  const c=t.imageContainer,img=t.imageElement;if(!c||!img||!img.naturalWidth)return 1;
  return Math.min(1,Math.max(.05,Math.min((c.clientWidth-24)/img.naturalWidth,(c.clientHeight-24)/img.naturalHeight)));
}
function applyImageScale(t,next,anchor){
  const c=t.imageContainer,stage=t.imageStage,img=t.imageElement;if(!c||!stage||!img||!img.naturalWidth)return;
  const oldScale=t.imageScale||1,viewX=anchor?anchor.clientX-c.getBoundingClientRect().left:c.clientWidth/2,viewY=anchor?anchor.clientY-c.getBoundingClientRect().top:c.clientHeight/2;
  const oldW=img.naturalWidth*oldScale,oldH=img.naturalHeight*oldScale,oldStageW=Math.max(c.clientWidth,oldW+24),oldStageH=Math.max(c.clientHeight,oldH+24);
  const imageX=(c.scrollLeft+viewX-(oldStageW-oldW)/2)/oldScale,imageY=(c.scrollTop+viewY-(oldStageH-oldH)/2)/oldScale;
  const scale=Math.max(.05,Math.min(8,next)),width=img.naturalWidth*scale,height=img.naturalHeight*scale,stageW=Math.max(c.clientWidth,width+24),stageH=Math.max(c.clientHeight,height+24);
  t.imageScale=scale;stage.style.width=stageW+'px';stage.style.height=stageH+'px';img.style.width=width+'px';img.style.height=height+'px';img.style.left=(stageW-width)/2+'px';img.style.top=(stageH-height)/2+'px';
  c.scrollLeft=(stageW-width)/2+imageX*scale-viewX;c.scrollTop=(stageH-height)/2+imageY*scale-viewY;
  if(activeTab===t.id)$('#finfo').textContent='图片 '+img.naturalWidth+' x '+img.naturalHeight+' · '+Math.round(scale*100)+'%';
}
function downloadPreview(path,objectURL){
  const a=document.createElement('a');a.href=objectURL||withToken('/api/preview?download=1&path='+encodeURIComponent(path));a.download=path.split(/[\\/]/).pop()||'image';document.body.appendChild(a);a.click();a.remove();
}
async function renderImagePreview(t){
  resetFileView();
  $('#fpath').textContent=t.path;$('#finfo').textContent='图片';
  const c=$('#file-content');c.innerHTML='';c.classList.add('image-preview');
  const stage=document.createElement('div');stage.className='image-stage';c.appendChild(stage);
  const img=document.createElement('img');img.alt=t.path.split(/[\\/]/).pop()||'图片预览';
  t.imageContainer=c;t.imageStage=stage;t.imageElement=img;
  for(const id of ['fZoomOut','fZoomFit','fZoomIn','fDownload'])$('#'+id).style.display='inline-flex';
  $('#fDownload').disabled=true;
  $('#fZoomOut').onclick=()=>applyImageScale(t,(t.imageScale||1)/1.2);
  $('#fZoomIn').onclick=()=>applyImageScale(t,(t.imageScale||1)*1.2);
  $('#fZoomFit').onclick=()=>applyImageScale(t,imageFitScale(t));
  $('#fDownload').onclick=()=>downloadPreview(t.path,t.imageObjectURL);
  c.onwheel=e=>{if(!img.naturalWidth)return;e.preventDefault();applyImageScale(t,(t.imageScale||1)*(e.deltaY<0?1.15:1/1.15),e)};
  img.onload=()=>{if(!img.naturalWidth||activeTab!==t.id)return;if(!t.imageScale)t.imageScale=imageFitScale(t);applyImageScale(t,t.imageScale)};
  img.onerror=()=>{
    if(activeTab!==t.id)return;
    c.classList.remove('image-preview');c.textContent='图片预览失败。';
    const b=document.createElement('button');b.className='sm';b.textContent='另存为';b.onclick=()=>downloadPreview(t.path,t.imageObjectURL);c.appendChild(b);
  };
  stage.appendChild(img);
  if(t.imageRequest)t.imageRequest.abort();const request=new AbortController();t.imageRequest=request;
  try{
    const response=await fetch(withToken('/api/preview?path='+encodeURIComponent(t.path)),{signal:request.signal});
    if(!response.ok)throw new Error((await response.text())||('HTTP '+response.status));
    const blob=await response.blob();if(request.signal.aborted)return;
    if(t.imageObjectURL)URL.revokeObjectURL(t.imageObjectURL);t.imageObjectURL=URL.createObjectURL(blob);img.src=t.imageObjectURL;$('#fDownload').disabled=false;
  }catch(e){if(request.signal.aborted)return;img.onerror();if(activeTab===t.id)c.insertAdjacentHTML('afterbegin','<span class="err">'+esc(String(e))+'</span>')}
}
function resetFileView(){
  $('#file-content').style.display='';$('#file-content').classList.remove('image-preview');$('#file-content').onwheel=null;$('#file-editor').style.display='none';
  for(const id of ['fZoomOut','fZoomFit','fZoomIn','fDownload'])$('#'+id).style.display='none';
  $('#fEdit').style.display='none';$('#fSave').style.display='none';$('#fCancel').style.display='none';
}
function updateFileInfo(t){
  $('#finfo').textContent=t.binary?'二进制':((t.asText?'文本试读 ': '')+formatSize(t.offset)+(t.eof?'':' / 未完'));
}
function renderFileTab(t){
  resetFileView();
  updateFileInfo(t);
  if(t.binary){
    const c=$('#file-content');c.innerHTML='<span class="meta">二进制文件，不支持在线查看/编辑。右键树节点可下载到本地。</span> ';
    const b=document.createElement('button');b.className='sm';b.textContent='按文本查看';b.onclick=()=>viewFileAsText(t);c.appendChild(b);return;
  }
  if(t.editing){startEdit(t);return}
  const c=$('#file-content');
  c.textContent=t.content;
  if(!t.eof){
    // 底部“加载更多”条，类似 GitHub review 的折叠展开：按需续读，不一次拉爆
    const bar=document.createElement('div');
    bar.style.cssText='padding:8px 0;margin-top:6px;border-top:1px dashed var(--line-hi);display:flex;gap:8px;align-items:center';
    const info=document.createElement('span');info.className='meta';info.textContent='已加载 '+formatSize(t.offset)+'，还有更多';bar.appendChild(info);
    const more=document.createElement('button');more.className='sm';more.textContent='加载下一段';
    more.onclick=()=>{more.disabled=true;more.textContent='加载中...';loadMoreFile(t)};bar.appendChild(more);
    const all=document.createElement('button');all.className='sm';all.textContent='加载全部';
    // 靠 loadMoreFile 的返回值退出，不能只看 t.eof：读失败时 eof 不会置位，
    // 只看 eof 会变成不停重试的请求洪水（断开连接时必现）。
    all.onclick=async()=>{all.disabled=true;more.disabled=true;while(!t.eof){if(!await loadMoreFile(t))break}};bar.appendChild(all);
    c.appendChild(bar);
  }else if(!t.asText){
    $('#fEdit').style.display='inline-block';$('#fEdit').onclick=()=>{t.editing=true;startEdit(t)};
  }
}
async function viewFileAsText(t){
  if(t.loadingMore)return;
  t.asText=true;t.binary=false;t.offset=0;t.content='';t.eof=false;t.decoder=makeFileDecoder();
  $('#file-content').textContent='按文本读取中...';
  await loadMoreFile(t);
}
function startEdit(t){
  $('#file-content').style.display='none';$('#file-editor').style.display='flex';
  $('#fEditor').value=t.draft!==undefined?t.draft:t.content;
  $('#fEditor').oninput=()=>{t.draft=$('#fEditor').value};
  $('#fEdit').style.display='none';$('#fSave').style.display='inline-block';$('#fCancel').style.display='inline-block';
  $('#fEditor').focus();
}
$('#fCancel').onclick=()=>{const t=tabs.find(x=>x.id===activeTab);if(!t)return;t.editing=false;t.draft=undefined;renderFileTab(t)};
$('#fSave').onclick=async()=>{
  const t=tabs.find(x=>x.id===activeTab);if(!t)return;
  const content=$('#fEditor').value;
  const r=await api('/api/call',{tool:'write_file',args:{path:currentFilePath,content:b64FromText(content),create:true}});
  if(r.ok){t.content=content;t.draft=undefined;termLog('<span class="ok">已保存: '+esc(currentFilePath)+'</span>')}
  else termLog('<span class="err">保存失败: '+esc(r.error)+'</span>');
};

// ========== 目录树 + 右键菜单 ==========
const treeCache={};
let driveLoadGeneration=0;
// joinRemote 按**远端**的分隔符拼路径。不能写死反斜杠：Linux 上 '\' 是合法文件名字符，
// 远端不会报错也不会纠正——/etc + '\' + hosts 得到 "/etc\hosts"（一个不存在的文件），
// 上传更阴，/tmp + '\' + a.txt 会在根目录建出一个名为 "tmp\a.txt" 的文件，静默传错地方。
function joinRemote(dir,name){
  const base=dir.replace(/[\\\/]$/,'');
  const isWin=remoteOS?remoteOS==='windows':peerHostIsWindows(peerHost);
  return base+(isWin?'\\':'/')+name;
}
async function fetchDirResult(path){
  const k=path.replace(/[\\\/]$/,'')||path;if(Object.prototype.hasOwnProperty.call(treeCache,k))return{ok:true,entries:treeCache[k]};
  const r=await api('/api/call',{tool:'list_dir',args:{path,max_entries:200}});if(!r.ok)return{ok:false,entries:[],error:r.error||'list_dir failed'};
  try{const d=parseMCP(r.result);if(d&&Array.isArray(d.entries)){treeCache[k]=d.entries;return{ok:true,entries:d.entries}}}catch{}
  return{ok:false,entries:[],error:'invalid list_dir response'};
}
async function fetchDir(path){return(await fetchDirResult(path)).entries}
function unixStartPathFromProbe(stdout){
  const lines=String(stdout||'').replace(/\r/g,'').split('\n'),cwd=lines[0]&&lines[0][0]==='/'?lines[0]:'/';
  if(lines[1])try{
    const raw=Uint8Array.from(atob(lines[1].trim()),c=>c.charCodeAt(0));
    const argv=new TextDecoder('utf-8').decode(raw).replace(/\0+$/,'').split('\0');let root='';
    for(let i=1;i<argv.length;i++){const a=argv[i];if(a==='--root'&&i+1<argv.length)root=argv[++i];else if(a.startsWith('--root='))root=a.slice(7)}
    if(root)return root[0]==='/'?root:cwd.replace(/\/$/,'')+'/'+root;
  }catch{}
  return '/';
}
async function probeUnixStartPath(){
  const script="pwd; if command -v base64 >/dev/null 2>&1 && [ -r \"/proc/$PPID/cmdline\" ]; then base64 \"/proc/$PPID/cmdline\" | tr -d '\\n'; fi; printf '\\n'";
  const r=await api('/api/call',{tool:'exec',args:{argv:['sh','-c',script],timeout_ms:8000}});
  if(!r.ok)return'/';const d=parseMCP(r.result);return unixStartPathFromProbe(d.stdout||'');
}
function formatDriveBytes(n){
  if(typeof n!=='number'||!isFinite(n)||n<0)return '';
  const KB=1024,MB=KB*1024,GB=MB*1024,TB=GB*1024;
  const fmt=(v,u)=>v>=100?Math.round(v)+u:(v>=10?v.toFixed(1)+u:v.toFixed(v>=1?1:2)+u);
  if(n>=TB)return fmt(n/TB,'TB');
  if(n>=GB)return fmt(n/GB,'GB');
  if(n>=MB)return fmt(n/MB,'MB');
  if(n>=KB)return Math.round(n/KB)+'KB';
  return Math.round(n)+'B';
}
function parseWinDrives(stdout){
  const raw=String(stdout||'').trim();
  if(!raw)return[];
  const normLabel=s=>String(s||'').replace(/[\s\u00a0\u2000-\u200b\u3000]+/g,' ').trim();
  const out=[],seen=new Set();
  const pushOne=(n,l,f,t)=>{
    const letter=String(n||'').trim().replace(/[:\\\/]+$/,'').toUpperCase();
    if(!/^[A-Z]$/.test(letter)||seen.has(letter))return;
    seen.add(letter);
    const fn=Number(f),tn=Number(t);
    out.push({letter,label:normLabel(l),free:isFinite(fn)&&fn>=0?fn:-1,total:isFinite(tn)&&tn>0?tn:-1});
  };
  const jIdx=raw.search(/[\[{]/);
  if(jIdx>=0){
    try{
      const parsed=JSON.parse(raw.slice(jIdx));
      const arr=Array.isArray(parsed)?parsed:[parsed];
      for(const item of arr){if(item&&typeof item==='object')pushOne(item.n,item.l,item.f,item.t)}
      if(out.length)return out;
    }catch{}
  }
  for(const line of raw.split(/\r?\n/)){
    const s=line.trim();
    if(/^[A-Z]$/i.test(s))pushOne(s,'',-1,-1);
  }
  return out;
}
async function loadDrives(){
  if(!connected)return;const generation=++driveLoadGeneration,tree=$('#tree');tree.innerHTML='<div class="tloading">加载中...</div>';
  if(peerWebShare){
    remoteOS='unix';
    const result=await fetchDirResult('/');
    if(generation!==driveLoadGeneration)return;
    tree.innerHTML='';
    if(!result.ok){
      const msg=result.error&&/尚未授权/.test(result.error)?'对端尚未授权共享目录（授权后回车刷新）':('目录不可访问：'+esc(dropFromErr(result.error)||result.error||''));
      tree.innerHTML='<div class="tloading">'+msg+'</div>';
      $('#treePath').value='/';
      return;
    }
    $('#treePath').value='/';addDirNode(tree,'/',true,true);
    return;
  }
  const psScript="[Console]::OutputEncoding=New-Object Text.UTF8Encoding($false);[IO.DriveInfo]::GetDrives()|%{ $n=$_.Name.TrimEnd('\\:');if($n -match '^[A-Za-z]$'){ $l='';$f=-1;$t=-1;if($_.IsReady){try{$l=$_.VolumeLabel;$f=$_.AvailableFreeSpace;$t=$_.TotalSize}catch{}} [PSCustomObject]@{n=$n;l=$l;f=$f;t=$t} } }|ConvertTo-Json -Compress";
  const r=await api('/api/call',{tool:'exec',args:{argv:['powershell','-NoProfile','-NonInteractive','-Command',psScript]}});
  if(generation!==driveLoadGeneration)return;tree.innerHTML='';
  if(r.ok){const d=parseMCP(r.result);const drives=parseWinDrives(d.stdout||'');
    if(drives.length>0){remoteOS='windows';for(const drv of drives)addDirNode(tree,drv.letter+':\\',true,false,drv);return}}
  remoteOS='unix';
  const preferred=await probeUnixStartPath(),candidates=[preferred,'/','.'].filter((p,i,a)=>p&&a.indexOf(p)===i);
  let startPath='',lastError='';
  for(const candidate of candidates){const result=await fetchDirResult(candidate);if(result.ok){startPath=candidate;break}lastError=result.error||lastError}
  if(generation!==driveLoadGeneration)return;tree.innerHTML='';
  if(!startPath){tree.innerHTML='<div class="tloading">默认目录不可访问'+(lastError?'：'+esc(dropFromErr(lastError)||lastError):'')+'</div>';return}
  $('#treePath').value=startPath;addDirNode(tree,startPath,true,true);
}
function addDirNode(parent,path,isRoot,isExpanded,driveInfo){
  const name=path.replace(/[\\\/]$/,'');
  const nd=document.createElement('div');nd.className=driveInfo?'tdir tdrv':'tdir';nd.dataset.path=path;nd.dataset.kind='dir';
  const arrow=document.createElement('span');arrow.className='arr closed';
  if(driveInfo){
    const top=document.createElement('div');top.className='drv-top';
    top.appendChild(arrow);top.appendChild(mkIco('drv'));
    const title=(driveInfo.label||'本地磁盘')+' ('+driveInfo.letter+':)';
    const nm=document.createElement('span');nm.className='drv-name';nm.textContent=title;top.appendChild(nm);
    nd.appendChild(top);
    if(driveInfo.total>0&&driveInfo.free>=0){
      const freeT=formatDriveBytes(driveInfo.free),totT=formatDriveBytes(driveInfo.total);
      const usedPct=Math.max(0,Math.min(100,Math.round(((driveInfo.total-driveInfo.free)/driveInfo.total)*100)));
      const meta=document.createElement('div');meta.className='drv-meta';
      const bar=document.createElement('span');bar.className='drv-bar';
      const fill=document.createElement('span');fill.className='drv-fill'+(usedPct>=90?' full':'');fill.style.width=usedPct+'%';
      bar.appendChild(fill);
      const sp=document.createElement('span');sp.className='drv-sp';sp.textContent=freeT+'/'+totT;
      meta.appendChild(bar);meta.appendChild(sp);
      nd.appendChild(meta);
      nd.title=title+' — 可用 '+freeT+' / 共 '+totT+'（已用 '+usedPct+'%）';
    }else{
      nd.title=title;
    }
  }else{
    nd.appendChild(arrow);
    const label=name.split(/[\\/]/).pop()||path;nd.appendChild(mkIco(isRoot?'drv':'dir'));nd.appendChild(document.createTextNode(label));
  }
  parent.appendChild(nd);
  const ch=document.createElement('div');ch.className='tchildren';ch.style.display='none';parent.appendChild(ch);
  let loaded=false;
  const toggle=async()=>{
    if(ch.style.display==='none'){
      if(!loaded){ch.innerHTML='<div class="tloading">加载...</div>';ch.style.display='';arrow.className='arr open';const entries=await fetchDir(path);ch.innerHTML='';entries.sort((a,b)=>(b.kind==='dir'?1:0)-(a.kind==='dir'?1:0));for(const e of entries){const full=joinRemote(path,e.name);if(e.kind==='dir')addDirNode(ch,full,false,false);else addFileNode(ch,full,e)}loaded=true}
      else{ch.style.display='';arrow.className='arr open'}
    }else{ch.style.display='none';arrow.className='arr closed'}
  };
  nd.onclick=async(ev)=>{ev.stopPropagation();await toggle()};
  nd.oncontextmenu=ev=>{ev.preventDefault();showCtxMenu(ev,path,'dir')};
  if(isExpanded)void toggle();
}
function addFileNode(parent,path,entry){
  const nd=document.createElement('div');nd.className='tfile';nd.dataset.path=path;nd.dataset.kind='file';
  nd.innerHTML='<span class="ico fil">'+ICO.fil+'</span>'+esc(entry.name)+'<span class="sz">'+formatSize(entry.size)+'</span>';
  nd.onclick=ev=>{ev.stopPropagation();showFile(path,entry)};
  nd.oncontextmenu=ev=>{ev.preventDefault();showCtxMenu(ev,path,'file')};
  parent.appendChild(nd);
}
$('#treePath').addEventListener('keydown',e=>{if(e.key==='Enter'){e.preventDefault();const p=$('#treePath').value.trim();if(p){$('#tree').innerHTML='';addDirNode($('#tree'),p,true,false)}}});

// 右键菜单：用闭包传路径，不拼 onclick 字符串。路径一旦进了 JS 字符串字面量，
// Windows 里极常见的 C:\temp / C:\node 就会被解释成 <TAB>emp / <换行>ode；而且
// esc() 产生的 &#39; 在 HTML 属性里会被解码回单引号，反而能闭合字符串。
const ctx=$('#ctxmenu');
function showCtxMenuAt(ev,items){
  ctx.innerHTML='';
  for(const [label,fn] of items){
    const d=document.createElement('div');d.className='ci'+(/结束|删除|终止/.test(label)?' danger':'');d.textContent=label;
    d.onclick=e=>{e.stopPropagation();ctx.style.display='none';fn()};
    ctx.appendChild(d);
  }
  ctx.style.display='block';
  ctx.style.left='0px';ctx.style.top='0px';
  const box=ctx.getBoundingClientRect();
  ctx.style.left=Math.max(0,Math.min(ev.clientX,window.innerWidth-box.width-4))+'px';
  ctx.style.top=Math.max(0,Math.min(ev.clientY,window.innerHeight-box.height-4))+'px';
}
function showCtxMenu(ev,path,kind){
  const items=kind==='file'
    ?[['📖 读取',()=>showFile(path,null)],['⬇ 下载到本地',()=>ctxDownload(path)],['📜 Tail 日志',()=>ctxTail(path)]]
    :[['📂 列出内容',()=>ctxListDir(path)],['🔎 在当前目录搜索',()=>openSearch(path)],['⬆ 上传到此目录',()=>ctxUpload(path)]];
  showCtxMenuAt(ev,items);
}
document.addEventListener('click',()=>ctx.style.display='none');

async function ctxTail(p){
  openTerm();
  termLog('<span class="cmd">tail '+esc(p)+'</span>');
  const r=await api('/api/call',{tool:'tail_log',args:{path:p,lines:100}});
  if(!r.ok){termLog('<span class="err">'+esc(r.error)+'</span>');return}
  const d=parseMCP(r.result);
  termLog(esc(d.lines||''));
  if(d.lines_truncated)termLog('<span class="meta">(内容过长，已保留最新部分；可减少 lines)</span>');
}
async function ctxListDir(p){
  openTab('dir:'+p,(p.split(/[\\/]/).filter(Boolean).pop()||p)+'/','file-box',async()=>{
    currentFilePath='';
    $('#fpath').textContent=p;$('#finfo').textContent='';
    resetFileView();
    $('#file-content').textContent='加载中...';
    const r=await api('/api/call',{tool:'list_dir',args:{path:p}});
    if(!r.ok){$('#file-content').innerHTML='<span class="err">'+esc(r.error)+'</span>';return}
    const d=parseMCP(r.result);
    if(!Array.isArray(d.entries)){$('#file-content').textContent=JSON.stringify(d,null,2);return}
    let h='<span class="meta">'+d.entries.length+' 条'+(d.truncated?'（已截断，共 '+esc(d.total)+' 条，可调 max_entries）':'')+'</span>\n';
    for(const e of d.entries)h+=(e.kind==='dir'?'📁':'📄')+' '+esc(e.name)+(e.kind==='dir'?'':' <span class="meta">'+formatSize(e.size)+'</span>')+'\n';
    $('#file-content').innerHTML=h;
  });
}
function ctxUpload(p){
  const input=document.createElement('input');input.type='file';
  input.onchange=async()=>{
    const file=input.files[0];if(!file)return;
    const remotePath=joinRemote(p,file.name);
    termLog('<span class="meta">上传中: '+esc(file.name)+' ('+formatSize(file.size)+')</span>');
    procToast('上传中: '+file.name+' (0%)',false);
    // 按块切片读取而不是一次性 file.arrayBuffer()，避免大文件占满内存，并控制在合理分块大小避免堵死通道。
    const CH=256*1024;
    let ok=true,errMsg='';
    desk.uploading=(desk.uploading||0)+1;
    try{
      let full=null,size=typeof file.size==='number'?file.size:-1;
      if(size<0){full=new Uint8Array(await file.arrayBuffer());size=full.length}
      if(!connected){ok=false;errMsg='连接已断开'}
      else if(size<=CH){
        const chunk=full||await readFileSlice(file,0,size);
        const r=await api('/api/call',{tool:'write_file',args:{path:remotePath,content:b64FromBytes(chunk),create:true}});
        if(!r.ok){ok=false;errMsg=r.error||'上传失败'}
      }else{
        for(let off=0;off<size;off+=CH){
          if(!connected){ok=false;errMsg='连接已断开';break}
          const end=Math.min(size,off+CH);
          const chunk=full?full.subarray(off,end):await readFileSlice(file,off,end);
          const args={path:remotePath,content:b64FromBytes(chunk)};
          // 同时携带 at 与 append：新版 share 走 WriteAt（幂等），旧版 share 忽略未知 at 后走 O_APPEND，避免重复截断。
          if(off===0)args.create=true;else{args.at=off;args.append=true}
          const r=await api('/api/call',{tool:'write_file',args});
          if(!r.ok){ok=false;errMsg=r.error||'上传失败';break}
          const pct=Math.min(100,Math.round((end/Math.max(1,size))*100));
          procToast('上传中: '+file.name+' ('+pct+'%)',false);
        }
      }
    }catch(e){ok=false;errMsg='读取本地文件失败: '+String((e&&e.message)||e)}
    finally{desk.uploading=Math.max(0,(desk.uploading||1)-1)}
    if(ok){procToast('上传完成: '+file.name,false);termLog('<span class="ok">上传完成: '+esc(remotePath)+'</span>');delete treeCache[p.replace(/[\\\/]$/,'')]}
    else{procToast('上传失败: '+errMsg,true);termLog('<span class="err">上传失败: '+esc(errMsg)+'</span>')}
  };
  input.click();
}
// 下载走后端 /api/download：read_file 经 humanize 后只剩文本，拿不到二进制原始字节，
// 而后端可以用 download_file（走裸 bridge）拿到完整字节再流给浏览器。
function ctxDownload(p){
  const a=document.createElement('a');
  a.href=withToken('/api/download?path='+encodeURIComponent(p)); // <a> 设不了自定义头，走 query
  a.download=p.split(/[\\/]/).pop()||'download';
  document.body.appendChild(a);a.click();a.remove();
  termLog('<span class="meta">已开始下载: '+esc(p)+'</span>');
}

// ========== parseMCP ==========
function parseMCP(res){if(!res)return{};let d=typeof res==='string'?JSON.parse(res):res;if(d&&d.content&&Array.isArray(d.content)&&d.content[0]&&d.content[0].text!==undefined){try{d=JSON.parse(d.content[0].text)}catch{}}return d||{}}

// ========== 远程桌面 ==========
// 画面：循环调用 screen_capture（请求-应答，串行，不堆积）；操控：鼠标/键盘事件排队，
// 合并连续 move 后串行调用 input，保证事件顺序。坐标一律按 0..1 归一化回传，由对端映射到真实像素。
const desk={running:false,loopId:0,queue:[],sending:false,uploading:0,pressed:new Set(),downBtns:new Set(),lastPos:null,pausedByHidden:false,frames:0,drawn:0,lastInput:0,t0:0,bytes:0,disp:1,toastTimer:0,hasFrame:false,
  flushRetryTimer:0,flushRetries:0,lastReleaseEvs:null,lastReleaseAt:0,
  sessStart:0,lastSeq:0,seqGap:0,seqGot:0,procMs:0,bps:0,fps:'',res:'',encId:0,capId:0,mode:'',dec:{h265:'',h264:''},rtt:0,h265Codec:'',h264Codec:'',
  cursor:null,curSeq:-1,cursorSw:0,cursorSh:0,cursorOff:null,cursorShape:null,cursorOffReady:false};
function openDesk(){openTab('desk','远程桌面','desk-box',()=>{deskStart()},false);if(typeof deskKeysRender==='function')deskKeysRender()}
$('#btnDesk').onclick=()=>openDesk();
// 刷新/重连：有画面时保留最后一帧，只在胶囊提示「恢复中」；首帧到达后回到 live。
// 必须先中止旧 desk.ac，否则阻塞在 reader.read() 的旧流不会立刻退出，会与新流并行泄漏解码器与连接。
$('#deskGo').onclick=()=>{if(desk.ac){desk.ac.abort();desk.ac=null}desk.loopId++;desk.running=false;deskStart()};
$('#deskRetry').onclick=()=>$('#deskGo').click();
// 文字提示：现在位于画面中央覆盖层，出错时 class=err
function deskMsg(s,isErr){const m=$('#deskMsg');m.textContent=s||'';m.className=isErr?'err':''}
// 界面状态：idle 未连接 / loading 等首帧 / resume 保留末帧重连中 / live 有画面 / error 出错。同步画面区、状态胶囊与覆盖层文案
const DESK_PILL={idle:'未连接',loading:'连接中…',resume:'恢复中…',live:'已连接',error:'出错'};
function deskState(st,msg){
  $('#desk-view').dataset.s=st;
  if(st==='live'&&!desk.sessStart)desk.sessStart=Date.now();
  const sig=$('#deskSig');
  if(sig){
    sig.dataset.state=st;
    sig.title=msg||'连接状态与信号详情';
    if(st==='idle')sig.dataset.s='idle';
    else if(st==='error')sig.dataset.s='bad';
    else if(st==='live')sig.dataset.s=(desk.rtt>=200?'bad':(desk.rtt>=80?'warn':'ok'));
  }
  $('#deskPillTxt').textContent=DESK_PILL[st]||st;
  if(st!=='live')$('#deskStat').textContent='';
  deskKeysSync();
  deskMsg(st==='live'?'':msg,st==='error');
}
// 有画面时的非致命错误（如输入下发失败）：用顶部短暂提示，不遮挡画面
function deskToast(s,ms){
  const t=$('#deskToast');t.textContent=s;t.style.display='block';
  clearTimeout(desk.toastTimer);desk.toastTimer=setTimeout(()=>{t.style.display='none'},ms||4000);
}
// deskInputUnknown：这次输入的结果未知（后端等不到远端回应），不代表被拒。
// 鼠标/按键请求已经发出去了，远端可能已经照做；此时既不该弹错误，也不该丢掉
// 排队里还没发的按键（否则正在输入的字母会被吞掉）。
// 只有超时算「结果未知」；连接级失败（没连、隧道断、MCP 子进程退出）必须明确
// 提示用户，否则会出现「键鼠毫无反应、界面一声不吭」。
function deskInputUnknown(s){
  s=String(s||'');
  if(/not_connected|tunnel_lost|mcp process exited|context canceled/.test(s))return false;
  // 连本机 GUI 后端都没通（fetch 抛错、请求超时中止）：这批请求是否送达无从判断，
  // 当作结果未知处理——不刷错误、不丢后续按键。
  if(/Failed to fetch|NetworkError|network error|load failed|AbortError|aborted/.test(s))return true;
  return /deadline_exceeded|context deadline exceeded/.test(s);
}
function deskErrText(e){
  const s=String(e||'');
  if(s.indexOf('desktop_readonly')>=0||s.indexOf('a11y_disabled')>=0)return '对端未开启操控权限（如手机未开启无障碍或关闭了触控开关），当前仅支持看屏；开启后请重新连接';
  if(s.indexOf('desktop_disabled')>=0)return peerWebShare?'对端尚未开启屏幕共享：请让对端在浏览器共享页点击「共享屏幕 / 窗口」或「共享摄像头」':'对端未启用远程桌面：请让对端用 share --enable-desktop 重新启动';
  if(s.indexOf('desktop_unsupported')>=0)return peerWebShare?'当前为浏览器共享模式：仅支持查看屏幕，不支持远程键鼠操控':'对端系统暂不支持远程桌面';
  if(s.indexOf('window_unsupported')>=0)return '对端系统暂不支持窗口枚举/聚焦（仅 Windows 与 Linux X11 支持）';
  if(s.indexOf('unknown_tool')>=0)return '对端版本过旧，没有远程桌面功能';
  if(s.indexOf('sas_unsupported')>=0)return '对端不是 Windows，无法发送 Ctrl+Alt+Del';
  if(/not_connected|tunnel_lost|mcp process exited|context canceled/.test(s))return '连接已断开，请重新连接后再操作';
  if(deskInputUnknown(s))return '远端响应较慢，操作可能已送达，画面恢复后请确认';
  const dr=dropFromErr(s);if(dr)return dr;
  return s;
}
function deskB64ToBytes(b64){const bin=atob(b64);const u=new Uint8Array(bin.length);for(let i=0;i<bin.length;i++)u[i]=bin.charCodeAt(i);return u}
// deskJpegSize 从 JPEG 的 SOF 段读出真实像素尺寸，读不出返回 null。解码前就检查，
// 防止对端在 width/height 里报小尺寸、实际塞一张巨图让 createImageBitmap 吃光内存。
function deskJpegSize(u){
  if(!u||u.length<4||u[0]!==0xFF||u[1]!==0xD8)return null;
  let i=2;
  while(i+8<u.length){
    if(u[i]!==0xFF)return null;
    const m=u[i+1];
    if(m===0xFF){i++;continue}
    if(m===0x01||(m>=0xD0&&m<=0xD7)){i+=2;continue}
    const len=(u[i+2]<<8)|u[i+3];
    if(len<2)return null;
    if(m>=0xC0&&m<=0xCF&&m!==0xC4&&m!==0xC8&&m!==0xCC)return{h:(u[i+5]<<8)|u[i+6],w:(u[i+7]<<8)|u[i+8]};
    i+=2+len;
  }
  return null;
}
// deskFrameOK 帧的真实尺寸是否可以安全解码。
function deskFrameOK(sz){return !!sz&&sz.w>0&&sz.h>0&&sz.w<=DESK_MAX_DIM&&sz.h<=DESK_MAX_DIM&&sz.w*sz.h<=DESK_MAX_PIXELS}
function deskSyncDisplays(n){
  n=deskInt(n,1,DESK_MAX_DISPLAYS,1);
  $('#deskDisp').classList.toggle('dk-hide',n<=1);
  const dl=$('#deskDispLbl');if(dl)dl.classList.toggle('dk-hide',n<=1);
  if(n===desk.disp)return;desk.disp=n;
  const sel=$('#deskDisp'),cur=sel.value;sel.innerHTML='';
  for(let i=0;i<n;i++){const o=document.createElement('option');o.value=i;o.textContent='显示器 '+(i+1)+(i===0?'（主）':'');sel.appendChild(o)}
  if(cur&&+cur<n)sel.value=cur;
}
// 被控端返回的数据不可信（被控端可能被篡改或本身恶意）：所有来自 screen_capture 的字段在使用前
// 一律强制转成有界整数，之后统计栏、布局、画布、显示器列表都只用净化后的值，
// 避免 innerHTML/CSS 注入脚本，以及用极大的 displays/宽高卡死页面。
// 单边上限挡不住面积：16384x16384 的画布要约 1GB 内存。面积按 8K（7680x4320）封顶，
// base64 数据按 16MiB 封顶（正常 1920 宽的帧远小于 1MiB）。
const DESK_MAX_DIM=16384,DESK_MAX_DISPLAYS=16,DESK_MAX_PIXELS=7680*4320,DESK_MAX_B64=16*1024*1024;
function deskInt(v,min,max,dflt){const n=typeof v==='number'?v:(typeof v==='string'&&/^[0-9]{1,9}$/.test(v)?+v:NaN);return Number.isFinite(n)?Math.min(max,Math.max(min,Math.floor(n))):dflt}
function deskSanitize(d){
  if(!d||typeof d!=='object')return d;
  const o=Object.assign({},d); // 不改原对象
  o.width=deskInt(d.width,1,DESK_MAX_DIM,0);o.height=deskInt(d.height,1,DESK_MAX_DIM,0);
  o.screen_width=deskInt(d.screen_width,1,DESK_MAX_DIM,0);o.screen_height=deskInt(d.screen_height,1,DESK_MAX_DIM,0);
  o.displays=deskInt(d.displays,1,DESK_MAX_DISPLAYS,1);
  o.seq=deskInt(d.seq,0,Number.MAX_SAFE_INTEGER,0);
  o.proc_ms=(d.proc_ms==null)?null:deskInt(d.proc_ms,0,3600000,-1);
  o.unchanged=d.unchanged===true;
  o.waited=d.waited===true;o.wait_ms=deskInt(d.wait_ms,0,10000,0);
  // 增量帧：只是整幅画面里的一块；坐标与整幅尺寸都必须在界内，否则拒绝
  o.delta=d.delta===true;o.x=deskInt(d.x,0,DESK_MAX_DIM,0);o.y=deskInt(d.y,0,DESK_MAX_DIM,0);
  o.canvas_w=deskInt(d.canvas_w,0,DESK_MAX_DIM,0);o.canvas_h=deskInt(d.canvas_h,0,DESK_MAX_DIM,0);
  o.data=typeof d.data==='string'?d.data:'';
  if(o.delta&&(o.canvas_w<1||o.canvas_h<1||o.x+o.width>o.canvas_w||o.y+o.height>o.canvas_h)){o.delta=false;o.data='';o.bad='对端返回的增量画面区域异常，已拒绝显示'}
  if(o.width*o.height>DESK_MAX_PIXELS){o.width=0;o.height=0;o.data='';o.bad='对端返回的画面尺寸异常，已拒绝显示'}
  if(o.data.length>DESK_MAX_B64){o.data='';o.bad='对端返回的画面数据过大，已拒绝显示'}
  return o;
}
// 取一帧：返回 {r,t0,t1,key}，由调用方按顺序 await，保证画面按序绘制。
// key 标识这次请求的显示器/宽度/画质，用于判断「上一帧能否作为 since 复用」。
function deskFetch(args,sig){const t0=performance.now();const key=args.display+'/'+args.max_width+'/'+args.quality;return api('/api/call',{tool:'screen_capture',args},sig).then(r=>({r,t0,t1:performance.now(),key}))}
// 自适应策略（帧率选“自动”时）：
//  - 上限 30 fps；请求是「请求-应答」，帧率受往返时延限制，所以按需保持 1~3 个请求在途（流水线）：
//    在途数 = 往返时延 / 被控端单帧处理耗时（取整，上限 3），刚好让被控端一直有活干又不堆积；旧被控端没有处理耗时字段时用 2；
//  - 用「网络时延」(往返 - 被控端处理耗时 proc_ms) 的指数滑动平均(ema)判断链路好坏：>400ms 降画质到“低”，
//    >900ms 再把宽度压到 800 并收成单请求；恢复到 <150ms 后再升回用户选择的档位（留迟滞，避免来回抖动）。
//    被控端处理慢（抓屏/编码耗时）不是网络问题，降画质帮不上，所以不计入；旧被控端没有 proc_ms 时按整段往返计；
//  - 画面无变化不重复传：请求带上一帧的 seq 作 since，被控端发现画面和参数都没变就只回 {unchanged:true}，
//    前端跳过解码与绘制；静止一阵后降低请求频率（有鼠标键盘操作立即恢复），每 30 秒强制取一次完整帧兜底。
const DESK_KEYFRAME_MS=30000;
// 长轮询：带 since 的请求让被控端在画面没变时最多等这么久，变了立即返回（省掉空轮询的往返与间隔，降延迟）
const DESK_WAIT_MS=800;
const DESK_DBG=/[?&]dbg=1(&|$)/.test(location.search);
// 二进制推流帧解析（36 字节固定大端帧头 + 裸编码 payload），所有尺寸/像素均做有界校验。
const DESK_BIN_HDR=36,DESK_CODEC_JPEG=1,DESK_CODEC_H264=2,DESK_CODEC_H265=3,DESK_FLAG_DELTA=1,DESK_FLAG_KEY=2,DESK_FLAG_UNCHANGED=4;
let deskRenderHud=null;
function deskParseBinaryFrame(u8){
  if(!u8||u8.byteLength<DESK_BIN_HDR)return{bad:'二进制帧头不完整'};
  if(u8[0]!==82||u8[1]!==65||u8[2]!==84||u8[3]!==70)return{bad:'二进制帧魔数无效'};
  if(u8[4]!==1)return{bad:'不支持的二进制帧版本: '+u8[4]};
  const dv=new DataView(u8.buffer,u8.byteOffset,u8.byteLength);
  const codec=u8[5],flags=u8[6];
  const displays=deskInt(u8[7],1,DESK_MAX_DISPLAYS,1);
  const canvas_w=deskInt(dv.getUint16(16,false),0,DESK_MAX_DIM,0);
  const canvas_h=deskInt(dv.getUint16(18,false),0,DESK_MAX_DIM,0);
  const x=deskInt(dv.getUint16(20,false),0,DESK_MAX_DIM,0);
  const y=deskInt(dv.getUint16(22,false),0,DESK_MAX_DIM,0);
  const w=deskInt(dv.getUint16(24,false),0,DESK_MAX_DIM,0);
  const h=deskInt(dv.getUint16(26,false),0,DESK_MAX_DIM,0);
  const screen_width=deskInt(dv.getUint16(28,false),0,DESK_MAX_DIM,0);
  const screen_height=deskInt(dv.getUint16(30,false),0,DESK_MAX_DIM,0);
  const proc_ms=dv.getUint16(32,false);
  const reserved=dv.getUint16(34,false);
  const seq=dv.getUint32(8,false)*4294967296+dv.getUint32(12,false);
  if(canvas_w*canvas_h>DESK_MAX_PIXELS||w*h>DESK_MAX_PIXELS)return{bad:'对端返回的画面像素数超过上限，已拒绝显示'};
  const payload=u8.subarray(DESK_BIN_HDR);
  if(payload.byteLength>DESK_MAX_B64)return{bad:'对端返回的画面数据过大，已拒绝显示'};
  return{codec,flags,displays,canvas_w,canvas_h,x,y,w,h,screen_width,screen_height,proc_ms,reserved,seq,payload};
}
// 解码自愈的退避表与恢复看门狗窗口。DESK_DEC_RECOVER_MS 取 2×GOP：后端 -g fps*2（30fps→2s），
// 重建解码器后最多要等一个新 GOP 才有下一个 IDR（静止画面下更是只能等看门狗兜底）。
const DESK_DEC_BACKOFF=[1000,2000],DESK_DEC_RECOVER_MS=4000,DESK_WAIT_KEY_MS=5000;
// deskDecodeBackoff：连续失败次数 → 下次允许重建前的等待毫秒数；返回 -1 表示该 codec 判废，
// 调用方应把它加入 badCodecs 并走"换 codec / 降 JPEG"的原有路径。纯函数，边界可单独验证。
// 1→2s 两档、第 3 次放弃：再多档也与验收目标（2s 内恢复）不符，且第 3 次已该换 codec。
function deskDecodeBackoff(fails){
  if(!(fails>0))return 0;
  if(fails>DESK_DEC_BACKOFF.length)return -1;
  return DESK_DEC_BACKOFF[fails-1];
}
// 光标帧（RATC）。与画面帧共用 [4B 长度][body] 外框，但魔数不同、坐标是显示器本地
// 物理像素。v1 只带坐标、可见位与显示器物理尺寸，前端画默认箭头；v2 额外带 RGBA 位图形状。
const DESK_CURSOR_LEN=30,DESK_CURSOR_V2_HDR=34,DESK_CURSOR_VISIBLE=1,
  DESK_CURSOR_HAS_SHAPE=2,DESK_CURSOR_HAS_COLOR=4,DESK_CURSOR_KEEP_SHAPE=8,DESK_CURSOR_MAX_SHAPE=65536;
// deskUploadCursorShape 仅在收到新形状时上传一次像素到离屏 canvas，避免 60Hz 绘制时反复
// new ImageData + 重设 off.width/height（销毁重建后备缓冲）+ putImageData。
function deskUploadCursorShape(shape){
  if(!shape||!(shape.w>0)||!(shape.h>0)){desk.cursorOffReady=false;return false}
  try{
    const img=new ImageData(shape.pix,shape.w,shape.h);
    const off=desk.cursorOff||(desk.cursorOff=document.createElement('canvas'));
    if(off.width!==shape.w)off.width=shape.w;
    if(off.height!==shape.h)off.height=shape.h;
    const octx=off.getContext('2d');
    if(!octx){desk.cursorOffReady=false;return false}
    octx.putImageData(img,0,0);
    desk.cursorOffReady=true;
    return true;
  }catch(e){desk.cursorOffReady=false;return false}
}
// deskIsCursorFrame 只判魔数：长度不够由 deskTakeCursor 里再挡。
function deskIsCursorFrame(u8){return !!u8&&u8.byteLength>=4&&u8[0]===82&&u8[1]===65&&u8[2]===84&&u8[3]===67}
// deskTakeCursor 解析并记下光标采样。坏帧只丢弃这一帧，绝不影响画面流。
// seq 单调：双 lane 下旧光标帧可能晚到，非单调的直接丢，指针不会回跳。
function deskTakeCursor(u8){
  if(u8.byteLength<DESK_CURSOR_LEN)return;
  const ver=u8[4];
  if(ver!==1&&ver!==2)return;
  const dv=new DataView(u8.buffer,u8.byteOffset,u8.byteLength);
  const disp=dv.getUint32(8,false),seq=dv.getUint16(12,false);
  // 丢弃旧帧/重放帧，防止双 lane 乱序让指针回跳。seq 是 u16，未初始化时 desk.curSeq=-1。
  // 用模 2^16 序列空间半圈比较：差值 0（重放）或 >=0x8000（落后于当前游标半圈以内，含跨 65535→0 回绕的迟到旧帧）一律丢弃。
  if(desk.curSeq>=0){const d=(seq-desk.curSeq)&0xffff;if(d===0||d>=0x8000)return}
  desk.curSeq=seq;
  const cur={display:disp,visible:(u8[5]&DESK_CURSOR_VISIBLE)!==0,x:dv.getInt32(14,false),y:dv.getInt32(18,false)};
  // v2 形状协议：
  //   - HAS_SHAPE：携带新形状像素，校验通过后更新 desk.cursorShape 并上传一次到离屏 canvas；
  //   - KEEP_SHAPE：仅更新坐标，复用已缓存的 desk.cursorShape（零拷贝、零 putImageData）；
  //   - 两者皆无（含 v1 帧或形状超限/截断）：清空缓存退回默认箭头。
  if(ver===2&&(u8[5]&DESK_CURSOR_HAS_SHAPE)){
    let okShape=false;
    if(u8.byteLength>=DESK_CURSOR_V2_HDR){
      const sw=u8[6],sh=u8[7],slen=dv.getUint32(30,false);
      if(sw>0&&sh>0&&slen===sw*sh*4&&slen<=DESK_CURSOR_MAX_SHAPE&&DESK_CURSOR_V2_HDR+slen<=u8.byteLength){
        const shape={w:sw,h:sh,color:(u8[5]&DESK_CURSOR_HAS_COLOR)!==0,
          hotX:dv.getInt16(22,false),hotY:dv.getInt16(24,false),
          pix:new Uint8ClampedArray(new Uint8Array(u8.buffer,u8.byteOffset+DESK_CURSOR_V2_HDR,slen))};
        cur.shape=shape;
        desk.cursorShape=shape;
        deskUploadCursorShape(shape);
        okShape=true;
      }
    }
    if(!okShape){desk.cursorShape=null;desk.cursorOffReady=false}
  }else if(ver===2&&(u8[5]&DESK_CURSOR_KEEP_SHAPE)&&desk.cursorShape){
    cur.shape=desk.cursorShape;
  }else{
    desk.cursorShape=null;desk.cursorOffReady=false;
  }
  desk.cursor=cur;
  // 光标帧自带该显示器物理尺寸：可能先于首个画面帧到达，那时 desk.sw/sh 还是旧流的，
  // 用它做坐标换算才不会被夹到画布边角。
  const cw=dv.getUint16(26,false),ch=dv.getUint16(28,false);
  if(cw)desk.cursorSw=cw;
  if(ch)desk.cursorSh=ch;
  deskDrawCursor();
}
// deskDrawCursor 把当前指针画到独立的透明叠加层 #deskCurCv 上（不污染主视频画布 #deskCv）。
// 每次绘制前先整层 clearRect：静止画面移动鼠标不会拖出满屏残影，光标隐藏或切屏也能立刻擦除，
// JPEG 增量帧（DELTA）重绘和截屏/录屏也不会混入前端叠画的光标。
function deskDrawCursor(){
  const cv=$('#deskCv'),curCv=$('#deskCurCv');
  if(!cv||!cv.width||!cv.height||!curCv)return;
  if(curCv.width!==cv.width||curCv.height!==cv.height){curCv.width=cv.width;curCv.height=cv.height}
  const ctx=curCv.getContext('2d');if(!ctx)return;
  ctx.clearRect(0,0,curCv.width,curCv.height);
  const c=desk.cursor,sel=+($('#deskDisp')||{}).value||0;
  // 不可见（系统隐藏了指针）或 display 与当前所选显示器不一致时仅清空叠加层、不画。
  if(!c||!c.visible||c.display!==sel)return;
  // 物理坐标 → 画布坐标。光标帧先到、画面帧后到时 desk.sw/sh 可能还是上一条流的旧值，
  // 所以优先用光标帧自己携带、按显示器记下的物理尺寸（cursorSw/Sh）。缺省按无缩放处理。
  const dw=desk.cursorSw>0?desk.cursorSw:desk.sw,dh=desk.cursorSh>0?desk.cursorSh:desk.sh;
  const sx=dw>0?curCv.width/dw:1,sy=dh>0?curCv.height/dh:1;
  const px=c.x*sx,py=c.y*sy;
  // 有形状（v2）：直接复用 deskUploadCursorShape 上传好的离屏 canvas，不再每帧重复 putImageData。
  if(c.shape&&c.shape.w>0&&c.shape.h>0&&(desk.cursorOffReady||deskUploadCursorShape(c.shape))){
    try{
      const w=c.shape.w*sx,h=c.shape.h*sy,ox=px-c.shape.hotX*sx,oy=py-c.shape.hotY*sy;
      ctx.save();ctx.drawImage(desk.cursorOff,ox,oy,w,h);ctx.restore();
      return;
    }catch(e){/* 退化到默认箭头 */}
  }
  // 无形状 / 形状坏：画简单箭头指针（P1 行为，任何 codec 路径都能叠画）。
  const s=Math.max(12,Math.min(curCv.width,curCv.height)*0.024);
  const x=Math.min(curCv.width-1,Math.max(0,px)),y=Math.min(curCv.height-1,Math.max(0,py));
  ctx.save();
  ctx.beginPath();
  ctx.moveTo(x,y);
  ctx.lineTo(x,y+s);
  ctx.lineTo(x+s*0.28,y+s*0.72);
  ctx.lineTo(x+s*0.52,y+s*0.94);
  ctx.lineTo(x+s*0.68,y+s*0.86);
  ctx.lineTo(x+s*0.44,y+s*0.64);
  ctx.lineTo(x+s,y+s*0.64);
  ctx.closePath();
  ctx.fillStyle='#fff';ctx.fill();
  ctx.lineWidth=Math.max(1,s*0.09);ctx.strokeStyle='#000';ctx.stroke();
  ctx.restore();
}
// deskLevelNext：根据一个窗口的实测帧率算下一档推流画质。纯函数，边界可单独验证。
// 降档分两级（极慢时一步到底）；升档一次一级，两者都要求连续两个窗口同向才动，
// 保证「很慢」档在链路恢复后能回到上一档，也不会在阈值附近反复重开流。
function deskLevelNext(level,fpsNow,target,downStreak,upStreak){
  const out={level:level,downStreak:downStreak,upStreak:upStreak};
  out.downStreak=fpsNow<target*0.55?downStreak+1:0;
  out.upStreak=fpsNow>=target*0.85?upStreak+1:0;
  if(out.downStreak>=2){out.level=level<2?Math.min(2,level+(fpsNow<target*0.3?2:1)):level;out.downStreak=0;out.upStreak=0}
  else if(out.upStreak>=2){out.level=Math.max(0,level-1);out.upStreak=0}
  return out;
}
// 帧元数据：序号跳变（丢帧/丢包代理指标）、服务端处理耗时、编码器与采集方式标识位
function deskFrameMeta(f){
  const seq=Number(f.seq)||0;
  if(seq){
    if(desk.lastSeq&&seq>desk.lastSeq){desk.seqGot++;if(seq>desk.lastSeq+1)desk.seqGap+=seq-desk.lastSeq-1;desk.lastSeq=seq}
    else if(!desk.lastSeq){desk.seqGot++;desk.lastSeq=seq}
  }
  if(f.reserved){desk.encId=f.reserved&0x0f;desk.capId=(f.reserved>>4)&0x0f}
  if(f.proc_ms)desk.procMs=f.proc_ms;
}
// 轻量纯 JS fMP4 muxer：将 H.264/H.265 Annex-B 帧零重编码封装为标准 ISO-BMFF (.mp4)。
function deskSplitAnnexB(u8){
  const out=[],n=u8.length;
  const find=from=>{
    for(let i=from;i+2<n;i++){
      if(u8[i]===0&&u8[i+1]===0){
        if(u8[i+2]===1)return[i,3];
        if(i+3<n&&u8[i+2]===0&&u8[i+3]===1)return[i,4];
      }
    }
    return[-1,0];
  };
  let [pos,sc]=find(0);
  while(pos>=0){
    const s=pos+sc,[np,nsc]=find(s),e=np>=0?np:n;
    if(s<e)out.push(u8.subarray(s,e));
    pos=np;sc=nsc;
  }
  return out;
}
function deskMP4Concat(arrs){
  let total=0;for(const a of arrs)total+=a.length;
  const out=new Uint8Array(total);let off=0;
  for(const a of arrs){out.set(a,off);off+=a.length}
  return out;
}
function deskMP4Box(type,...parts){
  const body=deskMP4Concat(parts),b=new Uint8Array(8+body.length),dv=new DataView(b.buffer);
  dv.setUint32(0,b.length,false);
  for(let i=0;i<4;i++)b[4+i]=type.charCodeAt(i);
  b.set(body,8);
  return b;
}
function deskMP4FullBox(type,ver,flags,...parts){
  const h=new Uint8Array(4);h[0]=ver&0xff;h[1]=(flags>>16)&0xff;h[2]=(flags>>8)&0xff;h[3]=flags&0xff;
  return deskMP4Box(type,h,...parts);
}
function deskMP4U32(v){const b=new Uint8Array(4);new DataView(b.buffer).setUint32(0,v>>>0,false);return b}
function deskMP4U16(v){const b=new Uint8Array(2);new DataView(b.buffer).setUint16(0,v&0xffff,false);return b}
function deskBuildFMP4(codec,frames,w,h){
  if(!frames||!frames.length)return null;
  const isHEVC=codec==='h265';
  let vps=null,sps=null,pps=null;
  const samples=[];
  for(const fr of frames){
    const nals=deskSplitAnnexB(fr.data),kept=[];
    for(const nal of nals){
      if(!nal.length)continue;
      if(isHEVC){
        const t=(nal[0]>>1)&0x3f;
        if(t===32){if(!vps)vps=nal;continue}
        if(t===33){if(!sps)sps=nal;continue}
        if(t===34){if(!pps)pps=nal;continue}
        if(t===35)continue; // AUD
      }else{
        const t=nal[0]&0x1f;
        if(t===7){if(!sps)sps=nal;continue}
        if(t===8){if(!pps)pps=nal;continue}
        if(t===9)continue; // AUD
      }
      kept.push(deskMP4U32(nal.length),nal);
    }
    if(kept.length)samples.push({buf:deskMP4Concat(kept),key:!!fr.key,dur:Math.max(1,fr.dur|0)});
  }
  if(!samples.length||!sps||!pps||(isHEVC&&!vps))return null;
  const ts=90000;
  let cfgBox;
  if(isHEVC){
    const hdr=new Uint8Array(23);
    hdr[0]=1;hdr[1]=1;hdr[12]=93;hdr[13]=0xf0;hdr[15]=0xfc;hdr[16]=0xfd;hdr[17]=0xf8;hdr[18]=0xf8;hdr[21]=0x0f;hdr[22]=3;
    const mkArr=(nt,n)=>deskMP4Concat([new Uint8Array([0x80|nt,0,1]),deskMP4U16(n.length),n]);
    cfgBox=deskMP4Box('hvcC',hdr,mkArr(32,vps),mkArr(33,sps),mkArr(34,pps));
  }else{
    cfgBox=deskMP4Box('avcC',new Uint8Array([1,sps[1]||0x42,sps[2]||0xe0,sps[3]||0x1f,0xff,0xe1]),deskMP4U16(sps.length),sps,new Uint8Array([1]),deskMP4U16(pps.length),pps);
  }
  const vEntryHead=new Uint8Array(78),vdv=new DataView(vEntryHead.buffer);
  vdv.setUint16(6,1,false);vdv.setUint16(24,w||1280,false);vdv.setUint16(26,h||720,false);
  vdv.setUint32(28,0x00480000,false);vdv.setUint32(32,0x00480000,false);vdv.setUint16(40,1,false);vdv.setUint16(74,24,false);vdv.setUint16(76,0xffff,false);
  const sampleEntry=deskMP4Box(isHEVC?'hvc1':'avc1',vEntryHead,cfgBox);
  const stsd=deskMP4FullBox('stsd',0,0,deskMP4U32(1),sampleEntry);
  const emptyTbl=t=>deskMP4FullBox(t,0,0,deskMP4U32(0));
  const stsz=deskMP4FullBox('stsz',0,0,deskMP4U32(0),deskMP4U32(0));
  const stbl=deskMP4Box('stbl',stsd,emptyTbl('stts'),emptyTbl('stsc'),stsz,emptyTbl('stco'));
  const dref=deskMP4FullBox('dref',0,0,deskMP4U32(1),deskMP4FullBox('url ',0,1));
  const minf=deskMP4Box('minf',deskMP4FullBox('vmhd',0,1,new Uint8Array(8)),deskMP4Box('dinf',dref),stbl);
  const mdhd=deskMP4FullBox('mdhd',0,0,deskMP4U32(0),deskMP4U32(0),deskMP4U32(ts),deskMP4U32(0),deskMP4U16(0x55c4),deskMP4U16(0));
  const hdlr=deskMP4FullBox('hdlr',0,0,deskMP4U32(0),new Uint8Array([118,105,100,101]),new Uint8Array(12),new Uint8Array([86,105,100,101,111,0]));
  const mdia=deskMP4Box('mdia',mdhd,hdlr,minf);
  const tkhdB=new Uint8Array(80),tdv=new DataView(tkhdB.buffer);
  tdv.setUint32(8,1,false);tdv.setUint32(36,0x00010000,false);tdv.setUint32(52,0x00010000,false);tdv.setUint32(68,0x40000000,false);
  tdv.setUint32(72,(w||1280)<<16,false);tdv.setUint32(76,(h||720)<<16,false);
  const trak=deskMP4Box('trak',deskMP4FullBox('tkhd',0,3,tkhdB),mdia);
  const mvhdB=new Uint8Array(96),mdv=new DataView(mvhdB.buffer);
  mdv.setUint32(8,ts,false);mdv.setUint32(16,0x00010000,false);mdv.setUint16(20,0x0100,false);
  mdv.setUint32(32,0x00010000,false);mdv.setUint32(48,0x00010000,false);mdv.setUint32(64,0x40000000,false);mdv.setUint32(92,2,false);
  const trex=deskMP4FullBox('trex',0,0,deskMP4U32(1),deskMP4U32(1),deskMP4U32(3000),deskMP4U32(0),deskMP4U32(0));
  const moov=deskMP4Box('moov',deskMP4FullBox('mvhd',0,0,mvhdB),trak,deskMP4Box('mvex',trex));
  const ftyp=deskMP4Box('ftyp',new Uint8Array([105,115,111,109,0,0,2,0,105,115,111,109,105,115,111,50,isHEVC?104:97,118,99,49,109,112,52,49]));
  // 单 fragment (moof + mdat)
  const trunEntries=new Uint8Array(samples.length*12),trdv=new DataView(trunEntries.buffer);
  const mdatParts=[];
  for(let i=0;i<samples.length;i++){
    trdv.setUint32(i*12,samples[i].dur,false);
    trdv.setUint32(i*12+4,samples[i].buf.length,false);
    trdv.setUint32(i*12+8,samples[i].key?0x02000000:0x01010000,false);
    mdatParts.push(samples[i].buf);
  }
  const mfhd=deskMP4FullBox('mfhd',0,0,deskMP4U32(1));
  const tfhd=deskMP4FullBox('tfhd',0,0x020000,deskMP4U32(1));
  const tfdt=deskMP4FullBox('tfdt',0,0,deskMP4U32(0));
  const trunPlaceholder=deskMP4FullBox('trun',0,0x000701,deskMP4U32(samples.length),deskMP4U32(0),trunEntries);
  const moofSize=8+mfhd.length+(8+tfhd.length+tfdt.length+trunPlaceholder.length);
  const trun=deskMP4FullBox('trun',0,0x000701,deskMP4U32(samples.length),deskMP4U32(moofSize+8),trunEntries);
  const moof=deskMP4Box('moof',mfhd,deskMP4Box('traf',tfhd,tfdt,trun));
  const mdat=deskMP4Box('mdat',...mdatParts);
  return deskMP4Concat([ftyp,moov,moof,mdat]);
}
// 录屏控制：H.265/H.264 模式下零重编码封装为标准 .mp4；JPEG 模式下通过 MediaRecorder 导出 WebM/MP4。
// 单次录屏设 256MiB 内存上限，达到后自动停止并保存，避免长时录屏撑爆浏览器标签页内存。
const DESK_REC_MAX_BYTES=256*1024*1024;
const deskRec={active:false,mode:'',chunks:[],bytes:0,gotKey:false,mr:null,w:0,h:0,lastAt:0,unsupported:false};
function deskRecToggle(reason){
  const btn=$('#deskRec');
  if(!deskRec.active){
    deskRec.active=true;deskRec.mode='';deskRec.chunks=[];deskRec.bytes=0;deskRec.gotKey=false;deskRec.mr=null;deskRec.w=0;deskRec.h=0;deskRec.lastAt=0;deskRec.unsupported=false;
    if(btn)btn.textContent='停止录屏';
    deskToast('开始录屏…');
    return;
  }
  deskRec.active=false;
  if(btn)btn.textContent='录屏';
  if(deskRec.mr&&deskRec.mr.state!=='inactive'){deskRec.mr.stop();if(reason)deskToast(reason);return}
  if((deskRec.mode==='h264'||deskRec.mode==='h265')&&deskRec.chunks.length){
    const mp4=deskBuildFMP4(deskRec.mode,deskRec.chunks,deskRec.w,deskRec.h);
    let blob,ext,label;
    if(mp4){blob=new Blob([mp4],{type:'video/mp4'});ext='.mp4';label=deskRec.mode.toUpperCase()+' 零重编码 MP4'}
    else{blob=new Blob(deskRec.chunks.map(c=>c.data),{type:'application/octet-stream'});ext='.'+deskRec.mode;label=deskRec.mode.toUpperCase()+' 裸流'}
    const a=document.createElement('a');a.href=URL.createObjectURL(blob);a.download='remote-desktop-'+Date.now()+ext;a.click();
    setTimeout(()=>URL.revokeObjectURL(a.href),5000);
    deskToast((reason?reason+'，':'')+'已保存 '+label+' 录屏');
  }else if(reason){deskToast(reason)}
  else{deskToast('录屏已停止（未采集到可保存帧）')}
  deskRec.chunks=[];deskRec.bytes=0;
}
function deskRecPickMime(){
  if(typeof MediaRecorder==='undefined'||typeof MediaRecorder.isTypeSupported!=='function')return '';
  for(const m of ['video/webm;codecs=vp9','video/webm;codecs=vp8','video/webm','video/mp4']){
    try{if(MediaRecorder.isTypeSupported(m))return m}catch{}
  }
  return '';
}
function deskRecFeedJPEG(cv){
  if(!deskRec.active||deskRec.unsupported||deskRec.mode==='h264'||deskRec.mode==='h265'||deskRec.mr)return;
  if(!cv||typeof cv.captureStream!=='function'||typeof MediaRecorder==='undefined'){
    deskRec.unsupported=true;
    deskToast('当前浏览器不支持 JPEG 模式录屏');
    return;
  }
  try{
    const mime=deskRecPickMime();
    const opts=mime?{mimeType:mime}:undefined;
    const stream=cv.captureStream(15);
    const mr=opts?new MediaRecorder(stream,opts):new MediaRecorder(stream);
    const finalMime=mime||mr.mimeType||'video/webm';
    const ext=finalMime.indexOf('mp4')>=0?'.mp4':'.webm';
    const label=ext==='.mp4'?'MP4':'WebM';
    deskRec.mode=ext==='.mp4'?'mp4':'webm';
    const parts=[];
    let mrBytes=0;
    mr.ondataavailable=e=>{
      if(!e.data||!e.data.size)return;
      parts.push(e.data);
      mrBytes+=e.data.size;
      if(mrBytes>=DESK_REC_MAX_BYTES&&deskRec.active)deskRecToggle('录屏已达 256MB 上限，自动停止保存');
    };
    mr.onstop=()=>{
      try{stream.getTracks().forEach(t=>t.stop())}catch{}
      if(parts.length){
        const blob=new Blob(parts,{type:finalMime});
        const a=document.createElement('a');a.href=URL.createObjectURL(blob);a.download='remote-desktop-'+Date.now()+ext;a.click();
        setTimeout(()=>URL.revokeObjectURL(a.href),5000);
        deskToast('已保存 '+label+' 录屏');
      }
      if(deskRec.mr===mr)deskRec.mr=null;
    };
    mr.start(1000);deskRec.mr=mr;
  }catch{
    deskRec.unsupported=true;
    deskToast('当前浏览器不支持该录屏封装格式');
  }
}
// HEVC 的 codec level 必须覆盖目标分辨率与帧率：L120 仅覆盖 1080p30，1080p60 需 L123；
// 后端走 Annex-B 字节流，优先探测 hev1.*，兼容再试 hvc1.*。
function deskHEVCCodecStrings(width,fps){
  const w=Number(width)||1920,f=Number(fps)||30,hi=f>35;
  const lv=w<=1280?'L93':(w<=1920?(hi?'L123':'L120'):(w<=2560?'L150':'L153'));
  return ['hev1.1.6.'+lv+'.B0','hvc1.1.6.'+lv+'.B0'];
}
// H.264 按目标分辨率与帧率匹配 Profile/Level：优先 Main (4D40，对齐后端 -profile:v main) →
// High (6400) → Baseline (42E0)，60fps 档位按标准升档（720p60→3.2/20、1080p60→4.2/2A、2K60→5.1/33、4K60→5.2/34）。
function deskH264CodecStrings(width,fps){
  const w=Number(width)||1920,f=Number(fps)||30,hi=f>35;
  const lv=w<=1280?(hi?'20':'1F'):(w<=1920?'2A':(w<=2560?(hi?'33':'32'):(hi?'34':'33')));
  const list=['avc1.4D40'+lv,'avc1.6400'+lv,'avc1.42E0'+lv];
  if(lv!=='1F')list.push('avc1.42E01F');
  return list;
}
// deskCreateByteBuf：流式分帧的滑动复用缓冲，消除每 chunk 全量重分配的 O(N^2) 拷贝与旧 ArrayBuffer 滞留。
// consume() 只推进 head 指针，绝不就地 copyWithin，确保当轮取出的帧切片在解码/构造 Blob 期间不被覆写。
function deskCreateByteBuf(){
  let buf=new Uint8Array(65536),head=0,tail=0;
  return{
    len(){return tail-head},
    peekU32(){return((buf[head]<<24)|(buf[head+1]<<16)|(buf[head+2]<<8)|buf[head+3])>>>0},
    slice(off,n){return buf.subarray(head+off,head+off+n)},
    push(chunk){
      const n=chunk.byteLength;
      if(!n)return;
      if(buf.length-tail<n){
        const used=tail-head;
        if(head>0&&buf.length-used>=n){
          buf.copyWithin(0,head,tail);
          head=0;tail=used;
        }else{
          let cap=buf.length;
          while(cap<used+n)cap*=2;
          const next=new Uint8Array(cap);
          if(used)next.set(buf.subarray(head,tail),0);
          buf=next;head=0;tail=used;
        }
      }
      buf.set(chunk,tail);
      tail+=n;
    },
    consume(n){
      head+=n;
      if(head>=tail){
        head=0;tail=0;
        if(buf.length>524288)buf=new Uint8Array(65536);
      }
    }
  };
}
// WebCodecs 解码队列上限：压到 5 帧以内，避免拖动窗口/高动态画面时在浏览器解码队列里
// 积压数百毫秒延迟；队列超限时跳过 delta 并等下一个关键帧立刻恢复。
const DESK_DEC_MAX_QUEUE=5;
async function deskDetectVideoCodecs(badSet,width,fps){
  const list=[];
  desk.h265Codec='';desk.h264Codec='';
  // 返回 hw/sw/''：优先按硬解探测，浏览器不支持硬解时退回软解探测，用于状态面板展示
  const probe=async c=>{
    try{const s=await VideoDecoder.isConfigSupported({codec:c,hardwareAcceleration:'prefer-hardware',optimizeForLatency:true});if(s&&s.supported)return 'hw'}catch{}
    try{const s=await VideoDecoder.isConfigSupported({codec:c,optimizeForLatency:true});if(s&&s.supported)return 'sw'}catch{}
    return '';
  };
  if(typeof VideoDecoder==='function'&&typeof VideoDecoder.isConfigSupported==='function'){
    if(!badSet.has('h265')){
      for(const c of deskHEVCCodecStrings(width,fps)){
        const lv=await probe(c);if(lv){list.push('h265');desk.dec.h265=lv;desk.h265Codec=c;break}
      }
    }
    if(!badSet.has('h264')){
      for(const c of deskH264CodecStrings(width,fps)){
        const lv=await probe(c);if(lv){list.push('h264');desk.dec.h264=lv;desk.h264Codec=c;break}
      }
    }
  }
  list.push('jpeg');
  return list;
}
async function deskRunBinaryStream(my,cv,ctx,ac){
  let restart=false,curCtl=null,vdec=null,vdecConfigured=false,vdecCodec=0,vdecDropUntilKey=false,tsUs=0;
  const badCodecs=new Set();
  const closeVdec=()=>{if(vdec){try{vdec.close()}catch{}vdec=null;vdecConfigured=false;vdecCodec=0;vdecDropUntilKey=false}};
  const onChange=()=>{restart=true;if(curCtl)curCtl.abort()};
  // 解码自愈：单个解码器出错不再立刻重开整条流（旧行为：黑屏数秒 + 该 codec 本会话永久禁用）。
  // 改为关掉解码器、等下一个关键帧重建，cfg 之前丢掉所有 delta（下面 vdecConfigured 分支本来就
  // 要求关键帧）。连续失败按 deskDecodeBackoff 退避（1s→2s），第 3 次才回落到换 codec / 降 JPEG。
  // 看门狗只在「退避后重建、已经喂进一个关键帧」时起：此时正常解码器必出一帧 output，
  // DESK_DEC_RECOVER_MS 内还没出画才算「没恢复」，记一次失败。不能从失败那一刻就起——
  // 画面静止时后端只发 36 字节心跳、本身就不产生新帧，提前起表会把「静止」误判成「解码器仍坏」，
  // 用户在静止画面上偶发一次抖动就会被连记三次失败、把好 codec 判废。
  let decFails=0,decReadyAt=0,decWatchTimer=0,decNeedWatch=false,decCodec=0,waitKeySince=0;
  const clearDecWatch=()=>{if(decWatchTimer){clearTimeout(decWatchTimer);decWatchTimer=0}};
  const resetDecHeal=()=>{closeVdec();clearDecWatch();decFails=0;decReadyAt=0;decNeedWatch=false;decCodec=0;waitKeySince=0};
  const armDecWatch=(cName)=>{
    clearDecWatch();
    decWatchTimer=setTimeout(()=>{
      decWatchTimer=0;
      if(my!==desk.loopId||ac.signal.aborted||restart)return;
      // 后台标签页/最小化窗口：浏览器会节流定时器并推迟 WebCodecs 输出，到点没出画不代表
      // 解码器坏了。跳过一次（不记失败），等回到前台后由下一个关键帧重建或下一次输出清零。
      // 用严格比较：document.hidden 在浏览器里一定是 boolean，非浏览器/桩环境别被 truthy 值骗到。
      if(document.hidden===true){armDecWatch(cName);return}
      desDecFail(cName); // 喂了关键帧仍没出画：记一次失败（到阈值会走换 codec 路径）
    },DESK_DEC_RECOVER_MS);
  };
  function desDecFail(cName){
    if(my!==desk.loopId||ac.signal.aborted)return;
    closeVdec();
    clearDecWatch();
    decFails++;
    const delay=deskDecodeBackoff(decFails);
    if(delay<0){badCodecs.add(cName);onChange();return}
    decReadyAt=performance.now()+delay;
    decNeedWatch=true; // 退避后重建解码器并喂进关键帧时再起看门狗
  }
  // 链路档位：0 好 / 1 慢 / 2 很慢。推流是服务端持续发包，慢链上不降质就会把上行
  // 打满——屏幕数据占满发送缓冲，键鼠回包被排在后面，表现就是「鼠标拖不动、打字没反应」。
  // 手动选了画质就不再自动调档；好档保持原有的 85，只在跑不满帧率时逐级降。
  // 恢复要求连续两个窗口都达标才降档、升级要求连续两个窗口都差才升档：只用单窗口
  // 又恰好卡在阈值上时，会在两档之间反复重开流（每重开一次都要等新画面）。
  let level=0,statT0=0,upStreak=0,downStreak=0,lastFrameAt=0;
  desk.drawnWin=0; // 帧率窗口计数（与候选档位判定配套）
  function deskTargetProfile(){
    const v=+$('#deskW').value;
    // 手动选了分辨率就必须严格按所选执行：自动档只能调整「自动」分辨率 +「自动」画质，
    // 不能把用户明确选择的「原画/高清」悄悄降成 1280x720 或改掉档位预设画质。
    if(v===1280)return{w:1280,q:55};
    if(v===1920)return{w:1920,q:78};
    if(v===2560)return{w:2560,q:85};
    if(v>=3840)return{w:3840,q:90};
    const qAuto=!+$('#deskQ').value;
    const lv=qAuto?Math.min(level,2):0; // 手动选了画质就不自动调档
    const dpr=Math.max(1,window.devicePixelRatio||1);
    const view=$('#desk-view');
    const cssW=document.fullscreenElement?(window.screen&&window.screen.width||window.innerWidth||1920):Math.max(view&&view.clientWidth||0,1280);
    // 自动档默认至少按 1920px 起步（避免非全屏侧边栏缩窄视口导致 1080p 桌面被二次缩小发糊），
    // 高 DPI / 2K / 4K 屏按实际物理像素最高取到 3840px。
    const phys=Math.max(1920,Math.round(cssW*dpr));
    let w=Math.min(3840,Math.ceil(phys/16)*16);
    let q=[85,55,35][lv];
    if(lv>=1)w=Math.min(w,1920);
    if(lv>=2)w=Math.min(w,1280);
    if(!qAuto)q=85; // 手动画质由调用方 qSel 覆盖；这里只占位
    return{w:w,q:q};
  }
  // 「自动」帧率取显示器刷新率（上限 60，与后端 desktopStreamMaxFPS 对齐）：只缓存纯物理刷新率，
  // 每次调用再按当前 protoDatagram 动态封顶（避免首次探测时尚未收到数据报标志而锁死 30fps）。
  // 切后台时 rAF 会被节流或挂起，增加 500ms 超时兜底且不把后台估计值写入缓存。
  let deskRawHzPromise=null;
  function deskRefreshHz(){
    const cap=deskRefreshHzCap();
    if(typeof requestAnimationFrame!=='function'||document.hidden===true)return Promise.resolve(cap);
    if(!deskRawHzPromise){
      deskRawHzPromise=new Promise(res=>{
        const gaps=[];let last=0,n=0,done=false;
        const finish=(hz,dropCache)=>{
          if(done)return;done=true;
          if(timer){clearTimeout(timer);timer=0}
          if(dropCache)deskRawHzPromise=null;
          res(hz);
        };
        let timer=setTimeout(()=>finish(60,true),500);
        const step=t=>{
          if(done)return;
          if(document.hidden===true){finish(60,true);return}
          if(last>0)gaps.push(t-last);
          last=t;n++;
          if(n<12){requestAnimationFrame(step);return}
          gaps.sort((a,b)=>a-b);
          const med=gaps[Math.floor(gaps.length/2)]||16.7;
          const hz=Math.round(1000/med);
          finish(hz>=25?Math.min(60,Math.max(30,hz)):60,false);
        };
        requestAnimationFrame(step);
      });
    }
    return deskRawHzPromise.then(hz=>Math.min(deskRefreshHzCap(),hz));
  }
  desk.onTransportSwap=onChange;
  const onFs=()=>{if(!+$('#deskW').value)onChange()};
  document.addEventListener('fullscreenchange',onFs);
  const ctrls=['#deskDisp','#deskW','#deskQ','#deskFps'].map(sel=>{const el=$(sel);if(el)el.addEventListener('change',onChange);return el}).filter(Boolean);
  let lastStat=0;
  try{
    while(my===desk.loopId&&connected&&activeTab==='desk'&&!ac.signal.aborted){
      resetDecHeal();
      desk.lastSeq=0;desk.seqGot=0;desk.seqGap=0;
      // 新流的 cursorSeq 从 0 重新计数。若不清游标，旧流已到几百/几千的 curSeq 会把
      // 新流从小数开始的 seq 全部当"陈旧帧"丢掉，鼠标不动时指针会永久冻结在旧位置。
      desk.curSeq=-1;desk.cursor=null;desk.cursorSw=0;desk.cursorSh=0;desk.cursorShape=null;desk.cursorOffReady=false;deskDrawCursor();
      // 新一次开流改用新档位，帧率窗口重新起算（重启本身不算一次「仍然差/仍然好」）
      // lastFrameAt 置 0：等新流真的画出第一帧才开始计帧率（否则重连的编码协商期会被算成「慢」）。
      statT0=performance.now();desk.drawnWin=0;upStreak=0;downStreak=0;lastFrameAt=0;
      const prof=deskTargetProfile(),wSel=prof.w,qSel=+$('#deskQ').value||prof.q;
      // 自动帧率在无数据报时取保守 30fps（deskRefreshHz 已按 protoDatagram 限制）；
      // 用户显式选 60 就按 60 请求，不再静默改成 30。
      const fpsSel=+$('#deskFps').value||await deskRefreshHz();
      const codecs=await deskDetectVideoCodecs(badCodecs,wSel,fpsSel);
      if(ac.signal.aborted||my!==desk.loopId)break;
      restart=false;
      const ctl=new AbortController();curCtl=ctl;
      const onAc=()=>ctl.abort();
      ac.signal.addEventListener('abort',onAc,{once:true});
      let resp;
      const useRtc=!!(rtcDirect&&rtcDirect.open);
      const streamParams={display:+$('#deskDisp').value||0,max_width:wSel,quality:qSel,max_fps:fpsSel,delta:true,codecs};
      try{
        if(useRtc){
          resp=await rtcDirectOpenDesktopStream(streamParams,ctl.signal);
        }else{
          resp=await fetch('/api/desktop/stream',{
            method:'POST',
            headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},
            body:JSON.stringify(streamParams),
            signal:ctl.signal
          });
        }
      }catch(e){
        ac.signal.removeEventListener('abort',onAc);
        if(curCtl===ctl)curCtl=null;
        if((restart||ctl.signal.aborted)&&!ac.signal.aborted)continue;
        return{fallback:false,error:ac.signal.aborted?null:deskErrText(e)};
      }
      if(resp.status===501){ac.signal.removeEventListener('abort',onAc);if(curCtl===ctl)curCtl=null;return{fallback:true}}
      if(!resp.ok||!resp.body){
        let em='HTTP '+resp.status;
        try{const j=await resp.json();if(j&&j.error)em=j.error}catch{}
        ac.signal.removeEventListener('abort',onAc);
        if(curCtl===ctl)curCtl=null;
        if(useRtc&&!ac.signal.aborted){
          rtcDirectClose(false);
          continue;
        }
        if((restart||ctl.signal.aborted)&&!ac.signal.aborted)continue;
        return{fallback:false,error:deskErrText(em)};
      }
      const reader=resp.body.getReader();
      const bbuf=deskCreateByteBuf();
      let curMode='JPEG';
      try{
        while(my===desk.loopId&&connected&&activeTab==='desk'&&!ac.signal.aborted&&!restart){
          const {value,done}=await reader.read();
          if(done)break;
          if(value&&value.byteLength)bbuf.push(value);
          while(bbuf.len()>=4){
            const frameLen=bbuf.peekU32();
            if(frameLen===0||frameLen>DESK_MAX_B64+DESK_BIN_HDR){return{fallback:false,error:'二进制流帧长度非法'}}
            if(bbuf.len()<4+frameLen)break;
            const frameBytes=bbuf.slice(4,frameLen);
            bbuf.consume(4+frameLen);
            // 光标帧（RATC）与画面帧（RATF）共用外框但魔数不同：先分流，别让光标帧掉进
            // deskParseBinaryFrame 被当成坏画面帧而终止整条流。
            if(deskIsCursorFrame(frameBytes)){deskTakeCursor(frameBytes);continue}
            const f=deskParseBinaryFrame(frameBytes);
            if(f.bad)return{fallback:false,error:f.bad};
            deskFrameMeta(f);
            deskSyncDisplays(f.displays);
            if(f.screen_width&&f.screen_height){const chg=f.screen_width!==desk.sw||f.screen_height!==desk.sh;desk.sw=f.screen_width;desk.sh=f.screen_height;if(chg)deskLayout()}
            desk.frames++;desk.bytes+=frameBytes.byteLength;desk.mode=curMode;
            if(!(f.flags&DESK_FLAG_UNCHANGED)&&f.payload.byteLength>0){
              if((f.codec===DESK_CODEC_H264||f.codec===DESK_CODEC_H265)&&typeof VideoDecoder==='function'){
                const isH265=f.codec===DESK_CODEC_H265;
                const cName=isH265?'h265':'h264';
                curMode=isH265?'H.265':'H.264';
                const isKey=!!(f.flags&DESK_FLAG_KEY);
                if(deskRec.active&&(deskRec.mode===''||deskRec.mode===cName)){
                  deskRec.mode=cName;
                  if(isKey)deskRec.gotKey=true;
                  if(deskRec.gotKey){
                    const nowMs=performance.now();
                    const dur=deskRec.lastAt?Math.min(90000,Math.max(1500,Math.round((nowMs-deskRec.lastAt)*90))):3000;
                    deskRec.lastAt=nowMs;
                    deskRec.w=f.canvas_w||deskRec.w||1280;deskRec.h=f.canvas_h||deskRec.h||720;
                    const copy=new Uint8Array(f.payload);
                    deskRec.chunks.push({data:copy,key:isKey,dur});
                    deskRec.bytes+=copy.byteLength;
                    if(deskRec.bytes>=DESK_REC_MAX_BYTES)deskRecToggle('录屏已达 256MB 上限，自动停止保存');
                  }
                }
                // 同条流内后端自动切换视频 codec（如 H.265 → H.264）：旧 codec 的退避与看门狗
                // 必须立即清空，不能拖累新 codec 首帧或在 4 秒后误关新解码器。
                if(decCodec&&decCodec!==f.codec){resetDecHeal()}
                decCodec=f.codec;
                if(!vdecConfigured||vdecCodec!==f.codec){
                  if(!isKey){
                    // 持续只收到 P 帧却未初始化解码器（例如首帧 IDR 丢失且画面变化少、久等不到下一个 GOP）：
                    // 超时后主动重开流让对端立即发新关键帧，避免画面永久停留在旧帧；后台标签页时清零计时，切回前台重算。
                    if(document.hidden===true){waitKeySince=0}
                    else{
                      const nowK=performance.now();
                      if(!waitKeySince)waitKeySince=Math.max(nowK,decReadyAt);
                      else if(nowK-waitKeySince>=DESK_WAIT_KEY_MS){waitKeySince=0;onChange();break}
                    }
                    continue;
                  }
                  if(performance.now()<decReadyAt){if(!waitKeySince)waitKeySince=decReadyAt;continue} // 退避窗口内先不重建，等时间到再看下一个关键帧；若随后画面静止则由超时看门狗兜底重开流
                  waitKeySince=0;
                  closeVdec();
                  try{
                    // 解码器实例比较：error 回调是异步的，触发时 vdec 可能已指向重建后的新实例，
                    // 直接 closeVdec() 会误关新解码器。只处理"自己这个实例"的错误。
                    const initW=f.canvas_w,initH=f.canvas_h;
                    const self=new VideoDecoder({
                      output:vf=>{
                        try{
                          // output 与 error 走同一个 codec task source：解码器 A 先解出一帧、
                          // 紧接着报 error，error 回调已经重建出 B 之后，A 那个已入队的 output
                          // 仍可能被调度执行。若这里不校验 vdec===self，就会把 B 的失败计数与
                          // 看门狗一起清掉——导致连续失败永远累不到阈值（该换 codec 换不掉），
                          // 或退避窗口被清零变成「重建→失败→立刻重建」。close() 撤不掉已入队的
                          // output task，所以只能在这里挡住。
                          if(vdec!==self)return;
                          if(my===desk.loopId){
                            // 成功出画即清零失败计数与看门狗：一次抖动已经自愈，不该再计入阈值。
                            decFails=0;decReadyAt=0;decNeedWatch=false;clearDecWatch();
                            const cw=vf.displayWidth||initW||cv.width,ch=vf.displayHeight||initH||cv.height;
                            const resized=cv.width!==cw||cv.height!==ch;
                            if(resized){cv.width=cw;cv.height=ch;deskLayout()}
                            ctx.drawImage(vf,0,0,cw,ch);
                            if(resized)deskDrawCursor(); // 光标在独立叠加层上，仅画布尺寸变化时同步重画
                            desk.hasFrame=true;
                            desk.drawn++;desk.drawnWin++;lastFrameAt=performance.now();
                            if($('#desk-view').dataset.s!=='live')deskState('live','已连接（'+curMode+'）');
                          }
                        }finally{try{vf.close()}catch{}}
                      },
                      error:()=>{
                        // 已被换代或已被别的失败路径关掉：这是过期的回调，不能重复计数。
                        if(vdec!==self)return;
                        desDecFail(cName);
                      }
                    });
                    vdec=self;
                    const hwDec=(isH265?desk.dec.h265:desk.dec.h264)==='hw';
                    vdec.configure({codec:isH265?(desk.h265Codec||'hev1.1.6.L93.B0'):(desk.h264Codec||'avc1.42E01F'),optimizeForLatency:true,hardwareAcceleration:hwDec?'prefer-hardware':'no-preference'});
                    vdecConfigured=true;vdecCodec=f.codec;vdecDropUntilKey=false;
                    // 每次新建解码器（含首次创建）在首个关键帧喂入后均启动看门狗：
                    // 若驱动声明支持但硬解静默不出画、也不报 error，4s 后可自动重建并降级。
                    decNeedWatch=true;
                  }catch{desDecFail(cName);break}
                }
                if(vdec&&vdec.state==='configured'){
                  // 解码队列积压背压：软解/弱机来不及消化时跳过非关键帧并等下一个关键帧恢复，
                  // 既避免累积数秒延迟或 OOM，又保证不把断裂的 P 帧参考链喂给解码器报错。
                  let skipDecode=false;
                  if(isKey){vdecDropUntilKey=false;waitKeySince=0}
                  else if(vdecDropUntilKey||(typeof vdec.decodeQueueSize==='number'&&vdec.decodeQueueSize>=DESK_DEC_MAX_QUEUE)){
                    vdecDropUntilKey=true;
                    skipDecode=true;
                    if(document.hidden===true){waitKeySince=0}
                    else{
                      const nowK=performance.now();
                      if(!waitKeySince)waitKeySince=nowK;
                      else if(nowK-waitKeySince>=DESK_WAIT_KEY_MS){waitKeySince=0;onChange();break}
                    }
                  }
                  if(!skipDecode){
                    const nowUs=Math.round(performance.now()*1000);
                    tsUs=nowUs>tsUs?nowUs:(tsUs+1);
                    try{vdec.decode(new EncodedVideoChunk({type:isKey?'key':'delta',timestamp:tsUs,data:f.payload}))}
                    catch{desDecFail(cName);break}
                    // 退避后的重建：关键帧已喂进去，正常必出一帧 output；到时没出画才算没恢复。
                    if(isKey&&decNeedWatch){decNeedWatch=false;armDecWatch(cName)}
                  }
                }
              }else if(f.codec===DESK_CODEC_JPEG){
                // 同条流内后端从 H.265/H.264 降级到 JPEG：立刻关闭旧解码器并取消看门狗，
                // 防止 4 秒后旧看门狗误判失败甚至 onChange() 强断正在正常播的 JPEG 流。
                if(vdec||decWatchTimer||decFails||decCodec){resetDecHeal()}
                curMode='JPEG';
                const blob=new Blob([f.payload],{type:'image/jpeg'});
                let bmp;
                try{bmp=await createImageBitmap(blob)}catch{continue}
                let resized=false;
                try{
                  if(my!==desk.loopId)break;
                  const cw=f.canvas_w||bmp.width,ch=f.canvas_h||bmp.height;
                  resized=cv.width!==cw||cv.height!==ch;
                  if(resized){cv.width=cw;cv.height=ch;deskLayout()}
                  if(f.flags&DESK_FLAG_DELTA){ctx.drawImage(bmp,f.x,f.y,f.w||bmp.width,f.h||bmp.height)}
                  else{ctx.drawImage(bmp,0,0,cw,ch)}
                }finally{try{if(bmp&&bmp.close)bmp.close()}catch{}}
                if(resized)deskDrawCursor(); // 光标在独立叠加层上，仅画布尺寸变化时同步重画
                desk.hasFrame=true;
                deskRecFeedJPEG(cv);
                desk.drawn++;desk.drawnWin++;lastFrameAt=performance.now();
                if($('#desk-view').dataset.s!=='live')deskState('live','已连接（JPEG）');
              }
            }else if(waitKeySince&&(!vdecConfigured||vdecDropUntilKey)){
              if(document.hidden===true){waitKeySince=0}
              else if(performance.now()-waitKeySince>=DESK_WAIT_KEY_MS){waitKeySince=0;onChange();break}
            }
            const now=performance.now();
            if(now-lastStat>=500){
              lastStat=now;const sec=Math.max(0.05,(now-desk.t0)/1000);
              const fpsT=(desk.drawn/sec).toFixed(1),bps=desk.bytes/sec;
              const sw=desk.sw||0,sh=desk.sh||0,cw=cv.width||0,ch=cv.height||0;
              const resT=(cw&&ch&&(cw!==sw||ch!==sh))?(cw+'x'+ch+'（源 '+sw+'x'+sh+'）'):(sw&&sh?(sw+'x'+sh):'');
              desk.bps=bps;desk.fps=fpsT;desk.res=resT;desk.cw=cw||sw;desk.ch=ch||sh;desk.mode=curMode;
              if(typeof deskRenderHud==='function')deskRenderHud();
              const spT=bps>=1048576?(bps/1048576).toFixed(1):(bps/1024).toFixed(0),spU=bps>=1048576?'MB/s':'KB/s';
              const rtcTag=useRtc?' · WebRTC直连':'';
              $('#deskStat').textContent=fpsT+' fps · '+spT+' '+spU+' · '+resT+' · '+curMode+rtcTag;
              // 自动档分辨率调控仅适用于 JPEG 推流：
              // H.264/H.265 已有服务端 ABR（真实发送背压 + 数据报坏帧率反馈）平滑控码率，
              // 且桌面流是变化驱动（静止/轻办公时真实帧率本就远低于 60fps），前端按低 FPS 降档
              // 会把正常办公画面一脚踢到 1280px 模糊档并几乎无法回升（需连续 6 秒 51fps 才能升）。
              const qAuto=!+$('#deskQ').value;
              const autoLevel=qAuto&&!+$('#deskW').value&&curMode==='JPEG';
              if(curMode!=='JPEG'&&level>0){
                level=0;upStreak=0;downStreak=0;statT0=now;desk.drawnWin=0;
                if(qAuto&&!+$('#deskW').value)onChange();
              }else if(!autoLevel){upStreak=0;downStreak=0;statT0=now;desk.drawnWin=0;lastFrameAt=now}
              else{
                // 文件上传期间带宽被临时占用，暂停自动降档窗口，避免反复中止重开桌面流导致卡顿。
                const active=now-lastFrameAt<1500&&!(desk.uploading>0);
                if(!active){statT0=now;desk.drawnWin=0;upStreak=0;downStreak=0}
                else{
                  const winSec=(now-statT0)/1000;
                  if(winSec>=3){
                    const cap=deskRefreshHzCap();
                    const target=Math.min(60,+$('#deskFps').value||cap),fpsNow=desk.drawnWin/winSec,prev=level;
                    const st=deskLevelNext(level,fpsNow,target,downStreak,upStreak);
                    level=st.level;downStreak=st.downStreak;upStreak=st.upStreak;
                    statT0=now;desk.drawnWin=0;
                    if(level!==prev)onChange(); // 下一轮循环用新档位重新开流
                  }
                }
              }
              if(sec>=5){desk.frames=0;desk.drawn=0;desk.bytes=0;desk.seqGot=0;desk.seqGap=0;desk.t0=now}
            }
          }
        }
      }catch(e){
        const em=String((e&&e.message)||e||'');
        if(useRtc&&!ac.signal.aborted&&em.indexOf('desktop_disabled')<0&&em.indexOf('desktop_unsupported')<0){
          rtcDirectClose(false);
          restart=true;
        }else if(!restart&&!ctl.signal.aborted&&!ac.signal.aborted){
          return{fallback:false,error:deskErrText(e)};
        }
      }finally{
        ac.signal.removeEventListener('abort',onAc);
        if(curCtl===ctl)curCtl=null;
        try{const p=reader.cancel();if(p&&p.catch)p.catch(()=>{})}catch{}
      }
      // 本轮流已结束：必须先关旧解码器再清状态，防止 500ms 等待期间旧 vdec 的异步 error
      // 回调污染下一轮的 decFails/decReadyAt、导致新流首帧关键帧被跳过。
      resetDecHeal();
      if(!restart&&!ctl.signal.aborted){
        if(ac.signal.aborted||my!==desk.loopId||!connected||activeTab!=='desk')break;
        await new Promise(r=>setTimeout(r,500));
      }
    }
    return{fallback:false,error:null};
  }finally{
    clearDecWatch();
    closeVdec();
    if(desk.onTransportSwap===onChange)desk.onTransportSwap=null;
    document.removeEventListener('fullscreenchange',onFs);
    ctrls.forEach(el=>el.removeEventListener('change',onChange));
  }
}
async function deskStart(){
  desk.pausedByHidden=false;
  if(desk.running)return;
  if(!connected){deskState('idle','尚未连接对端：请先在顶部输入协助码并点击「连接」');return}
  desk.running=true;const my=++desk.loopId;desk.frames=0;desk.drawn=0;desk.bytes=0;desk.t0=performance.now();
  // 已有画面时只进「恢复中」：旧画面继续可见，避免每次切回来都黑屏等首帧
  if(!desk.hasFrame)deskState('loading','正在获取画面…');
  else if($('#desk-view').dataset.s!=='live')deskState('resume','正在恢复画面…');
  const cv=$('#deskCv'),ctx=cv.getContext('2d',{alpha:false,desynchronized:true})||cv.getContext('2d');
  const ac=new AbortController();desk.ac=ac;
  // 优先尝试二进制服务端推流（零 Base64、无 RTT 轮询上限）；旧版 share 返回 501 时自动无感回落。
  if(!desk.streamUnsupported&&typeof createImageBitmap==='function'&&window.ReadableStream){
    const sr=await deskRunBinaryStream(my,cv,ctx,ac);
    if(sr&&sr.fallback){desk.streamUnsupported=true}
    else{
      ac.abort();if(desk.ac===ac)desk.ac=null;
      if(my===desk.loopId){desk.running=false;if(sr&&sr.error)deskState('error',sr.error);else if(!connected)deskState('idle',dropInfo?'连接已断开：'+dropInfo.text+'。'+dropInfo.hint:'连接已断开，请重新连接对端')}
      return;
    }
  }
  let pollCtl=null; // 在途长轮询请求的独立取消句柄：切换显示器/宽度/画质/帧率时立即中止，不必等它超时
  // ema：网络时延；pema：被控端处理耗时（-1 表示对端没有回传）；have：最近一次绘制的完整帧；still：连续“未变化”次数
  let ema=0,pema=-1,level=0,lastStart=0,inflight=[],fail=null,lastStat=0,still=0;
  const have={seq:0,key:'',at:0};
  // sharp：画面静止后升到高画质（增量帧很小，高画质几乎不增加带宽）；链路变差(level>0)或手动选画质时关闭
  let sharp=false,sharpWarmup=false,longPoll=false,samples=0,lastWait=0;
  const params=()=>{
    const wSel=+$('#deskW').value||1920,qSel=+$('#deskQ').value;
    let w=wSel,q=qSel;
    // 画质“自动”：按链路档位取质量（好 70 / 慢 50 / 很慢 35，与上游一致，首帧不变慢；画面静止后升到 95），很慢时再把宽度压到 800
    if(!qSel){q=[70,50,35][level];if(sharp&&level===0)q=95;if(level>=2)w=Math.min(w,800)}
    const a={display:+$('#deskDisp').value||0,max_width:w,quality:q,delta:true};
    const key=a.display+'/'+a.max_width+'/'+a.quality;
    if(have.seq&&have.key===key&&performance.now()-have.at<DESK_KEYFRAME_MS){a.since=have.seq;a.wait=DESK_WAIT_MS}
    return a;
  };
  const qSel_=()=>!!+$('#deskQ').value;
  const issue=()=>{lastStart=performance.now();const ctl=new AbortController();pollCtl=ctl;const onAc=()=>ctl.abort();ac.signal.addEventListener('abort',onAc,{once:true});inflight.push(deskFetch(params(),ctl.signal).finally(()=>ac.signal.removeEventListener('abort',onAc)))};
  // 参数切换时中止在途长轮询：否则新参数要等旧请求（最长 DESK_WAIT_MS）返回后才生效。
  // api() 会吞掉异常、把 abort resolve 成 {ok:false,error:"AbortError…"}，所以这里只置标志，
  // 由循环在 !r.ok 处识别并 continue（catch AbortError 分支永远走不到，已删除）。
  let pollAborted=false;
  const abortPoll=()=>{if(pollCtl){pollAborted=true;pollCtl.abort()}};
  const pollCtrls=['#deskDisp','#deskW','#deskQ','#deskFps'].map(sel=>{const el=$(sel);if(el)el.addEventListener('change',abortPoll);return el}).filter(Boolean);
  const sleep=ms=>new Promise(res=>setTimeout(res,ms));
  while(my===desk.loopId&&connected&&activeTab==='desk'){
    const fpsSel=+$('#deskFps').value,auto=!fpsSel,anyAuto=auto||!+$('#deskQ').value;
    let interval=1000/(auto?30:fpsSel);
    // 静止且近期没有操作：放慢轮询，省被控端 CPU（每次轮询仍要抓屏+哈希）；一有操作或画面变化立即恢复
    const quiet=still>=8&&performance.now()-(desk.lastInput||0)>1500;
    if(quiet&&!longPoll)interval=Math.max(interval,still>=40?200:100);
    let depth=1;
    if(auto&&!quiet&&level<2){depth=2;if(level===0&&pema>0)depth=Math.max(1,Math.min(3,Math.ceil((ema+pema)/pema)))}
    if(longPoll&&lastWait>=60)depth=1; // 长轮询在空等：多发只会收到重复响应；画面持续变化(几乎不用等)时再恢复流水线
    // 补足在途请求；相邻两次请求至少间隔 interval/depth，避免一次性打出两个相同的帧。
    // 已有在途请求时，等待间隔与“最早的请求返回”二者先到者处理，保证第 2、3 路真的能发出去。
    if(inflight.length<depth){
      const gap=interval/depth-(performance.now()-lastStart);
      if(gap<=0){issue();continue}
      if(!inflight.length){await sleep(gap);if(my!==desk.loopId)break;continue}
      const first=await Promise.race([inflight[0],sleep(gap).then(()=>null)]);
      if(my!==desk.loopId)break;
      if(first===null)continue;
    }
    if(!inflight.length)break;
    const {r,t0,t1,key}=await inflight.shift();
    if(my!==desk.loopId)break;
    const rtt=Math.round(t1-t0);
    if(!r.ok){if(pollAborted){pollAborted=false;continue}fail=deskErrText(r.error);break}
    let d;try{d=deskSanitize(parseMCP(r.result))}catch(e){fail='解析帧失败';break}
    if(d&&d.bad){fail=d.bad;break}
    let unchanged=!!(d&&d.unchanged&&!d.data&&have.seq);
    // 流水线里较早发出的请求可能比后面的晚到：画布已更新到更新的 seq，迟到的旧帧直接丢弃，避免画面回退
    if(d&&d.data&&d.seq&&have.seq&&have.key===key&&d.seq<have.seq)unchanged=true;
    // 增量帧必须叠在尺寸一致、同参数的现有画布上；对不上就放弃增量，下一个请求不带 since 以取整帧
    if(d&&d.delta&&(!have.seq||have.key!==key||cv.width!==d.canvas_w||cv.height!==d.canvas_h)){have.seq=0;continue}
    if(!d||(!d.data&&!unchanged)){fail=deskErrText(JSON.stringify(d||{}));break}
    const proc=(d.proc_ms!=null&&d.proc_ms>=0)?d.proc_ms:-1;
    const net=proc>=0?Math.max(0,rtt-proc-(d.wait_ms||0)):Math.max(0,rtt-(d.wait_ms||0));
    longPoll=d.waited===true;lastWait=d.wait_ms||0;
    if(proc>=0)pema=pema<0?proc:pema*0.8+proc*0.2;
    samples++;
    if(samples<=2){/* 冷启动样本：被控端首次抓屏初始化、连接初期背景请求都会让它异常大，不据此降质 */}
    else if(anyAuto){
      ema=ema?ema*0.8+net*0.2:net;
      if(ema>900)level=2;else if(ema>400)level=Math.max(level,1);else if(ema<150)level=0;
      else if(ema<300&&level===2)level=1;
    }else{ema=net;level=0}
    if(level>0||qSel_()){sharp=false;sharpWarmup=false}
    // 调试出口：仅地址带 ?dbg=1 时记录最近 200 帧的往返/处理/网络/ema/档位/在途数到 window.__deskDbg；平时不产生任何对象
    if(DESK_DBG){(window.__deskDbg=window.__deskDbg||[]).push({t:Math.round(performance.now()),rtt,proc,net,ema:Math.round(ema),level,inflight:inflight.length,un:unchanged,delta:!!d.delta,kb:Math.round((d.data?d.data.length*0.75:0)/1024)});if(window.__deskDbg.length>200)window.__deskDbg.shift()}
    if(unchanged){still++;if(still>=4&&level===0&&!qSel_()&&!sharp){sharp=true;sharpWarmup=true}}
    else{
      // 画面恢复变化：从 q95 退回自动档；但切到 q95 本身会改变请求 key 并返回一帧“新画面”，
      // 这一帧不算内容变化（sharpWarmup），否则会与静止升档形成来回振荡。
      if(sharpWarmup)sharpWarmup=false;else sharp=false;
      still=0;
      try{
        const u=deskB64ToBytes(d.data);
        if(!deskFrameOK(deskJpegSize(u))){fail='对端返回的画面尺寸异常，已拒绝显示';break}
        const bm=await createImageBitmap(new Blob([u],{type:'image/jpeg'}));
        try{
          if(!d.delta&&d.width>0&&d.height>0&&(cv.width!==d.width||cv.height!==d.height)){cv.width=d.width;cv.height=d.height}
          // 显示大小由真实屏幕尺寸决定，与返回图像的像素尺寸（自动画质会改宽度）无关，画面不会忽大忽小
          if(d.screen_width>0&&d.screen_height>0&&(desk.sw!==d.screen_width||desk.sh!==d.screen_height)){desk.sw=d.screen_width;desk.sh=d.screen_height;deskLayout()}
          ctx.drawImage(bm,d.delta?d.x:0,d.delta?d.y:0);
        }finally{try{if(bm&&bm.close)bm.close()}catch{}}
        desk.hasFrame=true;
      }catch(e){fail='绘制帧失败: '+e;break}
      // 旧被控端不回 seq：have.seq 保持 0，永远不会带 since，行为与改造前一致
      if(d.seq){have.seq=d.seq;have.key=key;have.at=performance.now()}
      desk.drawn++;
    }
    if($('#desk-view').dataset.s!=='live')deskState('live','');
    $('#deskPillTxt').innerHTML='已连接 · <span class="dk-num" style="min-width:3ch">'+Math.round(rtt)+'</span> ms';
    deskSyncDisplays(d.displays||1);
    desk.frames++;desk.bytes+=(d.data?d.data.length*0.75:0);desk.mode='JPEG';
    if(rtt)desk.rtt=rtt;
    if(proc>=0)desk.procMs=proc;
    const now=performance.now(),sec=(now-desk.t0)/1000;
    // 统计口径：fps = 画面实际更新的帧率（静止时为 0，并标注“静止”）；悬停提示里另给请求率。KB/s 为画面数据的网速。
    if(now-lastStat>=500&&sec>0){
      lastStat=now;
      const fpsT=(desk.drawn/sec).toFixed(1),reqT=(desk.frames/sec).toFixed(1),bps=desk.bytes/sec;
      const sw=deskInt(d.screen_width||desk.sw,0,DESK_MAX_DIM,0),sh=deskInt(d.screen_height||desk.sh,0,DESK_MAX_DIM,0);
      const cw=cv.width||0,ch=cv.height||0;
      const resT=(cw&&ch&&(cw!==sw||ch!==sh))?(cw+'x'+ch+'（源 '+sw+'x'+sh+'）'):(sw&&sh?(sw+'x'+sh):'');
      desk.bps=bps;desk.fps=fpsT;desk.res=resT;desk.cw=cw||sw;desk.ch=ch||sh;desk.mode='JPEG(轮询)';
      if(typeof deskRenderHud==='function')deskRenderHud();
      const spT=bps>=1048576?(bps/1048576).toFixed(1):(bps/1024).toFixed(0),spU=bps>=1048576?'MB/s':'KB/s';
      const lowT=anyAuto&&level?' · 已降质':'',stillT=still>=5?' · 静止':'';
      const st=fpsT+' fps · '+spT+' '+spU+' · '+sw+'x'+sh+stillT+lowT;
      $('#deskStat').textContent=fpsT+' fps · '+spT+' '+spU+' · '+resT+' · JPEG(轮询)'+stillT+lowT;
      $('#deskSig').title=st+'\n画面更新 '+fpsT+' 帧/秒，请求 '+reqT+' 次/秒；往返 '+rtt+' ms'+(proc>=0?'（被控端处理 '+proc+' ms，网络 '+net+' ms）':'');
      if(sec>=5){desk.frames=0;desk.drawn=0;desk.bytes=0;desk.t0=now} // 滚动窗口，反映最近的帧率
    }
  }
  pollCtrls.forEach(el=>el.removeEventListener('change',abortPoll));
  ac.abort();
  if(desk.ac===ac)desk.ac=null;
  if(my===desk.loopId){desk.running=false;if(fail)deskState('error',fail);else if(!connected)deskState('idle',dropInfo?'连接已断开：'+dropInfo.text+'。'+dropInfo.hint:'连接已断开，请重新连接对端')}
}
function deskAbort(){
  desk.streamUnsupported=false;
  if(desk.ac){
    desk.ac.abort();desk.ac=null;desk.loopId++;desk.running=false;
    // 离开桌面页只是停流省带宽，不能顺手把画面擦掉：保留最后一帧，切回来先看到旧画面，
    // 后台重连的首帧到达后再切回 live。只有从未拿到过画面时才继续走 loading 遮罩。
    if(desk.hasFrame)deskState('resume','已暂停推流，返回后自动恢复');
    else deskState('loading','正在获取画面…');
  }
}
// 画面显示尺寸：适应窗口=按屏幕宽高比缩放到视口内；原始大小=1 屏幕像素对应 1 CSS 像素（可滚动）
function deskLayout(){
  const view=$('#desk-view'),cv=$('#deskCv');
  if(!desk.sw||!desk.sh||!view)return;
  if(view.classList.contains('actual')){cv.style.width=desk.sw+'px';cv.style.height=desk.sh+'px';return}
  const cs=getComputedStyle(view),aw=view.clientWidth-parseFloat(cs.paddingLeft)-parseFloat(cs.paddingRight),ah=view.clientHeight-parseFloat(cs.paddingTop)-parseFloat(cs.paddingBottom);
  if(aw<=0||ah<=0)return;
  const k=Math.min(aw/desk.sw,ah/desk.sh,2);
  cv.style.width=Math.max(1,Math.floor(desk.sw*k))+'px';cv.style.height=Math.max(1,Math.floor(desk.sh*k))+'px';
}
function deskPos(e){const cv=$('#deskCv'),r=cv.getBoundingClientRect();return{x:Math.min(1,Math.max(0,(e.clientX-r.left)/r.width)),y:Math.min(1,Math.max(0,(e.clientY-r.top)/r.height))}}
function deskBtn(e){return e.button===2?'right':(e.button===1?'middle':'left')}
const DESK_CODE_MAP={
  Minus:'-',Equal:'=',BracketLeft:'[',BracketRight:']',Backslash:'\\',
  Semicolon:';',Quote:"'",Backquote:'\x60',Comma:',',Period:'.',Slash:'/',Space:' ',
  ShiftLeft:'Shift',ShiftRight:'Shift',ControlLeft:'Control',ControlRight:'Control',
  AltLeft:'Alt',AltRight:'Alt',MetaLeft:'Meta',MetaRight:'Meta',
  NumpadDecimal:'.',NumpadAdd:'+',NumpadSubtract:'-',NumpadMultiply:'*',NumpadDivide:'/',NumpadEnter:'Enter'
};
// 物理键码映射：按 e.code 透传标准键名，使远端中文输入法（微软拼音/搜狗等）与组合键原生可用，
// 且 Shift+符号键按下/松开始终配对同一键名，避免卡键。
function deskMapKey(e){
  const c=e.code||'';
  if(c.startsWith('Key')&&c.length===4)return c[3].toLowerCase();
  if(c.startsWith('Digit')&&c.length===6)return c[5];
  if(c.startsWith('Numpad')&&c.length===7&&c[6]>='0'&&c[6]<='9')return c[6];
  if(DESK_CODE_MAP[c])return DESK_CODE_MAP[c];
  return e.key||'';
}
let deskMoveTimer=0;
function deskPush(ev,force){
  if(!connected||(!force&&!$('#deskCtl').checked))return;
  desk.lastInput=performance.now(); // 有操作：帧循环退出“静止降频”
  const q=desk.queue;
  if(ev.type==='move'&&q.length&&q[q.length-1].type==='move')q[q.length-1]=ev;else q.push(ev);
  // 普通鼠标移动做 16ms 合并节流；按住按键拖拽窗口时缩至 8ms（120Hz）以降低拖拽跟手延迟。
  if(ev.type==='move'&&q.length===1){
    const gap=(desk.downBtns&&desk.downBtns.size)?8:16;
    if(!deskMoveTimer)deskMoveTimer=setTimeout(()=>{deskMoveTimer=0;deskFlush()},gap);
    return;
  }
  if(deskMoveTimer){clearTimeout(deskMoveTimer);deskMoveTimer=0}
  deskFlush();
}
// deskReleaseAllInputs 按「鼠标键 → 普通键 → 修饰键」顺序释放本端记录的全部按下态，
// 使用 force=true 绕过 #deskCtl.checked 检查，确保切换为只看不控、失焦或切后台时远端绝不卡键。
function deskReleaseAllInputs(){
  const rel=[];
  if(desk.downBtns&&desk.downBtns.size){
    const p=desk.lastPos||{x:0.5,y:0.5};
    const btns=Array.from(desk.downBtns);
    desk.downBtns.clear();
    for(const b of btns)rel.push({type:'up',x:p.x,y:p.y,button:deskBtn({button:b})});
  }
  if(desk.pressed.size){
    const plain=[],mods=[];
    for(const k of desk.pressed){
      if(DESK_KEY_MODS.includes(k))mods.push(k);else plain.push(k);
    }
    desk.pressed.clear();
    for(const k of plain)rel.push({type:'key_up',key:k});
    for(const k of mods)rel.push({type:'key_up',key:k});
  }
  if(rel.length){
    // 对端已进入只读锁定态时仅清空本地按下态，不再向只读对端发送注定失败的释放包。
    if(peerWebShare||peerHandshakeReadOnly||peerRuntimeReadOnly){
      desk.lastReleaseEvs=null;
      return;
    }
    // 保留最近一次尚未确认送达的抬起批次：若页面随即关闭导致 blur 触发的普通 fetch 被中止，
    // pagehide 可借此通过 keepalive:true 兜底重发。
    desk.lastReleaseEvs=rel.slice();
    desk.lastReleaseAt=performance.now();
    for(const ev of rel)deskPush(ev,true);
  }
}
// 对端是不是 macOS：只看 peer_host 末尾的系统字段（末字段是架构），与 peerHostIsWindows 同规则。
function peerHostIsDarwin(h){
  const f=String(h||'').trim().split(/\s+/);if(f.length<2)return false;
  const sys=f.slice(0,-1),d=x=>String(x||'').toLowerCase()==='darwin';
  return d(sys[sys.length-1])||(sys.length>=2&&d(sys[sys.length-2]));
}
// 快捷键：浏览器在捕获键盘时（全屏/焦点在画面）抓不到的几类组合键由按钮直接下发，
// 整套 按下…抬起 放在同一次 input 调用里发出，修饰键不会因为中途失败/断线而卡住。
// 键名取 Windows/Linux/macOS 三端后端都认的 Control/Alt/Meta/Shift/Tab/Escape 等；
// macOS 对端把 Control/Alt 换成 Meta（Cmd），与浏览器上的习惯一致。
const DESK_KEY_DEFAULTS=[
  {id:'ctrl-c',label:'Ctrl+C',keys:['Control','c']},
  {id:'ctrl-v',label:'Ctrl+V',keys:['Control','v']},
  {id:'alt-tab',label:'Alt+Tab',keys:['Alt','Tab']},
  {id:'win',label:'Win',keys:['Meta']},
  {id:'esc',label:'Esc',keys:['Escape']},
  {id:'lock',label:'锁屏',keys:['lock']}
];
const DESK_KEYS_STORE='ra-desk-keys';
const DESK_KEY_MODS=['Control','Alt','Shift','Meta','ControlRight','AltRight','ShiftRight','MetaRight'];
// 软键盘：一行一个物理键位，keys 为 data-key（下单键时直接追加到组合键），
// label 为按钮显示名，w 为宽度档位。修饰键标 mod，点一下按下（再点抬起）。
const DESK_SOFT_KB=[
  [{k:'Escape',l:'Esc'},{gap:1},{k:'F1'},{k:'F2'},{k:'F3'},{k:'F4'},{gap:.5},{k:'F5'},{k:'F6'},{k:'F7'},{k:'F8'},{gap:.5},{k:'F9'},{k:'F10'},{k:'F11'},{k:'F12'},{gap:.5},{k:'PrintScreen',l:'PrtSc'},{k:'ScrollLock',l:'ScrLk'},{k:'Pause'}],
  [{k:'\x60',l:'\x60'},{k:'1'},{k:'2'},{k:'3'},{k:'4'},{k:'5'},{k:'6'},{k:'7'},{k:'8'},{k:'9'},{k:'0'},{k:'-'},{k:'='},{k:'Backspace',l:'⌫',t:'Backspace',w:2},{gap:.5},{k:'Insert',l:'Ins'},{k:'Home'},{k:'PageUp',l:'PgUp'}],
  [{k:'Tab',l:'Tab',w:1.5},{k:'q'},{k:'w'},{k:'e'},{k:'r'},{k:'t'},{k:'y'},{k:'u'},{k:'i'},{k:'o'},{k:'p'},{k:'['},{k:']'},{k:'\\',w:1.5},{gap:.5},{k:'Delete',l:'Del'},{k:'End'},{k:'PageDown',l:'PgDn'}],
  [{k:'CapsLock',l:'Caps',w:1.75},{k:'a'},{k:'s'},{k:'d'},{k:'f'},{k:'g'},{k:'h'},{k:'j'},{k:'k'},{k:'l'},{k:';'},{k:"'"},{k:'Enter',l:'Enter',w:2.25},{gap:3.5}],
  [{k:'Shift',l:'Shift',w:2.25,mod:1},{k:'z'},{k:'x'},{k:'c'},{k:'v'},{k:'b'},{k:'n'},{k:'m'},{k:','},{k:'.'},{k:'/'},{k:'Shift',l:'Shift',w:2.75,mod:1},{gap:.5},{gap:1},{k:'ArrowUp',l:'↑'},{gap:1}],
  [{k:'Control',l:'Ctrl',w:1.25,mod:1},{k:'Meta',l:'Win',w:1.25,mod:1},{k:'Alt',l:'Alt',w:1.25,mod:1},{k:' ',l:'Space',w:6.25},{k:'AltRight',l:'Alt',t:'右 Alt（Right Alt）',w:1.25,mod:1},{k:'MetaRight',l:'Win',t:'右 Win（Right Win）',w:1.25,mod:1},{k:'ContextMenu',l:'Menu',w:1.25},{k:'ControlRight',l:'Ctrl',t:'右 Ctrl（Right Ctrl）',w:1.25,mod:1},{gap:.5},{k:'ArrowLeft',l:'←'},{k:'ArrowDown',l:'↓'},{k:'ArrowRight',l:'→'}]
];
const DESK_KEYS_FALLBACK=()=>DESK_KEY_DEFAULTS.map(d=>({id:d.id,label:d.label,keys:d.keys.slice()}));
// 美化键名：Control→Ctrl、Meta→Win 等，用于按钮与列表面板显示。
const DESK_KEY_NAMES={Control:'Ctrl',Alt:'Alt',Shift:'Shift',Meta:'Win',ControlRight:'R Ctrl',AltRight:'R Alt',ShiftRight:'R Shift',MetaRight:'R Win',ContextMenu:'Menu',Escape:'Esc',Backspace:'Backspace',Enter:'Enter',Tab:'Tab',CapsLock:'Caps',Delete:'Del',Insert:'Ins',PageUp:'PgUp',PageDown:'PgDn',PrintScreen:'PrtSc',ScrollLock:'ScrLk',Pause:'Pause',ArrowLeft:'←',ArrowUp:'↑',ArrowDown:'↓',ArrowRight:'→',' ':'Space'};
function deskKeyName(k){return DESK_KEY_NAMES[k]||(k.length===1?k.toUpperCase():k)}
function deskKeysLabel(keys){return keys.map(k=>k==='sas'?'Ctrl+Alt+Del':(k==='lock'?'锁屏':deskKeyName(k))).join('+')}
// 组合键合法性：sas 单独成项；否则必须含至少一个修饰键，或为单系统键（Esc/Tab/F1-24/方向键等）。
const DESK_FN_RE=/^F([1-9]|1[0-9]|2[0-4])$/;
// 系统保留键：Ctrl+Alt+Del 由安全桌面独占，普通 SendInput 伪造不了，只能走后端 SAS，
// 而 SAS 又要求 share 以服务方式运行 + 组策略放行，因此不作为快捷键提供。
// Win 键不在其列：注入 VK_LWIN 能正常弹出开始菜单。
const DESK_RESERVED={sas:'Ctrl+Alt+Del'};
function deskReservedReason(keys){
  for(const k of keys){
    if(DESK_RESERVED[k])return '「'+DESK_RESERVED[k]+'」是系统保留键，不能添加为快捷键：'+
      'Ctrl+Alt+Del 由系统安全桌面独占，普通注入伪造不了';
  }
  return '';
}
function deskKeysValid(keys){
  if(!keys.length)return '组合键不能为空';
  const reserved=deskReservedReason(keys);if(reserved)return reserved;
  if(keys.includes('lock'))return keys.length===1?'':'锁屏必须单独作为一项';
  const mods=keys.filter(k=>DESK_KEY_MODS.includes(k));
  const plain=keys.filter(k=>!DESK_KEY_MODS.includes(k));
  // 单按 Win 弹开始菜单是有效用法；其它修饰键不能单独成项。
  if(!plain.length&&!(keys.length===1&&(keys[0]==='Meta'||keys[0]==='MetaRight')))return '组合键必须包含一个非修饰键';
  if(new Set(keys).size!==keys.length)return '组合键里有重复按键';
  if(mods.length)return '';
  const k=keys[0];
  if(k==='Escape'||k==='Tab'||DESK_FN_RE.test(k)||/^Arrow/.test(k)||['Insert','Delete','Home','End','PageUp','PageDown','PrintScreen','ScrollLock','Pause','Backspace','ContextMenu','Meta','MetaRight'].includes(k))return '';
  return '组合键必须包含 Ctrl / Alt / Shift / Win，或使用 Esc、Tab、F1–F24 等系统键';
}
let deskKeySeq=0;
function deskKeyNewId(){return 'k'+(++deskKeySeq).toString(36)+Date.now().toString(36)}
function deskKeysLoad(){
  try{
    const v=JSON.parse(localStorage.getItem(DESK_KEYS_STORE)||'null');
    if(Array.isArray(v)){
      // 旧版本可能存过 SAS 项（已不支持，丢弃）、或用 Win+L 当锁屏（注入不生效，改成后端 lock）。
      let changed=false;
      const kept=v.filter(x=>x&&Array.isArray(x.keys)&&x.keys.length&&!deskReservedReason(x.keys))
        .map(x=>{
          let keys=x.keys.slice();
          if(keys.length===2&&(keys[0]==='Meta'||keys[0]==='MetaRight')&&keys[1]==='l'){keys=['lock'];changed=true}
          return{id:x.id||deskKeyNewId(),label:keys[0]==='lock'?'锁屏':(String(x.label||'')||deskKeysLabel(keys)),keys};
        });
      if(changed||kept.length!==v.length)setTimeout(()=>deskKeysSave(kept),0);
      return kept;
    }
  }catch(e){}
  return DESK_KEYS_FALLBACK();
}
function deskKeysSave(list){try{localStorage.setItem(DESK_KEYS_STORE,JSON.stringify(list))}catch(e){}}
let deskKeyList=deskKeysLoad();
// 对端不支持锁屏（如 Linux 无可用会话投递方式）时本次连接内禁用锁屏按钮。
let deskLockUnavailable=false;
// Ctrl+Alt+Del 走 sas.dll（SendSAS）：它根本不是一组按键，伪造 Ctrl/Alt/Delete 到不了
// 安全桌面，所以后端单独收到一个 type=sas 事件。其余组合键展开成 按下…抬起。
function deskComboEvents(id,darwin,keys){
  const item=deskKeyList.find(x=>x.id===id)||{};
  let src=(keys||item.keys||[]).slice();
  if(src.includes('sas'))return[{type:'sas'}];
  // 锁屏走系统接口（Windows LockWorkStation / macOS Ctrl+Cmd+Q）：Win+L 是安全序列，
  // 用普通按键注入不会真的锁屏，所以手动存的 Win+L 也一律映射成 lock。
  if(src.includes('lock')||(src.length===2&&(src[0]==='Meta'||src[0]==='MetaRight')&&src[1]==='l'))return[{type:'lock'}];
  // macOS 对端把首个修饰键 Control/Alt 换成 Cmd，与浏览器上的习惯一致。
  if(darwin&&src.length>1&&(src[0]==='Control'||src[0]==='ControlRight'||src[0]==='Alt'||src[0]==='AltRight'))src[0]='Meta';
  const ev=[];
  src.forEach(k=>ev.push({type:'key_down',key:k}));
  src.slice().reverse().forEach(k=>ev.push({type:'key_up',key:k}));
  return ev;
}
async function deskCombo(id){
  if(!connected||!$('#deskCtl').checked){deskToast('未连接或已关闭“允许操控”，无法发送快捷键');return false}
  const item=deskKeyList.find(x=>x.id===id);
  if(!item)return false;
  const darwin=peerHostIsDarwin(peerHost);
  desk.lastInput=performance.now();
  try{
    const r=await api('/api/call',{tool:'input',args:{display:+$('#deskDisp').value||0,events:deskComboEvents(id,darwin)}});
    if(!r.ok){
      if(/lock_unsupported/.test(String(r.error||''))){
        deskLockUnavailable=true;deskKeysRender();
        deskToast('对端系统不支持远程锁屏（Windows 走 LockWorkStation，macOS 用 Ctrl+Cmd+Q）',8000);return false;
      }
      if(isDeskReadOnlyErr(r.error)){
        lockDeskControlReadOnly(deskErrText(r.error));
        deskToast(deskErrText(r.error));return false;
      }
      deskToast('快捷键发送失败：'+deskErrText(r.error));return false;
    }
    return true;
  }catch(e){deskToast('快捷键发送失败：'+e);return false}
}
function deskKeysSync(){
  const on=connected&&$('#deskCtl').checked;
  const host=$('#deskKeyBtns');
  if(!host)return;
  Array.from(host.children).forEach(b=>{b.disabled=!on||b.dataset.unavailable==='1'});
}
// 渲染快捷键按钮：配置一变就重建，按钮 id 只用于定位（不依赖固定值）。
function deskKeysRender(){
  const host=$('#deskKeyBtns');if(!host)return;
  host.innerHTML='';
  if(!deskKeyList.length){const e=document.createElement('span');e.className='dk-keys-empty';e.textContent='未设置快捷键';host.appendChild(e);deskKeysSync();return}
  let needSave=false;
  deskKeyList.forEach(item=>{
    if(!item.id){item.id=deskKeyNewId();needSave=true}
    const b=document.createElement('button');
    b.type='button';b.className='dk-btn';b.dataset.keyId=item.id;
    const darwin=peerHostIsDarwin(peerHost);
    b.textContent=item.label;
    const keys=item.keys;
    let hint='';
    let unavailable=false;
    if(keys.includes('lock')){
      hint=deskLockUnavailable?'（对端系统不支持远程锁屏）':'';
      unavailable=deskLockUnavailable;
    }else if(keys.includes('sas')){
      // 旧配置遗留的 SAS 项：不再提供按钮，提示删除。
      hint='（Ctrl+Alt+Del 已不再作为快捷键，请删除）';unavailable=true;
    }else if(darwin&&keys.length>1&&(keys[0]==='Control'||keys[0]==='Alt')){
      hint='（macOS 对端为 Cmd+'+deskKeysLabel(keys.slice(1))+'）';
    }
    b.title='发送 '+deskKeysLabel(keys)+hint;
    if(unavailable)b.dataset.unavailable='1';
    b.onclick=()=>{deskCombo(item.id).then(()=>{const k=$('#deskKb');if(k&&k.focus)k.focus()})};
    host.appendChild(b);
  });
  if(needSave)deskKeysSave(deskKeyList);
  deskKeysSync();
}
// 同一时刻只跑一轮 flush：先 push 后 return —— 若在发送过程中又有事件进来，
// 这一轮会在发送完后接着把新排进队列的事件发掉，不会永远卡在「翻页」上。
async function deskFlush(){
  if(desk.sending)return;
  if(desk.flushRetryTimer){clearTimeout(desk.flushRetryTimer);desk.flushRetryTimer=0}
  desk.sending=true;
  let needRetry=false;
  try{
    while(desk.queue.length){
      const evs=desk.queue.splice(0,100);
      const args={display:+$('#deskDisp').value||0,events:evs};
      const r=await api('/api/desktop/input',args);
      // 早先批次迟到的明确失败：只提示一次，不影响本批结论，也不动队列。
      // 成功、丢弃、失败三种响应都可能带着它，所以先处理再分支。
      if(r.notice){
        if(isDeskReadOnlyErr(r.notice)){
          lockDeskControlReadOnly(deskErrText(r.notice));
          deskToast(deskErrText(r.notice));
          desk.queue=[];
          desk.lastReleaseEvs=null;
          break;
        }
        deskToast(deskErrText(r.notice));
      }
      if(r.ok){
        desk.flushRetries=0;
        if(!desk.queue.length)desk.lastReleaseEvs=null;
        continue;
      }
      if(isDeskReadOnlyErr(r.error)){
        lockDeskControlReadOnly(deskErrText(r.error));
        deskToast(deskErrText(r.error));
        desk.queue=[];
        desk.lastReleaseEvs=null;
        break;
      }
      // 后端显式标记连接已断时按确定失败处理：不依赖错误文案匹配，文案改了也不会静默。
      const unk=!r.conn_lost&&deskInputUnknown(r.error);
      if(unk){
        // 结果未知（只有旧版后端会把 15 秒超时当成失败回给浏览器）：可能已生效，
        // 不弹错误（慢链路上每批都弹会刷屏），也不丢后面还没发的按键。
        // 只给「本批内按下了却没能抬起」的键补抬起（批内已成对的不要再补，否则远端
        // 会收到多余的 up，在修饰键/拖拽场景可能误放）；补的抬起插在队首，
        // 排在后续新按键之前，避免迟到的 up 把用户重新按下的键又放掉。
        const held=new Map();
        evs.forEach(x=>{
          if(x.type==='down'&&x.button)held.set('b'+x.button,x);
          else if(x.type==='up'&&x.button)held.delete('b'+x.button);
          else if(x.type==='key_down'&&x.key)held.set('k'+x.key,x);
          else if(x.type==='key_up'&&x.key)held.delete('k'+x.key);
        });
        const rel=[];
        held.forEach((x,k)=>rel.push(k[0]==='b'?{type:'up',x:x.x,y:x.y,button:x.button}:{type:'key_up',key:x.key}));
        if(rel.length)desk.queue.unshift(...rel);
        needRetry=true;
        break;
      }
      // 确定失败（含连接已断）：后面照发也是同样结局，只保留抬起事件避免远端卡键。
      deskToast(deskErrText(r.error));
      desk.queue=desk.queue.filter(x=>x.type==='up'||x.type==='key_up');
      if(!r.conn_lost)needRetry=true;
      break;
    }
  }finally{
    desk.sending=false;
    if(needRetry&&connected&&desk.queue.length&&desk.flushRetries<3&&!desk.flushRetryTimer){
      desk.flushRetries++;
      desk.flushRetryTimer=setTimeout(()=>{desk.flushRetryTimer=0;if(connected&&desk.queue.length)deskFlush()},300);
    }
  }
}
(function(){
  const cv=$('#deskCv'),kb=$('#deskKb');
  cv.addEventListener('mousemove',e=>{const p=deskPos(e);desk.lastPos=p;deskPush({type:'move',x:p.x,y:p.y})});
  cv.addEventListener('mousedown',e=>{kb.focus();e.preventDefault();if(!$('#deskCtl').checked)return;(desk.downBtns=desk.downBtns||new Set()).add(e.button);const p=deskPos(e);desk.lastPos=p;deskPush({type:'down',x:p.x,y:p.y,button:deskBtn(e)})});
  const upHandler=e=>{e.preventDefault();const p=deskPos(e);desk.lastPos=p;deskPush({type:'up',x:p.x,y:p.y,button:deskBtn(e)})};
  window.addEventListener('mouseup',e=>{if(desk.downBtns&&desk.downBtns.has(e.button)){desk.downBtns.delete(e.button);upHandler(e)}});
  cv.addEventListener('contextmenu',e=>e.preventDefault());
  cv.addEventListener('wheel',e=>{e.preventDefault();const p=deskPos(e);const dy=Math.max(-1200,Math.min(1200,Math.round(e.deltaY*1.2)));if(dy)deskPush({type:'wheel',x:p.x,y:p.y,dy:dy})},{passive:false});
  kb.addEventListener('keydown',e=>{if(e.isComposing||e.key==='Process')return;
    if(!$('#deskCtl').checked)return;
    e.preventDefault();
    const k=deskMapKey(e);
    if(!k)return;
    // 修饰键按住不放时浏览器会持续触发 repeat keydown，过滤掉重复按下以减少噪声与误判。
    if(e.repeat&&DESK_KEY_MODS.includes(k))return;
    desk.pressed.add(k);deskPush({type:'key_down',key:k});
  });
  kb.addEventListener('keyup',e=>{
    if(!$('#deskCtl').checked)return;
    e.preventDefault();
    const k=deskMapKey(e);
    if(!k||!desk.pressed.has(k))return;
    desk.pressed.delete(k);deskPush({type:'key_up',key:k});
  });
  // 「键盘已捕获」提示 3 秒后自动淡出隐藏，不遮挡左上角画面；失焦或重新聚焦时重置。
  let hintHideTimer=0;
  const clearHintHide=()=>{if(hintHideTimer){clearTimeout(hintHideTimer);hintHideTimer=0}const h=$('#deskHint');if(h)h.classList.remove('auto-hide')};
  kb.addEventListener('focus',()=>{
    clearHintHide();
    if($('#deskCtl').checked){
      hintHideTimer=setTimeout(()=>{hintHideTimer=0;const h=$('#deskHint');if(h&&document.activeElement===kb&&$('#deskCtl').checked)h.classList.add('auto-hide')},3000);
    }
  });
  // 失焦或窗口失焦时把还按着的键鼠都按安全顺序抬起，防止对端卡键/拖拽锁死
  kb.addEventListener('blur',()=>{clearHintHide();deskReleaseAllInputs()});
  window.addEventListener('blur',()=>{clearHintHide();deskReleaseAllInputs()});
  // 页面关闭/刷新时无法等待常规异步 flush：合并当前按住键鼠、队列中残留抬起事件以及
  // 刚由 blur/visibilitychange 发出但尚未确认送达的抬起批次，统一走 keepalive POST 兜底释放。
  window.addEventListener('pagehide',()=>{
    clearHintHide();
    if(!connected)return;
    const evs=[];
    if(desk.downBtns&&desk.downBtns.size){
      const p=desk.lastPos||{x:0.5,y:0.5};
      for(const b of desk.downBtns)evs.push({type:'up',x:p.x,y:p.y,button:deskBtn({button:b})});
      desk.downBtns.clear();
    }
    if(desk.pressed.size){
      const plain=[],mods=[];
      for(const k of desk.pressed){if(DESK_KEY_MODS.includes(k))mods.push(k);else plain.push(k)}
      desk.pressed.clear();
      for(const k of plain)evs.push({type:'key_up',key:k});
      for(const k of mods)evs.push({type:'key_up',key:k});
    }
    if(desk.queue.length){
      const rest=[];
      for(const x of desk.queue){
        if(x.type==='up'||x.type==='key_up')evs.push(x);
        else rest.push(x);
      }
      desk.queue=rest;
    }
    if(!evs.length&&desk.lastReleaseEvs&&desk.lastReleaseEvs.length&&performance.now()-desk.lastReleaseAt<2000){
      evs.push(...desk.lastReleaseEvs);
    }
    desk.lastReleaseEvs=null;
    if(!evs.length||typeof fetch!=='function')return;
    try{
      const p=fetch('/api/desktop/input',{
        method:'POST',
        keepalive:true,
        headers:{'Content-Type':'application/json','X-Auth-Token':TOKEN},
        body:JSON.stringify({display:+$('#deskDisp').value||0,events:evs})
      });
      if(p&&p.catch)p.catch(()=>{});
    }catch{}
  });
  // 浏览器切后台标签页/最小化时：先释放按住键鼠；若未在录屏则暂停拉流省带宽/CPU，切回前台秒级恢复
  document.addEventListener('visibilitychange',()=>{
    if(document.hidden===true){
      clearHintHide();
      deskReleaseAllInputs();
      if(connected&&activeTab==='desk'&&desk.running&&!(deskRec&&deskRec.active)){
        desk.pausedByHidden=true;
        deskAbort();
      }
    }else if(document.hidden===false&&desk.pausedByHidden){
      desk.pausedByHidden=false;
      if(connected&&activeTab==='desk'&&!desk.running)deskStart();
    }
  });
})();
// 工具栏交互：适应/原始大小、全屏、只看不控
(function(){
  const view=$('#desk-view');
  const fit=$('#deskFit');
  fit.onclick=()=>{
    const actual=!view.classList.contains('actual');
    view.classList.toggle('actual',actual);
    fit.setAttribute('aria-pressed',String(actual));
    $('#deskFitTxt').textContent=actual?'原始大小':'适应窗口';
    deskLayout();
  };
  if(window.ResizeObserver)new ResizeObserver(()=>deskLayout()).observe(view);else window.addEventListener('resize',deskLayout);
  const box=$('#desk-box'),bar=$('#desk-bar'),full=$('#deskFull');
  if(!box.requestFullscreen)full.style.display='none';
  full.onclick=()=>{if(document.fullscreenElement)document.exitFullscreen();else box.requestFullscreen().catch(e=>deskToast('无法进入全屏: '+e))};
  const recBtn=$('#deskRec');if(recBtn)recBtn.onclick=()=>deskRecToggle();
  const shotBtn=$('#deskShot');
  if(shotBtn)shotBtn.onclick=()=>{
    const cv=$('#deskCv');
    const stv=$('#desk-view').dataset.s;
    if(!cv||!cv.width||!cv.height||(stv!=='live'&&stv!=='resume')){deskToast('暂无画面可截屏');return}
    cv.toBlob(blob=>{
      if(!blob){deskToast('截屏失败');return}
      const host=(peerHost||'remote').split(' ')[0].replace(/[^a-zA-Z0-9._@-]+/g,'_');
      const a=document.createElement('a');a.href=URL.createObjectURL(blob);
      a.download=host+'-'+new Date().toISOString().replace(/[:.]/g,'-')+'.png';
      a.click();setTimeout(()=>URL.revokeObjectURL(a.href),4000);
      deskToast('截屏已保存');
    },'image/png');
  };
  let deskDropHost='',deskDropDir='';
  async function resolveDeskUploadDir(){
    if(peerWebShare)return '/';
    if(deskDropDir&&deskDropHost&&deskDropHost===peerHost)return deskDropDir;
    const win=peerHostIsWindows(peerHost);
    // Linux 桌面目录可能是 ~/Desktop 或中文系统的 ~/桌面，且非交互式 sh 通常未导出 XDG_DESKTOP_DIR；
    // 优先 xdg-user-dir DESKTOP / user-dirs.dirs，并确认目标目录真实存在，最后回退 $HOME 或 /tmp。
    const unixScript=[
      'd=""',
      'if command -v xdg-user-dir >/dev/null 2>&1; then d=$(xdg-user-dir DESKTOP 2>/dev/null || true); fi',
      'if [ -z "$d" ] && [ -r "${XDG_CONFIG_HOME:-$HOME/.config}/user-dirs.dirs" ]; then d=$(sed -n \'s/^XDG_DESKTOP_DIR="\\(.*\\)"$/\\1/p\' "${XDG_CONFIG_HOME:-$HOME/.config}/user-dirs.dirs" | head -n 1 | sed "s|\\$HOME|$HOME|g"); fi',
      'for c in "$d" "$XDG_DESKTOP_DIR" "$HOME/Desktop" "$HOME/桌面" "$HOME" "/tmp"; do if [ -n "$c" ] && [ -d "$c" ]; then printf "%s" "$c"; exit 0; fi; done',
      'printf "/tmp"'
    ].join('; ');
    const r=await api('/api/call',{tool:'exec',args:win
      ?{argv:['powershell','-NoProfile','-Command','[Environment]::GetFolderPath("Desktop")'],timeout_ms:5000}
      :{argv:['sh','-c',unixScript],timeout_ms:5000}});
    const dir=(r.ok?execResultText(r):'').replace(/[\r\n]+/g,'').trim();
    const valid=dir&&(win?/^[A-Za-z]:[\\\/]|^\\\\/.test(dir):dir.startsWith('/'));
    if(valid){deskDropHost=peerHost;deskDropDir=dir;return dir}
    return win?'C:\\Users\\Public\\Desktop':'/tmp';
  }
  async function deskUploadFiles(fileList){
    if(!connected||!fileList||!fileList.length)return;
    desk.uploading=(desk.uploading||0)+1;
    try{
      const dir=await resolveDeskUploadDir();
      // 128 KiB 原始块经 base64+AEAD 后约 228 KiB（~164 个 UDP 包），可落进单个 P2P 发送窗口
      // （maxInflight=256），不长时间死占 P2PConn 写锁，保证上传期间键鼠与桌面流仍可穿插响应。
      const CH=128*1024;
      for(const file of fileList){
        const safeName=String(file.name||'upload.bin').replace(/[\\\/]+/g,'_');
        const remotePath=joinRemote(dir,safeName);
        deskToast('上传中: '+file.name+' (0%)');
        let ok=true,errMsg='';
        try{
          let full=null,size=typeof file.size==='number'?file.size:-1;
          if(size<0){full=new Uint8Array(await file.arrayBuffer());size=full.length}
          if(!connected){ok=false;errMsg='连接已断开'}
          else if(size<=CH){
            const chunk=full||await readFileSlice(file,0,size);
            const r=await api('/api/call',{tool:'write_file',args:{path:remotePath,content:b64FromBytes(chunk),create:true}});
            if(!r.ok){ok=false;errMsg=r.error||'上传失败'}
          }else{
            for(let off=0;off<size;off+=CH){
              if(!connected){ok=false;errMsg='连接已断开';break}
              const end=Math.min(size,off+CH);
              const chunk=full?full.subarray(off,end):await readFileSlice(file,off,end);
              const args={path:remotePath,content:b64FromBytes(chunk)};
              // 同时携带 at 与 append：新版 share 走 WriteAt，旧版 share 忽略未知 at 后走 O_APPEND。
              if(off===0)args.create=true;else{args.at=off;args.append=true}
              const r=await api('/api/call',{tool:'write_file',args});
              if(!r.ok){ok=false;errMsg=r.error||'上传失败';break}
              const pct=Math.min(100,Math.round((end/Math.max(1,size))*100));
              deskToast('上传中: '+file.name+' ('+pct+'%)');
            }
          }
        }catch(e){ok=false;errMsg='读取本地文件失败（暂不支持直接拖入文件夹）: '+String((e&&e.message)||e)}
        if(ok){deskToast('已上传到: '+remotePath);termLog('<span class="ok">远程桌面上传完成: '+esc(remotePath)+'</span>')}
        else{deskToast('上传失败: '+errMsg);termLog('<span class="err">远程桌面上传失败: '+esc(errMsg)+'</span>')}
      }
    }finally{desk.uploading=Math.max(0,(desk.uploading||1)-1)}
  }
  const upBtn=$('#deskUpload'),fileIn=$('#deskFileIn');
  if(upBtn&&fileIn){
    upBtn.onclick=()=>{if(!connected){deskToast('尚未连接对端');return}fileIn.value='';fileIn.click()};
    fileIn.onchange=()=>{if(fileIn.files&&fileIn.files.length)deskUploadFiles(Array.from(fileIn.files))};
  }
  view.addEventListener('dragover',e=>{if(!connected)return;e.preventDefault();view.classList.add('dragover')});
  view.addEventListener('dragleave',e=>{if(e.target===view)view.classList.remove('dragover')});
  view.addEventListener('drop',e=>{e.preventDefault();view.classList.remove('dragover');if(connected&&e.dataTransfer&&e.dataTransfer.files&&e.dataTransfer.files.length)deskUploadFiles(Array.from(e.dataTransfer.files))});
  let fsHideTimer=null,fsHoverBar=false;
  const fsSelectFocused=()=>{const ae=document.activeElement;return !!(ae&&bar.contains(ae)&&ae.tagName==='SELECT')};
  const fsShowBar=()=>{if(document.fullscreenElement!==box)return;bar.classList.remove('fs-hide');if(fsHideTimer){clearTimeout(fsHideTimer);fsHideTimer=null}};
  const fsArmHide=()=>{const inf=$('#deskInfo');if(document.fullscreenElement!==box||fsHoverBar||fsSelectFocused()||(inf&&!inf.hidden))return;if(fsHideTimer)clearTimeout(fsHideTimer);fsHideTimer=setTimeout(()=>{const inf2=$('#deskInfo');if(document.fullscreenElement===box&&!fsHoverBar&&!fsSelectFocused()&&(!inf2||inf2.hidden))bar.classList.add('fs-hide')},1500)};
  bar.addEventListener('mouseenter',()=>{fsHoverBar=true;fsShowBar()});
  bar.addEventListener('mouseleave',()=>{fsHoverBar=false;fsArmHide()});
  bar.addEventListener('focusin',()=>{if(fsSelectFocused())fsShowBar()});
  bar.addEventListener('focusout',()=>{setTimeout(fsArmHide,0)});
  ['#deskW','#deskFps'].forEach(sel=>{const el=$(sel);if(el)el.addEventListener('change',()=>{if(document.fullscreenElement===box){try{el.blur()}catch{}const k=$('#deskKb');if(k&&k.focus)k.focus();fsArmHide()}})});
  box.addEventListener('mousemove',e=>{if(document.fullscreenElement!==box)return;if(e.clientY<=10){fsShowBar()}else if(!fsHoverBar&&!bar.classList.contains('fs-hide')&&!fsHideTimer){fsArmHide()}});
  document.addEventListener('fullscreenchange',()=>{
    const inFs=document.fullscreenElement===box;
    full.lastChild.textContent=inFs?'退出全屏':'全屏';
    if(inFs){fsShowBar();fsArmHide()}else{if(fsHideTimer){clearTimeout(fsHideTimer);fsHideTimer=null}fsHoverBar=false;bar.classList.remove('fs-hide')}
    const w=$('#deskWho');if(w&&peerHost)w.textContent=peerHost.split(' ')[0];
    deskLayout();
    if(navigator.keyboard){
      if(inFs&&navigator.keyboard.lock){navigator.keyboard.lock(['AltLeft','AltRight','Tab','MetaLeft','MetaRight','Escape']).catch(()=>{})}
      else if(!inFs&&navigator.keyboard.unlock){try{navigator.keyboard.unlock()}catch{}}
    }
  });
  const ctl=$('#deskCtl');
  const syncCtl=()=>{if(!ctl.checked)deskReleaseAllInputs();view.classList.toggle('ro',!ctl.checked);const h=$('#deskHint');if(h&&!ctl.checked)h.classList.remove('auto-hide');deskKeysSync()};
  ctl.addEventListener('change',syncCtl);syncCtl();
})();


// 快捷键编辑面板：录制（按下组合键）+ 软键盘点选 + 增删，配置存本机 localStorage。
(function(){
  const panel=$('#deskKeysPanel'),openBtn=$('#deskKeysEdit'),closeBtn=$('#deskKeysClose');
  if(!panel||!openBtn)return;
  let open=false,recording=false,recKeys=[],pending=[];
  const capEl=$('#deskKeyCapture'),capTxt=$('#deskKeyCaptureTxt'),capMsg=$('#deskKeyCaptureMsg'),
    listEl=$('#deskKeyList'),kbEl=$('#deskKbSoft'),errEl=$('#deskKeysErr');
  function setErr(s){if(errEl)errEl.textContent=s||''}
  // 浏览器 KeyboardEvent → 后端认的键名，修饰键统一成 Control/Alt/Shift/Meta。
  function toKeyList(e){
    const c=e.code||'';
    const special={ControlLeft:'Control',AltLeft:'Alt',ShiftLeft:'Shift',MetaLeft:'Meta',ControlRight:'ControlRight',AltRight:'AltRight',ShiftRight:'ShiftRight',MetaRight:'MetaRight'};
    if(special[c])return special[c];
    if(c.startsWith('Key')&&c.length===4)return c[3].toLowerCase();
    if(c.startsWith('Digit')&&c.length===6)return c[5];
    if(c.startsWith('Numpad')&&c.length===7&&c[6]>='0'&&c[6]<='9')return c[6];
    if(c==='Space')return ' ';
    return e.key||'';
  }
  function renderCapture(){
    if(recording){capEl.classList.add('on');capTxt.textContent='录制中…';capMsg.textContent='按下组合键（Esc 取消录制）';return}
    capEl.classList.remove('on');
    capTxt.textContent=recKeys.length?deskKeysLabel(recKeys):'录制';
    capMsg.textContent=recKeys.length?'点「添加」保存这张组合键':'点此并按下组合键';
  }
  function syncModButtons(){
    if(!kbEl)return;
    Array.from(kbEl.querySelectorAll('.mod')).forEach(b=>b.classList.toggle('pressed',pending.includes(b.dataset.key)));
  }
  function renderList(){
    if(!listEl)return;
    listEl.innerHTML='';
    if(!deskKeyList.length){listEl.innerHTML='<span class="empty">还没有快捷键，用下面的软键盘或录制添加</span>';return}
    deskKeyList.forEach(item=>{
      const row=document.createElement('span');row.className='row';
      const nm=document.createElement('span');nm.className='nm';nm.textContent=item.label;row.appendChild(nm);
      const sub=deskKeysLabel(item.keys);
      if(sub!==item.label){const lb=document.createElement('span');lb.className='lb';lb.textContent='('+sub+')';row.appendChild(lb)}
      const del=document.createElement('button');del.type='button';del.className='del';del.title='删除';del.textContent='×';
      del.onclick=()=>{deskKeyList=deskKeyList.filter(x=>x!==item);deskKeysSave(deskKeyList);deskKeysRender();renderList();setErr('')};
      row.appendChild(del);
      listEl.appendChild(row);
    });
  }
  function renderKb(){
    if(!kbEl)return;
    kbEl.innerHTML='';
    DESK_SOFT_KB.forEach(rowDef=>{
      const row=document.createElement('div');row.className='krow';
      rowDef.forEach(def=>{
        const c=document.createElement('span');c.className='kcell';
        c.style.setProperty('--t',String(Math.round((def.gap!=null?def.gap:(def.w||1))*4)));
        if(!def.gap){
          const b=document.createElement('button');b.type='button';b.className='k'+(def.mod?' mod':'');
          b.dataset.key=def.k;b.textContent=def.l||def.k;
          b.title=def.t||(def.k===' '?'Space':def.k);
          b.onclick=()=>onSoftKey(def.k,!!def.mod);
          c.appendChild(b);
        }
        row.appendChild(c);
      });
      kbEl.appendChild(row);
    });
  }
  function onSoftKey(k,isMod){
    if(DESK_RESERVED[k]){setErr(deskReservedReason([k]));return}
    if(!isMod){
      // 非修饰键：替换 pending 里的旧非修饰键，最多一个。
      pending=pending.filter(x=>DESK_KEY_MODS.includes(x));
      pending.push(k);
    }else{
      const at=pending.indexOf(k);
      if(at>=0)pending.splice(at,1);else pending.push(k);
    }
    recKeys=pending.slice();
    syncModButtons();renderCapture();setErr('');
  }
  function clearPending(){pending=[];recKeys=[];syncModButtons();renderCapture();setErr('')}
  function toggleRecord(){recording=!recording;if(recording){pending=[];recKeys=[];syncModButtons()}renderCapture();if(recording)capEl.focus()}
  function onRecordKey(e){
    if(!recording)return;
    e.preventDefault();e.stopPropagation();
    if(e.key==='Escape'&&!e.ctrlKey&&!e.altKey&&!e.metaKey&&!e.shiftKey){recording=false;clearPending();return}
    const k=toKeyList(e);
    if(!k)return;
    if(DESK_RESERVED[k]){setErr(deskReservedReason([k]));return}
    if(!recKeys.includes(k))recKeys.push(k);
    pending=recKeys.slice();
    syncModButtons();
    if(!DESK_KEY_MODS.includes(k))recording=false; // 按下最后那个非修饰键即完成录制
    renderCapture();
  }
  function addCurrent(){
    let keys=recKeys.slice();
    if(keys.length===3&&keys.slice().sort().join(',')==='Alt,Control,Delete'){
      setErr('「Ctrl+Alt+Del」是系统保留键，不能作为快捷键');return;
    }
    // Win+L 的意图就是锁屏：统一存成 lock，实际发送走系统锁屏接口。
    if(keys.length===2&&(keys[0]==='Meta'||keys[0]==='MetaRight')&&keys[1]==='l')keys=['lock'];
    const bad=deskKeysValid(keys);
    if(bad){setErr(bad);return}
    const label=deskKeysLabel(keys);
    if(deskKeyList.some(x=>deskKeysLabel(x.keys)===label)){setErr('这个组合键已经存在');return}
    deskKeyList=deskKeyList.concat([{id:deskKeyNewId(),label,keys}]);
    deskKeysSave(deskKeyList);deskKeysRender();renderList();clearPending();
  }
  const addBtn=$('#deskKeysAdd'),clearBtn=$('#deskKeysClear'),resetBtn=$('#deskKeysReset');
  if(addBtn)addBtn.onclick=addCurrent;
  if(clearBtn)clearBtn.onclick=clearPending;
  if(resetBtn)resetBtn.onclick=()=>{deskKeyList=DESK_KEYS_FALLBACK();deskKeysSave(deskKeyList);deskKeysRender();renderList();clearPending()};
  if(closeBtn)closeBtn.onclick=()=>close();
  capEl.addEventListener('click',toggleRecord);
  capEl.addEventListener('keydown',e=>{
    if(recording){onRecordKey(e);return}
    if(e.key==='Enter'||e.key===' '){e.preventDefault();toggleRecord()}
  });
  document.addEventListener('keydown',e=>{if(recording)onRecordKey(e)},true);
  function openPanel(){
    open=true;panel.hidden=false;openBtn.setAttribute('aria-expanded','true');
    renderList();renderKb();renderCapture();setErr('');
  }
  function close(){open=false;recording=false;panel.hidden=true;openBtn.setAttribute('aria-expanded','false');clearPending()}
  openBtn.onclick=e=>{e.stopPropagation();open?close():openPanel()};
  panel.addEventListener('click',e=>e.stopPropagation());
  document.addEventListener('click',()=>{if(open&&!recording)close()});
  document.addEventListener('keydown',e=>{if(e.key==='Escape'&&open&&!recording)close()});
  document.addEventListener('fullscreenchange',()=>{if(open)close()});
  deskKeysRender();
})();

// 工具栏：第二排默认收起，信号胶囊显示连接时长与链路状态，点击展开连接详情
(function(){
  const bar=$('#desk-bar'),more=$('#deskMore'),sig=$('#deskSig'),info=$('#deskInfo'),clock=$('#deskClock');
  let moreOpen=false;
  const setOpen=open=>{moreOpen=open;bar.classList.toggle('more-open',open);more.setAttribute('aria-expanded',String(open));more.dataset.open=String(open);$('#deskMoreTxt').textContent=open?'收起':'更多';deskLayout()};
  more.onclick=e=>{e.stopPropagation();setOpen(!moreOpen)};
  const ENC={1:'软编 x264/x265',2:'硬编 NVENC',3:'硬编 QSV',4:'硬编 AMF',5:'硬编 MediaFoundation',6:'硬编 VideoToolbox',7:'硬编 VAAPI',8:'硬编 V4L2'};
  const CAP={1:'DXGI 桌面复制',2:'GDI BitBlt',3:'X11（SHM/XDamage）',4:'Wayland（wlr-screencopy）',5:'ScreenCaptureKit',6:'CoreGraphics'};
  const lossPct=()=>{const t=desk.seqGot+desk.seqGap;return t?desk.seqGap*100/t:0};
  function fmtRate(bps){
    if(!bps)return '—';
    const v=bps>=1048576?(bps/1048576).toFixed(1)+' MB/s':(bps/1024).toFixed(0)+' KB/s';
    return v+' · '+(bps*8/1e6).toFixed(1)+' Mbps';
  }
  function clockText(){
    if(!desk.sessStart)return '00:00:00';
    const s=Math.max(0,Math.floor((Date.now()-desk.sessStart)/1000)),p=n=>String(n).padStart(2,'0');
    return p(Math.floor(s/3600))+':'+p(Math.floor(s%3600/60))+':'+p(s%60);
  }
  function signalLevel(){
    const st=$('#desk-view').dataset.s;
    if(!connected||st==='idle')return 'idle';
    if(st==='error')return 'bad';
    const loss=lossPct();
    if(loss>=60||desk.rtt>=200)return 'bad';
    if(loss>=25||desk.rtt>=80)return 'warn';
    return 'ok';
  }
  function codecText(){
    if(desk.mode==='JPEG')return 'JPEG（软件编码）';
    const enc=ENC[desk.encId]||'编码器未知';
    const dec=desk.dec[desk.mode==='H.265'?'h265':(desk.mode==='H.264'?'h264':'')];
    return enc+(dec==='hw'?' · 浏览器硬解':(dec==='sw'?' · 浏览器软解':''));
  }
  function row(k,v,cls){return '<div class="row"><span class="k">'+esc(k)+'</span><span class="v '+(cls||'')+'">'+esc(v)+'</span></div>'}
  function rows(){
    const loss=lossPct(),hasLoss=desk.seqGot+desk.seqGap>0;
    const lossCls=!hasLoss?'':(loss>=60?'bad':(loss>=25?'warn':'good'));
    const rttCls=!desk.rtt?'':(desk.rtt>=200?'bad':(desk.rtt>=80?'warn':'good'));
    const rtcOn=!!(rtcDirect&&rtcDirect.open);
    const chanText=rtcOn?(rtcDirect.pathType==='lan'?'WebRTC 局域网直连':'WebRTC P2P 直连'):(protoDatagram?'QUIC 数据报':'可靠流 / 中继');
    return '<div class="hd"><span>连接状态</span><button type="button" class="x" id="deskInfoX" aria-label="关闭">×</button></div>'+
      row('远端系统',peerHost||'—')+row('传输通道',chanText,rtcOn?'good':'')+row('网络延时',desk.rtt?desk.rtt+' ms':'—',rttCls)+
      row('帧延时',desk.procMs?desk.procMs+' ms':'—')+
      row('丢帧率',hasLoss?loss.toFixed(1)+'%（背压跳帧）':'—',lossCls)+
      row('实时帧率',desk.fps?desk.fps+' fps':'—')+
      row('画面分辨率',desk.res||'—')+
      row('带宽占用',fmtRate(desk.bps))+
      '<div class="sep"></div>'+
      row('编解码器',codecText())+row('编码模式',desk.mode||'—')+row('采集方式',CAP[desk.capId]||'未知');
  }
  function place(){
    const r=sig.getBoundingClientRect();
    info.style.left=Math.max(8,Math.min(window.innerWidth-366,r.left-8))+'px';
    info.style.top=Math.min(Math.max(8,window.innerHeight-300),r.bottom+8)+'px';
  }
  function fmtBitrate(bps){
    if(!bps)return '—';
    const mbps=bps*8/1e6;
    if(mbps>=1)return mbps.toFixed(1)+' Mbps';
    return Math.round(bps*8/1000)+' Kbps';
  }
  function renderHud(){
    const hud=$('#deskHud');if(!hud)return;
    const lv=signalLevel();
    hud.dataset.s=lv;
    const mEl=$('#deskHudMode'),rEl=$('#deskHudRes'),rttEl=$('#deskHudRtt'),fpsEl=$('#deskHudFps'),bitEl=$('#deskHudBit');
    if(mEl)mEl.textContent=desk.mode||'—';
    const rw=desk.cw||desk.sw||0,rh=desk.ch||desk.sh||0;
    if(rEl)rEl.textContent=(rw&&rh)?(rw+'×'+rh):(desk.res||'—');
    if(rttEl){
      const rtt=desk.rtt;
      const hasRtt=typeof rtt==='number'&&isFinite(rtt)&&(rtt>0||(rtt===0&&desk.rttKnown));
      rttEl.textContent=hasRtt?(rtt+' ms'):'— ms';
      rttEl.className='hd-rtt'+(!hasRtt?'':(rtt>=200?' bad':(rtt>=80?' warn':' good')));
    }
    if(fpsEl)fpsEl.textContent=desk.fps?(desk.fps+' fps'):'— fps';
    if(bitEl)bitEl.textContent=fmtBitrate(desk.bps);
  }
  deskRenderHud=renderHud;
  function render(){renderHud();if(info.hidden)return;info.innerHTML=rows();const x=$('#deskInfoX');if(x)x.onclick=()=>hide()}
  let netTimer=0,netBusy=false;
  async function refreshNet(){
    if(netBusy)return;
    if(rtcDirect&&rtcDirect.open&&rtcDirect.rttMs>0)return;
    netBusy=true;
    try{
      const r=await api('/api/status',{});
      if(rtcDirect&&rtcDirect.open&&rtcDirect.rttMs>0)return;
      if(r&&typeof r.latency_ms==='number'){desk.rtt=r.latency_ms;desk.rttKnown=true;renderHud();if(!info.hidden)render()}
    }finally{netBusy=false}
  }
  function show(){if(!connected){deskToast('尚未连接对端');return}info.hidden=false;sig.setAttribute('aria-expanded','true');place();render();refreshNet();if(!netTimer)netTimer=setInterval(refreshNet,3000)}
  function hide(){info.hidden=true;sig.setAttribute('aria-expanded','false');if(netTimer){clearInterval(netTimer);netTimer=0}}
  sig.onclick=e=>{e.stopPropagation();info.hidden?show():hide()};
  info.onclick=e=>e.stopPropagation();
  document.addEventListener('click',()=>{if(!info.hidden)hide()});
  document.addEventListener('keydown',e=>{if(e.key==='Escape'&&!info.hidden)hide()});
  window.addEventListener('resize',()=>{if(!info.hidden)place()});
  document.addEventListener('fullscreenchange',()=>{if(!info.hidden)hide()});
  let tick=0;
  setInterval(()=>{
    tick++;
    // 桌面页活跃且在前台时每 3 秒静默采一次 RTT（防重入），让右上角 HUD 与信号胶囊延迟保持最新
    if(tick%3===0&&!netTimer&&connected&&activeTab==='desk'&&document.hidden!==true)refreshNet();
    if(clock)clock.textContent=clockText();
    if(sig)sig.dataset.s=signalLevel();
    renderHud();
    if(!info.hidden)render();
  },1000);
  setOpen(false);
})();

// ========== 工具函数 ==========
function formatSize(n){if(!n)return'';if(n<1024)return n+'B';if(n<1024*1024)return(n/1024).toFixed(1)+'K';return(n/1024/1024).toFixed(1)+'M'}
function esc(s){return String(s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]))}
// write_file 的 content 是 base64（Go 端为 []byte）。发明文会被当 base64 解码：多数会
// 报错，但恰好落在 base64 字母表且长度为 4 倍数的短内容会被静默解成垃圾字节写进文件。
// btoa 只吃 latin1，所以必须先用 TextEncoder 转成 UTF-8 字节，中文才不会坏。
function b64FromBytes(bytes){
  let bin='';const CH=0x8000; // 分块，避免 apply 参数过多爆栈
  for(let i=0;i<bytes.length;i+=CH)bin+=String.fromCharCode.apply(null,bytes.subarray(i,i+CH));
  return btoa(bin);
}
function b64FromText(s){return b64FromBytes(new TextEncoder().encode(s))}
async function readFileSlice(file,off,end){
  if(file&&typeof file.slice==='function')return new Uint8Array(await file.slice(off,end).arrayBuffer());
  const all=new Uint8Array(await file.arrayBuffer());
  return all.subarray(off,end);
}

// ========== 目录树宽度拖拽 ==========
// 之前这里只有 CSS（col-resize 光标 + 一个没人加过的 .dragging 样式），根本没有 JS，
// 所以分隔条拖不动；而按住横拖时浏览器就按默认行为走——把界面文字一路选成蓝底。
// 用 pointer 事件 + setPointerCapture：捕获后即使指针跑出细条（拖快时必然发生）事件
// 也还在，不用往 document 上挂全局 listener 再记得摘掉。
(function(){
  const rz=$('#resizer'),panel=$('#tree-panel');
  if(!rz||!panel)return;
  const toggle=$('#treeToggle');
  if(toggle)toggle.onclick=()=>{
    const collapsed=document.body.classList.toggle('tree-collapsed');
    // 展开（可见）为按下态 aria-pressed=true，收起为弹起态 aria-pressed=false
    toggle.setAttribute('aria-label',collapsed?'展开远端目录树':'收起远端目录树');
    toggle.setAttribute('aria-pressed',collapsed?'false':'true');
    toggle.title=collapsed?'展开远端目录树':'收起远端目录树';
    if(typeof deskLayout==='function')deskLayout();
  };
  let dragging=false;
  rz.addEventListener('pointerdown',e=>{
    dragging=true;
    rz.classList.add('dragging');
    document.body.classList.add('resizing'); // 拖动期间全局禁选
    if(rz.setPointerCapture)rz.setPointerCapture(e.pointerId);
    e.preventDefault(); // 阻止浏览器起手就开始选字
  });
  rz.addEventListener('pointermove',e=>{
    if(!dragging)return;
    const w=e.clientX-panel.getBoundingClientRect().left;
    // 夹住范围：太窄看不到树，太宽把右侧挤没
    panel.style.width=Math.max(120,Math.min(w,window.innerWidth-240))+'px';
  });
  const stop=e=>{
    if(!dragging)return;
    dragging=false;
    rz.classList.remove('dragging');
    document.body.classList.remove('resizing');
    if(rz.releasePointerCapture&&e.pointerId!==undefined){try{rz.releasePointerCapture(e.pointerId)}catch(_){}}
  };
  rz.addEventListener('pointerup',stop);
  rz.addEventListener('pointercancel',stop);
})();

// ========== 底部可收起/展开日志面板 ==========
(function(){
  const panel=$('#log-panel'),hdr=$('#log-hdr'),toggle=$('#log-toggle'),body=$('#log-body'),
    badge=$('#log-badge'),preview=$('#log-preview'),rz=$('#log-resizer'),
    copyBtn=$('#log-copy'),clearBtn=$('#log-clear');
  if(!panel||!toggle||!body)return;
  const MAX_LOG_LINES=1500;
  let lastSeq=0,unread=0,unreadErr=false,lines=[];
  function isCollapsed(){return panel.classList.contains('collapsed')}
  function syncBadge(){
    if(!badge)return;
    if(unread>0&&isCollapsed()){
      badge.textContent=unread>99?'99+':String(unread);
      badge.classList.toggle('has-err',unreadErr);
      badge.hidden=false;
    }else{
      badge.hidden=true;
      badge.classList.remove('has-err');
    }
  }
  function setCollapsed(col){
    panel.classList.toggle('collapsed',col);
    toggle.setAttribute('aria-expanded',col?'false':'true');
    if(rz)rz.hidden=col;
    if(!col){
      unread=0;unreadErr=false;syncBadge();
      body.scrollTop=body.scrollHeight;
    }
    if(typeof deskLayout==='function')deskLayout();
  }
  function appendLogEntry(entry){
    if(!entry||!entry.text)return;
    if(entry.seq&&entry.seq<=lastSeq)return;
    if(entry.seq)lastSeq=entry.seq;
    const atBottom=body.scrollHeight-body.scrollTop-body.clientHeight<24;
    const row=document.createElement('div');
    row.className='log-line'+(entry.level==='error'?' error':(entry.level==='warn'?' warn':''));
    const ts=document.createElement('span');ts.className='log-ts';ts.textContent=entry.time||'';row.appendChild(ts);
    const src=document.createElement('span');src.className='log-src '+(entry.source||'webui');src.textContent=entry.source||'webui';row.appendChild(src);
    const txt=document.createElement('span');txt.className='log-txt';txt.textContent=entry.text;row.appendChild(txt);
    body.appendChild(row);
    lines.push((entry.time?entry.time+' ':'')+'['+(entry.source||'webui')+'] '+entry.text);
    while(lines.length>MAX_LOG_LINES){lines.shift();if(body.firstChild)body.removeChild(body.firstChild)}
    if(preview)preview.textContent='['+(entry.source||'webui')+'] '+entry.text;
    if(isCollapsed()){
      unread++;if(entry.level==='error')unreadErr=true;
      syncBadge();
    }else if(atBottom){
      body.scrollTop=body.scrollHeight;
    }
  }
  function copyLogText(text){
    if(!text){procToast('当前没有可复制的日志',false);return}
    const fallback=()=>{
      try{
        const ta=document.createElement('textarea');
        ta.value=text;ta.style.position='fixed';ta.style.opacity='0';
        document.body.appendChild(ta);ta.select();
        const ok=document.execCommand&&document.execCommand('copy');
        ta.remove();
        procToast(ok?('已复制 '+lines.length+' 条日志'):'复制失败，请手动选中复制',!ok);
      }catch(_){procToast('复制失败，请手动选中复制',true)}
    };
    if(navigator.clipboard&&navigator.clipboard.writeText){
      navigator.clipboard.writeText(text).then(()=>procToast('已复制 '+lines.length+' 条日志',false)).catch(fallback);
    }else{fallback()}
  }
  let historyLoaded=false,pendingLogs=[],clearGen=0;
  toggle.addEventListener('click',()=>{setCollapsed(!isCollapsed())});
  if(hdr)hdr.addEventListener('click',e=>{if(e.target.closest&&e.target.closest('button'))return;setCollapsed(!isCollapsed())});
  if(copyBtn)copyBtn.addEventListener('click',()=>{copyLogText(lines.join('\n'))});
  if(clearBtn)clearBtn.addEventListener('click',()=>{
    clearGen++;pendingLogs=[];historyLoaded=true;
    body.innerHTML='';lines=[];unread=0;unreadErr=false;syncBadge();
    if(preview)preview.textContent='日志已清空';
    if(TOKEN&&typeof fetch==='function')fetch('/api/logs',{method:'DELETE',headers:{'X-Auth-Token':TOKEN}}).catch(()=>{});
  });
  if(rz){
    let dragging=false,startY=0,startH=0;
    rz.addEventListener('pointerdown',e=>{
      if(isCollapsed())return;
      dragging=true;startY=e.clientY;startH=panel.getBoundingClientRect().height||190;
      rz.classList.add('dragging');document.body.classList.add('log-resizing');
      if(rz.setPointerCapture)rz.setPointerCapture(e.pointerId);
      e.preventDefault();
    });
    rz.addEventListener('pointermove',e=>{
      if(!dragging)return;
      const h=startH+(startY-e.clientY);
      const maxH=Math.max(140,Math.floor((window.innerHeight||800)*0.55));
      panel.style.height=Math.max(90,Math.min(h,maxH))+'px';
      if(typeof deskLayout==='function')deskLayout();
    });
    const stop=e=>{
      if(!dragging)return;
      dragging=false;rz.classList.remove('dragging');document.body.classList.remove('log-resizing');
      if(rz.releasePointerCapture&&e.pointerId!==undefined){try{rz.releasePointerCapture(e.pointerId)}catch(_){}}
    };
    rz.addEventListener('pointerup',stop);
    rz.addEventListener('pointercancel',stop);
  }
  function onStreamLog(entry){
    if(!entry||!entry.text)return;
    if(!historyLoaded){pendingLogs.push(entry);return}
    appendLogEntry(entry);
  }
  es.addEventListener('log',e=>{try{onStreamLog(JSON.parse(e.data||'{}'))}catch(_){}});
  if(TOKEN&&typeof fetch==='function'){
    const myGen=clearGen;
    fetch('/api/logs',{headers:{'X-Auth-Token':TOKEN}}).then(r=>r.ok?r.json():null).then(d=>{
      if(myGen!==clearGen)return;
      const init=(d&&Array.isArray(d.logs))?d.logs:[];
      const merged=init.concat(pendingLogs).sort((a,b)=>(a.seq||0)-(b.seq||0));
      pendingLogs=[];historyLoaded=true;
      merged.forEach(appendLogEntry);
    }).catch(()=>{
      if(myGen!==clearGen)return;
      const rest=pendingLogs.slice().sort((a,b)=>(a.seq||0)-(b.seq||0));
      pendingLogs=[];historyLoaded=true;
      rest.forEach(appendLogEntry);
    });
  }else{historyLoaded=true}
  window.__logPanel={append:appendLogEntry,setCollapsed,isCollapsed};
})();

openTerm();
</script>
<link rel="stylesheet" href="/assets/pty/pty_term.css">
<script src="/assets/pty/pty_term.js"></script>
</body>
</html>`)
