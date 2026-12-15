#!/usr/bin/env bash
#
# 在一台全新的 Debian 12 服务器上一键部署：
#   1. remote-assist relay（节点模式，加入签名节点列表）
#   2. relay-dashboard（本机看板，读 relay 扩展接口）
#   3. Tailscale（把本机加入你的 tailnet，看板只在 tailnet + 回环上提供）
#   4. 生成节点入网申请 node-request.json（拿给目录管理员签发）
#
# relay 从 GitHub Releases 下载最新版本，并按 Release 里的 SHA256SUMS 校验。
# 看板仓库是私有的，服务器上匿名取不到：必须用 --dashboard-bin 传入本机已下载的
# 二进制（Windows 上直接跑 scripts/deploy-relay-from-local.ps1，它会自动下载、
# 校验、上传），或用 --skip-dashboard 只部署 relay。
#
# 可重复执行：证书、入网申请已存在时绝不覆盖（证书指纹变了，节点列表里登记的
# 节点就对不上了）；--upgrade 会替换二进制并重启服务。
#
# 用法（root）：
#   ./deploy-relay-linux.sh --node-name cn-shanghai-1 --operator official \
#       --host relay.example.com --dashboard-bin ./relay-dashboard-linux-amd64 \
#       --dashboard-sha256 <sha256> [--region cn] [--ts-authkey-file ./key]
#
# 只用 --dry-run 看看会做什么，不改动任何东西。
# __USAGE_END__

set -euo pipefail
umask 022

# ---------- 默认值 ----------
# relay 产物由独立仓库发布（源码仍在主仓，那个仓库只做构建）
RELAY_REPO="kegechen/remote-assist-relay"
DASHBOARD_REPO="kegechen/relay-dashboard"
DIRECTORY_URL="https://relay-list.ifly.qzz.io/v1/directory"

RELAY_DIR="/opt/relay"
DASHBOARD_DIR="/opt/relay-dashboard"
CERTS_DIR="/etc/relay/certs"
STATE_DIR="/var/lib/relay/state"
AUDIT_DIR="/var/log/relay"
AUDIT_FILE="${AUDIT_DIR}/audit.jsonl"
BLOCKLIST_FILE="/var/lib/relay/blocklist.json"
DASHBOARD_DATA_DIR="/var/lib/relay-dashboard"
DASHBOARD_CRED_FILE="${DASHBOARD_DATA_DIR}/web-credentials.json"
DASHBOARD_ANALYTICS_DB="${DASHBOARD_DATA_DIR}/analytics.db"

RELAY_LISTEN=":8443"
QUIC_LISTEN=""             # 空 = 不开 QUIC（--with-quic 开启）
STUN_LISTEN=""             # 空 = 不开自带 STUN/UDP 3478（--with-stun 开启）
ADVERTISE_STUN=""          # 下发给客户端的 STUN 列表（逗号分隔），relay:3478 不可达时用
HOST_ONLY=""               # --host 的 host 部分，端口固定 8443
EXT_LISTEN="127.0.0.1:18444"
WEB_LISTEN_LOOPBACK="127.0.0.1:9000"
WEB_PORT="9000"

NODE_NAME=""
OPERATOR="official"
REGION=""
TCP_ADDR=""
QUIC_ADDR=""

TS_AUTHKEY="${TS_AUTHKEY:-}"
TS_AUTHKEY_FILE=""
TS_HOSTNAME=""
SKIP_TAILSCALE=0
SKIP_DASHBOARD=0
FORCE_UPGRADE=0
INSECURE_LOCAL_BIN=0
APPLY_UFW=0
DRY_RUN=0
RELAY_VERSION=""
DASHBOARD_VERSION=""
# 本机（驱动脚本）已经下载好的二进制：优先于 GitHub 下载，看板仓库是私有的，服务器上通常取不到。
RELAY_BINARY=""
DASHBOARD_BINARY=""
RELAY_SHA256=""
DASHBOARD_SHA256=""

# 出网通道（都在服务器上生效）：
#   RELAY_HTTPS_PROXY / HTTPS_PROXY：curl 自动识别，不必另行处理；
#   GH_MIRROR / --gh-mirror：GitHub 加速站前缀（如 https://ghfast.top），只用于公共仓库的 Release 资产。
GH_PROXY="${GH_PROXY:-}"
GH_MIRROR="${GH_MIRROR:-}"

# ---------- 输出 ----------
if [ -t 1 ]; then
    C_INFO=$'\033[1;34m[deploy]\033[0m'
    C_WARN=$'\033[1;33m[deploy]\033[0m'
    C_ERR=$'\033[1;31m[deploy] 错误:\033[0m'
else
    C_INFO='[deploy]'
    C_WARN='[deploy]'
    C_ERR='[deploy] 错误:'
fi
info()  { printf '%s %s\n' "$C_INFO" "$*"; }
warn()  { printf '%s %s\n' "$C_WARN" "$*" >&2; }
fail()  { printf '%s %s\n' "$C_ERR" "$*" >&2; exit 1; }

usage() {
    # 头部注释到 __USAGE_END__ 为止，不依赖硬编码行号。
    # 用 BASH_SOURCE：从别的目录用相对路径或经 sh -c 调用时 $0 可能不可读。
    local self="${BASH_SOURCE[0]:-$0}"
    if [ -r "$self" ]; then
        sed -n '2,/^# __USAGE_END__$/p' "$self" | sed '$d' | sed 's/^# \{0,1\}//'
    else
        printf '%s\n' "用法见脚本头部注释（当前无法读取 $self）"
    fi
    cat <<'EOF'

选项:
  --node-name NAME        节点名（默认本机 hostname；不能有空格）
  --operator NAME         节点运营者（默认 official）
  --region NAME           地区（可选，不能有空格）
  --host HOST             节点对外地址（域名或公网 IP），端口 8443
  --tcp LIST              显式 TCP 地址，逗号分隔（与 --host 二选一）
  --quic LIST             显式 QUIC 地址（默认与 TCP 相同，仅在 --with-quic 时申报）
  --with-quic             开启 QUIC/UDP 8443（TCP 被限速/黑洞时客户端回落，需放行 UDP）
  --with-stun             开启自带 STUN/UDP 3478（UDP 中继兜底）
  --advertise-stun LIST   下发给客户端的 STUN（host:port，最多 4 个，逗号分隔）；
                          本机 UDP 3478 对外不通时用，客户端拿它做公网地址发现；
                          不能含空白/引号/%(会被 systemd 展开)，用 PowerShell 调用时
                          整个逗号列表加引号；改动它会重启 relay（中断进行中的会话）
  --ts-authkey KEY        Tailscale auth key（带上则全自动加入 tailnet）
  --ts-authkey-file PATH  从文件读 auth key（驱动脚本用，避免出现在命令行里）
  --ts-hostname NAME      Tailscale 设备名
  --skip-tailscale        不安装/不加入 Tailscale
  --no-tailscale          --skip-tailscale 的别名
  --skip-dashboard        不部署看板
  --directory-url URL     签名节点列表地址（默认官方列表）
  --gh-mirror URL         GitHub 加速站前缀（如 https://ghfast.top），下载慢时用
                          （也可设 GH_MIRROR；HTTPS_PROXY 环境变量本身就会生效）
  --relay-version TAG     固定 relay 版本（默认最新）
  --dashboard-version TAG 固定看板版本（默认最新）
  --relay-bin PATH        用本机已下载的 relay 二进制（跳过 GitHub 下载）
  --relay-sha256 HEX      --relay-bin 的期望 SHA-256
  --dashboard-bin PATH    用本机已下载的看板二进制（看板仓库私有，必须给）
  --dashboard-sha256 HEX  --dashboard-bin 的期望 SHA-256
  --insecure-local-bin    本地二进制没给 SHA-256 时也安装（默认拒绝）
  --upgrade               已安装时也重新下载覆盖二进制并重启（证书/申请不动）
  --apply-ufw             用 ufw 自动添加规则（默认只打印清单）
  --dry-run               只打印将执行的步骤
  -h, --help              显示本帮助
EOF
}

# ---------- 架构探测 ----------
detect_arch() {
    case "$(uname -m)" in
        x86_64|amd64)   printf 'amd64' ;;
        aarch64|arm64)  printf 'arm64' ;;
        *) fail "不支持的 CPU 架构: $(uname -m)（仅支持 x86_64/aarch64）" ;;
    esac
}
ARCH="$(detect_arch)"

# ---------- 参数 ----------
need_arg() { [ $# -ge 2 ] || fail "参数 $1 缺少取值"; }
while [ $# -gt 0 ]; do
    case "$1" in
        --node-name) need_arg "$@"; NODE_NAME="$2"; shift 2 ;;
        --operator) need_arg "$@"; OPERATOR="$2"; shift 2 ;;
        --region) need_arg "$@"; REGION="$2"; shift 2 ;;
        --host) need_arg "$@"; HOST_ONLY="$2"; shift 2 ;;
        --tcp) need_arg "$@"; TCP_ADDR="$2"; shift 2 ;;
        --quic) need_arg "$@"; QUIC_ADDR="$2"; shift 2 ;;
        --with-quic) QUIC_LISTEN=":8443"; shift ;;
        --with-stun) STUN_LISTEN=":3478"; shift ;;
        --advertise-stun) need_arg "$@"; ADVERTISE_STUN="$2"; shift 2 ;;
        --ts-authkey) need_arg "$@"; TS_AUTHKEY="$2"; shift 2 ;;
        --ts-authkey-file)
            need_arg "$@"
            [ -r "$2" ] || fail "读不到 auth key 文件 $2"
            TS_AUTHKEY_FILE="$2"
            shift 2
            ;;
        --ts-hostname) need_arg "$@"; TS_HOSTNAME="$2"; shift 2 ;;
        --skip-tailscale|--no-tailscale) SKIP_TAILSCALE=1; shift ;;
        --skip-dashboard) SKIP_DASHBOARD=1; shift ;;
        --relay-version) need_arg "$@"; RELAY_VERSION="$2"; shift 2 ;;
        --dashboard-version) need_arg "$@"; DASHBOARD_VERSION="$2"; shift 2 ;;
        --directory-url) need_arg "$@"; DIRECTORY_URL="$2"; shift 2 ;;
        --gh-mirror) need_arg "$@"; GH_MIRROR="$2"; shift 2 ;;
        --relay-bin) need_arg "$@"; RELAY_BINARY="$2"; shift 2 ;;
        --relay-sha256) need_arg "$@"; RELAY_SHA256="$2"; shift 2 ;;
        --dashboard-bin) need_arg "$@"; DASHBOARD_BINARY="$2"; shift 2 ;;
        --dashboard-sha256) need_arg "$@"; DASHBOARD_SHA256="$2"; shift 2 ;;
        --upgrade) FORCE_UPGRADE=1; shift ;;
        --insecure-local-bin) INSECURE_LOCAL_BIN=1; shift ;;
        --apply-ufw) APPLY_UFW=1; shift ;;
        --dry-run) DRY_RUN=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) fail "不认识的参数: $1（--help 查看用法）" ;;
    esac
done

# 下面两个值会原样进 systemd 的 ExecStart=：unit 会再做一次词法与说明符解析，值里含
# 空白、引号、% $ ` 或反斜杠会被拆词/展开，甚至注入额外指令（换行能加一条 ExecStartPre）。
# STUN 列表与目录地址本来只用主机名、IP、端口和 URL 字符，出现这些字符一定是写错了。
check_exec_value() {
    local name="$1" v="$2"
    case "$v" in
        *[[:space:]]*|*\'*|*\"*|*%*|*'$'*|*'`'*|*\\*)
            fail "${name} 不能包含空白、引号、% \$ \` 或反斜杠（会破坏 systemd unit）: ${v}" ;;
    esac
}
[ -n "$DIRECTORY_URL" ] || fail "--directory-url 不能为空"
case "$DIRECTORY_URL" in
    https://*|http://*) ;;
    *) fail "--directory-url 必须是 http(s):// URL: $DIRECTORY_URL" ;;
esac
check_exec_value "--directory-url" "$DIRECTORY_URL"
check_exec_value "--advertise-stun" "$ADVERTISE_STUN"

[ -n "$NODE_NAME" ] || NODE_NAME="$(hostname | cut -d. -f1)"
check_no_space_or_glob() {
    local name="$1" v="$2"
    case "$v" in
        *[[:space:]]*|*'*'*|*'?'*|*'['*|*']'*)
            fail "${name} 不能包含空白或通配符: ${v}" ;;
    esac
}
check_no_space_or_glob "节点名/运营者/地区" "$NODE_NAME$OPERATOR$REGION"
if [ -n "$TS_HOSTNAME" ]; then
    case "$TS_HOSTNAME" in
        *[[:space:]]*|-*) fail "--ts-hostname 不能包含空白或以 - 开头: ${TS_HOSTNAME}" ;;
    esac
fi
check_addr_list() {
    local name="$1" v="$2"
    # --tcp / --quic 允许 IPv6 的方括号 [addr]:port，但禁止空白与 * ? 通配符。
    case "$v" in
        *[[:space:]]*|*'*'*|*'?'*)
            fail "${name} 不能包含空白或通配符: ${v}" ;;
    esac
}
if [ -n "$TCP_ADDR" ]; then
    check_addr_list "--tcp" "$TCP_ADDR"
fi
if [ -n "$QUIC_ADDR" ]; then
    check_addr_list "--quic" "$QUIC_ADDR"
fi
[ -z "$HOST_ONLY" ] || {
    [ -z "$TCP_ADDR" ] || fail "--host 与 --tcp 只能给一个"
    case "$HOST_ONLY" in
        \[*\]) ;; # 带方括号的 IPv6，后面直接拼端口
        *:*)
            case "$HOST_ONLY" in
                *::*) fail "--host 的 IPv6 地址要写成 [地址]（如 --host [2001:db8::1]）；要指定端口或多地址请用 --tcp" ;;
                *) fail "--host 只写主机名或 IP（端口固定 8443）；要指定端口或多地址请用 --tcp" ;;
            esac
            ;;
    esac
    TCP_ADDR="${HOST_ONLY}:8443"
}
[ -n "$TCP_ADDR" ] || fail "需要 --host 或 --tcp 给出节点对外地址（管理员签发时会实际连接核对证书）"
# relay 固定监听 :8443；对外地址用别的端口时，必须由云厂商/防火墙把该端口转发到本机 8443。
# 逐行读取，避开 glob 与词分割；空元素（末尾逗号等）跳过，relay 自己也会丢弃。
printf '%s\n' "$TCP_ADDR" | tr ',' '\n' | while IFS= read -r addr; do
    [ -n "$addr" ] || continue
    case "$addr" in
        *:8443) ;;
        *) warn "relay 在本机监听 :8443，但申报的 TCP 地址 ${addr} 不是 8443 端口；请确认外部端口已转发到本机 8443" ;;
    esac
done
# QUIC 未开启时不申报 QUIC 地址；开启时默认与 TCP 同一个 host:port（TCP/UDP 可共用端口号）。
if [ -z "$QUIC_LISTEN" ]; then
    [ -z "$QUIC_ADDR" ] || [ "$QUIC_ADDR" = "$TCP_ADDR" ] ||
        fail "给了 --quic 但没有 --with-quic：QUIC 不开监听时不能申报地址"
    QUIC_ADDR=""
else
    if [ -z "$QUIC_ADDR" ]; then
        tcp8443=0
        while IFS= read -r a; do
            case "$a" in
                *:8443) tcp8443=$((tcp8443 + 1)) ;;
            esac
        done <<EOF
$(printf '%s\n' "$TCP_ADDR" | tr ',' '\n')
EOF
        [ "$tcp8443" -gt 0 ] ||
            fail "--with-quic 实际监听 :8443，但 --tcp 里没有 8443 端口的地址；请用 --quic host:8443 显式给出 QUIC 对外地址"
        QUIC_ADDR="$TCP_ADDR"
    fi
fi

# 看板仓库是私有的，服务器上匿名下载必然 404：首次安装或 --upgrade 时没有本地二进制才拦截；
# 已装看板且不强制升级时允许直接重跑（如 Tailscale 授权后重跑补 tailnet 监听/UFW 规则）。
if [ "$SKIP_DASHBOARD" -eq 0 ] && [ -z "$DASHBOARD_BINARY" ] && { [ ! -x "$DASHBOARD_DIR/relay-dashboard" ] || [ "$FORCE_UPGRADE" -eq 1 ]; }; then
    fail "看板仓库是私有的，服务器上无法匿名下载。请用 --dashboard-bin 传入本机已下载的看板二进制（Windows 下直接运行 scripts/deploy-relay-from-local.ps1），或用 --skip-dashboard 只部署 relay"
fi
if [ "$SKIP_DASHBOARD" -eq 1 ] && [ -n "$DASHBOARD_BINARY" ]; then
    fail "--skip-dashboard 与 --dashboard-bin 不能同时给"
fi

if [ "$DRY_RUN" -eq 1 ]; then
    info "dry-run：将部署到 $RELAY_DIR / $DASHBOARD_DIR"
    info "节点名 ${NODE_NAME}，运营者 ${OPERATOR}${REGION:+（${REGION}）}"
    info "节点地址 TCP=${TCP_ADDR} QUIC=${QUIC_ADDR:-禁用}"
    info "STUN/UDP3478=${STUN_LISTEN:-禁用}  advertise-stun=${ADVERTISE_STUN:-未配置}"
    if [ "$SKIP_DASHBOARD" -eq 1 ]; then
        info "看板：本次不部署"
    else
        info "看板监听 127.0.0.1:${WEB_PORT} + tailnet:${WEB_PORT}（二进制 ${DASHBOARD_BINARY}）"
    fi
    info "端口清单见部署完成后的汇总"
    exit 0
fi

[ "$(id -u)" -eq 0 ] || fail "需要 root 运行（当前 uid $(id -u)）"

# 独占临时目录（0700 root:root），所有下载文件、校验清单、unit 临时文件与 authkey 临时文件
# 均放于此，退出/中断由 trap 统一清理，杜绝 /tmp 路径预测与临时文件泄漏。
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# ---------- 依赖 ----------
info "安装基础依赖"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends ca-certificates curl coreutils iproute2
# openssl 用来打印证书指纹。装不上也不中止：指纹之后从缺省，汇总里会提示。
command -v openssl >/dev/null 2>&1 || apt-get install -y -qq --no-install-recommends openssl || true

# ---------- 下载 ----------
# 加速站前缀 + GitHub 原始地址。加速站是「前缀直拼」形式：
#   https://ghfast.top/https://github.com/<repo>/releases/download/<tag>/<asset>
mirror_url() {
    local url="$1"
    if [ -n "$GH_MIRROR" ]; then
        printf '%s/%s' "${GH_MIRROR%/}" "$url"
    else
        printf '%s' "$url"
    fi
}

resolve_tag() {
    local repo="$1" url loc
    url="https://github.com/${repo}/releases/latest"
    if [ -n "$GH_PROXY" ]; then
        url="${GH_PROXY}${url}"
    fi
    loc=""
    if command -v curl >/dev/null 2>&1; then
        # 不能加 -L：跟随到最终 200 页面时 %{redirect_url} 恒为空；只读 302 的 Location。
        loc=$(curl -fsS -o /dev/null -w '%{redirect_url}' \
            --connect-timeout 10 --max-time 30 "$url" 2>/dev/null || true)
    fi
    case "$loc" in
        */releases/tag/?*) printf '%s' "${loc##*/releases/tag/}" ;;
        *) printf '' ;;
    esac
}

download() {
    local src="$1" dst="$2" allow_proxy="${3:-1}"
    if [ "$allow_proxy" -eq 1 ] && [ -n "$GH_PROXY" ]; then
        src="${GH_PROXY}${src}"
    fi
    curl -fL --retry 3 --connect-timeout 10 --max-time 600 \
        --silent --show-error -o "$dst" "$src"
}

# 下载 Release 资产：先试加速站（只用于公共仓库），再回退 GitHub 直连 + 可选代理。
# $1=仓库 $2=tag（空=latest）$3=资产名 $4=输出路径；$5=1 时允许加速站。
download_asset() {
    local repo="$1" tag="$2" asset="$3" dst="$4" use_mirror="${5:-1}"
    local url="https://github.com/${repo}/releases/download"
    if [ -n "$tag" ]; then
        url="${url}/${tag}/${asset}"
    else
        url="https://github.com/${repo}/releases/latest/download/${asset}"
    fi
    if [ "$use_mirror" -eq 1 ] && [ -n "$GH_MIRROR" ]; then
        info "加速站下载 ${asset}（${GH_MIRROR}）"
        # 已加 GH_MIRROR 前缀时不再叠拼 GH_PROXY，避免拼出双前缀非法 URL。
        if download "$(mirror_url "$url")" "$dst" 0; then
            return 0
        fi
        warn "加速站下载失败，回退 GitHub 直连"
        rm -f "$dst"
    fi
    download "$url" "$dst" 1
}

# 计算文件小写 SHA-256：走 stdin 重定向，避开 GNU sha256sum 对含反斜杠路径输出行首 '\'。
file_sha256() {
    sha256sum < "$1" | awk '{print tolower($1)}'
}

# 校验 SHA256SUMS：$1=本地文件，$2=SHA256SUMS，$3=Release 里的资产名。
# 失败返回 1 而不是 exit：调用方的 if ! 才能统一清理临时文件。
verify_sum() {
    local file="$1" sums="$2" base="$3" want got
    want=$(tr -d '\r' < "$sums" | awk -v f="$base" '$2 == f || $2 == "*" f { print tolower($1); exit }')
    if ! [[ "$want" =~ ^[0-9a-f]{64}$ ]]; then
        warn "$base 不在 SHA256SUMS 里或哈希格式非法"
        return 1
    fi
    got=$(file_sha256 "$file")
    if [ "$got" != "$want" ]; then
        warn "$base 校验失败（期望 $want，实际 $got）"
        return 1
    fi
    info "$base 校验通过"
}

# 真正替换二进制。下一步要执行它自检，所以先装成 .new，通过后才 mv 到目标名；
# 旧文件保留为 .prev 便于回滚。$1=新文件，$2=目标。
# 返回 0=已替换，1=与现有文件完全相同（不替换、不需要重启）。
replace_binary() {
    local staged="$1" dest="$2"
    install -m 0755 "$staged" "${dest}.new"
    if ! "${dest}.new" --version >/dev/null 2>&1; then
        rm -f "${dest}.new"
        fail "${dest} 新二进制无法执行（架构不对或文件损坏），旧程序未改动"
    fi
    if [ -f "$dest" ] && cmp -s "${dest}.new" "$dest"; then
        # 内容没变就不要覆盖、也不要重启（重启会掐断正在进行的协助会话）。
        rm -f "${dest}.new"
        info "$dest 内容未变化"
        return 1
    fi
    # 用 -f 而不是 -x：目标被外部改成不可执行时也要留一份回滚点。
    if [ -f "$dest" ]; then
        cp -f "$dest" "${dest}.prev"
    fi
    mv -f "${dest}.new" "$dest"
    return 0
}

# 装一个二进制。$1=仓库 $2=资产名 $3=目标路径 $4=固定版本
# $5=本地二进制（可选，优先）$6=期望 SHA-256
# 装成功且内容有变化时把 LAST_BINARY_CHANGED 置 1，调用方据此决定是否重启服务。
LAST_BINARY_CHANGED=0
install_binary() {
    local repo="$1" asset="$2" dest="$3" pinned="$4" src="${5:-}" want="${6:-}"
    local tag base tmp got
    LAST_BINARY_CHANGED=0
    if [ -x "$dest" ] && [ "$FORCE_UPGRADE" -eq 0 ]; then
        info "$dest 已存在，跳过下载（--upgrade 可强制更新）"
        return 0
    fi
    # 本机已下载好的二进制：核对调用方给的 SHA-256 后直接用。
    if [ -n "$src" ]; then
        [ -f "$src" ] || fail "找不到本地二进制 $src"
        if [ -z "$want" ]; then
            [ "$INSECURE_LOCAL_BIN" -eq 1 ] ||
                fail "本地二进制 $src 没有给 SHA-256；确认来源可信时加 --insecure-local-bin 跳过校验"
            warn "本地二进制 $src 未校验 SHA-256（--insecure-local-bin）"
        else
            want="$(printf '%s' "$want" | tr -d '\r\n' | tr '[:upper:]' '[:lower:]')"
            [[ "$want" =~ ^[0-9a-f]{64}$ ]] || fail "调用方给的 SHA-256 格式非法: $want"
            got="$(file_sha256 "$src")"
            [ "$got" = "$want" ] || fail "本地二进制 $src 的 SHA-256 与调用方给的不一致（期望 $want，实际 $got）"
            info "$asset 校验通过"
        fi
        if replace_binary "$src" "$dest"; then
            LAST_BINARY_CHANGED=1
            info "已从本地安装 ${asset} 到 $dest"
        fi
        return 0
    fi
    tmp="$(mktemp "$TMP_DIR/bin.XXXXXX")"
    local sums
    sums="$(mktemp "$TMP_DIR/sums.XXXXXX")"
    tag="$pinned"
    [ -n "$tag" ] || tag="$(resolve_tag "$repo")"
    # 二进制走加速站（公共仓库），SHA256SUMS 是小文件、始终从 GitHub 取，避免加速站缓存过期。
    if ! { info "下载 ${asset}（${tag:-latest}）" &&
        download_asset "$repo" "$tag" "$asset" "$tmp" 1 &&
        download_asset "$repo" "$tag" "SHA256SUMS" "$sums" 0 &&
        verify_sum "$tmp" "$sums" "$asset"; }; then
        rm -f "$tmp" "$sums"
        fail "安装 ${asset} 失败"
    fi
    if replace_binary "$tmp" "$dest"; then
        LAST_BINARY_CHANGED=1
        info "已安装 $dest"
    fi
    rm -f "$tmp" "$sums"
}

mkdir -p "$RELAY_DIR" "$DASHBOARD_DIR" "$CERTS_DIR" "$STATE_DIR" "$AUDIT_DIR" \
    "$DASHBOARD_DATA_DIR" /var/lib/relay
chown root:root "$RELAY_DIR" "$DASHBOARD_DIR"
chmod 0755 "$RELAY_DIR" "$DASHBOARD_DIR"
chmod 0700 "$CERTS_DIR" "$STATE_DIR" "$DASHBOARD_DATA_DIR"

fix_binary() {
    chown root:root "$1" && chmod 0755 "$1"
}

# 先下载、校验、装好程序，再碰服务：校验失败时线上服务完全不受影响。
# （relay 的程序与各级父目录必须 root 所有、组与其他人不可写，看板升级助手会核对这条链。）
install_binary "$RELAY_REPO" "remote-assist-relay-linux-${ARCH}" "$RELAY_DIR/relay" "$RELAY_VERSION" \
    "$RELAY_BINARY" "$RELAY_SHA256"
RELAY_BINARY_CHANGED=$LAST_BINARY_CHANGED
DASHBOARD_BINARY_CHANGED=0
if [ "$SKIP_DASHBOARD" -eq 0 ]; then
    install_binary "$DASHBOARD_REPO" "relay-dashboard-linux-${ARCH}" "$DASHBOARD_DIR/relay-dashboard" "$DASHBOARD_VERSION" \
        "$DASHBOARD_BINARY" "$DASHBOARD_SHA256"
    DASHBOARD_BINARY_CHANGED=$LAST_BINARY_CHANGED
fi

fix_binary "$RELAY_DIR/relay"
[ "$SKIP_DASHBOARD" -eq 1 ] || fix_binary "$DASHBOARD_DIR/relay-dashboard"

"$RELAY_DIR/relay" --version
if [ "$SKIP_DASHBOARD" -eq 0 ]; then
    "$DASHBOARD_DIR/relay-dashboard" --version || true
fi
if [ -n "$ADVERTISE_STUN" ]; then
    # 用 relay 自己的校验器预检：坏值在写 unit 之前中止，不会留下坏 unit 进入重启循环。
    if ! "$RELAY_DIR/relay" --version --advertise-stun "$ADVERTISE_STUN" >/dev/null; then
        fail "--advertise-stun 不合法（host:port，最多 4 项，逗号分隔，不能是回环/保留地址）: $ADVERTISE_STUN"
    fi
fi

# 创建专用低权限系统账号运行公网监听的 relay.service（监听端口均 >1024，无需 root）。
RELAY_USER="relay"
if ! id -u "$RELAY_USER" >/dev/null 2>&1; then
    useradd --system --no-create-home --shell /usr/sbin/nologin "$RELAY_USER"
fi

# 老节点从 User=root 降权迁移到 User=relay 时，必须先停掉旧 root 进程再 chown：
# 否则旧进程在随后的 systemctl restart 优雅关停时，会通过新建 0600 临时文件 + rename
# 把 blocklist.json / ext-events/meta.json 改回 root:root (0600)，新 relay 进程启动立刻权限不足。
if systemctl is-active --quiet relay.service 2>/dev/null; then
    _cur_relay_user="$(systemctl show -p User --value relay.service 2>/dev/null || true)"
    if [ "$_cur_relay_user" != "$RELAY_USER" ]; then
        info "检测到旧 relay.service 以 ${_cur_relay_user:-root} 运行，先停服再迁移目录属主至 ${RELAY_USER}"
        systemctl stop relay.service
    fi
fi

# ---------- TLS 证书（绝不覆盖） ----------
if [ -f "$CERTS_DIR/server.crt" ] && [ -f "$CERTS_DIR/server.key" ]; then
    info "复用已有 TLS 证书 $CERTS_DIR/server.crt"
else
    info "生成自签 TLS 证书（节点列表按指纹认节点，之后不要删掉重新生成）"
    "$RELAY_DIR/relay" --gen-certs --certs-dir "$CERTS_DIR"
fi
chown -R "${RELAY_USER}:${RELAY_USER}" "$CERTS_DIR" "$STATE_DIR" "$AUDIT_DIR" /var/lib/relay
chmod 0600 "$CERTS_DIR/server.key"
CERT_FP=""
if command -v openssl >/dev/null 2>&1; then
    CERT_FP=$(openssl x509 -in "$CERTS_DIR/server.crt" -noout -fingerprint -sha256 \
        | sed 's/.*=//; s/://g' | tr '[:upper:]' '[:lower:]')
    info "证书指纹: $CERT_FP"
else
    warn "没有 openssl，跳过证书指纹；可运行: openssl x509 -in ${CERTS_DIR}/server.crt -noout -fingerprint -sha256"
fi

# ---------- relay systemd ----------
RELAY_ARGS="--listen ${RELAY_LISTEN} --certs-dir ${CERTS_DIR} --state-dir ${STATE_DIR}"
RELAY_ARGS="${RELAY_ARGS} --audit ${AUDIT_FILE} --blocklist-db ${BLOCKLIST_FILE}"
RELAY_ARGS="${RELAY_ARGS} --ext-listen ${EXT_LISTEN} --directory-url ${DIRECTORY_URL} --directory-refresh 5m"
if [ -n "$QUIC_LISTEN" ]; then
    RELAY_ARGS="${RELAY_ARGS} --quic-listen ${QUIC_LISTEN}"
fi
if [ -n "$STUN_LISTEN" ]; then
    RELAY_ARGS="${RELAY_ARGS} --stun ${STUN_LISTEN}"
fi
if [ -n "$ADVERTISE_STUN" ]; then
    RELAY_ARGS="${RELAY_ARGS} --advertise-stun ${ADVERTISE_STUN}"
fi

# 单元内容没变且服务在跑就不重启：重启会掐断正在进行的协助会话。
# $2=1 表示二进制刚被替换过，必须重启才能跑上新程序。
install_unit() {
    local name="$1" force="${2:-0}" tmp
    tmp="$(mktemp "$TMP_DIR/unit.XXXXXX")"
    cat >"$tmp"
    if ! cmp -s "$tmp" "/etc/systemd/system/${name}" || [ "$force" -eq 1 ]; then
        if [ "$force" -eq 1 ] && cmp -s "$tmp" "/etc/systemd/system/${name}" 2>/dev/null; then
            info "${name} 二进制已更新，重启服务"
        else
            info "更新 ${name} 并重启"
        fi
        install -m 0644 "$tmp" "/etc/systemd/system/${name}"
        rm -f "$tmp"
        systemctl daemon-reload
        systemctl enable "$name" >/dev/null
        systemctl restart "$name"
    else
        rm -f "$tmp"
        info "${name} 没有变化，保持运行"
        systemctl enable "$name" >/dev/null
        systemctl is-active --quiet "$name" || systemctl start "$name"
    fi
}

install_unit relay.service "$RELAY_BINARY_CHANGED" <<EOF
[Unit]
Description=Remote Assist Relay
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${RELAY_USER}
Group=${RELAY_USER}
WorkingDirectory=${RELAY_DIR}
ExecStart=${RELAY_DIR}/relay ${RELAY_ARGS}
Restart=always
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
CapabilityBoundingSet=
ReadWritePaths=/var/lib/relay /var/log/relay

[Install]
WantedBy=multi-user.target
EOF

info "等待 relay 启动并生成扩展接口密钥"
for _ in $(seq 1 30); do
    if [ -s "${STATE_DIR}/ext-api.key" ]; then
        break
    fi
    sleep 1
done
[ -s "${STATE_DIR}/ext-api.key" ] || fail "relay 未生成 ${STATE_DIR}/ext-api.key，查看 journalctl -u relay"
# 升级已有节点时 ext-api.key 早已存在：再等 2 秒确认 Type=simple 进程稳定存活，不把崩溃重启循环判成功。
sleep 2
systemctl is-active --quiet relay.service || fail "relay 启动失败，查看 journalctl -u relay -n 100"
info "relay 已运行：TCP ${RELAY_LISTEN}"

# ---------- Tailscale ----------
TAILNET_IP=""
tailscale_ip() { tailscale ip -4 2>/dev/null | head -n1 || true; }
if [ "$SKIP_TAILSCALE" -eq 0 ]; then
    if ! command -v tailscale >/dev/null 2>&1; then
        info "安装 Tailscale"
        curl -fsSL https://pkgs.tailscale.com/stable/debian/bookworm.noarmor.gpg \
            -o /usr/share/keyrings/tailscale-archive-keyring.gpg
        curl -fsSL https://pkgs.tailscale.com/stable/debian/bookworm.tailscale-keyring.list \
            -o /etc/apt/sources.list.d/tailscale.list
        apt-get update -qq
        apt-get install -y -qq tailscale
    fi
    systemctl enable --now tailscaled >/dev/null 2>&1 || true

    TS_LOG="/var/log/relay-tailscale-up.log"
    install -m 0600 /dev/null "$TS_LOG"
    if [ -z "$(tailscale_ip)" ]; then
        info "加入 Tailscale"
        TS_ARGS=()
        if [ -n "$TS_HOSTNAME" ]; then
            TS_ARGS=(--hostname "$TS_HOSTNAME")
        fi
        # auth key 始终经 0600 文件以 --auth-key="file:<path>" 传入，避免暴露在 /proc/<pid>/cmdline。
        if [ -z "$TS_AUTHKEY_FILE" ] && [ -n "$TS_AUTHKEY" ]; then
            TS_AUTHKEY_FILE="$(mktemp "$TMP_DIR/ts-authkey.XXXXXX")"
            chmod 0600 "$TS_AUTHKEY_FILE"
            printf '%s' "$TS_AUTHKEY" >"$TS_AUTHKEY_FILE"
        elif [ -n "$TS_AUTHKEY_FILE" ]; then
            # 清理可能的 \r\n 后写到受保护的临时文件，确保 tailscale file: 读取稳定。
            _ts_clean="$(mktemp "$TMP_DIR/ts-authkey.XXXXXX")"
            chmod 0600 "$_ts_clean"
            tr -d '\r\n' <"$TS_AUTHKEY_FILE" >"$_ts_clean"
            TS_AUTHKEY_FILE="$_ts_clean"
        fi
        if [ -n "$TS_AUTHKEY_FILE" ] && [ -s "$TS_AUTHKEY_FILE" ]; then
            info "使用 auth key 自动加入 Tailscale（经文件传入，不进命令行）"
            tailscale up --auth-key="file:${TS_AUTHKEY_FILE}" "${TS_ARGS[@]}" || fail "tailscale up 失败"
        else
            # 不加 --timeout：登录链接打印后要在这里等用户完成授权（最多 5 分钟）。
            tailscale up "${TS_ARGS[@]}" >"$TS_LOG" 2>&1 &
            ts_pid=$!
            shown=""
            for _ in $(seq 1 60); do
                if [ -n "$(tailscale_ip)" ]; then
                    break
                fi
                url=$(grep -o 'https://login.tailscale.com/[^ ]*' "$TS_LOG" 2>/dev/null | head -n1 || true)
                if [ -n "$url" ] && [ "$url" != "$shown" ]; then
                    warn "请用浏览器打开并授权: $url"
                    shown="$url"
                fi
                sleep 5
            done
            if [ -z "$(tailscale_ip)" ] && kill -0 "$ts_pid" 2>/dev/null; then
                kill "$ts_pid" 2>/dev/null || true
            fi
        fi
    fi
    TAILNET_IP="$(tailscale_ip)"
    if [ -n "$TAILNET_IP" ]; then
        info "Tailscale 已加入，本机 tailnet IP: $TAILNET_IP"
    else
        warn "Tailscale 尚未完成授权（见 $TS_LOG）。完成 tailscale up 后重新运行本脚本即可补上 tailnet 监听。"
    fi
else
    warn "--skip-tailscale：看板只监听回环，请经 SSH 隧道访问"
fi

# ---------- 看板 ----------
WEB_LISTEN="${WEB_LISTEN_LOOPBACK}"
if [ -n "$TAILNET_IP" ]; then
    WEB_LISTEN="${WEB_LISTEN},${TAILNET_IP}:${WEB_PORT}"
fi
DASHBOARD_LISTENER_SUMMARY="${WEB_LISTEN}"

if [ "$SKIP_DASHBOARD" -eq 0 ]; then
    DASH_AFTER="network-online.target relay.service"
    DASH_WANTS="relay.service"
    if [ -n "$TAILNET_IP" ]; then
        DASH_AFTER="${DASH_AFTER} tailscaled.service"
        DASH_WANTS="${DASH_WANTS} tailscaled.service"
    fi
    install_unit relay-dashboard.service "$DASHBOARD_BINARY_CHANGED" <<EOF
[Unit]
Description=Remote Assist Dashboard
After=${DASH_AFTER}
Wants=${DASH_WANTS}

[Service]
Type=simple
User=root
ExecStart=${DASHBOARD_DIR}/relay-dashboard --relay-ext-url http://${EXT_LISTEN} --relay-ext-key-file ${STATE_DIR}/ext-api.key --data-dir ${DASHBOARD_DATA_DIR} --web-listen ${WEB_LISTEN} --web-cred-file ${DASHBOARD_CRED_FILE} --analytics-db ${DASHBOARD_ANALYTICS_DB} --relay-unit relay.service --web-upgrade
Restart=on-failure
RestartSec=3
PrivateTmp=true
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF

    # Type=simple 下进程刚 exec 就算 active；等几秒再看，避免把重启循环里的启动算成功。
    dashboard_up=0
    for _ in $(seq 1 10); do
        sleep 1
        if ! systemctl is-active --quiet relay-dashboard.service; then
            break
        fi
        dashboard_up=$((dashboard_up + 1))
    done
    [ "$dashboard_up" -ge 5 ] || fail "看板启动后 5 秒内退出，查看 journalctl -u relay-dashboard -n 100"
    info "看板已运行：${WEB_LISTEN}"
    if [ -f "${DASHBOARD_CRED_FILE}.bootstrap" ]; then
        # 密码不写进 stdout（可能被部署日志捕获），只给路径，由操作员自己 cat。
        info "看板一次性引导密码在 ${DASHBOARD_CRED_FILE}.bootstrap（首次登录会强制改密，改完删掉该文件）"
    fi
fi

# ---------- 节点入网申请 ----------
NODE_REQUEST="/var/lib/relay/node-request.json"
if [ -f "$NODE_REQUEST" ]; then
    info "入网申请已存在，复用 $NODE_REQUEST"
    # 申请文件不覆盖（签发用的是文件里的内容）。参数改过时必须提醒，否则签发出来的仍是旧地址。
    # 外壳是 {"request":"<base64>","sig":"..."}，节点名/地址在 base64 里的 JSON 中。
    # 解析失败不能影响部署：|| true 兜住 pipefail，解析不出就只警告。
    req_text="$( { sed -n 's/.*"request": *"\([^"]*\)".*/\1/p' "$NODE_REQUEST" |
        base64 -d 2>/dev/null | tr -d ' \n\t'; } || true)"
    [ -n "$req_text" ] || warn "解析不出 $NODE_REQUEST 的内容，跳过一致性检查"
    case "$req_text" in
        *"\"name\":\"${NODE_NAME}\""*) ;;
        "") ;;
        *) warn "现有申请里的节点名不是 ${NODE_NAME}：如要改节点名，删掉 $NODE_REQUEST 后重跑" ;;
    esac
    # 提取 JSON 字符串数组片段（匹配到 `"]` 而非单个 `]`，兼容 IPv6 地址里的 `]` 如 "[2001:db8::1]:8443"）。
    extract_json_arr() {
        local json="$1" field="$2"
        awk -v key="\"${field}\":[" '
            {
                i = index($0, key)
                if (i == 0) exit
                s = substr($0, i + length(key))
                if (substr(s, 1, 1) == "]") exit
                j = index(s, "\"]")
                if (j > 0) print substr(s, 1, j)
            }
        ' <<< "$json"
    }
    if [ -n "$req_text" ]; then
        tcp_seg="$(extract_json_arr "$req_text" "tcp")"
        printf '%s\n' "$TCP_ADDR" | tr ',' '\n' | while IFS= read -r want_addr; do
            [ -n "$want_addr" ] || continue
            case "$tcp_seg" in
                *"\"${want_addr}\""*) ;;
                *) warn "现有申请里没有 TCP 地址 ${want_addr}：如要改地址，删掉 $NODE_REQUEST 后重跑" ;;
            esac
        done
    fi
    case "$req_text" in
        *"\"operator\":\"${OPERATOR}\""*) ;;
        "") ;;
        *) warn "现有申请里的运营者不是 ${OPERATOR}" ;;
    esac
    if [ -n "$QUIC_ADDR" ] && [ -n "$req_text" ]; then
        quic_seg="$(extract_json_arr "$req_text" "quic")"
        printf '%s\n' "$QUIC_ADDR" | tr ',' '\n' | while IFS= read -r want_addr; do
            [ -n "$want_addr" ] || continue
            case "$quic_seg" in
                *"\"${want_addr}\""*) ;;
                *) warn "现有申请里没有 QUIC 地址 ${want_addr}：如要启用/修改 QUIC 地址，删掉 $NODE_REQUEST 后重跑" ;;
            esac
        done
    fi
else
    info "生成节点入网申请（不含任何秘密）"
    REQ_ARGS=()
    if [ -n "$REGION" ]; then
        REQ_ARGS+=(--region "$REGION")
    fi
    if [ -n "$QUIC_ADDR" ]; then
        REQ_ARGS+=(--quic "$QUIC_ADDR")
    fi
    "$RELAY_DIR/relay" node-request \
        --certs-dir "$CERTS_DIR" \
        --name "$NODE_NAME" --operator "$OPERATOR" \
        --tcp "$TCP_ADDR" "${REQ_ARGS[@]}" \
        --out "$NODE_REQUEST"
fi

# ---------- 防火墙清单 ----------
if [ "$APPLY_UFW" -eq 1 ]; then
    ufw_status="$(LC_ALL=C ufw status 2>/dev/null || true)"
    if command -v ufw >/dev/null 2>&1 && printf '%s\n' "$ufw_status" | grep -q 'Status: active'; then
        info "按参数添加 ufw 规则"
        ufw allow 22/tcp
        ufw allow 8443/tcp
        if [ -n "$QUIC_LISTEN" ]; then
            ufw allow 8443/udp
        fi
        if [ -n "$STUN_LISTEN" ]; then
            ufw allow 3478/udp
        fi
        if [ "$SKIP_TAILSCALE" -eq 0 ]; then
            ufw allow 41641/udp
            if [ "$SKIP_DASHBOARD" -eq 0 ]; then
                # 接口不存在时 ufw 会返回非零，set -e 会把已完成的部署判成失败。
                if ip link show tailscale0 >/dev/null 2>&1; then
                    ufw allow in on tailscale0 to any port "$WEB_PORT" proto tcp
                else
                    warn "tailscale0 尚未建立，跳过看板规则；Tailscale 加入后重跑本脚本会补上"
                fi
            fi
        fi
    else
        warn "ufw 未启用或未安装，跳过（不会主动 enable，避免锁死 SSH）"
    fi
fi

# ---------- 汇总 ----------
cat <<EOF

==================== 部署完成 ====================
节点名:        ${NODE_NAME}
运营者:        ${OPERATOR}${REGION:+（${REGION}）}
TCP 地址:      ${TCP_ADDR}
QUIC 地址:     ${QUIC_ADDR:-禁用}
下发 STUN:     ${ADVERTISE_STUN:-未配置（客户端用 relay:3478 + 内置公共 STUN）}
证书文件:      ${CERTS_DIR}/server.crt
证书指纹:      ${CERT_FP:-（未取到，见上方提示）}
relay 服务:    systemctl status relay
看板服务:      systemctl status relay-dashboard$([ "$SKIP_DASHBOARD" -eq 1 ] && echo " （本次未部署）")
看板监听:      ${DASHBOARD_LISTENER_SUMMARY}$( [ "$SKIP_DASHBOARD" -eq 1 ] && echo " （本次未部署看板）" )
扩展接口:      ${EXT_LISTEN}（只回环）
状态目录:      ${STATE_DIR}
审计日志:      ${AUDIT_FILE}

需要开放的端口（云安全组 + 主机防火墙都要）:
  入站 TCP 8443       relay 主监听，所有客户端（必须）
  入站 UDP 8443       QUIC 回落，TCP 被限速/黑洞时用$( [ -z "$QUIC_LISTEN" ] && echo "（本次未开启）" )
  入站 UDP 3478       自带 STUN / UDP 中继兜底$( [ -z "$STUN_LISTEN" ] && echo "（本次未开启）" )
  入站 TCP 22         SSH 管理（建议限来源 IP）
  入站 UDP 41641      Tailscale 直连（可选，不开放也能走 DERP）
  入站 TCP ${WEB_PORT}      看板：不要对公网开，只 tailnet（ufw allow in on tailscale0）$([ "$SKIP_DASHBOARD" -eq 1 ] && echo "（本次未部署）")
  出站 TCP 443        GitHub、Tailscale、节点列表（relay-list）
  出站 UDP 123        NTP
  不涉及防火墙:       ${EXT_LISTEN} 只绑定回环

ufw 等价命令:
  ufw allow 22/tcp; ufw allow 8443/tcp$( [ -n "$QUIC_LISTEN" ] && echo "; ufw allow 8443/udp" )$( [ -n "$STUN_LISTEN" ] && echo "; ufw allow 3478/udp" ); ufw allow 41641/udp
  ufw allow in on tailscale0 to any port ${WEB_PORT} proto tcp

下一步（在你自己的管理员机器上执行）:
  1. 签发节点证书:
       relay-admin sign-node$([ "$OPERATOR" = official ] && echo " --official") $NODE_REQUEST
     （不给 --prefix 时自动分配第一个空闲前缀；--official 只给自己的节点用）
  2. 打开节点列表管理页，上传 sign-node 打印出的节点证书，先设 disabled 观察，
     确认后启用并保存发布。
  3. relay 每 5 分钟拉一次列表，拉到并认出自己后开始发带前缀的协助码；
     也可立即 systemctl restart relay 让它马上拉取。
     日志里出现 "this relay is node <前缀>" 即成功。

首次访问看板（必须先完成首次改密，否则 tailnet 监听返回 403）:
  一次性引导密码在 ${DASHBOARD_CRED_FILE}.bootstrap（root 可读，改密后删掉）:
      ssh root@<服务器> cat ${DASHBOARD_CRED_FILE}.bootstrap
  从你的电脑: ssh -L ${WEB_PORT}:127.0.0.1:${WEB_PORT} root@<服务器> 后访问
              http://127.0.0.1:${WEB_PORT} ，登录并改密码；
              之后就能直接访问 http://${TAILNET_IP:-<tailnet-ip>}:${WEB_PORT}
==================================================
EOF

info "入网申请内容（可直接发给目录管理员）:"
cat "$NODE_REQUEST"

info "全部完成。relay 日志: journalctl -u relay -f"
