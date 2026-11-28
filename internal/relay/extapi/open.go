package extapi

import (
	"log"
	"os"
	"path/filepath"
	"sort"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 磁盘启动流程（启动恢复）：
//
//	拿 .lock → 读 meta.json → 按 clean 分支恢复 → 立即写 clean=false（fsync）
//	→ 迟到丢弃非零先补一条 dropped → 追加 relay_started。
//
// 任何一步失败都退化为纯内存并记日志，事件接口照常可用：拿不到锁（另一实例重叠
// 运行）记 spill_state=locked；写 clean=false 失败记 spill_state=meta_error；两者都
// 换新 log_id、序号从 1 起，本进程不再碰元数据与段文件。

// initDisk 初始化磁盘侧并执行启动恢复。失败时 l.disk 保持 nil（纯内存）。hook 是测试
// 注入点（生产为 nil），在拿到进程锁之后调用。
func (l *EventLog) initDisk(hook func()) {
	dir := filepath.Join(l.cfg.StateDir, extDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("ext api: create event dir %s: %v (memory only)", dir, err)
		l.spillState = relayext.SpillMetaError
		return
	}
	lk, err := acquireFileLock(procLockPath(dir))
	if err != nil {
		// 另一个实例重叠运行是部署错误，本进程内不重试拿锁（中途切回磁盘日志会换
		// log_id，徒增缺口）；重启后恢复。
		log.Printf("ext api: %v (memory only)", err)
		l.spillState = relayext.SpillLocked
		return
	}
	l.disk = &diskState{dir: dir, spillOn: l.cfg.SpillBytes > 0, metaOK: true, lock: lk}
	if hook != nil {
		hook()
	}

	meta, metaErr := readMeta(metaPath(dir))
	switch {
	case metaErr != nil:
		l.startFreshLog(metaErr)
	case meta.Clean:
		l.continueCleanLog(&meta)
	default:
		l.recoverCrashedLog(&meta)
	}

	// 立即写 clean=false 并 fsync：成功之前不发任何事件——旧元数据可能还是上次正常
	// 关停的 clean=true，此时若照常发号，再崩溃一次重启就会按正常关停续编、重用序号。
	l.clean = false
	l.reserveOn = true
	if err := l.persistMeta(true); err != nil {
		log.Printf("ext api: persist clean=false meta: %v (memory only, new log id)", err)
		l.degradeToPureMemory(relayext.SpillMetaError)
	}
}

// degradeToPureMemory 退化为纯内存：换新 log_id、序号从 1 起、丢掉已装回的磁盘视图，
// 本进程不再写元数据与段文件（纯内存日志的序号与盘上日志无关，混写会让序号区间重叠）。
func (l *EventLog) degradeToPureMemory(state string) {
	l.logID = newLogID()
	l.nextSeq = 1
	l.reserved = 0
	l.acked = 0
	l.head = 0
	l.lastTsMs = 0
	l.drops = nil
	l.late = relayext.DroppedData{}
	l.runs = nil
	l.memBytes = 0
	l.spillBytes = 0
	l.reserveOn = false
	l.clean = false
	l.prevClean = nil
	l.logContinued = false
	if d := l.disk; d != nil {
		if d.active != nil {
			_ = d.active.close()
			d.active = nil
			d.activeInRuns = false
		}
		d.metaOK = false
	}
	l.spillState = state
}

// startFreshLog 元数据缺失 / 损坏 / 版本不认识：新开日志（新 log_id，序号从 1 起），
// 原有段文件删除；消费方按 log_reset 处理。
func (l *EventLog) startFreshLog(cause error) {
	log.Printf("ext api: event meta unreadable (%v), starting a new event log", cause)
	l.logID = newLogID()
	l.nextSeq = 1
	l.reserved = 0
	l.acked = 0
	l.head = 0
	l.prevClean = nil
	l.logContinued = false
	l.removeSegments()
}

// continueCleanLog 上次正常关停：沿用 log_id，next_seq = meta.next_seq，落盘段原样
// 保留可读。
func (l *EventLog) continueCleanLog(meta *metaFile) {
	l.logID = meta.LogID
	l.nextSeq = meta.NextSeq
	l.reserved = meta.ReservedUntil
	l.acked = meta.Acked
	l.drops = meta.Drops
	l.late = meta.LateDrops
	diskLast := l.loadSegments(false)
	l.head = max(diskLast, satSub(meta.NextSeq))
	l.prevClean = &trueValue
	l.logContinued = true
}

// recoverCrashedLog 上次崩溃（clean=false）：扫描段并截掉不完整尾行，得到盘上最后
// 序号；L = max(meta.acked, 盘上最后序号, 0)（没有段文件时取 meta.acked）；
// next_seq = reserved_until（跳过所有可能已经发出过的序号）；[L+1, reserved_until-1]
// 记为一段 partial 丢弃区间（内存里没来得及落盘的事件，类别与条数未知）。
func (l *EventLog) recoverCrashedLog(meta *metaFile) {
	l.logID = meta.LogID
	l.reserved = meta.ReservedUntil
	l.nextSeq = meta.ReservedUntil
	l.acked = meta.Acked
	l.drops = meta.Drops
	l.late = meta.LateDrops
	diskLast := l.loadSegments(true)
	lastKnown := max(meta.Acked, diskLast)
	if lastKnown < satSub(l.reserved) {
		l.addDrop(dropInterval{
			From:     lastKnown + 1,
			To:       satSub(l.reserved),
			Partial:  true,
			FromTsMs: meta.LastTsMs,
			ToTsMs:   l.now().UnixMilli(),
		})
	}
	l.head = satSub(l.reserved)
	l.prevClean = &falseValue
	l.logContinued = true
}

// satSub 返回 n-1，n 为 0 时返回 0（无符号下溢保护）。
func satSub(n uint64) uint64 {
	if n == 0 {
		return 0
	}
	return n - 1
}

var (
	trueValue  = true
	falseValue = false
)

// replayLateDrops 元数据里记着上次进程的迟到丢弃时，先补发一条 dropped 并清零
// （在 relay_started 之前：clean=true 之后不再发出旧进程的序号，迟到的丢弃也不漏账）。
func (l *EventLog) replayLateDrops() {
	l.dropMu.Lock()
	late := l.late
	l.late = relayext.DroppedData{}
	l.dropMu.Unlock()
	if late.Counts == (relayext.DropCounts{}) {
		return
	}
	l.issue(relayext.EventDropped, late)
}

// issueRelayStarted 在事件日志打开后、开始服务之前追加 relay_started。
func (l *EventLog) issueRelayStarted() {
	l.issue(relayext.EventRelayStarted, relayext.RelayStartedData{
		Version:      l.cfg.Version,
		StartedAtMs:  l.cfg.StartedAtMs,
		PrevClean:    l.prevClean,
		LogContinued: l.logContinued,
	})
}

// removeSegments 删除事件目录里的全部段文件（新开日志时；尽力而为，失败只记日志）。
func (l *EventLog) removeSegments() {
	for _, path := range l.segmentPaths() {
		if err := os.Remove(path); err != nil {
			log.Printf("ext api: remove stale segment %s: %v", filepath.Base(path), err)
		}
	}
}

// segmentPaths 按首序号升序列出事件目录里的段文件。
func (l *EventLog) segmentPaths() []string {
	matches, err := filepath.Glob(filepath.Join(l.disk.dir, "seg-*.jsonl"))
	if err != nil {
		log.Printf("ext api: list segments: %v", err)
		return nil
	}
	type named struct {
		first uint64
		path  string
	}
	files := make([]named, 0, len(matches))
	for _, p := range matches {
		first, err := segFirstFromName(filepath.Base(p))
		if err != nil {
			log.Printf("ext api: skip odd file %s: %v", filepath.Base(p), err)
			continue
		}
		files = append(files, named{first: first, path: p})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].first < files[j].first })
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.path
	}
	return paths
}

// loadSegments 扫描段文件并装回读者视图。truncateTail 为 true 时把最后一个段的崩溃
// 残留半行截掉。最后一个段（含空段）重新接为活动段。返回盘上最后一条完整记录的序号
// （没有段文件时为 0）。段中间的坏行记成 partial 丢弃区间。
func (l *EventLog) loadSegments(truncateTail bool) uint64 {
	paths := l.segmentPaths()
	var lastDisk uint64
	var activeSR *segRun
	var emptyFirst uint64
	var emptyPath string
	var emptyOffset int64
	for i, path := range paths {
		first, _ := segFirstFromName(filepath.Base(path))
		scan, err := scanSegment(path, first)
		if err != nil {
			log.Printf("ext api: scan segment %s: %v", filepath.Base(path), err)
			continue
		}
		isLast := i == len(paths)-1
		if isLast && truncateTail && scan.tailIncomplete {
			if err := os.Truncate(path, scan.completeOffset); err != nil {
				log.Printf("ext api: truncate crash tail of %s: %v", filepath.Base(path), err)
			} else {
				log.Printf("ext api: truncated crash tail of %s (%d bytes)", filepath.Base(path), scan.completeOffset)
			}
		}
		for _, bad := range scan.badRanges {
			l.addDrop(bad)
		}
		if isLast {
			emptyFirst, emptyPath, emptyOffset = first, path, scan.completeOffset
		}
		if scan.last == 0 {
			continue // 没有完整记录：不留读者视图，但仍是活动段的候选
		}
		sr := &segRun{
			first:    first,
			last:     scan.last,
			path:     path,
			size:     scan.completeOffset,
			counts:   scan.counts,
			fromTsMs: scan.fromTsMs,
			toTsMs:   scan.toTsMs,
		}
		l.insertSegRun(sr)
		if isLast {
			activeSR = sr // 只有序号最大的段才可能是活动段；前面的段都已封存
		}
		lastDisk = scan.last
	}
	switch {
	case activeSR != nil:
		// 活动段：重新接上最后一个有记录的段。
		if sf, err := attachSegment(activeSR); err != nil {
			log.Printf("ext api: reopen active segment: %v", err)
		} else {
			l.disk.active = sf
			l.disk.activeInRuns = true
		}
	case emptyPath != "":
		// 最后一个段是空的（只有崩溃残留半行或刚轮换）：接为活动段，不进读者视图。
		sr := &segRun{first: emptyFirst, path: emptyPath, size: emptyOffset}
		if sf, err := attachSegment(sr); err != nil {
			log.Printf("ext api: reopen empty active segment: %v", err)
		} else {
			l.disk.active = sf
			l.disk.activeInRuns = false
		}
	}
	return lastDisk
}
