package proto

import "context"

// sessionCtxKey 是 Session 在 context 里的私有键类型。用具名空结构体而不用字符串，
// 避免与其它包塞进同一 ctx 的键冲突。
type sessionCtxKey struct{}

// WithSession 把本次工具调用所属的会话快照放进 ctx，供工具读取能力位（如 DeskCursor）。
//
// 为什么走 ctx 而不是包级变量：工具调用是长调用、绑定在自己这次请求的 ctx 上，
// 多会话交错时 ctx 天然隔离；包级变量则会在两个会话并发时互相串——一个会话拿到了
// 另一个会话的能力位，就可能往不认识 RATC 的客户端发光标帧、导致对方黑屏。
//
// 放进去的是**值快照**，不是指针：会话可能在调用期间换 key（P2P 升降级），但工具读的
// 是"这次请求开始时对端通告了什么能力"，这个值不该跟着变。
func WithSession(ctx context.Context, sess Session) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, sess)
}

// SessionContext 取出 WithSession 放进去的会话快照。ok=false 表示不是工具派发路径
// （目前只有 handleReq 派发的工具调用会 WithSession，单测直接调用工具、流事件等路径不带
// 会话），调用方应按"没有能力"处理——零值 Session 的 DeskCursor 是 false，正好落到
// "不发光标帧"，fail-safe。
func SessionContext(ctx context.Context) (Session, bool) {
	sess, ok := ctx.Value(sessionCtxKey{}).(Session)
	return sess, ok
}
