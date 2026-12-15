package relayext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 客户端（方案 §4.8）：给每个请求签名、校验响应签名、管理 boot。
//
//   - 签名：每个请求用新生成的 nonce（32 个小写十六进制）与当前墙钟的 Unix 毫秒签名。
//   - 密钥：每个请求前重读密钥文件，relay 换密钥后下一次调用即用新密钥；401 不重试（客户端
//     不会拿着旧密钥，relay 那边还没重读时立即重试也同样失败）。
//   - boot：Info 记下 boot_id，其他调用带上它（还没记下时先取一次 /v1/info，这是初始化，
//     不是重试）。relay 换了进程（401 boot_mismatch）时重新取 /v1/info、用新的 nonce 与
//     时间戳重试一次：relay 在处理之前就拒绝了第一次（nonce 未记入），重发不会重复执行。
//     重试仍然 boot_mismatch（期间又换了进程）才返回 ErrBootChanged 并清掉记下的 boot。
//     WithBoot 钉住单次调用的 boot：boot_mismatch 直接返回 ErrBootChanged，不重试，也不动
//     记下的 boot。
//   - 响应签名：relay 在签名校验通过之后的所有响应（含错误响应）都带签名；缺失或不对即
//     「relay 身份校验失败」（ErrResponseSignature），不重试，响应内容一概不采信。唯一例外
//     是签名校验通过之前的拒绝（401、400、403、413）：relay 按规定不签名，这里照常报
//     *APIError，其中 401 一律当作 unauthorized。
//   - 地址：baseURL 必须是 http://<loopback IP 字面量>[:端口]；不经代理、不跟随重定向。
//
// 错误：ErrBootChanged；*StaleGenError（errors.Is ErrStaleGen）；*LogResetError（errors.Is
// ErrLogReset）；*APIError（其余错误响应，401 时 errors.Is ErrUnauthorized）；
// ErrResponseSignature；以及密钥文件、网络与 ctx 的错误。前三种不并入 *APIError。

// 黑名单处置名（BlocklistAction 的 action），对应 POST /v1/blocklist/<action>。
const (
	BlocklistActionBan      = "ban"
	BlocklistActionUnban    = "unban"
	BlocklistActionAllow    = "allow"
	BlocklistActionDisallow = "disallow"
)

// DefaultClientTimeout 是 ctx 没有期限时单次调用的期限；长轮询（Events 的 wait）另加 wait。
const DefaultClientTimeout = 30 * time.Second

const (
	maxRequestBodyBytes  = 64 << 10 // 与 relay 的请求体上限一致
	maxResponseBodyBytes = 32 << 20
	maxKeyFileBytes      = 4 << 10
	maxErrorTextBytes    = 200 // 错误响应文本截短到这个长度
	contentTypeJSON      = "application/json"
)

// ErrBaseURL 表示 baseURL 不是 http://<loopback IP 字面量>[:端口]（不能带路径、查询串、
// 片段或用户信息）。
var ErrBaseURL = errors.New("relayext: base URL must be http://<loopback IP>[:port]")

// Client 是扩展接口的客户端，可被多个 goroutine 同时使用。
type Client struct {
	base    string // http://host[:port]
	keyFile string
	hc      *http.Client
	clock   func() time.Time
	timeout time.Duration

	mu   sync.Mutex
	boot string // 记下的 boot_id；空 = 还没记下或已失效
}

// ClientOption 是 New 的选项。
type ClientOption func(*clientOptions)

type clientOptions struct {
	clock   func() time.Time
	timeout time.Duration
	boot    string
}

// WithClock 指定签名时间戳用的墙钟（默认 time.Now）。
func WithClock(now func() time.Time) ClientOption {
	return func(o *clientOptions) {
		if now != nil {
			o.clock = now
		}
	}
}

// WithTimeout 指定 ctx 没有期限时单次调用的期限（默认 DefaultClientTimeout；≤0 时用默认值）。
func WithTimeout(d time.Duration) ClientOption {
	return func(o *clientOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

// WithBootSeed 让客户端一开始就记着 boot（例如调用方保存的上次 Info.BootID）：第一次调用
// 不必先取 info；relay 在此期间重启过时与其他 boot_mismatch 一样刷新后重试一次。要发现
// relay 是否重启过，用 WithBoot 钉住单次调用。
func WithBootSeed(boot string) ClientOption {
	return func(o *clientOptions) { o.boot = boot }
}

// CallOption 是单次调用的选项。
type CallOption func(*callOptions)

type callOptions struct {
	boot string
}

// WithBoot 钉住本次调用的 boot：请求就带这个 boot（不用记下的，也不先取 info）。relay 的
// boot_id 不是它时返回 ErrBootChanged，不重试，也不改动记下的 boot。
func WithBoot(boot string) CallOption {
	return func(o *callOptions) { o.boot = boot }
}

// New 构造客户端。baseURL 形如 http://127.0.0.1:<端口>，主机必须是 loopback IP 字面量；
// keyFile 是共享密钥文件的路径，每个请求前重读（New 本身不读）。
func New(baseURL, keyFile string, opts ...ClientOption) (*Client, error) {
	base, err := checkBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if keyFile == "" {
		return nil, errors.New("relayext: key file path is required")
	}
	o := clientOptions{clock: time.Now, timeout: DefaultClientTimeout}
	for _, opt := range opts {
		opt(&o)
	}
	if o.boot != "" && !isLowerHex(o.boot, BootIDHexLen) {
		return nil, fmt.Errorf("%w: boot seed", ErrAuthFormat)
	}
	tr := &http.Transport{
		Proxy:               nil, // 只连 loopback，绝不经代理
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second, // 短于 relay 的空闲超时，避免复用正被关闭的连接
	}
	hc := &http.Client{
		Transport: tr,
		// 不跟随重定向：重定向响应不带签名，按身份校验失败处理。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Client{base: base, keyFile: keyFile, hc: hc, clock: o.clock, timeout: o.timeout, boot: o.boot}, nil
}

func checkBaseURL(raw string) (string, error) {
	bad := fmt.Errorf("%w: %q", ErrBaseURL, raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") {
		return "", bad
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return "", bad
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return "", bad
		}
	}
	return "http://" + u.Host, nil
}

// Boot 返回记下的 boot_id；还没记下或已失效（收到过 boot_mismatch）时为空。
func (c *Client) Boot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

// clearBoot 在 boot 仍是 used 时清掉（并发调用可能已经记下了新的）。
func (c *Client) clearBoot(used string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.boot == used {
		c.boot = ""
	}
}

// Info GET /v1/info（不绑定 boot），并记下其中的 boot_id。
func (c *Client) Info(ctx context.Context) (Info, error) {
	ctx, cancel := c.withTimeout(ctx, 0)
	defer cancel()
	return c.info(ctx)
}

func (c *Client) info(ctx context.Context) (Info, error) {
	var info Info
	if _, err := c.send(ctx, http.MethodGet, PathInfo, nil, NoBoot, &info); err != nil {
		return Info{}, err
	}
	if !isLowerHex(info.BootID, BootIDHexLen) {
		return Info{}, fmt.Errorf("relayext: relay returned malformed boot_id %q", info.BootID)
	}
	c.mu.Lock()
	c.boot = info.BootID
	c.mu.Unlock()
	return info, nil
}

// Status GET /v1/status。
func (c *Client) Status(ctx context.Context, opts ...CallOption) (Status, error) {
	var out Status
	_, err := c.do(ctx, http.MethodGet, PathStatus, nil, nil, 0, opts, &out)
	return out, err
}

// Sessions GET /v1/sessions[?away=1]：返回强类型结果与原始 JSON（含本包还不认识的字段）。
func (c *Client) Sessions(ctx context.Context, away bool, opts ...CallOption) (SessionsResponse, json.RawMessage, error) {
	var q url.Values
	if away {
		q = url.Values{"away": {"1"}}
	}
	var out SessionsResponse
	raw, err := c.do(ctx, http.MethodGet, PathSessions, q, nil, 0, opts, &out)
	if err != nil {
		return SessionsResponse{}, nil, err
	}
	return out, raw, nil
}

// Certificates GET /v1/certificates。
func (c *Client) Certificates(ctx context.Context, opts ...CallOption) (Certificates, error) {
	var out Certificates
	_, err := c.do(ctx, http.MethodGet, PathCertificates, nil, nil, 0, opts, &out)
	return out, err
}

// BlocklistQuery GET /v1/blocklist：查询参数原样传递，响应原样返回。
func (c *Client) BlocklistQuery(ctx context.Context, query url.Values, opts ...CallOption) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, PathBlocklist, query, nil, 0, opts, nil)
}

// BlocklistRecords GET /v1/blocklist/records：查询参数原样传递，响应原样返回。
func (c *Client) BlocklistRecords(ctx context.Context, query url.Values, opts ...CallOption) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, PathBlocklistRecords, query, nil, 0, opts, nil)
}

// BlocklistDetail GET /v1/blocklist/detail?ip=：响应原样返回。
func (c *Client) BlocklistDetail(ctx context.Context, ip string, opts ...CallOption) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, PathBlocklistDetail, url.Values{"ip": {ip}}, nil, 0, opts, nil)
}

// BlocklistAction POST /v1/blocklist/<action>：action 取 BlocklistAction* 之一，请求体
// （BlocklistActionRequest 的 JSON，可带本包还不认识的字段）与响应都原样透传。
func (c *Client) BlocklistAction(ctx context.Context, action string, body json.RawMessage, opts ...CallOption) (json.RawMessage, error) {
	var path string
	switch action {
	case BlocklistActionBan:
		path = PathBlocklistBan
	case BlocklistActionUnban:
		path = PathBlocklistUnban
	case BlocklistActionAllow:
		path = PathBlocklistAllow
	case BlocklistActionDisallow:
		path = PathBlocklistDisallow
	default:
		return nil, fmt.Errorf("relayext: unknown blocklist action %q", action)
	}
	if body == nil {
		body = json.RawMessage{}
	}
	return c.do(ctx, http.MethodPost, path, nil, body, 0, opts, nil)
}

// Joins GET /v1/joins。
func (c *Client) Joins(ctx context.Context, opts ...CallOption) (JoinsState, error) {
	var out JoinsState
	_, err := c.do(ctx, http.MethodGet, PathJoins, nil, nil, 0, opts, &out)
	return out, err
}

// JoinsPause POST /v1/joins/pause，返回暂停后的状态。代次过旧时返回 *StaleGenError。
func (c *Client) JoinsPause(ctx context.Context, req JoinsPauseRequest, opts ...CallOption) (JoinsState, error) {
	return c.postJoins(ctx, PathJoinsPause, req, opts)
}

// JoinsResume POST /v1/joins/resume，返回恢复后的状态。gen 为 0 表示不带代次；代次过旧时
// 返回 *StaleGenError。
func (c *Client) JoinsResume(ctx context.Context, gen uint64, opts ...CallOption) (JoinsState, error) {
	return c.postJoins(ctx, PathJoinsResume, JoinsResumeRequest{Gen: gen}, opts)
}

func (c *Client) postJoins(ctx context.Context, path string, req any, opts []CallOption) (JoinsState, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return JoinsState{}, err
	}
	var out JoinsState
	_, err = c.do(ctx, http.MethodPost, path, nil, body, 0, opts, &out)
	return out, err
}

// Events GET /v1/events：读 after 之后的事件。logID 为空时不带（只有 after 为 0 时 relay
// 才接受）；limit ≤ 0 时用 relay 的默认值；wait > 0 时长轮询，向上取整到秒（relay 只接受
// 0–30 秒）。事件日志不是 logID 那个时返回 *LogResetError。
func (c *Client) Events(ctx context.Context, logID string, after uint64, limit int, wait time.Duration, opts ...CallOption) (EventsPage, error) {
	q := url.Values{"after": {strconv.FormatUint(after, 10)}}
	if logID != "" {
		q.Set("log_id", logID)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var waitSec int64
	if wait > 0 {
		waitSec = int64((wait + time.Second - 1) / time.Second)
		q.Set("wait", strconv.FormatInt(waitSec, 10))
	}
	var out EventsPage
	_, err := c.do(ctx, http.MethodGet, PathEvents, q, nil, time.Duration(waitSec)*time.Second, opts, &out)
	return out, err
}

// Ack POST /v1/events/ack：确认已持久处理到 seq（含），返回确认后的事件日志状态。事件日志
// 不是 logID 那个时返回 *LogResetError。
func (c *Client) Ack(ctx context.Context, logID string, seq uint64, opts ...CallOption) (EventLogInfo, error) {
	body, err := json.Marshal(AckRequest{LogID: logID, Seq: seq})
	if err != nil {
		return EventLogInfo{}, err
	}
	var out EventLogInfo
	_, err = c.do(ctx, http.MethodPost, PathEventsAck, nil, body, 0, opts, &out)
	return out, err
}

// ClientUpdate GET /v1/client-update：读取客户端版本下发策略、生效公告与同步状态。
func (c *Client) ClientUpdate(ctx context.Context, opts ...CallOption) (ClientUpdateStatus, error) {
	var out ClientUpdateStatus
	_, err := c.do(ctx, http.MethodGet, PathClientUpdate, nil, nil, 0, opts, &out)
	return out, err
}

// SetClientUpdate POST /v1/client-update：更新客户端版本下发策略并立即同步生效。
// 服务端可能需要遍历上游镜像源拉取 SHA256SUMS，因此放宽超时余量。
func (c *Client) SetClientUpdate(ctx context.Context, req ClientUpdateRequest, opts ...CallOption) (ClientUpdateStatus, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return ClientUpdateStatus{}, err
	}
	var out ClientUpdateStatus
	_, err = c.do(ctx, http.MethodPost, PathClientUpdate, nil, body, 35*time.Second, opts, &out)
	return out, err
}

// SyncClientUpdate POST /v1/client-update/sync：立即从上游拉取一次最新版本或锁定版本的校验和。
func (c *Client) SyncClientUpdate(ctx context.Context, req ClientUpdateSyncRequest, opts ...CallOption) (ClientUpdateStatus, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return ClientUpdateStatus{}, err
	}
	var out ClientUpdateStatus
	_, err = c.do(ctx, http.MethodPost, PathClientUpdateSync, nil, body, 35*time.Second, opts, &out)
	return out, err
}

// withTimeout 在 ctx 没有期限时加上默认期限（另加长轮询的 wait）。
func (c *Client) withTimeout(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout+wait)
}

// do 执行一次绑定 boot 的调用：确定 boot（钉住的、记下的，或先取 info）→ 发送。
// boot_mismatch 时钉住的调用直接返回 ErrBootChanged；没钉住的清掉记下的 boot、重新取 info
// 后重试一次，仍然对不上才返回 ErrBootChanged。
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte, wait time.Duration, opts []CallOption, out any) (json.RawMessage, error) {
	var co callOptions
	for _, opt := range opts {
		opt(&co)
	}
	ctx, cancel := c.withTimeout(ctx, wait)
	defer cancel()

	pinned := co.boot != ""
	boot := co.boot
	switch {
	case pinned:
		if !isLowerHex(boot, BootIDHexLen) {
			return nil, fmt.Errorf("%w: pinned boot", ErrAuthFormat)
		}
	default:
		if boot = c.Boot(); boot == "" {
			info, err := c.info(ctx)
			if err != nil {
				return nil, err
			}
			boot = info.BootID
		}
	}
	uri := path
	if len(query) > 0 {
		uri += "?" + query.Encode()
	}
	raw, err := c.send(ctx, method, uri, body, boot, out)
	if pinned || !errors.Is(err, ErrBootChanged) {
		return raw, err
	}
	c.clearBoot(boot)
	info, err := c.info(ctx)
	if err != nil {
		return nil, err
	}
	raw, err = c.send(ctx, method, uri, body, info.BootID, out)
	if errors.Is(err, ErrBootChanged) {
		c.clearBoot(info.BootID)
	}
	return raw, err
}

// send 签名并发送一个请求，校验响应签名，把错误响应映射成错误；成功时把响应解码进 out
// （非 nil 时），返回去掉首尾空白的响应体。
func (c *Client) send(ctx context.Context, method, uri string, body []byte, boot string, out any) (json.RawMessage, error) {
	if len(body) > maxRequestBodyBytes {
		return nil, fmt.Errorf("relayext: request body exceeds %d bytes", maxRequestBodyBytes)
	}
	key, err := c.readKey()
	if err != nil {
		return nil, err
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+uri, rd)
	if err != nil {
		return nil, fmt.Errorf("relayext: build request: %w", err)
	}
	auth, err := SignRequest(key, method, req.URL.RequestURI(), body, boot, c.clock())
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderAuthorization, auth.Header())
	if body != nil {
		req.Header.Set("Content-Type", contentTypeJSON)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("relayext: read response: %w", err)
	}
	if len(data) > maxResponseBodyBytes {
		return nil, fmt.Errorf("relayext: response exceeds %d bytes", maxResponseBodyBytes)
	}

	status := resp.StatusCode
	sig := resp.Header.Get(HeaderResponseSig)
	if sig == "" && unsignedRejection(status) {
		e := apiError(status, data)
		if status == http.StatusUnauthorized {
			e.Code = CodeUnauthorized // 不签名的 401 只能是签名没通过，不信其中的 code
		}
		return nil, e
	}
	if err := VerifyResponse(key, auth.Nonce, status, data, sig); err != nil {
		return nil, fmt.Errorf("relayext: relay identity check failed (%s %s): %w", method, req.URL.Path, ErrResponseSignature)
	}

	if status < 200 || status > 299 {
		return nil, responseError(status, data)
	}
	raw := bytes.TrimSpace(data)
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("relayext: decode %s response: %w", req.URL.Path, err)
		}
	} else if !json.Valid(raw) {
		return nil, fmt.Errorf("relayext: %s response is not valid JSON", req.URL.Path)
	}
	return json.RawMessage(raw), nil
}

// readKey 读密钥文件（每个请求一次）。
func (c *Client) readKey() (Key, error) {
	f, err := os.Open(c.keyFile)
	if err != nil {
		return Key{}, fmt.Errorf("relayext: read key file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes))
	if err != nil {
		return Key{}, fmt.Errorf("relayext: read key file: %w", err)
	}
	k, err := ParseKeyFile(data)
	if err != nil {
		return Key{}, fmt.Errorf("relayext: key file %s: %w", c.keyFile, err)
	}
	return k, nil
}

// unsignedRejection 是 relay 在签名校验通过之前的拒绝：按规定不签名。
func unsignedRejection(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge:
		return true
	}
	return false
}

// responseError 把签名校验通过的错误响应映射成错误。
func responseError(status int, data []byte) error {
	e := apiError(status, data)
	switch {
	case status == http.StatusUnauthorized && e.Code == CodeBootMismatch:
		return ErrBootChanged
	case status == http.StatusConflict && e.Code == CodeStaleGen:
		var r StaleGenResponse
		if err := json.Unmarshal(data, &r); err == nil {
			return &StaleGenError{MaxGen: r.MaxGen}
		}
	case status == http.StatusConflict && e.Code == CodeLogReset:
		var r LogResetResponse
		if err := json.Unmarshal(data, &r); err == nil {
			return &LogResetError{LogID: r.LogID, First: r.First, Head: r.Head}
		}
	}
	return e
}

// apiError 解析 {"error","code"}；响应体不是 JSON 时 Message 为截短的响应体文本。
func apiError(status int, data []byte) *APIError {
	e := &APIError{Status: status}
	var r ErrorResponse
	if err := json.Unmarshal(data, &r); err == nil {
		e.Code, e.Message = errorText(r.Code), errorText(r.Error)
	} else {
		e.Message = errorText(string(data))
	}
	return e
}

// errorText 截短错误文本、去掉控制字符，避免把整页响应或终端控制序列带进调用方的日志。
func errorText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorTextBytes {
		s = s[:maxErrorTextBytes]
	}
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
