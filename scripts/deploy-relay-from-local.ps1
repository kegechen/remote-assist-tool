#Requires -Version 5.1
<#
.SYNOPSIS
  在本机（Windows + PowerShell）一键把 relay、看板部署到一台 Debian 12 服务器，
  并把它加入签名节点列表、接入 Tailscale。

.DESCRIPTION
  只需要 IP 和用户名：程序默认取最新版本（看板仓库是私有的，用本机已登录的 gh 下载），
  然后用 SSH / SCP 推到服务器，在服务器上执行 deploy-relay-linux.sh 完成安装。

  下载慢时有三条通道，按顺序自动挑：
    1. -Proxy 显式指定的代理；
    2. 本机 127.0.0.1:20808（Clash 等常见端口，探到就用）；
    3. Windows 系统代理；
  都不通就直连。另可用 -GhMirror 走 GitHub 加速站下公共仓库的大文件
  （SHA256SUMS 始终从 GitHub 取，加速站只传二进制，哈希不符自动回退 gh）。

  前置条件（只在本机）：
    - 已能免密 SSH 登录目标机：ssh <user>@<ip> true
    - 已安装 gh 并登录（gh auth status）。

.EXAMPLE
  .\deploy-relay-from-local.ps1
  .\deploy-relay-from-local.ps1 -TargetHost relay.example.com -User root -RelayHost relay.example.com
  .\deploy-relay-from-local.ps1 -SkipDashboard -WithQuic -WithStun
  .\deploy-relay-from-local.ps1 -SkipDashboard -AdvertiseStun 'stun.chat.bilibili.com:3478,stun.cloudflare.com:3478'
  .\deploy-relay-from-local.ps1 -Proxy http://127.0.0.1:20808
  .\deploy-relay-from-local.ps1 -GhMirror https://ghfast.top
#>
[CmdletBinding()]
param(
    [string]$TargetHost,
    [string]$User = 'root',
    [int]$Port = 22,
    # 节点对外地址（域名或公网 IP），默认与 -TargetHost 相同
    [string]$RelayHost,
    [string]$NodeName,
    [string]$Operator = 'official',
    [string]$Region,
    [string]$RelayVersion = 'latest',
    [string]$DashboardVersion = 'latest',
    [string]$RelayRepo = 'kegechen/remote-assist-relay',
    [string]$DashboardRepo = 'kegechen/relay-dashboard',
    # 下载通道：显式代理 > 本机 20808 > 系统代理 > 直连
    [string]$Proxy = '',
    [switch]$NoProxy,
    # GitHub 加速站前缀，如 https://ghfast.top；只用于公共仓库的大文件
    [string]$GhMirror = '',
    [switch]$WithQuic,
    [switch]$WithStun,
    # 下发给客户端的 STUN 列表（host:port，逗号分隔，最多 4 个）。未加引号的逗号列表
    # 会被 PowerShell 拆成数组，这里按数组接收，发送前再拼回逗号串。
    [string[]]$AdvertiseStun,
    [switch]$SkipTailscale,
    [switch]$SkipDashboard,
    [string]$TsHostname,
    [switch]$Upgrade,
    [switch]$DryRun,
    [switch]$KeepWorkDir
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

# Windows PowerShell 5.1 的控制台常是 GBK，中文会乱码。有 pwsh 就用 pwsh 重跑自己；
# PowerShell 7 默认 UTF-8，不会有这个问题。
if ($PSVersionTable.PSVersion.Major -lt 7 -and -not $env:RAT_DEPLOY_REEXEC) {
    $pwsh = Get-Command pwsh -ErrorAction SilentlyContinue
    if ($pwsh) {
        # 子进程直接写同一个控制台，先把代码页切到 UTF-8，否则中文按 GBK 解码成乱码。
        try { [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false) } catch { }
        try { & chcp.com 65001 | Out-Null } catch { }
        $env:RAT_DEPLOY_REEXEC = '1'
        # 不能直接把 @PSBoundParameters 传给外部 exe：PS 5.1 会把 [string[]]（如 -AdvertiseStun）
        # 拆成 '-AdvertiseStun:a' 'b'，让后一项变成位置参数导致绑定失败。手动构造参数数组透传。
        $forwardArgs = @()
        foreach ($kv in $PSBoundParameters.GetEnumerator()) {
            $k = $kv.Key
            $v = $kv.Value
            if ($v -is [System.Management.Automation.SwitchParameter]) {
                if ($v.IsPresent) { $forwardArgs += "-$k" }
            } elseif ($v -is [System.Array]) {
                $forwardArgs += @("-$k", ($v -join ','))
            } else {
                $forwardArgs += @("-$k", "$v")
            }
        }
        & $pwsh.Source -NoProfile -ExecutionPolicy Bypass -File $PSCommandPath @forwardArgs
        exit $LASTEXITCODE
    }
    # 没有 pwsh：至少让本进程的输出按 UTF-8 写。
    try { [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false) } catch { }
}

function Info($m) { Write-Host "[local] $m" -ForegroundColor Cyan }
function Warn($m) { Write-Host "[local] $m" -ForegroundColor Yellow }
function Die($m) { Write-Host "[local] 错误: $m" -ForegroundColor Red; exit 1 }

function Ask($prompt, $default) {
    $suffix = ''
    if ($default) { $suffix = " [$default]" }
    $v = Read-Host "$prompt$suffix"
    if (-not $v) { return $default }
    return $v
}

function AskSecret($prompt) {
    $sec = Read-Host $prompt -AsSecureString
    $bstr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($sec)
    try { return [Runtime.InteropServices.Marshal]::PtrToStringBSTR($bstr) }
    finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($bstr) }
}

function Run-Checked($exe, $exeArgs, $what) {
    & $exe @exeArgs
    if ($LASTEXITCODE -ne 0) { Die "$what 失败（退出码 $LASTEXITCODE）" }
}

# PS 5.1 在 $ErrorActionPreference='Stop' 下，外部命令配合 2>$null/2>&1 只要写 stderr 就会抛
# NativeCommandError 中止脚本。统一通过此 helper 临时放宽并按 $LASTEXITCODE 返回状态与 stdout。
function Invoke-NativeQuiet($exe, $exeArgs) {
    $old = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $out = & $exe @exeArgs 2>$null
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $old
    }
    return @{ Code = $code; Output = $out }
}

# 校验关键参数：禁空白、引号及前导 '-'（防止 PS 5.1 向 ssh.exe 传参时双引号破坏引号边界或被当成 ssh 选项）。
function Assert-SafeToken($name, $val) {
    if (-not $val) { return }
    if ($val -match '[\s"''`]' -or $val.StartsWith('-')) {
        Die "$name 不能包含空白/引号或以 '-' 开头：$val"
    }
}

# ---------- 交互补全 ----------
if (-not $TargetHost) { $TargetHost = Ask '服务器 IP 或域名' }
if (-not $TargetHost) { Die '需要服务器 IP 或域名' }
$sshHost = $TargetHost.Trim('[', ']')
$scpHost = if ($sshHost -match ':') { "[$sshHost]" } else { $sshHost }
if (-not $RelayHost) { $RelayHost = $scpHost }
if (-not $NodeName) {
    $defaultName = ($TargetHost -replace '\.', '-') -replace '[^A-Za-z0-9-]', '-'
    $NodeName = Ask '节点名（会向用户公开展示）' $defaultName
}
Assert-SafeToken 'User' $User
Assert-SafeToken 'TargetHost' $TargetHost
Assert-SafeToken 'RelayHost' $RelayHost
Assert-SafeToken 'NodeName' $NodeName
Assert-SafeToken 'Operator' $Operator
Assert-SafeToken 'Region' $Region
Assert-SafeToken 'TsHostname' $TsHostname

$sshTarget = "$User@$sshHost"
$scpTarget = "$User@$scpHost"
$sshArgs = @('-p', "$Port", '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15', '-o', 'StrictHostKeyChecking=accept-new')

# ---------- DryRun 提前返回（不下载、不上传、不索取明文 Tailscale auth key） ----------
if ($DryRun) {
    Info "dry-run：目标 $sshTarget（端口 $Port），节点名 $NodeName，对外地址 $RelayHost"
    Info "relay 版本：$RelayVersion（仓库 $RelayRepo），看板：$(if ($SkipDashboard) { '跳过' } else { "$DashboardVersion（$DashboardRepo）" })"
    Info "选项：WithQuic=$WithQuic WithStun=$WithStun SkipTailscale=$SkipTailscale Upgrade=$Upgrade AdvertiseStun=$($AdvertiseStun -join ',')"
    Info 'dry-run 模式不下载、不上传文件、不修改远端服务器。'
    exit 0
}

Info "检查免密 SSH 并探测远端架构：$sshTarget"
$probe = Invoke-NativeQuiet 'ssh' ($sshArgs + @('--', $sshTarget, 'uname -m'))
if ($probe.Code -ne 0) { Die "连不上 $sshTarget（需要先配好免密登录，端口 $Port）" }
$remoteMachine = ("$($probe.Output)").Trim()
$remoteArch = switch ($remoteMachine) {
    'x86_64'  { 'amd64' }
    'amd64'   { 'amd64' }
    'aarch64' { 'arm64' }
    'arm64'   { 'arm64' }
    default   { Die "不支持的远端 CPU 架构：$remoteMachine（仅支持 x86_64/aarch64）" }
}
Info "远端架构：$remoteMachine -> linux-$remoteArch"

# ---------- 下载通道 ----------
# 优先级：-Proxy 显式 > Windows 系统代理 / gh proxy-url.txt > 本机 127.0.0.1:20808 > 直连。
# gh 走 HTTPS_PROXY/HTTP_PROXY（环境变量优先级高于 gh 自己的配置），curl 显式 -x。
function Parse-WinInetProxy([string]$raw) {
    if (-not $raw) { return '' }
    $raw = $raw.Trim()
    if (-not $raw) { return '' }
    if ($raw -match '=') {
        # 分协议格式：http=127.0.0.1:7890;https=127.0.0.1:7890
        $picked = ''
        foreach ($part in ($raw -split ';')) {
            if ($part -match '^\s*https=(.+)$') { $picked = $Matches[1].Trim(); break }
            if (-not $picked -and $part -match '^\s*http=(.+)$') { $picked = $Matches[1].Trim() }
        }
        $raw = $picked
    }
    if (-not $raw) { return '' }
    if ($raw -notmatch '^[a-zA-Z]+://') { $raw = "http://$raw" }
    return $raw
}

$proxyUrlFile = Join-Path $env:USERPROFILE 'AppData\Local\gh\proxy-url.txt'
if ($NoProxy) {
    $Proxy = ''
    Info '下载通道：按 -NoProxy 直连'
} elseif (-not $Proxy) {
    $sysProxy = ''
    if (Test-Path -LiteralPath $proxyUrlFile) {
        $rawFile = Get-Content -LiteralPath $proxyUrlFile -Raw -ErrorAction SilentlyContinue
        if ($rawFile) { $sysProxy = "$rawFile".Trim() }
    }
    if (-not $sysProxy) {
        try {
            $reg = Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -ErrorAction Stop
            if ($reg.ProxyEnable -eq 1 -and $reg.ProxyServer) {
                $sysProxy = Parse-WinInetProxy ([string]$reg.ProxyServer)
            }
        } catch { }
    }
    if ($sysProxy) {
        $Proxy = $sysProxy
        Info "下载通道：系统代理 $Proxy"
    } elseif (Test-NetConnection -ComputerName 127.0.0.1 -Port 20808 -InformationLevel Quiet -WarningAction SilentlyContinue) {
        $Proxy = 'http://127.0.0.1:20808'
        Info '下载通道：本机代理 127.0.0.1:20808'
    } else {
        Info '下载通道：直连（没有探到代理）'
    }
} else {
    Info "下载通道：-Proxy $Proxy"
}

function Set-DownloadProxy($on) {
    if ($on) {
        $env:HTTPS_PROXY = $Proxy
        $env:HTTP_PROXY = $Proxy
    } else {
        # 直连时把大小写代理变量与 ALL_PROXY 一并清掉，否则 gh/curl 仍会继承环境代理。
        Remove-Item Env:HTTPS_PROXY, Env:HTTP_PROXY, Env:https_proxy, Env:http_proxy, Env:ALL_PROXY, Env:all_proxy -ErrorAction SilentlyContinue
    }
}

Set-DownloadProxy ($Proxy -ne '')

# ---------- 本机下载并校验 Release ----------
# 两个仓库的 Release 都经 gh 取（gh 对公开仓库同样要求登录），看板仓库还是私有的。
if (-not (Get-Command gh -ErrorAction SilentlyContinue)) {
    Die '本机没有 gh：先 winget install GitHub.cli，再 gh auth login'
}
$ghAuth = Invoke-NativeQuiet 'gh' @('auth', 'status')
if ($ghAuth.Code -ne 0) { Die 'gh 还没登录，先运行 gh auth login' }

$work = Join-Path ([IO.Path]::GetTempPath()) ("rat-deploy-" + [Guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Force -Path $work | Out-Null
Info "临时目录：$work"

function Get-ReleaseTag($repo, $version) {
    if ($version -and $version -ne 'latest') { return $version }
    $res = Invoke-NativeQuiet 'gh' @('api', "repos/$repo/releases/latest", '--jq', '.tag_name')
    if ($res.Code -ne 0 -or -not $res.Output) { return '' }
    return ("$($res.Output)").Trim()
}

# 从加速站直取二进制。返回 $true 表示下好了且哈希与 SHA256SUMS 一致。
function Get-AssetFromMirror($repo, $version, $asset, $want) {
    if (-not $GhMirror) { return $false }
    if (-not (Get-Command curl.exe -ErrorAction SilentlyContinue)) {
        Warn '本机没有 curl.exe，跳过加速站'
        return $false
    }
    $tag = Get-ReleaseTag $repo $version
    if (-not $tag) {
        Warn '取不到 Release 标签，跳过加速站'
        return $false
    }
    $url = ($GhMirror.TrimEnd('/')) + "/https://github.com/$repo/releases/download/$tag/$asset"
    $path = Join-Path $work $asset
    Info "加速站下载 $asset（$GhMirror）"
    # curl.exe 不认 WinINET 设置，代理在这里显式传。
    $curlArgs = @('--fail', '--location', '--silent', '--show-error', '--retry', '2',
        '--connect-timeout', '10', '--max-time', '900', '--output', $path)
    if ($Proxy) { $curlArgs += @('-x', $Proxy) }
    $curlArgs += $url
    $ok = $false
    try {
        # 进度条会污染本机输出（被重定向时全是回车），静默下载、只在失败时给结论。
        $res = Invoke-NativeQuiet 'curl.exe' $curlArgs
        $ok = ($res.Code -eq 0)
    } catch {
        Warn "加速站请求出错：$($_.Exception.Message)"
    }
    if (-not $ok -or -not (Test-Path -LiteralPath $path)) {
        Warn '加速站下载失败，回退 gh'
        Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
        return $false
    }
    $got = Get-FileSha256 $path
    if ($got -ne $want) {
        # 加速站缓存了别的版本或不完整：丢掉，回退 gh 重下。
        Warn "加速站文件哈希不符（期望 $want，实际 $got），回退 gh"
        Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
        return $false
    }
    Info "校验通过（加速站）：$asset"
    return $true
}

function Get-Asset($repo, $version, $asset, $want, $allowMirror) {
    if ($allowMirror -and (Get-AssetFromMirror $repo $version $asset $want)) {
        return (Join-Path $work $asset)
    }
    $dl = @('release', 'download')
    if ($version -and $version -ne 'latest') { $dl += $version }
    $dl += @('--repo', $repo, '--pattern', $asset, '--dir', $work, '--clobber')
    Run-Checked 'gh' $dl "下载 $repo $version $asset"
    $path = Join-Path $work $asset
    if (-not (Test-Path -LiteralPath $path)) { Die "下载后找不到 $path" }
    return $path
}

function Get-Sum($repo, $version, $asset) {
    $dir = Join-Path $work ("sums-" + ($repo -replace '[^A-Za-z0-9]', '-'))
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $dl = @('release', 'download')
    if ($version -and $version -ne 'latest') { $dl += $version }
    $dl += @('--repo', $repo, '--pattern', 'SHA256SUMS', '--dir', $dir, '--clobber')
    Run-Checked 'gh' $dl "下载 $repo $version SHA256SUMS"

    $pattern = '(?i)^([0-9a-f]{64})\s+\*?' + [regex]::Escape($asset) + '$'
    $hit = Get-Content -LiteralPath (Join-Path $dir 'SHA256SUMS') |
        Where-Object { $_ -match $pattern } | Select-Object -First 1
    if (-not $hit) { Die "$asset 不在 SHA256SUMS 里" }
    return (($hit -split '\s+')[0]).ToLowerInvariant()
}

# 不用 Get-FileHash：有的机器上 Utility 模块坏了会报“无法识别”。直接用 .NET 读文件算。
function Get-FileSha256($path) {
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $fs = [IO.File]::OpenRead($path)
        try {
            return ([BitConverter]::ToString($sha.ComputeHash($fs)) -replace '-', '').ToLowerInvariant()
        } finally { $fs.Dispose() }
    } finally { $sha.Dispose() }
}

function Verify-File($path, $want, $label) {
    $got = Get-FileSha256 $path
    if ($got -ne $want) { Die "$label 校验失败：期望 $want，实际 $got" }
    Info "校验通过：$label"
}

$relayAsset = "remote-assist-relay-linux-$remoteArch"
$dashAsset = "relay-dashboard-linux-$remoteArch"

# 下载前统一解析并钉死具体 tag，避免 latest 在取 SHA256SUMS 与取二进制之间发生发版切换。
$resolvedRelayVer = Get-ReleaseTag $RelayRepo $RelayVersion
if ($resolvedRelayVer) { $RelayVersion = $resolvedRelayVer }
if (-not $SkipDashboard) {
    $resolvedDashVer = Get-ReleaseTag $DashboardRepo $DashboardVersion
    if ($resolvedDashVer) { $DashboardVersion = $resolvedDashVer }
}

# 先取 SHA256SUMS（小文件，一律从 GitHub 取），加速站下的二进制才有东西可比。
$relaySum = Get-Sum $RelayRepo $RelayVersion $relayAsset
Info "下载 relay（$RelayVersion）"
$relayPath = Get-Asset $RelayRepo $RelayVersion $relayAsset $relaySum $true
Verify-File $relayPath $relaySum $relayAsset

$dashPath = $null
$dashSum = $null
if (-not $SkipDashboard) {
    $dashSum = Get-Sum $DashboardRepo $DashboardVersion $dashAsset
    Info "下载看板（$DashboardVersion）"
    # 私有仓库：加速站只带不了鉴权，强制走 gh（此时已按需挂上代理）。
    $dashPath = Get-Asset $DashboardRepo $DashboardVersion $dashAsset $dashSum $false
    Verify-File $dashPath $dashSum $dashAsset
}

# ---------- 上传与执行（统一 try/finally 保证异常或中断时清理远端/本地临时文件） ----------
$scriptPath = Join-Path $PSScriptRoot 'deploy-relay-linux.sh'
if (-not (Test-Path -LiteralPath $scriptPath)) { Die "找不到 $scriptPath（与本脚本放在同一目录）" }
$scriptSum = Get-FileSha256 $scriptPath

# 参数单引号转义（POSIX）。用 char 拼装，避免 PowerShell 里 '' 的歧义。
function Quote-Sh([string]$s) {
    $q = [string][char]39
    $esc = $q + '\' + $q + $q
    return $q + $s.Replace($q, $esc) + $q
}

$remoteDir = ''
$code = 1
try {
    # 在远端用 mktemp -d 创建独占 0700 目录（显式模板 /tmp/rat-deploy.XXXXXX，不受 $TMPDIR 影响）。
    $mkRes = Invoke-NativeQuiet 'ssh' ($sshArgs + @('--', $sshTarget, 'umask 077 && mktemp -d /tmp/rat-deploy.XXXXXX'))
    if ($mkRes.Code -ne 0 -or -not $mkRes.Output) { Die '创建远端临时目录失败' }
    $remoteDir = ("$($mkRes.Output)").Trim()
    if ($remoteDir -notmatch '^/tmp/rat-deploy\.[A-Za-z0-9]{6}$') {
        $remoteDir = ''
        Die "远端 mktemp 返回异常路径，中止执行"
    }
    $remoteRelay = "$remoteDir/relay"
    $remoteDash = "$remoteDir/relay-dashboard"
    $remoteScript = "$remoteDir/deploy-relay-linux.sh"
    $remoteKey = "$remoteDir/ts-authkey"

    Info "上传到服务器 $remoteDir（0700 独占目录）"
    $scpArgs = @('-P', "$Port", '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15', '-o', 'StrictHostKeyChecking=accept-new')
    Run-Checked 'scp' ($scpArgs + @('--', $relayPath, "${scpTarget}:$remoteRelay")) '上传 relay'
    if ($dashPath) {
        Run-Checked 'scp' ($scpArgs + @('--', $dashPath, "${scpTarget}:$remoteDash")) '上传看板'
    }
    Run-Checked 'scp' ($scpArgs + @('--', $scriptPath, "${scpTarget}:$remoteScript")) '上传部署脚本'

    # ---------- Tailscale auth key（可选，经 ssh 管道以 0600 落盘，不在本机落盘、不上命令行） ----------
    $hasAuthKey = $false
    if (-not $SkipTailscale) {
        $tsKey = AskSecret 'Tailscale auth key（留空则服务器打印网页授权链接，回车继续）'
        if ($tsKey) {
            if ($tsKey -notmatch '^[A-Za-z0-9_-]+$') { Die 'auth key 含意外字符' }
            $old = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                $tsKey | & ssh @sshArgs $sshTarget "umask 077 && install -m 0600 /dev/stdin $(Quote-Sh $remoteKey)" 2>$null | Out-Null
                $keyCode = $LASTEXITCODE
            } finally {
                $ErrorActionPreference = $old
            }
            if ($keyCode -ne 0) { Die "上传 auth key 失败（退出码 $keyCode）" }
            $hasAuthKey = $true
        }
    }

    # ---------- 组装远端命令 ----------
    $remoteArgs = @(
        '--host', $RelayHost,
        '--node-name', $NodeName,
        '--operator', $Operator,
        '--relay-bin', $remoteRelay,
        '--relay-sha256', $relaySum
    )
    if ($SkipDashboard) {
        $remoteArgs += '--skip-dashboard'
    } else {
        $remoteArgs += @('--dashboard-bin', $remoteDash, '--dashboard-sha256', $dashSum)
    }
    if ($Region) { $remoteArgs += @('--region', $Region) }
    if ($WithQuic) { $remoteArgs += '--with-quic' }
    if ($WithStun) { $remoteArgs += '--with-stun' }
    if ($AdvertiseStun) { $remoteArgs += @('--advertise-stun', ($AdvertiseStun -join ',')) }
    if ($SkipTailscale) { $remoteArgs += '--skip-tailscale' }
    if ($TsHostname) { $remoteArgs += @('--ts-hostname', $TsHostname) }
    if ($hasAuthKey) { $remoteArgs += @('--ts-authkey-file', $remoteKey) }
    if ($Upgrade) { $remoteArgs += '--upgrade' }
    if ($DryRun) { $remoteArgs += '--dry-run' }
    # 服务器若自己要从 GitHub 取 relay（没传 --relay-bin 时不会走这条），带上加速站。
    if ($GhMirror) { $remoteArgs += @('--gh-mirror', $GhMirror) }

    $quoted = (($remoteArgs | ForEach-Object { Quote-Sh $_ }) -join ' ')
    # 执行前先核对远端脚本的 SHA-256 与本机一致，防止任何窗口期篡改。
    $verifyAndRun = "printf '%s  %s\n' $(Quote-Sh $scriptSum) $(Quote-Sh $remoteScript) | sha256sum -c - >/dev/null && if [ `$(id -u) -eq 0 ]; then bash $(Quote-Sh $remoteScript) $quoted; else sudo bash $(Quote-Sh $remoteScript) $quoted; fi"
    if ($User -ne 'root') { Warn '非 root 用户：若 sudo 需要密码，请在提示时输入；也可改用 root。' }

    Info '开始在服务器上部署（可能持续数分钟）'
    # -t 申请终端：交互式 tailscale up 的登录链接能实时显示在本机。
    # ssh 往 stderr 写字时 PowerShell 5.1 会报 NativeCommandError，这里临时放宽并按退出码判断。
    $old = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        & ssh @sshArgs -t $sshTarget $verifyAndRun
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $old
    }
} finally {
    # 无论成功、失败还是 Ctrl+C 中断，必定清理远端临时目录（含 auth key）与本机临时目录。
    if ($remoteDir -match '^/tmp/rat-deploy\.[A-Za-z0-9]{6}$') {
        $null = Invoke-NativeQuiet 'ssh' ($sshArgs + @($sshTarget, "rm -rf $(Quote-Sh $remoteDir)"))
    }
    if (-not $KeepWorkDir -and (Test-Path -LiteralPath $work)) {
        Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
    }
}

if ($code -ne 0) { Die "服务器端部署退出码 $code（见上方输出）" }
Info '完成。请按上方汇总在本机签发节点证书，并上传到节点列表管理页。'
