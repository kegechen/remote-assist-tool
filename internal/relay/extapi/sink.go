package extapi

import (
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 生产端：relay 核心通过 relay.EventSink 投递事件；封口与迟到丢弃在 sink 与写入者
// 里按固定顺序完成（§方案 4.6.3）：
//
//	① 持写锁置「已封口」（此后的常规投递一律不进通道）
//	② 写入者把常规通道排空
//	③ 同步追加 Final 的最终会话与流量事件
//	④ 生产端丢弃计数非零则追加一条 dropped
//	⑤ 追加 relay_stopping
//
// 封口之后到达的投递不占序号，按类计入迟到丢弃（late_drops），下次启动在
// relay_started 之前补发一条 dropped。

// sealMsg 触发写入者执行封口第 2–5 步。
type sealMsg struct {
	final relay.FinalBatch
	done  chan struct{}
}

func (sealMsg) isCtl() {}

// sink 实现 relay.EventSink。值类型即可：它只是 EventLog 的一层薄壳。
type sink struct {
	l *EventLog
}

func (s sink) Session(ev relayext.SessionEventData) {
	s.l.enqueue(classSession, relayext.EventSession, ev)
}

func (s sink) Conn(ev relayext.ConnEventData) {
	s.l.enqueue(classConn, relayext.EventConn, ev)
}

func (s sink) Traffic(ev relayext.TrafficEventData) {
	s.l.enqueue(classTraffic, relayext.EventTraffic, ev)
}

// Final 关停专用：封口并按固定顺序同步追加最终事件（不经有界通道，不会因队列满被丢）。
func (s sink) Final(final relay.FinalBatch) {
	s.l.Seal(final)
}

// Sink 返回 relay 装配用的事件接收端。
func (l *EventLog) Sink() relay.EventSink { return sink{l: l} }

// enqueue 常规投递：持读锁检查「已封口」并完成非阻塞入通道——两步在同一把读锁里，
// 封口（写锁）之后不可能再有投递进入通道或产生生产端丢弃（写入者排空通道不取这把
// 锁，锁序 sinkMu→dropMu 无反向路径）。通道满按类计入生产端丢弃（事件从未拿到序号，
// 封口前落账的由封口第 4 步补发一条 dropped）；封口后按类计入迟到丢弃。
func (l *EventLog) enqueue(cls eventClass, typ string, data any) {
	l.sinkMu.RLock()
	if l.sealed {
		l.sinkMu.RUnlock()
		l.recordLateDrop(cls)
		return
	}
	select {
	case l.ch <- intakeMsg{typ: typ, data: data}:
		l.sinkMu.RUnlock()
	default:
		l.recordProducerDrop(cls) // 在读锁内落账：封口第 1 步之后不再有新的生产端丢弃
		l.sinkMu.RUnlock()
	}
}

// Seal 封口常规投递并按固定顺序完成第 2–5 步，返回时全部落账。幂等：已封口时直接
// 返回。调用方不在写入者 goroutine 里。
func (l *EventLog) Seal(final relay.FinalBatch) {
	l.sinkMu.Lock()
	if l.sealed {
		l.sinkMu.Unlock()
		return
	}
	l.sealed = true
	l.sinkMu.Unlock()
	done := make(chan struct{})
	select {
	case l.ctlCh <- sealMsg{final: final, done: done}:
	case <-l.doneCh: // 写入者已退出（Close 之后再封口）：不再有新序号，直接返回
		return
	}
	select {
	case <-done:
	case <-l.doneCh:
	}
}

// handleCtl 处理一条控制消息；返回 true 表示写入者应退出。
func (l *EventLog) handleCtl(c ctlMsg) bool {
	switch m := c.(type) {
	case sealMsg:
		l.drainQueued()        // ② 排空常规通道（不补发丢弃，顺序留给第 4 步）
		l.appendFinal(m.final) // ③ 最终事件同步直写
		l.flushProducerDrops() // ④ 生产端丢弃计数非零则补发 dropped
		// ⑤ relay_stopping；迟到的投递从此只进 late_drops（封口在 sink 侧已生效）。
		l.issue(relayext.EventRelayStopping, relayext.RelayStoppingData{AtMs: l.now().UnixMilli()})
		l.afterBatch()
		if m.done != nil {
			close(m.done)
		}
	case ackMsg:
		l.applyAck(m.seq)
		if m.done != nil {
			close(m.done)
		}
	case finishMsg:
		l.finishWrites()
		l.releaseDisk()
		l.stopOnce.Do(func() { close(l.stopCh) }) // 挂起与之后的长轮询立即返回
		return true
	}
	return false
}

// appendFinal 把 FinalBatch 的最终会话与流量事件同步追加进日志（封口第 3 步）。
// 只在写入者 goroutine 里调用。
func (l *EventLog) appendFinal(final relay.FinalBatch) {
	for i := range final.Sessions {
		l.issue(relayext.EventSession, final.Sessions[i])
	}
	if final.Traffic != nil {
		l.issue(relayext.EventTraffic, *final.Traffic)
	}
}
