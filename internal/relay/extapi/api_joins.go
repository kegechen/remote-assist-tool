package extapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 暂停新 join（方案 §4.3、§4.5）：GET /v1/joins、POST /v1/joins/pause、/v1/joins/resume。
//
// 暂停状态、代次规则与到期判断都在 relay 包里；这里做 HTTP 层的范围校验（ttl_sec 10–600、
// gen 不超过 2^53−1，范围外 400 invalid_argument），把 *relayext.StaleGenError 写成 409
// stale_gen（响应体带 max_gen），成功时返回操作后的状态。每个写操作写一条 ext_request 审计。

// JoinsBackend 是暂停 join 依赖的 relay 能力，*relay.Server 实现它。
type JoinsBackend interface {
	JoinsState() relayext.JoinsState
	PauseJoins(message string, ttl time.Duration, gen uint64) error
	ResumeJoins(gen uint64) error
}

var _ JoinsBackend = (*relay.Server)(nil)

// 暂停时长 ttl_sec 的取值范围（秒）。
const (
	minJoinsPauseTTLSec = 10
	maxJoinsPauseTTLSec = 600
)

// 暂停 join 的固定错误文本。
var (
	msgJoinsTTLRange = "ttl_sec must be between " + strconv.Itoa(minJoinsPauseTTLSec) +
		" and " + strconv.Itoa(maxJoinsPauseTTLSec)
	msgJoinsGenRange = "gen must not exceed " + strconv.FormatUint(relayext.MaxJoinsGen, 10)
)

const msgStaleGen = "stale gen"

func (a *api) registerJoins() {
	if a.opt.Joins == nil {
		return
	}
	a.handle(http.MethodGet, relayext.PathJoins, a.handleJoins)
	a.handle(http.MethodPost, relayext.PathJoinsPause, a.handleJoinsPause)
	a.handle(http.MethodPost, relayext.PathJoinsResume, a.handleJoinsResume)
	a.caps = append(a.caps, relayext.CapJoinsPause)
}

// handleJoins GET /v1/joins：是否暂停、备注、剩余秒数、已见的最大代次。
func (a *api) handleJoins(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.opt.Joins.JoinsState())
}

// handleJoinsPause POST /v1/joins/pause：暂停（或续期）新 join。message 只是备注，由
// relay 过滤控制字符、截到 200 字符后写日志。
func (a *api) handleJoinsPause(w http.ResponseWriter, r *http.Request) {
	rec := auditRecord{Op: "joins.pause"}
	var req relayext.JoinsPauseRequest
	switch err := decodeStrict(r.Body, maxActionBodyBytes, &req); {
	case err != nil:
		rec.Status = writeBodyError(w, err)
	case req.TTLSec < minJoinsPauseTTLSec || req.TTLSec > maxJoinsPauseTTLSec:
		rec.Status = http.StatusBadRequest
		writeError(w, rec.Status, relayext.CodeInvalidArgument, msgJoinsTTLRange)
	case req.Gen > relayext.MaxJoinsGen:
		rec.Status = http.StatusBadRequest
		writeError(w, rec.Status, relayext.CodeInvalidArgument, msgJoinsGenRange)
	default:
		rec.Status = a.joinsResult(w, a.opt.Joins.PauseJoins(req.Message, time.Duration(req.TTLSec)*time.Second, req.Gen))
	}
	a.opt.Audit(rec)
}

// handleJoinsResume POST /v1/joins/resume：恢复新 join。
func (a *api) handleJoinsResume(w http.ResponseWriter, r *http.Request) {
	rec := auditRecord{Op: "joins.resume"}
	var req relayext.JoinsResumeRequest
	switch err := decodeStrict(r.Body, maxActionBodyBytes, &req); {
	case err != nil:
		rec.Status = writeBodyError(w, err)
	case req.Gen > relayext.MaxJoinsGen:
		rec.Status = http.StatusBadRequest
		writeError(w, rec.Status, relayext.CodeInvalidArgument, msgJoinsGenRange)
	default:
		rec.Status = a.joinsResult(w, a.opt.Joins.ResumeJoins(req.Gen))
	}
	a.opt.Audit(rec)
}

// joinsResult 写暂停 / 恢复的结果并返回状态码：成功返回操作后的状态；代次过旧 409
// stale_gen（带 max_gen）；relay 的范围兜底错误 400；其他 500。
func (a *api) joinsResult(w http.ResponseWriter, err error) int {
	var stale *relayext.StaleGenError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, a.opt.Joins.JoinsState())
		return http.StatusOK
	case errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, relayext.StaleGenResponse{
			ErrorResponse: relayext.ErrorResponse{Error: msgStaleGen, Code: relayext.CodeStaleGen},
			MaxGen:        stale.MaxGen,
		})
		return http.StatusConflict
	case errors.Is(err, relay.ErrJoinsTTLOutOfRange):
		writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgJoinsTTLRange)
		return http.StatusBadRequest
	case errors.Is(err, relay.ErrJoinsGenOutOfRange):
		writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgJoinsGenRange)
		return http.StatusBadRequest
	default:
		writeError(w, http.StatusInternalServerError, relayext.CodeInternal, msgInternal)
		return http.StatusInternalServerError
	}
}
