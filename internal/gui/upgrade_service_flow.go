package gui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// serviceUpgradePlan 把服务模式升级中「可复用的纯逻辑」抽出来，便于单测：
// 备份/失败文件名、服务控制命令、恢复命令。
type serviceUpgradePlan struct {
	svc    *serviceIdentity
	backup string // 旧 exe 备份
	failed string // 换上新 exe 后失败时移开的位置
	helper string // 候选二进制（用于 upgrade-finalize 替换/回滚）
}

func newServiceUpgradePlan(svc *serviceIdentity, helper, id string) serviceUpgradePlan {
	return serviceUpgradePlan{
		svc:    svc,
		backup: svc.ExePath + ".old-" + id,
		failed: svc.ExePath + ".failed-" + id,
		helper: helper,
	}
}

// decodeCodeFile 解析协助码文件（纯函数）。
func decodeCodeFile(raw string, out *upgradeCodeFile) error {
	return json.Unmarshal([]byte(strings.TrimSpace(raw)), out)
}

// handleServiceUpgrade 服务模式（SCM / systemd）下的通道内升级：
//
//	上传候选 → 起过渡 share 接管通道 → 装新 exe → 结束旧服务子进程（服务监管自动拉起
//	新版）→ 从服务的 --code-file 读回新协助码 → 连到服务 share → 结束过渡 share。
//
// 为什么不能直接停服务：服务 share 就是这条控制通道本身，停服务等于亲手切断自己，
// 后续命令（含回滚）都发不出去，服务会停在 STOPPED。过渡 share 让通道活过服务重启；
// 同一时刻最多两个 share，收尾只剩服务监管的那一个。Linux 的 systemd unit 以普通用户
// 运行，systemctl stop/start 需要 root/polkit，所以两个平台都只杀主进程、交给监管拉起。
func (s *Server) handleServiceUpgrade(ctx context.Context, w http.ResponseWriter, client *MCPClient,
	localPath, filename string, probe remoteProcessProbe, svc *serviceIdentity,
	oldCode, oldServer string, oldNoAuth bool, oldMinProto, effectiveServer, defaultServer, verifiedSHA string) {

	packageArch, err := inspectUpgradeBinary(localPath, probe.OS)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if packageArch != probe.Arch {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("升级包架构为 %s/%s，远端为 %s/%s", probe.OS, packageArch, probe.OS, probe.Arch)})
		return
	}
	if localVersion := localCandidateVersion(localPath); localVersion != "" {
		if newer, known := newerBuild(localVersion, probe.Version); known && !newer {
			writeUpgradeNotNeeded(w, probe.Version, localVersion)
			return
		}
	}

	id := randomUpgradeID()
	upgradeDir := remoteJoin(probe.OS, upgradeStageParent(probe), ".remote-assist-upgrade-"+id)
	candidate := remoteJoin(probe.OS, upgradeDir, "remote-assist-new"+exeSuffix(probe.OS))
	controllerCode := remoteJoin(probe.OS, upgradeDir, "controller.json")
	controllerPID := remoteJoin(probe.OS, upgradeDir, "controller.pid")
	controllerLog := remoteJoin(probe.OS, upgradeDir, "controller.log")
	plan := newServiceUpgradePlan(svc, candidate, id)

	if err := prepareRemoteUpgradeDir(ctx, client, probe.OS, upgradeDir); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "创建远端升级目录失败: " + err.Error()})
		return
	}
	// 过渡 share 由我们自己起，收尾必须由我们结束；失败分支同样要清理。
	controllerAttempted := false // 已发出启动命令（子进程可能已经起来了）
	controllerPIDValue := 0
	controllerDone := false // 已主动结束，defer 不再处理
	connectedToController := false
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		// 若当前通道仍连在过渡 share（controller）上，必须先删暂存目录再杀 controller：
		// 否则先杀 controller 会自断控制通道，导致 removeRemoteUpgradeDir 必然失败并留下完整二进制与活协助码。
		if connectedToController && !controllerDone {
			_ = removeRemoteUpgradeDir(cleanCtx, client, probe.OS, upgradeDir)
		}
		if !controllerDone {
			pid := controllerPIDValue
			if pid <= 1 && controllerAttempted {
				// 启动命令已发出但没等到回执（exec 超时等）：按本次升级目录里的 pid 文件兜底。
				// 目录名每次随机新建，文件只可能是本流程的过渡 share 写的。
				if raw, err := readRemoteText(cleanCtx, client, controllerPID); err == nil {
					if v, perr := parseUpgradePID(raw); perr == nil {
						pid = v
					}
				}
			}
			if pid > 1 {
				_ = killRemotePID(cleanCtx, client, probe.OS, pid)
			}
		}
		if !connectedToController || controllerDone {
			_ = removeRemoteUpgradeDir(cleanCtx, client, probe.OS, upgradeDir)
		}
	}()

	var localSize int64
	if st, statErr := os.Stat(localPath); statErr == nil {
		localSize = st.Size()
	}
	s.AppendLog("upgrade", fmt.Sprintf("开始分块上传 %s（%.1f MiB）到 %s（服务模式）", filename, float64(localSize)/(1<<20), candidate))
	s.upgradeMeter("upload", 0, 0, localSize, "正在上传 "+filename)
	s.beginUpgradeUploadTrack(candidate, filename, localSize)
	var transfer struct {
		Bytes int64 `json:"bytes"`
	}
	uploadErr := callRemoteJSON(ctx, client, "upload_file", map[string]any{"local_path": localPath, "remote_path": candidate}, &transfer)
	s.endUpgradeUploadTrack()
	if uploadErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "上传升级包失败，服务未改动: " + uploadErr.Error()})
		return
	}
	s.AppendLog("upgrade", fmt.Sprintf("上传完成 %s（%d 字节）", filename, transfer.Bytes))
	s.upgradeMeter("stage", 100, localSize, localSize, "上传完成，正在校验远端二进制")
	if verifiedSHA != "" {
		if err := verifyRemoteBinarySHA256(ctx, client, probe.OS, candidate, verifiedSHA); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "远端升级包完整性校验失败，服务未改动: " + err.Error()})
			return
		}
	}
	if probe.OS == "linux" {
		if _, err := execRemote(ctx, client, []string{"chmod", "0755", candidate}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "设置升级包执行权限失败: " + err.Error()})
			return
		}
	}
	versionResult, err := execRemote(ctx, client, []string{candidate, "--version"})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "候选二进制无法在远端运行: " + err.Error()})
		return
	}
	candidateVersion := extractVersion(versionResult.Stdout)
	if candidateVersion == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无法读取候选二进制版本"})
		return
	}
	if newer, known := newerBuild(candidateVersion, probe.Version); known && !newer {
		writeUpgradeNotNeeded(w, probe.Version, candidateVersion)
		return
	}

	// 1) 先让过渡 share 接管通道：服务 share 随后会被服务监管结束，而这条控制通道
	//    （我们）必须活下来。过渡 share 是普通的 --new-instance，不碰服务实例锁与宿主
	//    code-file，也不与服务的持久 ClientID 冲突。
	s.upgradeProgress("正在启动过渡 share 接管通道")
	controllerAttempted = true
	if err := startServiceTransition(ctx, client, probe, candidate, controllerCode, controllerPID, controllerLog, effectiveServer); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "启动过渡 share 失败，服务未改动: " + err.Error()})
		return
	}
	progressCtx, progressCancel := context.WithTimeout(ctx, 60*time.Second)
	controllerInfo, controllerPIDObserved, err := waitForUpgradeFiles(progressCtx, client, controllerCode, controllerPID)
	progressCancel()
	// 先记录已经观测到的 PID：即使这里失败，defer 也能把过渡 share 收掉，不留孤儿。
	controllerPIDValue = controllerPIDObserved
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "过渡 share 未能发布协助码，服务未改动: " + err.Error()})
		return
	}
	controllerServer := upgradeReconnectServer(oldServer, defaultServer, controllerInfo.Server)
	controllerMeta, connErr := reconnectPeer(ctx, client, controllerInfo.Code, controllerServer, oldNoAuth, oldMinProto)
	if retry, used, ok := upgradeRetryServer(oldServer, defaultServer, controllerServer, connErr); ok {
		s.upgradeProgress("连不上过渡 share 写下的地址 " + controllerServer + "，改用连 old 时的地址 " + used + " 再试")
		if meta, retryErr := reconnectPeer(ctx, client, controllerInfo.Code, retry, oldNoAuth, oldMinProto); retryErr == nil {
			controllerMeta, connErr, controllerServer = meta, nil, retry
		}
	}
	if connErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "连接过渡 share 失败，服务未改动: " + connErr.Error()})
		return
	}
	// 通道已迁到过渡 share：此后即使本流程中途失败，自动重连也应以它为准。
	connectedToController = true
	s.setLiveTarget(controllerInfo.Code, controllerServer, controllerMeta)
	// 过渡 share 的版本即候选版本：它已是新版，后续步骤用它自带的 upgrade-finalize
	// 做清理/回滚也一致（服务装上的就是同一个二进制）。
	s.upgradeProgress("通道已切到过渡 share（" + controllerMeta.PeerVersion + "）")

	// 记录码文件基准时间：用来判定"服务 share 已写新码"（见 codeFileBaseline）。
	// 服务 share 用持久 ClientID，relay 复用会话时新码可能与旧码相同（"协助码不变"
	// 正是设计目标），所以只认"文件在基准之后被重写过"，不比对内容。
	codeMTime, _ := remoteMTime(ctx, client, svc.OS, svc.CodeFile)
	codeMTime = codeFileBaseline(codeMTime)

	// 2) 装新 exe。Windows 上运行中的 exe 可以改名：旧文件挪成备份、候选放到原路径，
	//    服务监管之后从原路径拉起的就是新版。
	s.upgradeProgress("正在安装新版本")
	if err := replaceServiceExecutable(ctx, client, svc, plan); err != nil {
		msg := "安装新版本失败，服务未改动: " + err.Error()
		note, reconnectedOld := s.rollbackServiceUpgrade(client, svc, plan, oldCode, oldServer, oldNoAuth, oldMinProto, defaultServer)
		if reconnectedOld {
			connectedToController = false
		}
		msg += note
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}

	// 3) 重启服务以加载新版本：
	//    - Windows：此时控制通道已切至独立过渡 share（不随服务停止而断），优先走完整
	//      stop → start 让 SCM 宿主父进程与 share 子进程一并退出并以新版重启，彻底释放旧 exe
	//      的映像映射，收尾时即可当场秒删 plan.backup（无需登记系统重启后删除）；若权限不足
	//      无法停服务，自动降级为仅结束旧子进程由监管重拉。
	//    - Linux：systemd unit 以普通用户运行无 systemctl restart 权限，结束主进程由
	//      Restart=always 拉起新版。
	oldServicePID := probe.PID
	if svc.OS == "linux" {
		if pid, pidErr := linuxMainPID(ctx, client, svc); pidErr == nil {
			oldServicePID = pid
		}
	}
	s.upgradeProgress("正在重启服务 " + svc.Name)
	if err := restartServiceForUpgrade(ctx, client, svc, oldServicePID); err != nil {
		msg := "重启服务失败: " + err.Error()
		note, reconnectedOld := s.rollbackServiceUpgrade(client, svc, plan, oldCode, oldServer, oldNoAuth, oldMinProto, defaultServer)
		if reconnectedOld {
			connectedToController = false
		}
		msg += note
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}

	// 4) 从服务的 --code-file 读回新码，连到服务 share。
	s.upgradeProgress("等待服务 share 写出新协助码")
	serviceCode, err := waitServiceCode(ctx, client, svc, codeMTime, serviceCodeTimeout)
	if err != nil {
		msg := "服务已重启，但没有读到新协助码: " + err.Error()
		note, reconnectedOld := s.rollbackServiceUpgrade(client, svc, plan, oldCode, oldServer, oldNoAuth, oldMinProto, defaultServer)
		if reconnectedOld {
			connectedToController = false
		}
		msg += note
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}
	s.upgradeProgress("正在连接服务 share")
	svcServer := upgradeReconnectServer(oldServer, defaultServer, serviceCode.Server)
	svcMeta, connErr := reconnectPeer(ctx, client, serviceCode.Code, svcServer, oldNoAuth, oldMinProto)
	if retry, used, ok := upgradeRetryServer(oldServer, defaultServer, svcServer, connErr); ok {
		s.upgradeProgress("连不上服务 share 写下的地址 " + svcServer + "，改用连 old 时的地址 " + used + " 再试")
		if meta, retryErr := reconnectPeer(ctx, client, serviceCode.Code, retry, oldNoAuth, oldMinProto); retryErr == nil {
			svcMeta, connErr, svcServer = meta, nil, retry
		}
	}
	if connErr != nil {
		// 过渡 share 马上会被 defer 结束，自动重连的目标要立刻改成服务 share 的新码，
		// 断线后 guardLoop 才能回连到真正活着的那个，而不是去撞已经退出的过渡 share。
		s.setReconnectTarget(serviceCode.Code, svcServer)
		msg := "升级已生效，但本端没能连上服务 share: " + connErr.Error()
		msg += "；请在远端用协助码 " + formatCodeForUser(serviceCode.Code) + " 重新连接"
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg, "new_code": serviceCode.Code, "new_version": candidateVersion})
		return
	}
	if svcMeta.PeerVersion != "" && extractVersion(svcMeta.PeerVersion) != candidateVersion {
		// 此时通道已切到服务 share：绝不可经服务 share 自身执行回滚（会停掉自己导致服务停死失联）。
		// 先尝试切回过渡 share（controller），切回成功后再回滚；若切回失败则保留当前服务通道交由用户处理。
		msg := fmt.Sprintf("升级后服务 share 版本不符：期望 %s，实际 %s", candidateVersion, svcMeta.PeerVersion)
		rebackCtx, rebackCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, rebackErr := reconnectPeer(rebackCtx, client, controllerInfo.Code, controllerServer, oldNoAuth, oldMinProto)
		rebackCancel()
		if rebackErr == nil {
			connectedToController = true
			note, reconnectedOld := s.rollbackServiceUpgrade(client, svc, plan, oldCode, oldServer, oldNoAuth, oldMinProto, defaultServer)
			if reconnectedOld {
				connectedToController = false
			}
			msg += note
		} else {
			connectedToController = false
			s.setReconnectTarget(serviceCode.Code, svcServer)
			msg += "；切回过渡通道失败，未执行自动回滚，已保留当前连接"
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg, "new_code": serviceCode.Code})
		return
	}
	connectedToController = false

	// 5) 收尾：优雅结束过渡 share 并等其退出（释放暂存目录内候选 exe 与日志句柄），
	//    再清理旧 exe 备份；完整重启服务后旧 exe 已无任何进程映射，可当场秒删。
	//    使用已安装到原路径的 svc.ExePath 执行辅助命令，避免占用暂存目录中的 candidate。
	s.upgradeProgress("正在结束过渡 share 并清理旧文件")
	cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	stopRemoteProcessGraceful(cleanCtx, client, probe.OS, svc.ExePath, controllerPIDValue, candidate)
	controllerDone = true // 已主动结束，defer 只负责删净 upgradeDir
	cleanupNote := removeBackupBestEffort(cleanCtx, client, svc, svc.ExePath, plan.backup)
	cancel()

	s.mu.Lock()
	if s.client == client {
		s.connected = true
		s.recordConnectMetadata(mustJSON(svcMeta), serviceCode.Code, svcServer, oldNoAuth, oldMinProto)
	}
	s.mu.Unlock()
	s.upgrading.Store(false)
	s.broadcast("event: connected\n")
	s.upgradeMeter("done", 100, 0, 0, "升级完成")
	s.AppendLog("upgrade", fmt.Sprintf("服务 %s 升级完成：%s → %s", svc.Name, probe.Version, candidateVersion))
	result := map[string]any{
		"ok": true, "current_version": probe.Version, "new_version": candidateVersion,
		"peer_version": svcMeta.PeerVersion, "replaced_path": probe.Exe,
		"service": svc.Name, "new_code": serviceCode.Code,
	}
	if verifiedSHA != "" {
		result["sha256"] = verifiedSHA
	}
	if cleanupNote != "" {
		result["warning"] = strings.TrimPrefix(cleanupNote, "；")
	}
	writeJSON(w, http.StatusOK, result)
}

// setLiveTarget 更新自动重连用的「最近一次连接目标」。升级把通道在 old / 过渡 / 服务
// share 之间迁移时同步记录，中途断线才能回到正确的一方，而不是过期的那一方。
func (s *Server) setLiveTarget(code, server string, meta connectMetadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastCode, s.lastServer = code, server
	if meta.PeerVersion != "" {
		s.peerVersion = meta.PeerVersion
	}
	if meta.PeerHost != "" {
		s.peerHost = meta.PeerHost
	}
	if meta.Server != "" {
		s.effectiveSrv = meta.Server
	}
	if meta.SessionID != "" {
		s.sessionID = meta.SessionID
	}
	s.datagram = meta.Datagram
	s.desktopReadOnly = meta.DesktopReadOnly
	s.connected = true
}

// setReconnectTarget 只更新自动重连目标，不改连通状态。用于「当前通道马上会被结束，
// 但下一次断线应该回连别处」的场合：guardLoop 在通道退出时读取 lastCode/lastServer。
func (s *Server) setReconnectTarget(code, server string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastCode, s.lastServer = code, server
}

func exeSuffix(remoteOS string) string {
	if remoteOS == "windows" {
		return ".exe"
	}
	return ""
}

// formatCodeForUser 让协助码更易读（12 位分 4 组）。
func formatCodeForUser(code string) string {
	var b strings.Builder
	for i, r := range code {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// startServiceTransition 用候选二进制起一个「过渡 share」：它接管 help 通道，在服务重启
// 期间替我们执行命令。以 upgrade-stage --controller 启动，进程脱离当前会话；参数沿用
// old share 的策略，只换 server/code-file，并剥掉服务相关旗标。
//
// Linux 旧版服务安装的 share 命令行里没有 --service-managed（systemd 直接 exec share，
// 进程树里也认不出），升级时传给过渡 share 的参数里可能带着 --enable-desktop 之外的东西
// 但绝不可能带着服务标记，这正是过渡 share 应有的身份。
func startServiceTransition(ctx context.Context, client *MCPClient, probe remoteProcessProbe, helper, codeFile, pidFile, logFile, server string) error {
	if server == "" {
		return errors.New("没有可用的中转服务地址，无法启动过渡 share")
	}
	// `--` 之前是 upgrade-stage 自己的参数，之后必须原样是 old share 的命令行：
	// --controller 会在里面剥掉 --service-managed / --upgrade-successor / --log-file，
	// 换成过渡 share 自己的日志文件（服务的日志由服务拉起的新子进程持有，两边同时写
	// 会互相截断）。
	args := []string{helper, "upgrade-stage", "--controller",
		"--old-pid", strconv.Itoa(probe.PID),
		"--code-file", codeFile, "--pid-file", pidFile, "--log-file", logFile,
		"--server", server, "--"}
	args = append(args, probe.Argv...)
	if _, err := execRemoteTimeout(ctx, client, args, 90000); err != nil {
		return err
	}
	return nil
}

// restartServiceForUpgrade 在已切换至过渡 share 后重启目标服务：
// Windows 优先执行完整 stop → start，让 Session 0 的 SCM 宿主进程与 share 子进程同时退出并
// 加载新版本 exe，彻底释放旧 exe 备份的映像占用（不再需要登记系统重启后删除）；
// 若 stop 失败（例如极端环境下非管理员/受限权限），平滑降级为仅结束旧子进程由监管重拉。
// Linux 仍采用结束主进程由 systemd Restart=always 拉起。
func restartServiceForUpgrade(ctx context.Context, client *MCPClient, svc *serviceIdentity, probePID int) error {
	if svc.OS == "windows" {
		if err := stopServiceForUpgrade(ctx, client, svc); err == nil {
			return startServiceForUpgrade(ctx, client, svc)
		}
		// stop 失败时降级：单次复查服务状态，若已停则直接拉起，否则仅结束旧子进程由 SCM 监管重拉。
		if waitServiceState(ctx, client, svc, false, 0) == nil {
			return startServiceForUpgrade(ctx, client, svc)
		}
		return restartServiceChild(ctx, client, svc, probePID)
	}
	return restartServiceChild(ctx, client, svc, probePID)
}

// stopRemoteProcessGraceful 优先通过已安装的新版二进制发送优雅退出信号并等待进程退出，
// 携带 expectedExe 防止 PID 复用误杀；失败时（如旧版不支持 stop-pid）无缝回落到 killRemotePID。
func stopRemoteProcessGraceful(ctx context.Context, client *MCPClient, remoteOS, helperExe string, pid int, expectedExe string) {
	if pid <= 1 {
		return
	}
	if remoteOS == "windows" && helperExe != "" {
		args := []string{helperExe, "upgrade-finalize", "--action", "stop-pid", "--pid", strconv.Itoa(pid)}
		if expectedExe != "" {
			args = append(args, "--expected-exe", expectedExe)
		}
		if _, err := execRemoteTimeout(ctx, client, args, 20000); err == nil {
			return
		}
	}
	_ = killRemotePID(ctx, client, remoteOS, pid)
}

// restartServiceChild 结束旧的服务子进程，让服务监管立刻从原路径拉起新版：
// Windows 的 SCM 主体在子进程退出后 2 秒内重拉；systemd 的 Restart=always 在
// RestartSec 后重拉。服务本身保持运行，不经过 STOPPED。
// probePID 是升级前那个 share（服务子进程）的 PID，只能按 PID 结束——绝不能按映像名。
//
// Linux 不调 systemctl restart：unit 以普通用户运行（User=...），对系统 unit 执行
// restart/stop 需要 root 或 polkit 授权，服务进程自己多半没有；而 kill 自己的主进程
// 不需要任何权限，Restart=always 会照常拉起。
func restartServiceChild(ctx context.Context, client *MCPClient, svc *serviceIdentity, probePID int) error {
	if svc.OS == "windows" {
		if probePID > 1 {
			if err := killRemotePID(ctx, client, svc.OS, probePID); err != nil {
				return fmt.Errorf("结束旧服务子进程失败: %w", err)
			}
		}
		// SCM 主体不随子进程退出，服务状态应保持 RUNNING。
		return waitServiceState(ctx, client, svc, true, serviceStartTimeout)
	}
	pid := probePID
	if cur, err := linuxMainPID(ctx, client, svc); err == nil {
		pid = cur
	}
	if pid <= 1 {
		return errors.New("无法确定服务主进程 PID")
	}
	if err := killRemotePID(ctx, client, svc.OS, pid); err != nil {
		return fmt.Errorf("结束旧服务主进程失败: %w", err)
	}
	if err := waitServiceMainPIDChange(ctx, client, svc, pid, serviceStartTimeout); err != nil {
		return err
	}
	return waitServiceState(ctx, client, svc, true, 10*time.Second)
}

// waitServiceMainPIDChange 等 systemd 用新进程替换 oldPID。杀掉主进程后 is-active 可能
// 短暂仍是 active（systemd 还没处理完退出），只等状态会立刻返回，所以必须等 MainPID 变。
func waitServiceMainPIDChange(ctx context.Context, client *MCPClient, svc *serviceIdentity, oldPID int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if pid, err := linuxMainPID(ctx, client, svc); err == nil && pid != oldPID {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("服务 %s 未在主进程 %d 退出后重新拉起", svc.Name, oldPID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// killRemotePID 按 PID 结束远端进程（Windows 用 taskkill /PID，Linux 用 kill -TERM）。
// 只按 PID，不用映像名：按映像名的 taskkill /IM 会误伤同一二进制的其他实例（包括
// 协助端自己的 remote-debug MCP 服务端）。目标已退出时按成功处理——并发重启、服务监管
// 提前重拉都会让 PID 消失，这不是失败。
func killRemotePID(ctx context.Context, client *MCPClient, remoteOS string, pid int) error {
	if pid <= 1 {
		return nil
	}
	if remoteOS == "windows" {
		_, err := execRemoteTimeout(ctx, client, []string{"taskkill", "/F", "/PID", strconv.Itoa(pid)}, 20000)
		if err == nil {
			return nil
		}
		// taskkill 对已退出的 PID 返回非零，且错误文本随系统语言变化。按 PID 复查一次：
		// 进程已不在就是成功（并发重启、服务监管提前重拉都会出现这种情况）。
		res, probeErr := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			fmt.Sprintf("if (Get-Process -Id %d -ErrorAction SilentlyContinue) { exit 0 } else { exit 3 }", pid)}, 15000)
		if probeErr != nil && res.ExitCode == 3 {
			return nil // 复查确认进程不存在
		}
		return err
	}
	res, err := execRemoteTimeout(ctx, client, []string{"kill", "-TERM", strconv.Itoa(pid)}, 20000)
	if err != nil && !strings.Contains(res.Stderr, "No such process") {
		return err
	}
	return nil
}

// linuxMainPID 取 systemd unit 的主进程 PID；取不到时返回 0。
func linuxMainPID(ctx context.Context, client *MCPClient, svc *serviceIdentity) (int, error) {
	res, err := execRemoteTimeout(ctx, client, []string{"systemctl", "show", "-p", "MainPID", "--value", svc.Name + ".service"}, 15000)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("无法读取服务 %s 的主进程 PID: %q", svc.Name, strings.TrimSpace(res.Stdout))
	}
	return pid, nil
}

// stopServiceForUpgrade 停服务并等它真正停下（回滚路径使用）。
func stopServiceForUpgrade(ctx context.Context, client *MCPClient, svc *serviceIdentity) error {
	if _, err := execRemoteTimeout(ctx, client, serviceControl(svc, "stop"), 30000); err != nil {
		// 已经停止的服务 sc.exe 会返回非零，用状态兜底确认。
		if stateErr := waitServiceState(ctx, client, svc, false, 5*time.Second); stateErr != nil {
			return fmt.Errorf("%w（状态确认: %v）", err, stateErr)
		}
	}
	return waitServiceState(ctx, client, svc, false, serviceStopTimeout)
}

// startServiceForUpgrade 起服务并等它进入运行状态。
func startServiceForUpgrade(ctx context.Context, client *MCPClient, svc *serviceIdentity) error {
	if _, err := execRemoteTimeout(ctx, client, serviceControl(svc, "start"), 30000); err != nil {
		return err
	}
	return waitServiceState(ctx, client, svc, true, serviceStartTimeout)
}

// replaceServiceExecutable 把候选文件换成服务可执行文件：先备份原文件，再把候选
// 复制/移动到目标路径。Windows 上运行中的 exe 不能覆盖，但可以改名；Linux 可直接
// 原子替换运行中的文件。
func replaceServiceExecutable(ctx context.Context, client *MCPClient, svc *serviceIdentity, plan serviceUpgradePlan) error {
	if svc.OS == "windows" {
		// 原文件改名到备份，再把候选复制到原路径（候选可能在系统临时目录，跨卷 rename 不可靠）。
		if _, err := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			windowsPowerShellArgScript(plan.svc.ExePath+"\n"+plan.backup+"\n"+plan.helper, "Move-Item -LiteralPath ($value -split \"`n\")[0] -Destination ($value -split \"`n\")[1] -Force; Copy-Item -LiteralPath ($value -split \"`n\")[2] -Destination ($value -split \"`n\")[0] -Force")}, 60000); err != nil {
			return fmt.Errorf("替换 Windows 服务可执行文件失败: %w", err)
		}
		return nil
	}
	// Linux 允许替换运行中的文件；先复制一份备份（回滚靠它），再原子替换并保留权限。
	if _, err := execRemoteTimeout(ctx, client, []string{"cp", "-p", "--", plan.svc.ExePath, plan.backup}, 60000); err != nil {
		return fmt.Errorf("备份 Linux 服务可执行文件失败: %w", err)
	}
	if _, err := execRemoteTimeout(ctx, client, []string{plan.helper, "upgrade-finalize", "--source", plan.helper, "--target", plan.svc.ExePath}, 60000); err != nil {
		// 替换失败时服务仍是旧版本，备份留着只会误导回滚，删掉。
		_ = removeWithRetryRemote(ctx, client, plan.svc.OS, plan.backup)
		return fmt.Errorf("替换 Linux 服务可执行文件失败: %w", err)
	}
	return nil
}

// restoreServiceFile 只恢复旧可执行文件，不动服务状态；恢复成功后顺手清理残留的 plan.failed。
func restoreServiceFile(ctx context.Context, client *MCPClient, svc *serviceIdentity, plan serviceUpgradePlan) error {
	if svc.OS == "windows" {
		script := "if (Test-Path -LiteralPath (($value -split \"`n\")[1])) { if (Test-Path -LiteralPath (($value -split \"`n\")[0])) { Move-Item -LiteralPath (($value -split \"`n\")[0]) -Destination (($value -split \"`n\")[2]) -Force }; Move-Item -LiteralPath (($value -split \"`n\")[1]) -Destination (($value -split \"`n\")[0]) -Force; if (Test-Path -LiteralPath (($value -split \"`n\")[2])) { Remove-Item -LiteralPath (($value -split \"`n\")[2]) -Force -ErrorAction SilentlyContinue } }"
		if _, err := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			windowsPowerShellArgScript(svc.ExePath+"\n"+plan.backup+"\n"+plan.failed, script)}, 60000); err != nil {
			return fmt.Errorf("恢复旧可执行文件失败: %w", err)
		}
		return nil
	}
	if _, err := execRemoteTimeout(ctx, client, []string{"sh", "-c",
		`if [ -f "$1" ]; then mv -f "$1" "$0"; fi; rm -f "$2"`, plan.svc.ExePath, plan.backup, plan.failed}, 60000); err != nil {
		return fmt.Errorf("恢复旧可执行文件失败: %w", err)
	}
	return nil
}

// rollbackServiceUpgrade 回滚：换回旧可执行文件、重新拉起服务，并用原协助码重新连上。
// 控制通道此时在过渡 share，不受服务重启影响。返回给用户看的说明以及是否已成功连回旧服务 share。
func (s *Server) rollbackServiceUpgrade(client *MCPClient, svc *serviceIdentity, plan serviceUpgradePlan, oldCode, oldServer string, oldNoAuth bool, oldMinProto, defaultServer string) (string, bool) {
	rbCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var errs []string
	reconnectedOld := false
	if svc.OS == "windows" {
		// Windows 必须先停服务：运行中的 exe 能改名，但"换回旧文件"必须先让监管停下，
		// 否则 SCM 会在文件还没放回时重新拉起。
		if err := stopServiceForUpgrade(rbCtx, client, svc); err != nil {
			errs = append(errs, "停止服务失败: "+err.Error())
		}
		if err := restoreServiceFile(rbCtx, client, svc, plan); err != nil {
			errs = append(errs, err.Error())
		}
		if err := startServiceForUpgrade(rbCtx, client, svc); err != nil {
			errs = append(errs, "重新启动服务失败: "+err.Error())
		}
	} else {
		// Linux 不需要 systemctl stop/start（服务进程多半没有那个权限）：先原地放回旧文件
		// （运行中的映像可以替换），再结束当前主进程，由 Restart=always 用旧文件重新拉起。
		if err := restoreServiceFile(rbCtx, client, svc, plan); err != nil {
			errs = append(errs, err.Error())
		}
		needStart := false
		pid, pidErr := linuxMainPID(rbCtx, client, svc)
		switch {
		case pidErr != nil:
			// unit 已经不在运行（可能因新版本崩溃循环用满 StartLimitBurst 停在 failed）。
			needStart = true
		default:
			if killErr := killRemotePID(rbCtx, client, svc.OS, pid); killErr != nil {
				errs = append(errs, "结束当前服务进程失败: "+killErr.Error())
				needStart = true
			} else if waitErr := waitServiceMainPIDChange(rbCtx, client, svc, pid, serviceStartTimeout); waitErr != nil {
				errs = append(errs, waitErr.Error())
				needStart = true
			}
		}
		if needStart {
			// 尝试显式 start；非 root 下可能被 polkit 拒绝，如实报告。
			if startErr := startServiceForUpgrade(rbCtx, client, svc); startErr != nil {
				errs = append(errs, "重新启动服务失败: "+startErr.Error())
			}
		}
	}
	if oldCode != "" {
		// 先记下回滚目标：即使这次立即回连失败，过渡 share 被结束后 guardLoop 也会
		// 按它重试恢复后的服务 share，而不是撞向已经退出的过渡 share。
		s.setReconnectTarget(oldCode, oldServer)
		// 服务刚拉起时 share 子进程尚需数秒完成 relay 注册，对回连做短窗口退避重试避免误报失败。
		retryDeadline := time.Now().Add(20 * time.Second)
		var lastErr error
		for {
			meta, err := reconnectPeer(rbCtx, client, oldCode, oldServer, oldNoAuth, oldMinProto)
			if err == nil {
				// 通道已回到旧 share：自动重连目标也要跟着回去，否则下次断线会连过渡 share。
				reconnectedOld = true
				s.setLiveTarget(oldCode, oldServer, meta)
				lastErr = nil
				break
			}
			lastErr = err
			if time.Now().After(retryDeadline) || rbCtx.Err() != nil {
				break
			}
			select {
			case <-rbCtx.Done():
			case <-time.After(1500 * time.Millisecond):
			}
		}
		if lastErr != nil {
			errs = append(errs, "用原协助码回连失败: "+lastErr.Error())
		}
	}
	if len(errs) == 0 {
		return "；已恢复旧版本并重新连上", reconnectedOld
	}
	return "；回滚也失败: " + strings.Join(errs, "；") + "。请手动检查服务状态与可执行文件", reconnectedOld
}

// removeWithRetryRemote 删除远端文件，Windows 用 PowerShell 重试（文件可能被扫描占用）；
// 目标已不存在直接返回成功，避免空转 5 秒并触发误报。
func removeWithRetryRemote(ctx context.Context, client *MCPClient, remoteOS, path string) error {
	if remoteOS == "windows" {
		script := "for ($i=0; $i -lt 20; $i++) { if (-not (Test-Path -LiteralPath $value)) { exit 0 }; try { Remove-Item -LiteralPath $value -Force -ErrorAction Stop; exit 0 } catch { Start-Sleep -Milliseconds 250 } }; exit 1"
		_, err := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			windowsPowerShellArgScript(path, script)}, 30000)
		return err
	}
	_, err := execRemoteTimeout(ctx, client, []string{"rm", "-f", path}, 15000)
	return err
}

// removeBackupBestEffort 删除旧 exe 备份。Windows 上服务监管进程（SCM 主体）仍映射着
// 旧映像时删不掉，这不是失败：改用 upgrade-finalize cleanup 把它登记为重启后删除，
// 避免备份永久残留。返回给用户看的说明（空串表示干净删除）。
func removeBackupBestEffort(ctx context.Context, client *MCPClient, svc *serviceIdentity, helper, backup string) string {
	if svc.OS != "windows" {
		if err := removeWithRetryRemote(ctx, client, svc.OS, backup); err != nil {
			return "；旧文件备份 " + backup + " 未删除，可手动删除"
		}
		return ""
	}
	if err := removeWithRetryRemote(ctx, client, svc.OS, backup); err == nil {
		return ""
	}
	if _, err := execRemoteTimeout(ctx, client, []string{helper, "upgrade-finalize", "--action", "cleanup", "--path", backup}, 60000); err != nil {
		return "；旧文件备份 " + backup + " 未删除（可手动删除）: " + err.Error()
	}
	return "；旧文件备份 " + backup + " 正被服务进程占用，已登记为系统重启后删除"
}
