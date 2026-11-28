package proto

// ErrJoinUnavailable 是 JoinResponse.Error 的专用标记：中转服务暂时不接受新的加入
// （升级、维护等暂停期间）。暂停期间对所有加入请求一律回它——不论协助码对错，不给
// 外部猜测者增加枚举信号；已建立的会话不受影响。客户端识别后按「稍后重试」提示，
// 不归入协助码错误，也不计入「连续被拒」的节制（服务端没有为它计失败）。
const ErrJoinUnavailable = "service unavailable"
