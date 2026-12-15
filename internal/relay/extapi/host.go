package extapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/version"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的宿主（方案 §4.6.3、§4.6.6）：把事件日志、密钥文件、鉴权与 HTTP 服务装配成
// relay.ExtHost。cmd/relay 在扩展接口开启时 NewHost 并 relay.Server.SetExtHost；relay 在
// 全部监听建立之后调 Open，关停收尾时调 Shutdown。
//
//	Open：开事件日志（relay_started 由它写入）→ 没有密钥文件就生成 → 起 HTTP（端口被占
//	      时后台重试）。只有事件日志打不开（配置缺陷、启动被取消）才算失败：此时什么都
//	      不留下，relay 照常服务、扩展接口保持关闭。密钥文件生成失败、端口被占都不致命。
//	Shutdown：事件日志关停（封口、追加最终事件与 relay_stopping、唤醒长轮询、最近有读取
//	      时等确认、写入者收尾）→ 关 HTTP。HTTP 一直服务到最后，消费方能读到尾部。

// ErrListenNotLoopback 表示扩展接口的监听地址不是 loopback IP 字面量：扩展接口不启用，
// relay 照常服务（方案 §4.1）。
var ErrListenNotLoopback = errors.New("ext api listen address must be a loopback IP literal")

// CheckListen 校验扩展接口的监听地址：loopback IP 字面量（127.0.0.1、[::1] 等）+ 端口
// 1–65535。主机不是 loopback 字面量（含主机名、空主机、通配地址）返回包装了
// ErrListenNotLoopback 的错误；格式或端口不对返回其他错误（配置错误）。
func CheckListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid ext api listen address %q: %w", addr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid ext api listen address %q: port must be between 1 and 65535", addr)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%w: %q", ErrListenNotLoopback, addr)
	}
	return nil
}

// HostConfig 是扩展接口宿主的配置。时长与阈值取零值时用默认值（测试注入短值）。
type HostConfig struct {
	// Listen 是监听地址，必须通过 CheckListen。
	Listen string
	// KeyFile 是共享密钥文件的路径；不存在时 Open 生成一个。
	KeyFile string
	// Events 是事件日志的配置。其中 Version / BootID / StartedAtMs / Clock 同时用于
	// /v1/info 与鉴权：Version 为空取 version.Info()，BootID 为空由 NewHost 随机生成，
	// StartedAtMs 为 0 取 NewHost 的时刻，Clock 为 nil 用 time.Now。
	Events Config
	// ListenInfo / NodeMode 原样出现在 /v1/info（只报配置值，仅供显示）。
	ListenInfo relayext.ListenInfo
	NodeMode   bool

	KeyReload         time.Duration // 密钥文件重读间隔；≤0 = DefaultKeyReload
	MaxClockSkew      time.Duration // 签名时间窗；≤0 = relayext.DefaultMaxClockSkew
	NonceRetention    time.Duration // nonce 保留时长；≤0 = relayext.DefaultNonceRetention
	NonceCapacity     int           // nonce 保留条数；≤0 = DefaultNonceCapacity
	BodyReadTimeout   time.Duration // 读请求体期限；≤0 = DefaultBodyReadTimeout
	MaxBodyBytes      int64         // 请求体上限；≤0 = DefaultMaxBodyBytes
	ReadHeaderTimeout time.Duration // ≤0 = DefaultReadHeaderTimeout
	WriteTimeout      time.Duration // ≤0 = DefaultWriteTimeout
	IdleTimeout       time.Duration // ≤0 = DefaultIdleTimeout
	MaxConns          int           // 并发连接上限；≤0 = DefaultMaxConns
	ListenRetry       time.Duration // 端口重试起始间隔；≤0 = DefaultListenRetry
	ListenRetryMax    time.Duration // 端口重试间隔上限；≤0 = DefaultListenRetryMax
}

// Host 是扩展接口的宿主，实现 relay.ExtHost。
type Host struct {
	srv *relay.Server
	cfg HostConfig

	mu     sync.Mutex
	log    *EventLog   // Open 成功后非 nil
	http   *httpServer // Open 成功后非 nil
	opened bool        // Open 已调用过（不论成败）
	shut   bool        // Shutdown 已调用过
}

var _ relay.ExtHost = (*Host)(nil)

// NewHost 构造宿主，不碰任何文件、不监听。srv 提供快照、黑名单、证书状态与暂停 join；
// 黑名单是否开启按 srv.Blocklist() 在构造时决定。
func NewHost(srv *relay.Server, cfg HostConfig) (*Host, error) {
	if srv == nil {
		return nil, errors.New("extapi: relay server is required")
	}
	if err := CheckListen(cfg.Listen); err != nil {
		return nil, err
	}
	if cfg.KeyFile == "" {
		return nil, errors.New("extapi: key file path is required")
	}
	if cfg.Events.Clock == nil {
		cfg.Events.Clock = time.Now
	}
	if cfg.Events.Version == "" {
		cfg.Events.Version = version.Info()
	}
	if cfg.Events.BootID == "" {
		id, err := relayext.NewBootID()
		if err != nil {
			return nil, fmt.Errorf("extapi: generate boot id: %w", err)
		}
		cfg.Events.BootID = id
	}
	if cfg.Events.StartedAtMs == 0 {
		cfg.Events.StartedAtMs = cfg.Events.Clock().UnixMilli()
	}
	return &Host{srv: srv, cfg: cfg}, nil
}

// BootID 返回本进程的启动标识（/v1/info 的 boot_id、签名里的 boot）。
func (h *Host) BootID() string { return h.cfg.Events.BootID }

// Addr 返回 HTTP 服务已监听的地址；Open 之前、Open 失败或端口重试中为 nil。
func (h *Host) Addr() net.Addr {
	h.mu.Lock()
	hs := h.http
	h.mu.Unlock()
	if hs == nil {
		return nil
	}
	return hs.Addr()
}

// Sink 返回事件接收端；Open 成功之前为 nil。
func (h *Host) Sink() relay.EventSink {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.log == nil {
		return nil
	}
	return h.log.Sink()
}

// Open 打开扩展接口：事件日志（含 relay_started）→ 密钥文件 → HTTP 服务。ctx 是 relay
// 的服务 ctx：它结束（关停第 1 步）时端口重试随之停止，已经起来的 HTTP 服务不受影响。
// 只能调用一次。
func (h *Host) Open(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.opened {
		return errors.New("extapi: host already opened")
	}
	h.opened = true

	l, err := Open(ctx, h.cfg.Events)
	if err != nil {
		return err
	}
	if generated, err := ensureKeyFile(h.cfg.KeyFile); err != nil {
		// 不致命：HTTP 照常起，所有请求 401；修好密钥文件后热换生效。
		log.Printf("ext api: key file %s could not be created: %v", h.cfg.KeyFile, err)
	} else if generated {
		log.Printf("ext api: generated key file %s", h.cfg.KeyFile)
	}

	c := h.cfg
	opt := apiOptions{
		Backend:      h.srv,
		Events:       l,
		Version:      c.Events.Version,
		BootID:       c.Events.BootID,
		StartedAtMs:  c.Events.StartedAtMs,
		Listen:       c.ListenInfo,
		NodeMode:     c.NodeMode,
		Clock:        c.Events.Clock,
		Joins:        h.srv,
		ClientUpdate: h.srv,
	}
	if h.srv.Blocklist() != nil {
		opt.Blocklist = h.srv
	}
	auth := newAuthenticator(authOptions{
		Keys:            newKeyStore(c.KeyFile, c.Events.Clock, c.KeyReload),
		BootID:          c.Events.BootID,
		Clock:           c.Events.Clock,
		MaxClockSkew:    c.MaxClockSkew,
		NonceRetention:  c.NonceRetention,
		NonceCapacity:   c.NonceCapacity,
		BodyReadTimeout: c.BodyReadTimeout,
		MaxBodyBytes:    c.MaxBodyBytes,
	})
	hs := newHTTPServer(httpOptions{
		Addr:              c.Listen,
		Handler:           auth.wrap(rejectOverflow(newAPI(opt))),
		ReadHeaderTimeout: c.ReadHeaderTimeout,
		WriteTimeout:      c.WriteTimeout,
		IdleTimeout:       c.IdleTimeout,
		MaxConns:          c.MaxConns,
		RetryInitial:      c.ListenRetry,
		RetryMax:          c.ListenRetryMax,
	})
	hs.start(ctx)
	h.log, h.http = l, hs
	return nil
}

// Shutdown 执行关停第 3–6 步：事件日志关停（见 EventLog.Shutdown），再关 HTTP 服务。ctx
// 是关停的总 deadline；事件日志收尾超时也照样关 HTTP（到期则强制关闭连接）。Open 没有
// 成功时、以及重复调用时是无操作。
//
// 不另外调 EventLog.Close：Shutdown 已让写入者收尾并释放进程锁；超时返回时写入者仍在
// 落盘，Close 会等它做完，把关停拖过 deadline。
func (h *Host) Shutdown(ctx context.Context, final relay.FinalBatch) error {
	h.mu.Lock()
	if h.shut || h.log == nil {
		h.mu.Unlock()
		return nil
	}
	h.shut = true
	l, hs := h.log, h.http
	h.mu.Unlock()

	logErr := l.Shutdown(ctx, final)
	httpErr := hs.close(ctx)
	if httpErr != nil {
		httpErr = fmt.Errorf("extapi: close http server: %w", httpErr)
	}
	return errors.Join(logErr, httpErr)
}
