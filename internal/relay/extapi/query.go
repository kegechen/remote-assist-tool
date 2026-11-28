package extapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 读取与确认的存储层 API。HTTP 层（后续步骤）只做参数校验与编解码：
//
//	Events  GET  /v1/events  → (EventsPage | *ResetError)
//	Ack     POST /v1/events/ack → (nil | *ResetError | ErrAckBeyondHead)
//
// 读者持 l.mu 拿一份只读视图（块列表快照与缺口），然后在锁外读文件；读到的字节只在
// 写入者已发布的提交偏移以内，所以活动段尾部的半行不会被当成坏行。

// ErrAckBeyondHead 确认的序号大于 head（HTTP 400）。
var ErrAckBeyondHead = errors.New("extapi: ack beyond head")

// ResetError 表示调用方记的事件日志已不是当前这个（HTTP 409 log_reset）：log_id 不符，
// 或 after 大于 head。携带当前 log_id / first / head 供消费方重新定位。
type ResetError struct {
	LogID string
	First uint64
	Head  uint64
}

func (e *ResetError) Error() string {
	return fmt.Sprintf("extapi: log reset (current log_id=%s first=%d head=%d)", e.LogID, e.First, e.Head)
}

// msgLogReset 是 409 log_reset 响应的 error 文本。
const msgLogReset = "log reset"

// Response 把 ResetError 转成线上响应体。
func (e *ResetError) Response() relayext.LogResetResponse {
	return relayext.LogResetResponse{
		ErrorResponse: relayext.ErrorResponse{Error: msgLogReset, Code: relayext.CodeLogReset},
		LogID:         e.LogID,
		First:         e.First,
		Head:          e.Head,
	}
}

const (
	// maxPageEvents 单页事件条数上限（线上 limit 的 1–1000 由 HTTP 层校验，这里兜底）。
	maxPageEvents = 1000
	// maxPageBytes 单页响应体的字节封顶（约 4 MiB）：达到即截页，下次请求继续。
	maxPageBytes = 4 << 20
)

// snapshot 是读者持 l.mu 取得的只读视图。
type snapshot struct {
	logID   string
	bootID  string
	first   uint64
	head    uint64
	runs    []run // 浅拷贝：内存块的 entries 切片头固定（写入者只追加或整块替换）
	gap     *relayext.Gap
	nextRun int // 第一个含 seq > after 的块下标
}

// Events 读取 seq > after 的事件，最多 limit 条；没有新事件时最多挂起 wait 后返回
// 空页（关停收尾之后立即返回）。log_id 为空只在 after=0 时允许（消费方第一次启动、
// 没有游标）。读取不改变日志状态（只更新读者偏移缓存与最近读取时刻）。
func (l *EventLog) Events(logID string, after uint64, limit int, wait time.Duration) (relayext.EventsPage, error) {
	return l.EventsContext(context.Background(), logID, after, limit, wait)
}

// EventsContext 同 Events；挂起期间 ctx 结束（调用方已断开）时立即返回空页，不占到 wait。
func (l *EventLog) EventsContext(ctx context.Context, logID string, after uint64, limit int, wait time.Duration) (relayext.EventsPage, error) {
	if limit <= 0 || limit > maxPageEvents {
		limit = maxPageEvents
	}
	var deadline time.Time
	if wait > 0 {
		deadline = time.Now().Add(wait)
	}
	for {
		l.mu.Lock()
		if err := l.checkLogLocked(logID, after, true); err != nil {
			l.mu.Unlock()
			return relayext.EventsPage{}, err
		}
		l.lastReadAt = l.now()
		snap := l.snapshotLocked(after)
		var wake <-chan struct{}
		empty := snap.nextRun >= len(snap.runs) && snap.gap == nil
		if empty && wait > 0 {
			wake = l.waitCh()
		}
		l.mu.Unlock()

		if !empty {
			events, err := l.readEvents(snap, after, limit)
			if err != nil {
				return relayext.EventsPage{}, err
			}
			return l.pageOf(snap, events), nil
		}
		if wait <= 0 {
			return l.pageOf(snap, []relayext.Event{}), nil
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return l.pageOf(snap, []relayext.Event{}), nil
		}
		timer := time.NewTimer(remain)
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
			return l.pageOf(snap, []relayext.Event{}), nil
		case <-l.stopCh:
			timer.Stop()
			return l.pageOf(snap, []relayext.Event{}), nil
		case <-ctx.Done():
			timer.Stop()
			return l.pageOf(snap, []relayext.Event{}), nil
		}
	}
}

// checkLogLocked 校验 log_id 与序号。strictAfter 为真时 after > head 也算日志重置。
// 调用方持有 l.mu。
func (l *EventLog) checkLogLocked(logID string, after uint64, strictAfter bool) error {
	reset := &ResetError{LogID: l.logID, First: l.firstRetained(), Head: l.head}
	if logID == "" {
		if after != 0 {
			return reset // 只有 after=0 允许省略 log_id
		}
		return nil
	}
	if logID != l.logID {
		return reset
	}
	if strictAfter && after > l.head {
		return reset
	}
	return nil
}

// snapshotLocked 取只读视图并算出前导缺口。调用方持有 l.mu。
func (l *EventLog) snapshotLocked(after uint64) snapshot {
	snap := snapshot{
		logID:  l.logID,
		bootID: l.cfg.BootID,
		first:  l.firstRetained(),
		head:   l.head,
		runs:   append([]run(nil), l.runs...),
	}
	// 第一个含 seq > after 的块。
	idx := 0
	for idx < len(snap.runs) && snap.runs[idx].lastSeq() <= after {
		idx++
	}
	snap.nextRun = idx
	if idx < len(snap.runs) {
		firstSeq := snap.runs[idx].firstSeq()
		if firstSeq > after+1 {
			gap := l.gapFor(after+1, firstSeq-1)
			snap.gap = &gap
		}
	} else if l.head > after {
		// 保留的事件都不在 after 之后，但 head 在其后：[after+1, head] 全是丢弃。
		gap := l.gapFor(after+1, l.head)
		snap.gap = &gap
	}
	return snap
}

// pageOf 组装响应页。
func (l *EventLog) pageOf(snap snapshot, events []relayext.Event) relayext.EventsPage {
	if events == nil {
		events = []relayext.Event{}
	}
	return relayext.EventsPage{
		LogID:  snap.logID,
		BootID: snap.bootID,
		First:  snap.first,
		Head:   snap.head,
		Events: events,
		Gap:    snap.gap,
	}
}

// readEvents 从快照里按序读出 seq > after 的事件：同一页内序号必须严格连续，碰到块之间
// 的空洞或坏行就在前一条截断（下一次以截断处为 after，空洞成为前导缺口）。前导缺口已
// 在快照里，页内读取从缺口之后的第一块起。
func (l *EventLog) readEvents(snap snapshot, after uint64, limit int) ([]relayext.Event, error) {
	var out []relayext.Event
	bytesLeft := maxPageBytes
	next := uint64(0) // 页内期望的下一个序号；0 表示还没读到第一条
	for i := snap.nextRun; i < len(snap.runs) && len(out) < limit && bytesLeft > 0; i++ {
		r := snap.runs[i]
		if next != 0 && r.firstSeq() != next {
			break // 块之间有空洞：截断
		}
		var evs []relayext.Event
		var truncated bool
		var err error
		switch r.kind {
		case runMem:
			evs, truncated, err = readMemRun(r, after, limit-len(out), &bytesLeft)
		case runSeg:
			evs, truncated, err = l.readSegRun(r, after, limit-len(out), &bytesLeft)
		}
		if err != nil {
			return nil, err
		}
		for _, ev := range evs {
			if next != 0 && ev.Seq != next {
				return out, nil // 页内不连续：截断
			}
			out = append(out, ev)
			next = ev.Seq + 1
		}
		if truncated {
			break
		}
		if len(evs) > 0 && next <= r.lastSeq() {
			break // 本块没读完（limit 或字节封顶）
		}
	}
	return out, nil
}

// readMemRun 读内存块里 seq > after 的事件（entries 是已发布的完整行）。
func readMemRun(r run, after uint64, max int, bytesLeft *int) ([]relayext.Event, bool, error) {
	var out []relayext.Event
	for _, e := range r.entries {
		if e.seq <= after {
			continue
		}
		if len(out) >= max || *bytesLeft <= 0 {
			break
		}
		var ev relayext.Event
		if err := parseInto(e.line, &ev); err != nil {
			return out, true, nil // 内存里的坏行不应出现，防御性截断
		}
		out = append(out, ev)
		*bytesLeft -= len(e.line)
	}
	return out, false, nil
}

// parseInto 解析一行信封。
func parseInto(line []byte, ev *relayext.Event) error {
	parsed, err := parseLine(bytes.TrimRight(line, "\n"))
	if err != nil {
		return err
	}
	*ev = parsed
	return nil
}

// readSegRun 读段文件里 seq > after 的事件。只读提交偏移（acquire 返回的 size）以内；
// 经读者偏移缓存从上次读到的位置继续，追赶时不重复扫描整段。坏行在前一条截断。
func (l *EventLog) readSegRun(r run, after uint64, max int, bytesLeft *int) ([]relayext.Event, bool, error) {
	f, size, err := r.seg.acquire()
	if err != nil {
		if errors.Is(err, errSegGone) || os.IsNotExist(err) {
			return nil, true, nil // 段刚被删（确认或超限）：本页到此截断
		}
		return nil, false, err
	}
	defer r.seg.release(f)

	offset := l.cachedOffset(r.seg, after)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, false, err
	}
	rd := bufio.NewReaderSize(io.LimitReader(f, size-offset), 64<<10)
	var out []relayext.Event
	pos := offset
	for len(out) < max && *bytesLeft > 0 {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			break // EOF：提交偏移以内读完（半行不会出现在提交偏移以内）
		}
		var ev relayext.Event
		if perr := parseInto(line, &ev); perr != nil {
			return out, true, nil // 坏行：在前一条截断，不越过
		}
		pos += int64(len(line))
		if ev.Seq <= after {
			continue
		}
		out = append(out, ev)
		*bytesLeft -= len(line)
		l.rememberOffset(r.seg, ev.Seq, pos)
	}
	return out, false, nil
}

// 读者偏移缓存：为每个段记「最近读到的序号 → 下一行起始偏移」，追赶型读者（after 恰好
// 等于上次读到的序号）直接从该偏移继续，不重复扫描整段。缓存只是加速，丢了从段头扫。
type offsetKey struct {
	seg *segRun
}

type offsetVal struct {
	seq    uint64
	offset int64
}

func (l *EventLog) cachedOffset(sr *segRun, after uint64) int64 {
	l.cacheMu.Lock()
	defer l.cacheMu.Unlock()
	if v, ok := l.offsetCache[offsetKey{sr}]; ok && v.seq <= after {
		return v.offset
	}
	return 0
}

func (l *EventLog) rememberOffset(sr *segRun, seq uint64, offset int64) {
	l.cacheMu.Lock()
	defer l.cacheMu.Unlock()
	if l.offsetCache == nil {
		l.offsetCache = make(map[offsetKey]offsetVal)
	}
	l.offsetCache[offsetKey{sr}] = offsetVal{seq: seq, offset: offset}
}

func (l *EventLog) forgetOffsets(sr *segRun) {
	l.cacheMu.Lock()
	delete(l.offsetCache, offsetKey{sr})
	l.cacheMu.Unlock()
}

// ackMsg 让写入者推进确认游标（串行于所有状态变更）。
type ackMsg struct {
	seq  uint64
	done chan struct{}
}

func (ackMsg) isCtl() {}

// Ack 确认已持久处理到 seq（含）。log_id 不符返回 *ResetError；seq 大于 head 返回
// ErrAckBeyondHead；小于已确认值视为无操作。确认推进后，已确认的内存条目释放、整段
// 已确认的段文件删除。
func (l *EventLog) Ack(logID string, seq uint64) error {
	l.mu.Lock()
	if logID != l.logID {
		err := &ResetError{LogID: l.logID, First: l.firstRetained(), Head: l.head}
		l.mu.Unlock()
		return err
	}
	if seq > l.head {
		l.mu.Unlock()
		return ErrAckBeyondHead
	}
	if seq <= l.acked {
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()
	done := make(chan struct{})
	select {
	case l.ctlCh <- ackMsg{seq: seq, done: done}:
	case <-l.stopCh:
		return nil
	}
	select {
	case <-done:
	case <-l.stopCh:
	}
	return nil
}

// applyAck 在写入者里推进确认游标并释放：内存条目 seq <= 确认值的丢掉（不记丢弃，是
// 已消费）；整段 last <= 确认值的段删除（活动段先轮换再删）。丢弃区间表里完全落在
// 确认值之内的区间也一并清理。调用方不在 l.mu 下。
func (l *EventLog) applyAck(seq uint64) {
	l.mu.Lock()
	if seq <= l.acked {
		l.mu.Unlock()
		return
	}
	l.acked = seq
	close(l.ackWake) // 唤醒关停时等确认的一方
	l.ackWake = make(chan struct{})
	if d := l.disk; d != nil && d.active != nil && d.activeInRuns && d.active.run.last <= seq {
		// 轮换失败会进入落盘降级并关掉活动段，两种情况下它都不再是活动段。
		_ = l.rotateSegment()
	}
	var dead []*segRun
	kept := l.runs[:0]
	for _, r := range l.runs {
		switch r.kind {
		case runMem:
			i := 0
			for i < len(r.entries) && r.entries[i].seq <= seq {
				l.memBytes -= int64(len(r.entries[i].line))
				r.memBytes -= int64(len(r.entries[i].line))
				i++
			}
			r.entries = r.entries[i:]
			if len(r.entries) == 0 {
				continue
			}
			kept = append(kept, r)
		case runSeg:
			if r.seg.last <= seq && !(l.disk != nil && l.disk.active != nil && l.disk.active.run == r.seg) {
				l.spillBytes -= r.seg.size
				dead = append(dead, r.seg)
				continue
			}
			kept = append(kept, r)
		}
	}
	l.runs = kept
	// 完全落在确认值之内的丢弃区间不再需要（消费方已越过它们）。
	drops := l.drops[:0]
	for _, d := range l.drops {
		if d.To <= seq {
			continue
		}
		drops = append(drops, d)
	}
	l.drops = drops
	l.mu.Unlock()
	for _, sr := range dead {
		l.forgetOffsets(sr)
		sr.markDelete()
	}
}
