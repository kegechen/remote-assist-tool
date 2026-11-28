package relay

import (
	"context"
	"log"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的事件生产与装配。
//
// relay 只定义接口，不实现存储与传输：ExtHost 的实现（事件日志与 HTTP 服务）在
// internal/relay/extapi，由 cmd/relay 在扩展接口开启时装配。未登记 ExtHost、或
// ExtHost.Open 失败时，relay 的行为与没有扩展接口时完全相同：所有投递点只多一次
// nil 判断，关停不做排空与事件收尾。

// FinalBatch 是关停阶段交给 ExtHost.Shutdown 的最后一批事件：各会话的最终会话事件
// （会话在关停时删除，close_reason="shutdown"）与最后不足一分钟的流量样本（这一段
// 没有流量时不带）。它们走直写路径，不经过容量有界的常规投递通道，不会因队列满被丢弃。
type FinalBatch struct {
	Sessions []relayext.SessionEventData
	Traffic  *relayext.TrafficEventData
}

// EventSink 是 relay 产生事件的接收端。Session / Conn / Traffic 是常规投递：实现必须
// 非阻塞（内部排队，队列满时丢弃并按类计数，之后补发一条 dropped 事件）；Final 只在
// 关停收尾时被 ExtHost 的实现按封口顺序调用，直写存储。
//
// 封口（关停后拒绝常规投递）与迟到投递的计数由实现负责：排空超时后残留的连接协程
// 仍可能投递，实现按「已封口」标志把它们按类计入迟到丢弃、不进入常规队列，保证封口
// 之后不再发出序号。
type EventSink interface {
	Session(ev relayext.SessionEventData)
	Conn(ev relayext.ConnEventData)
	Traffic(ev relayext.TrafficEventData)
	Final(final FinalBatch)
}

// ExtHost 是扩展接口的宿主。relay 在全部监听建立之后、开始接受连接之前调 Open；
// 关停收尾时调 Shutdown。
type ExtHost interface {
	// Sink 返回事件接收端。relay 只在 Open 成功后读取一次。
	Sink() EventSink
	// Open 打开扩展接口（事件日志、HTTP 服务）。TCP / QUIC 监听全部成功之后、开始
	// 接受连接之前调用。失败时 relay 照常开始服务，扩展接口保持关闭：sink 不装配、
	// 关停不排空，行为与未登记宿主时相同。
	Open(ctx context.Context) error
	// Shutdown 执行关停收尾：封口常规投递、排空常规队列、直写 final（最终会话事件与
	// 最后的流量样本）、按生产端丢弃计数补发 dropped、追加 relay_stopping。ctx 带关停
	// 总 deadline；排空超时也会被调用，任何一步超时都不跳过后续收尾。
	Shutdown(ctx context.Context, final FinalBatch) error
}

// SetExtHost 登记扩展接口宿主。只登记，不改变任何行为：真正的装配（Open、装 sink、
// 登记关停排空）发生在 StartWithContextReady 内、全部监听建立之后。必须 Start 前调用。
func (s *Server) SetExtHost(h ExtHost) {
	s.extHost = h
}

// extShutdown 关停收尾：把 FinalBatch 交给宿主（封口常规投递、排空队列、直写 final、
// 按丢弃计数补 dropped、追加 relay_stopping）。排空超时同样被调用：宿主实现不得因
// ctx 超时跳过后续收尾。只在装配点（Open 成功）登记，之后只读。
func (s *Server) extShutdown(ctx context.Context, final FinalBatch) {
	if err := s.extHost.Shutdown(ctx, final); err != nil {
		log.Printf("ext api shutdown failed: %v", err)
	}
}

// 连接结果的优先级：一条连接断开时只产生一条连接事件，取该连接上出现过的最高级结果。
// registered/joined/activated 属正常推进，不携带 detail。
var connOutcomeRank = map[string]int{
	relayext.ConnOutcomeScanned:    0,
	relayext.ConnOutcomeFailed:     1,
	relayext.ConnOutcomeRegistered: 2,
	relayext.ConnOutcomeJoined:     2,
	relayext.ConnOutcomeActivated:  3,
	relayext.ConnOutcomeRejected:   4,
}

// setConnOutcome 记录这条连接的最新结果：优先级低于当前值的调用被忽略。只由该连接的
// 读循环 goroutine 在 serveConn 生命周期内调用，断开时的投递也在同一个 goroutine，无锁。
func (c *ClientConn) setConnOutcome(outcome, detail string) {
	if connOutcomeRank[outcome] < connOutcomeRank[c.eventOutcome] {
		return
	}
	c.eventOutcome = outcome
	c.eventDetail = detail
	if outcome == relayext.ConnOutcomeRegistered || outcome == relayext.ConnOutcomeJoined || outcome == relayext.ConnOutcomeActivated {
		c.eventDetail = ""
	}
}

// emitConn 投递一条连接结果事件。扩展接口未开启时只多一次 nil 判断。
func (s *Server) emitConn(ip, outcome, detail string) {
	if s.eventSink != nil {
		s.eventSink.Conn(relayext.ConnEventData{IP: ip, Outcome: outcome, Detail: detail})
	}
}

// emitSession 投递一条会话事件。事件本体由 SessionManager 在锁内构造、解锁后经它
// 投递。扩展接口未开启时只多一次 nil 判断。
func (s *Server) emitSession(ev relayext.SessionEventData) {
	if s.eventSink != nil {
		s.eventSink.Session(ev)
	}
}
