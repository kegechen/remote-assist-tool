package extapi

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 关停的存储侧（方案 §4.6.6 第 3–5 步）：
//
//	③ 封口并按固定顺序追加最终事件（Seal）
//	④ 唤醒挂起的长轮询；最近有过读取时最多等 cfg.AckWait，让确认追到 head
//	⑤ 写入者收尾：内存里剩下的事件落盘，落不了盘的按类记精确丢弃区间；有状态目录、
//	   持有进程锁且元数据可写时写 clean=true 并 fsync，否则不写任何文件
//
// 第 6 步（关闭对外服务）由调用方在 Shutdown 返回后完成。

// finishMsg 让写入者执行收尾后退出。
type finishMsg struct{}

func (finishMsg) isCtl() {}

// Shutdown 执行关停第 3–5 步。ctx 是关停的总 deadline：等确认受它截断；收尾无论前面的
// 等待是否超时都会执行，只是 ctx 到期后不再等它做完（返回 ctx 的错误，写入者继续）。
// 返回后写入者已退出、进程锁已释放；读取仍可用（长轮询立即返回），之后的投递计入迟到
// 丢弃，确认不再生效。重复调用是无操作。
func (l *EventLog) Shutdown(ctx context.Context, final relay.FinalBatch) error {
	l.Seal(final)
	l.mu.Lock()
	l.wakeReaders()
	l.mu.Unlock()
	l.awaitAck(ctx)
	return l.finish(ctx)
}

// awaitAck 最近 cfg.RecentRead 内有过读取时，等确认追到 head，最多 cfg.AckWait 或到
// ctx 结束；没有最近读取（没有在线的消费方）时不等。
func (l *EventLog) awaitAck(ctx context.Context) {
	l.mu.Lock()
	recent := !l.lastReadAt.IsZero() && l.now().Sub(l.lastReadAt) < l.cfg.RecentRead
	l.mu.Unlock()
	if !recent {
		return
	}
	timer := time.NewTimer(l.cfg.AckWait)
	defer timer.Stop()
	for {
		l.mu.Lock()
		caught := l.acked >= l.head
		wake := l.ackWake
		l.mu.Unlock()
		if caught {
			return
		}
		select {
		case <-wake:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		case <-l.doneCh:
			return
		}
	}
}

// finish 让写入者收尾并等它退出（最多到 ctx 结束）。
func (l *EventLog) finish(ctx context.Context) error {
	select {
	case l.ctlCh <- finishMsg{}:
	case <-l.doneCh:
		return nil // 已收尾或已 Close
	}
	select {
	case <-l.doneCh:
		return nil
	case <-ctx.Done():
	}
	select {
	case <-l.doneCh: // 恰好同时做完
		return nil
	default:
		return fmt.Errorf("extapi: finish event log: %w", ctx.Err())
	}
}

// finishWrites 写入者收尾（关停第 5 步）。内存里剩下的事件：开启落盘且不在纯内存状态
// 时落盘（落盘降级中不等重试点，先尝试一次）；落不了盘的部分、不落盘或纯内存状态时的
// 全部，按类记丢弃区间——这些事件已有序号，条数精确、partial=false，否则 clean=true
// 之后会留下没记账的序号空洞。有状态目录、持有进程锁且不在 meta_error 状态时，把从未
// 拿到序号的生产端丢弃并入 late_drops（下次启动补发），写 clean=true 并 fsync；否则不写
// 任何文件，丢弃区间与迟到计数只留在内存里。只在写入者 goroutine 里调用。
func (l *EventLog) finishWrites() {
	persist := l.disk != nil && l.disk.metaOK
	spill := persist && l.disk.spillOn

	l.mu.Lock()
	var batch []entry
	kept := l.runs[:0]
	for _, r := range l.runs {
		if r.kind == runMem {
			batch = append(batch, r.entries...)
			continue
		}
		kept = append(kept, r)
	}
	l.runs = kept
	l.memBytes = 0
	if spill && l.degraded {
		l.spillAt = time.Time{} // 不等重试点：关停时先尝试一次落盘
	}
	var d dropInterval
	open := false
	for _, e := range batch {
		if spill {
			if err := l.appendToDisk(e); err == nil {
				continue
			}
			spill = false // 写失败已进入落盘降级：剩下的都记丢弃
		}
		if open && e.seq != d.To+1 {
			l.addDrop(d)
			open = false
		}
		if !open {
			d = dropInterval{From: e.seq, FromTsMs: e.ts}
			open = true
		}
		d.To = e.seq
		d.ToTsMs = e.ts
		e.cls.add(&d.Counts)
	}
	if open {
		l.addDrop(d)
	}
	l.mu.Unlock()

	if !persist {
		return
	}
	l.enforceDiskCap()

	// 活动段 fsync 并封存；做不到就不写 clean=true（下次按崩溃恢复，缺口记 partial）。
	l.mu.Lock()
	synced := true
	if l.disk.active != nil {
		if err := l.rotateSegment(); err != nil {
			synced = false
		}
	}
	l.mu.Unlock()

	l.dropMu.Lock()
	if l.prod != (relayext.DropCounts{}) {
		l.late.Counts.Session += l.prod.Session
		l.late.Counts.Conn += l.prod.Conn
		l.late.Counts.Traffic += l.prod.Traffic
		if l.late.FromTsMs == 0 || (l.prodFrom != 0 && l.prodFrom < l.late.FromTsMs) {
			l.late.FromTsMs = l.prodFrom
		}
		if l.prodTo > l.late.ToTsMs {
			l.late.ToTsMs = l.prodTo
		}
		l.prod = relayext.DropCounts{}
		l.prodFrom, l.prodTo = 0, 0
	}
	l.dropMu.Unlock()

	if synced {
		l.clean = true
	} else {
		log.Printf("ext api: active segment not synced, leaving event log marked unclean")
	}
	if err := l.persistMeta(true); err != nil {
		log.Printf("ext api: write final event meta: %v", err)
	}
}
