package relay

// 黑名单查询与处置的扩展接口层（扩展接口的 HTTP 层直接调用，见 internal/relay/extapi）。
//
// 这里只做参数校验与错误映射：查询参数、分页游标、上限常量都在 blocklist 包里；本文件把它们
// 翻译成 HTTP 状态码与 relayext.ErrorResponse.Code，并保证 error 字符串与原来的 Web API 逐字相同，
// 调用方（外部工具）按字符串比较不受影响。处置历史里的操作人由调用方以 actor 传入。

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

const (
	extBlocklistMinDuration = time.Minute
	extBlocklistMaxDuration = 365 * 24 * time.Hour
	extBlocklistMaxNoteLen  = 200
	// extBlocklistMaxBodyBytes 与原来 Web API 的请求体上限相同（4 KiB），超限返回 413。
	extBlocklistMaxBodyBytes = 4 << 10
	// extActorMaxLen 是操作人显示名的字节上限（与调用方清洗规则一致，超出在入口拒绝）。
	extActorMaxLen = 64
)

// extBlocklistStatuses 是列表查询 status 参数的取值白名单（与原来的 Web API 相同）。
var extBlocklistStatuses = map[string]bool{
	"": true, "all": true, "banned": true, "allowlisted": true,
	"grace": true, "suspect": true, "tracked": true,
}

// ExtError 是扩展接口层使用的错误：HTTP 状态码 + relayext 错误码 + 人可读文本。
type ExtError struct {
	Status int    // HTTP 状态码
	Code   string // relayext.Code* 之一
	Msg    string // 人可读，原样写进 ErrorResponse.Error
}

func (e *ExtError) Error() string { return e.Msg }

func extErr(status int, code, msg string) *ExtError {
	return &ExtError{Status: status, Code: code, Msg: msg}
}

// errExtBlocklistDisabled / errExtRecordsDisabled 是两个固定 404。
var (
	errExtBlocklistDisabled = extErr(http.StatusNotFound, relayext.CodeBlocklistDisabled, relayext.MsgBlocklistDisabled)
	errExtRecordsDisabled   = extErr(http.StatusNotFound, relayext.CodeRecordsDisabled, relayext.MsgRecordsDisabled)
)

// normalizeExtActor 校验操作人显示名：含控制字符或超过 64 字节时拒绝（调用方应已清洗过）。
func normalizeExtActor(actor string) (string, error) {
	if len(actor) > extActorMaxLen {
		return "", extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid actor")
	}
	for _, r := range actor {
		if r < 0x20 || r == 0x7f {
			return "", extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid actor")
		}
	}
	return actor, nil
}

// ExtBlocklistQuery 解析 GET /v1/blocklist 的查询参数并执行查询。
// 参数非法返回 400 invalid_argument，错误字符串与原 Web API 相同；黑名单关闭返回 404 blocklist_disabled。
func (s *Server) ExtBlocklistQuery(values map[string][]string) (blocklist.Page, error) {
	bl := s.Blocklist()
	if bl == nil {
		return blocklist.Page{}, errExtBlocklistDisabled
	}
	get := func(k string) string {
		if v := values[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	f := blocklist.Filter{Status: get("status"), Reason: get("reason"), Limit: blocklist.DefaultPageLimit}
	if !extBlocklistStatuses[f.Status] {
		return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid status")
	}
	if f.Reason != "" && f.Reason != "auto" && f.Reason != "manual" {
		return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid reason")
	}
	f.Kind, f.Search, f.Sort, f.Order = get("kind"), get("q"), get("sort"), get("order")
	if err := f.Validate(); err != nil {
		return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
			strings.TrimPrefix(err.Error(), blocklist.ErrInvalidFilter.Error()+": "))
	}
	if raw := get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid offset")
		}
		f.Offset = n
	}
	if raw := get("cursor"); raw != "" {
		if err := blocklist.ParseCursor(raw); err != nil {
			return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid cursor")
		}
		f.Cursor = raw
		f.Dir = get("dir")
		if f.Dir != "next" && f.Dir != "prev" {
			return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "dir must be next or prev")
		}
	}
	if raw := get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > blocklist.MaxPageLimit {
			return blocklist.Page{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
				"limit must be between 1 and "+strconv.Itoa(blocklist.MaxPageLimit))
		}
		f.Limit = n
	}
	return bl.Query(f), nil
}

// ExtBlocklistRecords 解析 GET /v1/blocklist/records 的查询参数并执行查询。
// 黑名单关闭返回 404 blocklist_disabled；处置记录未开启返回 404 records_disabled。
func (s *Server) ExtBlocklistRecords(values map[string][]string) (blocklist.RecordPage, error) {
	bl := s.Blocklist()
	if bl == nil {
		return blocklist.RecordPage{}, errExtBlocklistDisabled
	}
	recs := bl.Records()
	if recs == nil {
		return blocklist.RecordPage{}, errExtRecordsDisabled
	}
	get := func(k string) string {
		if v := values[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	f := blocklist.RecordFilter{
		Target: get("target"), State: get("state"), Reason: get("reason"),
		End: get("end"), Search: get("q"),
	}
	if raw := get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > blocklist.MaxPageLimit {
			return blocklist.RecordPage{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
				"limit must be between 1 and "+strconv.Itoa(blocklist.MaxPageLimit))
		}
		f.Limit = n
	}
	if raw := get("cursor"); raw != "" {
		c, err := blocklist.ParseRecordCursor(raw)
		if err != nil {
			return blocklist.RecordPage{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid cursor")
		}
		f.Cursor = c
	}
	if err := f.Validate(); err != nil {
		if errors.Is(err, blocklist.ErrInvalidCursor) {
			return blocklist.RecordPage{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid cursor")
		}
		return blocklist.RecordPage{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
			strings.TrimPrefix(err.Error(), blocklist.ErrInvalidFilter.Error()+": "))
	}
	return recs.Query(f), nil
}

// ExtBlocklistDetail 返回 GET /v1/blocklist/detail?ip= 的结果。
func (s *Server) ExtBlocklistDetail(ip string) (blocklist.EntryView, error) {
	bl := s.Blocklist()
	if bl == nil {
		return blocklist.EntryView{}, errExtBlocklistDisabled
	}
	key, err := blocklist.NormalizeKey(ip)
	if err != nil {
		return blocklist.EntryView{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
			"invalid ip: single IPv4/IPv6 address or IPv6 /64 prefix required")
	}
	entry, ok := bl.Detail(key)
	if !ok {
		return blocklist.EntryView{}, extErr(http.StatusNotFound, relayext.CodeNotFound, "ip not tracked")
	}
	return entry, nil
}

// extParseSpan 校验「时长或永久」二选一：永久时不得带时长，否则时长需在 [1 分钟, 365 天]。
func extParseSpan(seconds int64, permanent bool) (time.Duration, error) {
	if permanent {
		if seconds != 0 {
			return 0, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid duration")
		}
		return 0, nil
	}
	d := time.Duration(seconds) * time.Second
	if seconds <= 0 || d < extBlocklistMinDuration || d > extBlocklistMaxDuration {
		return 0, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, "invalid duration")
	}
	return d, nil
}

// ExtBlocklistAction 执行 POST /v1/blocklist/{ban,unban,allow,disallow}。
// 请求体由 HTTP 层按原结构、原 4 KiB 上限严格解析后传入；这里做业务校验并映射错误。
// 返回的响应结构与原来 Web API 的 {ok, warning, entry} 一致。
func (s *Server) ExtBlocklistAction(action string, req relayext.BlocklistActionRequest, bodyErr error) (relayext.BlocklistActionResponse, error) {
	bl := s.Blocklist()
	if bl == nil {
		return relayext.BlocklistActionResponse{}, errExtBlocklistDisabled
	}
	if bodyErr != nil {
		var mbe *http.MaxBytesError
		if errors.As(bodyErr, &mbe) {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusRequestEntityTooLarge,
				relayext.CodeInvalidArgument, "request body too large")
		}
		return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
			relayext.CodeInvalidArgument, "invalid request body")
	}
	if utf8.RuneCountInString(req.Note) > extBlocklistMaxNoteLen {
		return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
			relayext.CodeInvalidArgument, "note too long")
	}
	actor, err := normalizeExtActor(req.Actor)
	if err != nil {
		return relayext.BlocklistActionResponse{}, err
	}
	ip, nerr := blocklist.NormalizeKey(req.IP)
	if nerr != nil {
		return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument,
			"invalid ip: single IPv4/IPv6 address or IPv6 /64 prefix required (no other CIDR, port or hostname)")
	}
	if req.Unban && action != "allow" {
		return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
			relayext.CodeInvalidArgument, "unban is only valid for allow")
	}

	resp := relayext.BlocklistActionResponse{OK: true}
	var opErr error
	switch action {
	case "ban":
		d, perr := extParseSpan(req.DurationSeconds, req.Permanent)
		if perr != nil || req.AlsoAllow || req.AllowDurationSeconds != 0 || req.AllowPermanent {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
				relayext.CodeInvalidArgument, "ban requires duration_seconds (60..31536000) or permanent")
		}
		var res blocklist.BanResult
		res, opErr = bl.Ban(ip, d, req.Permanent, actor, req.Note)
		resp.Warning = res.Warning
	case "allow":
		d, perr := extParseSpan(req.DurationSeconds, req.Permanent)
		if perr != nil || req.AlsoAllow || req.AllowDurationSeconds != 0 || req.AllowPermanent {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
				relayext.CodeInvalidArgument, "allow requires duration_seconds (60..31536000) or permanent")
		}
		var res blocklist.BanResult
		res, opErr = bl.AllowWithOptions(ip, blocklist.AllowSpec{Duration: d, Permanent: req.Permanent}, actor, req.Note, req.Unban)
		resp.Warning = res.Warning
	case "unban":
		if req.DurationSeconds != 0 || req.Permanent {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
				relayext.CodeInvalidArgument, "unban does not take a duration")
		}
		var spec *blocklist.AllowSpec
		if req.AlsoAllow {
			d, perr := extParseSpan(req.AllowDurationSeconds, req.AllowPermanent)
			if perr != nil {
				return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
					relayext.CodeInvalidArgument, "also_allow requires allow_duration_seconds (60..31536000) or allow_permanent")
			}
			spec = &blocklist.AllowSpec{Duration: d, Permanent: req.AllowPermanent}
		} else if req.AllowDurationSeconds != 0 || req.AllowPermanent {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
				relayext.CodeInvalidArgument, "allow_* fields require also_allow")
		}
		opErr = bl.Unban(ip, actor, req.Note, spec)
	case "disallow":
		if req.DurationSeconds != 0 || req.Permanent || req.AlsoAllow || req.AllowDurationSeconds != 0 || req.AllowPermanent {
			return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest,
				relayext.CodeInvalidArgument, "disallow only takes ip and note")
		}
		opErr = bl.Disallow(ip, actor, req.Note)
	default:
		return relayext.BlocklistActionResponse{}, extErr(http.StatusNotFound,
			relayext.CodeNotFound, "unknown blocklist action")
	}

	switch {
	case errors.Is(opErr, blocklist.ErrNotBanned), errors.Is(opErr, blocklist.ErrNotAllowlisted),
		errors.Is(opErr, blocklist.ErrStaticAllowed):
		return relayext.BlocklistActionResponse{}, extErr(http.StatusConflict, relayext.CodeConflict, opErr.Error())
	case errors.Is(opErr, blocklist.ErrInvalidIP), errors.Is(opErr, blocklist.ErrInvalidDuration):
		return relayext.BlocklistActionResponse{}, extErr(http.StatusBadRequest, relayext.CodeInvalidArgument, opErr.Error())
	case errors.Is(opErr, blocklist.ErrCapacity):
		return relayext.BlocklistActionResponse{}, extErr(http.StatusServiceUnavailable, relayext.CodeUnavailable, opErr.Error())
	case opErr != nil:
		return relayext.BlocklistActionResponse{}, extErr(http.StatusInternalServerError,
			relayext.CodeInternal, "blocklist action failed")
	}
	// 成功响应带条目快照（与原来一致）；条目刚好被并发清掉时省略即可。
	if entry, ok := bl.Detail(ip); ok {
		if raw, err := json.Marshal(entry); err == nil {
			resp.Entry = raw
		}
	}
	return resp, nil
}

// decodeExtBlocklistAction 按原 Web API 的结构与 4 KiB 上限严格解析处置请求体（未知字段拒绝）。
func decodeExtBlocklistAction(body io.Reader, limit int64) (relayext.BlocklistActionRequest, error) {
	var req relayext.BlocklistActionRequest
	dec := json.NewDecoder(io.LimitReader(body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, err
	}
	// 只允许一个 JSON 值：多余内容（含超限被截断的半截）都按非法请求体处理。
	if extra := dec.Decode(&struct{}{}); extra != io.EOF {
		return req, errExtBlocklistExtraBody
	}
	return req, nil
}

var errExtBlocklistExtraBody = errors.New("invalid request body")
