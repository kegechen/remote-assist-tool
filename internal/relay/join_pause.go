package relay

// 暂停新的 join：外部工具在需要让 relay 不再接受新加入时（升级、维护等）调用
// PauseJoins，带到期时间；到期后惰性恢复，不需要任何后台 goroutine。
//
// 暂停期间所有 join 一律以固定标记 proto.ErrJoinUnavailable 拒绝（原因 joins_paused），
// 判断在协助码查找与限流之前，不论协助码对错、对端在不在，对外都只有同一响应，不给
// 协助码枚举增加信号。拒绝不累计 joinFailures、不计封禁分、不断连；已建立的会话与
// share 的注册不受影响（它不算「有人在用」，重启后会自动重连）。
//
// 代次 gen（可选，0 表示不带）：relay 在内存里记已见过的最大值，请求带的 gen 小于它
// 返回 *relayext.StaleGenError，不改变状态；等于或大于就执行并更新最大值。作用是在途
// 请求乱序到达时不会互相覆盖。最大值不持久化，relay 重启后从 0 开始。

import (
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/remote-assist/tool/pkg/relayext"
)

var (
	// ErrJoinsGenOutOfRange 表示代次超过 2^53−1（JSON 数字能精确表示的上限），relay 未执行。
	// HTTP 层校验之后这里只是兜底。
	ErrJoinsGenOutOfRange = errors.New("relay: joins generation exceeds 2^53-1")
	// ErrJoinsTTLOutOfRange 表示暂停时长不是正数，relay 未暂停。范围校验（10–600 秒）
	// 由 HTTP 层做，这里只挡住非正数。
	ErrJoinsTTLOutOfRange = errors.New("relay: joins pause TTL must be positive")
)

// joinsPausedReason 是暂停期拒绝的原因名：审计日志与连接结果事件都用它，
// 对外始终回同一个固定标记，不给协助码枚举增加信号。
const joinsPausedReason = "joins_paused"

// joinsPausedState 是一次暂停的内容。不可变：续期换一个新的值，不在原地修改。
type joinsPausedState struct {
	message string    // 备注，只写日志与查询接口
	until   time.Time // 到期时刻（time.Now().Add，单调时钟，不持久化）
}

// joinPauseState 是暂停新 join 的全部状态。
// 热路径（join）只做一次原子读；pause / resume 由 mu 串行化，代次检查与状态更新在同一把
// 锁内完成。到期清除用 CAS，只有一个协程记日志。
type joinPauseState struct {
	mu     sync.Mutex // 串行化 pause / resume（含代次比较与最大值更新）
	state  atomic.Pointer[joinsPausedState]
	maxGen atomic.Uint64
	now    func() time.Time // nil = time.Now；只由测试在并发开始前替换
}

// nowFunc 返回时钟；零值取 time.Now。
func (p *joinPauseState) nowFunc() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// current 返回当前有效的暂停；已到期时惰性清除并记一条日志，返回 nil。
func (p *joinPauseState) current() *joinsPausedState {
	st := p.state.Load()
	if st == nil {
		return nil
	}
	if !p.nowFunc().Before(st.until) {
		if p.state.CompareAndSwap(st, nil) {
			log.Printf("Joins pause expired (message: %q), accepting new joins again", st.message)
		}
		return nil
	}
	return st
}

// PauseJoins 暂停新的 join，ttl 之后自动恢复（惰性判断）；重复调用即续期，以最后一次为准。
// message 只是备注（过滤控制字符、最多 200 字符，空串用固定文案），只写入日志，不发给客户端。
// gen 为 0 表示不带代次（不检查也不更新最大值）。
func (s *Server) PauseJoins(message string, ttl time.Duration, gen uint64) error {
	if ttl <= 0 {
		return ErrJoinsTTLOutOfRange
	}
	if gen > relayext.MaxJoinsGen {
		return ErrJoinsGenOutOfRange
	}
	if msg := sanitizePauseMessage(message); msg != "" {
		message = msg
	} else {
		message = "join failed"
	}
	p := &s.joinPause
	p.mu.Lock()
	defer p.mu.Unlock()
	if gen != 0 {
		if err := p.checkGenLocked(gen); err != nil {
			return err
		}
		p.maxGen.Store(gen)
	}
	st := &joinsPausedState{message: message, until: p.nowFunc().Add(ttl)}
	p.state.Store(st)
	log.Printf("New joins paused for %s (message: %q, gen: %d)", ttl, message, gen)
	return nil
}

// ResumeJoins 恢复新的 join。gen 为 0 表示不带代次（不检查也不更新最大值）。
func (s *Server) ResumeJoins(gen uint64) error {
	if gen > relayext.MaxJoinsGen {
		return ErrJoinsGenOutOfRange
	}
	p := &s.joinPause
	p.mu.Lock()
	defer p.mu.Unlock()
	if gen != 0 {
		if err := p.checkGenLocked(gen); err != nil {
			return err
		}
		p.maxGen.Store(gen)
	}
	p.state.Store(nil)
	log.Printf("New joins resumed (gen: %d)", gen)
	return nil
}

// checkGenLocked 按代次规则检查请求：小于已见最大值返回 *relayext.StaleGenError。
// 调用方持有 p.mu。
func (p *joinPauseState) checkGenLocked(gen uint64) error {
	if max := p.maxGen.Load(); gen < max {
		return &relayext.StaleGenError{MaxGen: max}
	}
	return nil
}

// JoinsPaused 报告当前是否暂停了新的 join。到期即视为未暂停（惰性清除）。
func (s *Server) JoinsPaused() bool { return s.joinPause.current() != nil }

// JoinsState 返回暂停状态的查询视图：是否暂停、备注、剩余秒数与已见的最大代次。
func (s *Server) JoinsState() relayext.JoinsState {
	out := relayext.JoinsState{MaxGen: s.joinPause.maxGen.Load()}
	st := s.joinPause.current()
	if st == nil {
		return out
	}
	out.Paused = true
	out.Message = st.message
	// 剩余秒数向上取整：只要还没到期就至少报 1 秒，避免「暂停中但剩余 0 秒」。
	if d := st.until.Sub(s.joinPause.nowFunc()); d > 0 {
		out.RemainingSec = int((d + time.Second - 1) / time.Second)
	}
	return out
}

// maxPauseMessageLen 是暂停备注的长度上限（按字符计）。
const maxPauseMessageLen = 200

// sanitizePauseMessage 过滤控制字符并截断到 maxPauseMessageLen 个字符：备注会写进日志，
// 不能让换行之类的字符伪造日志行。
func sanitizePauseMessage(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		n++
		if n >= maxPauseMessageLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}
