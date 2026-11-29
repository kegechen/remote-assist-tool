package extapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// extDirName 是状态目录下事件存储子目录的名字。
const extDirName = "ext-events"

// run 是一段连续序号的存储位置：内存块或磁盘段。段块在前、内存块在后（事件只会从
// 内存块的最旧端移进段）；run 之间是缺口。调用方持有 l.mu。
//
// 读者在锁外读快照里的块，所以写入者对共享数据只做读者看不见的修改：内存块的
// entries 只在尾部追加或从头部重新切片（不原地挪动元素）；段的最后序号与提交偏移在
// 段自己的锁下更新。
type runKind uint8

const (
	runMem runKind = iota
	runSeg
)

type run struct {
	kind runKind
	// runMem：连续的内存条目。
	entries  []entry
	memBytes int64
	// runSeg：磁盘段（活动段或已封存的段）。
	seg *segRun
}

func (r *run) firstSeq() uint64 {
	if r.kind == runMem {
		return r.entries[0].seq
	}
	return r.seg.first
}

func (r *run) lastSeq() uint64 {
	if r.kind == runMem {
		return r.entries[len(r.entries)-1].seq
	}
	last, _ := r.seg.published()
	return last
}

// ctlMsg 是发给写入者 goroutine 的控制消息（封口等，随提交接入）。
type ctlMsg interface{ isCtl() }

// EventLog 是扩展接口的事件日志：生产端通道、写入者 goroutine、内存队列、磁盘段、
// 元数据与读取确认的存储层。所有状态变更（追加、落盘、删段、写元数据）都由一个写入者
// goroutine 串行执行；读者只在 l.mu 下拿只读视图。
type EventLog struct {
	cfg Config

	// 封口：常规投递持读锁检查，关停收尾持写锁置位（封口之后的投递不进通道、按类
	// 计入迟到丢弃）。随封口提交接入。
	sinkMu sync.RWMutex
	sealed bool

	ch       chan intakeMsg // 常规投递；满了由投递方丢弃并按类计数
	ctlCh    chan ctlMsg
	stopCh   chan struct{}
	stopOnce sync.Once
	doneCh   chan struct{}

	mu         sync.Mutex // 保护以下状态：写入者写、读者读
	runs       []run
	drops      []dropInterval
	head       uint64 // 本日志内已发出的最大序号（0 = 还没发过）
	acked      uint64
	nextSeq    uint64
	reserved   uint64 // reserved_until：已持久化的预留上界（不含）
	lastTsMs   int64
	memBytes   int64
	spillBytes int64
	spillState string
	logID      string

	// 以下字段只在写入者 goroutine 里访问（Open 初始化期间还没有并发）。
	disk           *diskState
	degraded       bool
	spillAt        time.Time // 上次落盘失败时刻（降级重试间隔的起点）
	reserveBlocked bool      // 预留失败停发期
	reserveAt      time.Time
	reserveOn      bool // 磁盘日志的序号预留（纯内存日志不预留）
	clean          bool // 元数据 clean 标记：打开后 false，关停收尾置 true
	prevClean      *bool
	logContinued   bool
	metaAt         time.Time
	metaWrites     int

	// failMeta 测试注入点（生产恒为 nil）：返回非 nil 时模拟一次元数据写失败。
	failMeta atomic.Pointer[func() error]
	// failSeg 测试注入点（生产恒为 nil）：返回非 nil 时模拟一次段文件写失败。
	failSeg atomic.Pointer[func() error]

	wakeChs    []chan struct{} // 挂起读者的唤醒通道，操作都在 l.mu 下
	ackWake    chan struct{}   // 确认推进时关闭并换新（关停等确认用），在 l.mu 下
	lastReadAt time.Time       // 最近一次读取的时刻（关停判断要不要等确认），在 l.mu 下

	cacheMu     sync.Mutex // 保护读者偏移缓存（读者之间并发）
	offsetCache map[offsetKey]offsetVal

	dropMu           sync.Mutex // 保护生产端丢弃与迟到丢弃计数（投递方与写入者并发）
	prod             relayext.DropCounts
	prodFrom, prodTo int64
	late             relayext.DroppedData
}

// intakeMsg 是常规投递通道里的一条消息。
type intakeMsg struct {
	typ  string
	data any
}

// diskState 是磁盘侧状态：事件目录与活动段。目录 0700（Windows 上继承数据目录的
// 受保护 DACL）。可变字段只在写入者 goroutine 里访问。
type diskState struct {
	dir          string
	lock         *fileLock // 进程互斥：先拿锁、再读元数据
	active       *segFile  // 活动段；nil = 本进程还没写过磁盘段
	activeInRuns bool      // 活动段的读者视图是否已进 runs
	spillOn      bool      // 落盘开启（SpillBytes > 0）
	metaOK       bool      // 本进程还写元数据与段文件（启动写元数据失败后转 false）
}

// initDiskHook 测试注入点（生产恒为 nil）：磁盘初始化拿到进程锁之后调用，模拟极慢
// 的磁盘。Open 在启动初始化 goroutine 之前读取它。
var initDiskHook func()

// Open 打开事件日志。StateDir 为空时只用内存（不写任何文件，每次启动新 log_id）；
// 非空时事件存储位于 <StateDir>/ext-events，启动流程见 initDisk（拿进程锁 → 读元数据
// → 崩溃恢复 → 写 clean=false）。磁盘上的任何问题都不致命：初始化失败或超过
// cfg.OpenTimeout 时退化为纯内存并记日志（超时记 spill_state=meta_error）。ctx 结束
// （启动被取消）时返回错误。BufferBytes 必须 >0（配置校验属于调用方的职责）。
func Open(ctx context.Context, cfg Config) (*EventLog, error) {
	cfg = cfg.normalized()
	if cfg.BufferBytes <= 0 {
		return nil, errors.New("extapi: buffer size must be positive")
	}
	l := newEventLog(cfg)
	if cfg.StateDir != "" {
		ok, err := l.initDiskWithin(ctx, initDiskHook)
		if err != nil {
			return nil, err
		}
		if !ok {
			log.Printf("ext api: event storage init exceeded %v, memory only (new log id)", cfg.OpenTimeout)
			l = newEventLog(cfg)
			l.spillState = relayext.SpillMetaError
		}
	} else {
		log.Printf("ext api: no state dir, event log is memory only (new log id per start)")
	}
	// 两种路径都以 relay_started 开头（打开后、开始服务之前）：磁盘日志先补发
	// late_drops 里的迟到计数，再报告本次启动。
	l.replayLateDrops()
	l.issueRelayStarted()
	go l.writer()
	return l, nil
}

// newEventLog 构造还没有打开存储的事件日志（纯内存初始状态）。
func newEventLog(cfg Config) *EventLog {
	return &EventLog{
		cfg:        cfg,
		ch:         make(chan intakeMsg, cfg.QueueDepth),
		ctlCh:      make(chan ctlMsg, 16),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		ackWake:    make(chan struct{}),
		nextSeq:    1,
		spillState: relayext.SpillOK,
		logID:      newLogID(),
	}
}

// initDiskWithin 在 cfg.OpenTimeout 之内完成磁盘初始化。超时返回 false：调用方放弃这个
// 事件日志、改用纯内存的新实例；被放弃的初始化在后台做完后释放它拿到的进程锁与段
// 句柄，它的状态不再被使用（它写下的 clean=false 让下次启动按崩溃恢复，不会重用序号）。
// ctx 结束时同样放弃并返回错误。
func (l *EventLog) initDiskWithin(ctx context.Context, hook func()) (bool, error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.initDisk(hook)
	}()
	timer := time.NewTimer(l.cfg.OpenTimeout)
	defer timer.Stop()
	var err error
	select {
	case <-done:
		return true, nil
	case <-timer.C:
	case <-ctx.Done():
		err = fmt.Errorf("extapi: open event log: %w", ctx.Err())
	}
	select {
	case <-done: // 恰好同时完成：照常使用
		return true, nil
	default:
	}
	go func() {
		<-done
		l.releaseDisk()
	}()
	return false, err
}

// writer 是写入者 goroutine：串行执行全部状态变更。
func (l *EventLog) writer() {
	defer close(l.doneCh)
	for {
		select {
		case m := <-l.ch:
			l.issue(m.typ, m.data)
			l.drainIntake()
		case c := <-l.ctlCh:
			if l.handleCtl(c) {
				return
			}
		case <-l.stopCh:
			return
		}
	}
}

// drainIntake 排空常规投递通道并逐条发出；随后补发生产端丢弃、限频写元数据、唤醒
// 等新事件的读者。
func (l *EventLog) drainIntake() {
	l.drainQueued()
	l.afterBatch()
}

// drainQueued 只排空常规投递通道并逐条发出，不做每轮收尾（封口第 2 步用：丢弃计数
// 的补发必须排在最终事件之后）。只在写入者 goroutine 里调用。
func (l *EventLog) drainQueued() {
	for {
		select {
		case m := <-l.ch:
			l.issue(m.typ, m.data)
		default:
			return
		}
	}
}

// afterBatch 每轮处理的收尾：补发 dropped、按落盘上限删最旧段、限频写元数据、唤醒
// 等新事件的读者。
func (l *EventLog) afterBatch() {
	l.flushProducerDrops()
	l.enforceDiskCap()
	if err := l.persistMeta(false); err != nil {
		log.Printf("ext api: write meta: %v", err)
	}
	l.wakeReaders()
}

// enforceDiskCap 磁盘占用超过落盘上限时删除最旧的段：事件序号只能向前删，删除前
// 按类别精确记账（记入丢弃区间）。最老的段若是活动段先轮换（Windows 上打开的写句柄
// 会挡住删除），之后由引用计数处理仍在读它的读者。调用方不在 l.mu 下。
func (l *EventLog) enforceDiskCap() {
	for {
		if l.disk == nil || !l.disk.metaOK || l.cfg.SpillBytes <= 0 {
			return
		}
		l.mu.Lock()
		if l.spillBytes <= l.cfg.SpillBytes {
			l.mu.Unlock()
			return
		}
		idx := -1
		var sr *segRun
		isActive := false
		for i := range l.runs {
			if l.runs[i].kind == runSeg {
				idx, sr = i, l.runs[i].seg
				isActive = l.disk.active != nil && l.disk.active.run == sr
				break
			}
		}
		if idx < 0 {
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		if isActive {
			// 轮换在锁外做：写入者只有本 goroutine 改 runs，idx 不会失效。
			if err := l.rotateSegment(); err != nil {
				return // 轮换失败已进入落盘降级，本轮不再删段
			}
		}
		l.mu.Lock()
		l.runs = append(l.runs[:idx], l.runs[idx+1:]...)
		l.spillBytes -= sr.size
		l.addDrop(dropInterval{
			From:     sr.first,
			To:       sr.last,
			Counts:   sr.counts,
			FromTsMs: sr.fromTsMs,
			ToTsMs:   sr.toTsMs,
		})
		l.mu.Unlock()
		l.forgetOffsets(sr)
		sr.markDelete()
	}
}

// persistMeta 把当前元数据写盘。immediate 为 true 跳过限频并 fsync；常规写至多每
// cfg.MetaInterval 一次。先在锁下取快照并记账，文件写在锁外。
func (l *EventLog) persistMeta(immediate bool) error {
	if l.disk == nil || !l.disk.metaOK {
		return nil
	}
	now := l.now()
	l.mu.Lock()
	if !immediate && now.Sub(l.metaAt) < l.cfg.MetaInterval {
		l.mu.Unlock()
		return nil
	}
	l.metaAt = now
	m := metaFile{
		Format:        metaFormat,
		LogID:         l.logID,
		ReservedUntil: l.reserved,
		Acked:         l.acked,
		Clean:         l.clean,
		NextSeq:       l.nextSeq,
		LastTsMs:      l.lastTsMs,
		Drops:         dropsSnapshot(l.drops),
	}
	l.dropMu.Lock()
	m.LateDrops = l.late
	l.dropMu.Unlock()
	l.metaWrites++
	l.mu.Unlock()
	if fail := l.failMeta.Load(); fail != nil {
		if err := (*fail)(); err != nil {
			return err
		}
	}
	return writeMetaAtomic(metaPath(l.disk.dir), &m, immediate)
}

// dropsSnapshot 拷贝丢弃区间表。
func dropsSnapshot(drops []dropInterval) []dropInterval {
	if len(drops) == 0 {
		return nil
	}
	return append([]dropInterval(nil), drops...)
}

// issue 发出一条事件：预留序号、编码、入内存队列、执行内存上限。发不出（停发期）
// 按生产端丢弃计数并返回 false。只在写入者 goroutine 里调用。
func (l *EventLog) issue(typ string, data any) bool {
	cls := classOfType(typ)
	if !l.reserveFor(l.nextSeq) {
		l.recordProducerDrop(cls)
		return false
	}
	ts := l.now().UnixMilli()
	seq := l.nextSeq
	line, err := buildLine(seq, ts, l.cfg.BootID, typ, data)
	if err != nil {
		// relayext 的事件数据类型都可编码，到不了这里；防御性按生产端丢弃记账。
		log.Printf("ext api: encode %s event: %v", typ, err)
		l.recordProducerDrop(cls)
		return false
	}
	l.mu.Lock()
	l.appendMem(entry{seq: seq, ts: ts, cls: cls, line: line})
	l.head = seq
	l.nextSeq = seq + 1
	l.lastTsMs = ts
	l.enforceBuffer()
	l.mu.Unlock()
	return true
}

// reserveFor 确保可以发出 seq。磁盘日志要发出 >= reserved_until 的序号前，先把
// reserved_until 抬高一个预留块并写进元数据（fsync）——崩溃后从 reserved_until 续编，
// 已发出的任何序号都 < reserved_until，永不重用。写失败时停止分配 >= reserved_until
// 的序号（新事件按生产端丢弃计数，随后由收尾补发 dropped），按 cfg.ReserveRetry 重试；
// 纯内存日志没有元数据，直接放行。
func (l *EventLog) reserveFor(seq uint64) bool {
	if !l.reserveOn || seq < l.reserved {
		return true
	}
	now := l.now()
	if l.reserveBlocked {
		if now.Sub(l.reserveAt) < l.cfg.ReserveRetry {
			return false
		}
		l.reserveBlocked = false
	}
	oldReserved := l.reserved
	newReserved := oldReserved + l.cfg.ReserveBlock
	if newReserved <= seq {
		newReserved = seq + 1
	}
	l.reserved = newReserved // 元数据必须带着新值写盘
	if err := l.persistMeta(true); err != nil {
		l.reserved = oldReserved
		l.reserveBlocked = true
		l.reserveAt = now
		log.Printf("ext api: reserve seq block failed, stop issuing >= %d: %v", oldReserved, err)
		return false
	}
	return true
}

// appendMem 把已编号事件追加到内存队列尾部（与尾块连续则并入，否则新开一块）。
// 调用方持有 l.mu。
func (l *EventLog) appendMem(e entry) {
	n := int64(len(e.line))
	if k := len(l.runs); k > 0 && l.runs[k-1].kind == runMem {
		tail := &l.runs[k-1]
		tail.entries = append(tail.entries, e)
		tail.memBytes += n
	} else {
		l.runs = append(l.runs, run{kind: runMem, entries: []entry{e}, memBytes: n})
	}
	l.memBytes += n
}

// enforceBuffer 内存队列超过上限时：落盘可用就把最旧的一批移进段文件；否则丢最旧并
// 记丢弃区间（条数精确、partial=false）。调用方持有 l.mu。
func (l *EventLog) enforceBuffer() {
	for l.memBytes > l.cfg.BufferBytes {
		idx := -1
		for i := range l.runs {
			if l.runs[i].kind == runMem {
				idx = i
				break
			}
		}
		if idx < 0 {
			return // 全在磁盘段里：没有可处理的内存事件（防御）
		}
		if !l.spillOldestRun(idx) {
			l.dropMemRun(idx)
		}
	}
}

// canSpill 报告当前是否能把事件移进磁盘段：落盘开启且磁盘侧可用；降级状态下要等
// 到重试点过后才允许再次落盘（appendToDisk 里先清降级标记再写，再失败重新降级）。
// 调用方持有 l.mu。
func (l *EventLog) canSpill() bool {
	if l.disk == nil || !l.disk.spillOn || !l.disk.metaOK {
		return false
	}
	if l.degraded && l.now().Sub(l.spillAt) < l.cfg.SpillRetry {
		return false
	}
	return true
}

// spillOldestRun 把最旧内存块的开头若干条移进磁盘段，直到内存回到上限以内或移空。
// 落盘不可用返回 false，由调用方丢最旧。写盘前先把整批取出：写盘过程中段块会插进
// runs（元素整体移位），不能用指向 runs 元素的指针跨越它。调用方持有 l.mu。
func (l *EventLog) spillOldestRun(idx int) bool {
	if !l.canSpill() {
		return false
	}
	src := l.runs[idx]
	budget := l.memBytes - l.cfg.BufferBytes
	k := 0
	for k < len(src.entries) && (budget > 0 || k == 0) {
		budget -= int64(len(src.entries[k].line))
		k++
	}
	batch := append([]entry(nil), src.entries[:k]...)
	moved := 0
	movedBytes := int64(0)
	for _, e := range batch {
		if err := l.appendToDisk(e); err != nil {
			break
		}
		moved++
		movedBytes += int64(len(e.line))
		l.memBytes -= int64(len(e.line))
	}
	if moved == 0 {
		return false
	}
	// 回到 runs：按首序号找到刚才那块（写盘插段可能让它移位），剪掉已移走的前缀。
	for i := range l.runs {
		r := &l.runs[i]
		if r.kind == runMem && len(r.entries) > 0 && r.entries[0].seq == batch[0].seq {
			r.entries = r.entries[moved:] // 重新切片：读者快照里的旧切片不受影响
			r.memBytes -= movedBytes
			if len(r.entries) == 0 {
				l.runs = append(l.runs[:i], l.runs[i+1:]...)
			}
			break
		}
	}
	return true
}

// dropMemRun 把最旧内存块开头的若干条丢掉并记丢弃区间（条数精确、partial=false），
// 直到内存回到上限以内或该块丢空。调用方持有 l.mu。
func (l *EventLog) dropMemRun(idx int) {
	r := &l.runs[idx]
	d := dropInterval{From: r.entries[0].seq}
	i := 0
	for i < len(r.entries) && l.memBytes > l.cfg.BufferBytes {
		e := r.entries[i]
		d.To = e.seq
		e.cls.add(&d.Counts)
		if d.FromTsMs == 0 {
			d.FromTsMs = e.ts
		}
		d.ToTsMs = e.ts
		l.memBytes -= int64(len(e.line))
		i++
	}
	r.entries = r.entries[i:] // 重新切片：读者快照里的旧切片不受影响
	if len(r.entries) == 0 {
		l.runs = append(l.runs[:idx], l.runs[idx+1:]...)
	}
	l.addDrop(d)
}

// appendToDisk 把一条已编号事件写进活动段（超过单段上限先轮换；写失败截回完整记录
// 并进入落盘降级）。调用方持有 l.mu。
func (l *EventLog) appendToDisk(e entry) error {
	if l.degraded {
		if l.now().Sub(l.spillAt) < l.cfg.SpillRetry {
			return errDegraded
		}
		// 到重试点：清降级标记重试一次；再失败会重新进入降级。
		l.degraded = false
		l.spillState = relayext.SpillOK
		log.Printf("ext api: retrying event spill after previous failure")
	}
	if fail := l.failSeg.Load(); fail != nil {
		if err := (*fail)(); err != nil {
			l.degradeDisk(err)
			return err
		}
	}
	d := l.disk
	// 段内序号必须连续、段名等于段内第一条记录的序号。重开后接上的活动段可能对不上
	// 这条记录（崩溃恢复让序号跳到了预留上限）：有记录的段封存，空段删掉，都从新段写。
	if d.active != nil && d.activeInRuns && d.active.run.last+1 != e.seq {
		if err := l.rotateSegment(); err != nil {
			return err
		}
	}
	if d.active != nil && !d.activeInRuns && d.active.run.first != e.seq {
		l.dropActiveSegment()
	}
	if d.active != nil && d.active.run.size+int64(len(e.line)) > l.cfg.SegmentMax {
		if err := l.rotateSegment(); err != nil {
			return err
		}
	}
	if d.active == nil {
		sf, err := openSegment(d.dir, e.seq)
		if err != nil {
			l.degradeDisk(err)
			return err
		}
		d.active = sf
		d.activeInRuns = false
	}
	n, err := d.active.append(e)
	if err != nil {
		_ = d.active.rollback()
		l.degradeDisk(err)
		return err
	}
	if d.activeInRuns {
		l.spillBytes += n
	} else {
		l.insertSegRun(d.active.run)
		d.activeInRuns = true
	}
	return nil
}

// insertSegRun 把一个段的读者视图插到段块与内存块的边界上（保持段在前）。调用方持有 l.mu。
func (l *EventLog) insertSegRun(sr *segRun) {
	i := 0
	for i < len(l.runs) && l.runs[i].kind == runSeg {
		i++
	}
	l.runs = append(l.runs, run{})
	copy(l.runs[i+1:], l.runs[i:])
	l.runs[i] = run{kind: runSeg, seg: sr}
	l.spillBytes += sr.size
}

// rotateSegment 封存当前活动段（fsync 并关闭），之后的写盘从新段开始。调用方持有 l.mu。
func (l *EventLog) rotateSegment() error {
	d := l.disk
	if d.active == nil {
		return nil
	}
	if err := d.active.sync(); err != nil {
		l.degradeDisk(err)
		return err
	}
	if err := d.active.close(); err != nil {
		l.degradeDisk(err)
		return err
	}
	d.active = nil
	d.activeInRuns = false
	return nil
}

// degradeDisk 进入落盘降级：活动段截回最后一条完整记录并封存（关写句柄），之后按只用
// 内存处理（丢最旧 + 记丢弃区间），按 cfg.SpillRetry 间隔重试落盘；恢复后从新段开始，
// 保证每个段内部的序号连续——降级期间丢掉的序号只会出现在段与段、段与内存块之间。
// 还没有完整记录的段（不在读者视图里）直接删掉。调用方持有 l.mu。
func (l *EventLog) degradeDisk(cause error) {
	if d := l.disk; d != nil && d.active != nil {
		if err := d.active.rollback(); err != nil {
			log.Printf("ext api: truncate segment after write failure: %v", err)
		}
		l.dropActiveSegment()
	}
	l.degraded = true
	l.spillAt = l.now()
	l.spillState = relayext.SpillDegraded
	log.Printf("ext api: event spill failed, memory only for now: %v", cause)
}

// dropActiveSegment 关掉活动段的写句柄；它还不在读者视图里（没有完整记录）时连文件
// 一起删掉。调用方持有 l.mu。
func (l *EventLog) dropActiveSegment() {
	d := l.disk
	if d.active == nil {
		return
	}
	_ = d.active.close()
	if !d.activeInRuns {
		if err := os.Remove(d.active.run.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("ext api: remove empty segment: %v", err)
		}
	}
	d.active = nil
	d.activeInRuns = false
}

// flushProducerDrops 生产端丢弃计数非零时补发一条 dropped（它自己拿序号）并清零计数。
// 由写入者在能写入时调用（每轮处理收尾、封口收尾）。调用方不在 l.mu 下。
func (l *EventLog) flushProducerDrops() bool {
	l.dropMu.Lock()
	if l.prod == (relayext.DropCounts{}) {
		l.dropMu.Unlock()
		return false
	}
	data := relayext.DroppedData{Counts: l.prod, FromTsMs: l.prodFrom, ToTsMs: l.prodTo}
	l.prod = relayext.DropCounts{}
	l.prodFrom, l.prodTo = 0, 0
	l.dropMu.Unlock()
	if l.issue(relayext.EventDropped, data) {
		return true
	}
	// 发不出（停发期）：计数放回，等预留恢复后再补发，不丢账。
	l.dropMu.Lock()
	l.prod.Session += data.Counts.Session
	l.prod.Conn += data.Counts.Conn
	l.prod.Traffic += data.Counts.Traffic
	if data.FromTsMs != 0 && (l.prodFrom == 0 || data.FromTsMs < l.prodFrom) {
		l.prodFrom = data.FromTsMs
	}
	if data.ToTsMs > l.prodTo {
		l.prodTo = data.ToTsMs
	}
	l.dropMu.Unlock()
	return false
}

// recordProducerDrop 记一次生产端丢弃（事件从未拿到序号）：按类计数并记首尾时刻。
func (l *EventLog) recordProducerDrop(cls eventClass) {
	if cls == classNone {
		return
	}
	l.dropMu.Lock()
	cls.add(&l.prod)
	ts := l.now().UnixMilli()
	if l.prodFrom == 0 || ts < l.prodFrom {
		l.prodFrom = ts
	}
	if ts > l.prodTo {
		l.prodTo = ts
	}
	l.dropMu.Unlock()
}

// recordLateDrop 记一次迟到丢弃（封口之后才到达的投递，不占序号）。
func (l *EventLog) recordLateDrop(cls eventClass) {
	if cls == classNone {
		return
	}
	l.dropMu.Lock()
	cls.add(&l.late.Counts)
	ts := l.now().UnixMilli()
	if l.late.FromTsMs == 0 || ts < l.late.FromTsMs {
		l.late.FromTsMs = ts
	}
	if ts > l.late.ToTsMs {
		l.late.ToTsMs = ts
	}
	l.dropMu.Unlock()
}

// firstRetained 返回仍保留的最小序号（没有保留事件时为 head+1；还没发过事件时为 1）。
// 调用方持有 l.mu。
func (l *EventLog) firstRetained() uint64 {
	if len(l.runs) > 0 {
		return l.runs[0].firstSeq()
	}
	if l.head == 0 {
		return 1
	}
	return l.head + 1
}

// waitCh 返回一个在下一次唤醒时关闭的通道（长轮询挂起用）。调用方持有 l.mu。
func (l *EventLog) waitCh() <-chan struct{} {
	ch := make(chan struct{})
	l.wakeChs = append(l.wakeChs, ch)
	return ch
}

// wakeReaders 唤醒所有挂起的读者。调用方持有 l.mu。
func (l *EventLog) wakeReaders() {
	if len(l.wakeChs) == 0 {
		return
	}
	for _, ch := range l.wakeChs {
		close(ch)
	}
	l.wakeChs = nil
}

// now 返回当前墙钟（可注入）。
func (l *EventLog) now() time.Time { return l.cfg.Clock() }

// Info 返回事件日志的当前状态（GET /v1/info 的 events 字段数据面）。
func (l *EventLog) Info() relayext.EventLogInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	info := relayext.EventLogInfo{
		LogID:      l.logID,
		First:      l.firstRetained(),
		Head:       l.head,
		Acked:      l.acked,
		MemBytes:   l.memBytes,
		SpillBytes: l.spillBytes,
		SpillState: l.spillState,
	}
	l.dropMu.Lock()
	info.Dropped = l.prod
	info.LateDrops = l.late
	l.dropMu.Unlock()
	return info
}

// LogID 返回当前事件日志的标识。
func (l *EventLog) LogID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.logID
}

// Close 停止写入者并释放磁盘资源（进程锁）。正常关停应走 Shutdown（封口、落盘并写
// clean=true）；Close 供测试与非常规退出使用，不保证内存里的事件落盘。Shutdown 之后
// 再 Close 是无操作。
func (l *EventLog) Close() {
	l.stopOnce.Do(func() { close(l.stopCh) })
	<-l.doneCh
	l.releaseDisk()
}

// releaseDisk 释放磁盘资源：关活动段句柄、释放进程锁。只在写入者退出后调用。
func (l *EventLog) releaseDisk() {
	if d := l.disk; d != nil {
		if d.active != nil {
			_ = d.active.close()
			d.active = nil
		}
		if d.lock != nil {
			_ = d.lock.Close()
			d.lock = nil
		}
	}
}

// newLogID 生成新事件日志的标识：16 字节随机数的小写十六进制。
func newLogID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("extapi: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
