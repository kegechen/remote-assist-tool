package androidshare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/client"
	"github.com/remote-assist/tool/internal/directory"
)

type relayCandidate struct {
	Label string
	Addr  string
}

// 内置直连兜底节点（仅在无法拉取官方签名目录且本地无缓存时使用）。
var builtinDirectNodes = []relayCandidate{
	{Label: "C·aliyun-sg", Addr: "8.222.226.20:8443"},
	{Label: "B·windows-cn", Addr: "113.44.139.100:8443"},
	{Label: "A·linux-overseas", Addr: "23.95.78.14:8443"},
	{Label: "W·wh-public", Addr: "8.162.4.2:8443"},
}

func extractActiveCandidates(verified *directory.Verified) []relayCandidate {
	if verified == nil {
		return nil
	}
	out := make([]relayCandidate, 0, len(verified.Nodes))
	seen := map[string]bool{}
	for _, n := range verified.Nodes {
		if n.Status != directory.StatusActive {
			continue
		}
		addrs := make([]string, 0, len(n.QUIC)+len(n.TCP))
		addrs = append(addrs, n.QUIC...)
		addrs = append(addrs, n.TCP...)
		label := n.Name
		if n.Prefix != "" {
			label = n.Prefix + "·" + n.Name
		}
		for _, addr := range addrs {
			addr = strings.TrimSpace(addr)
			if addr == "" || seen[addr] {
				continue
			}
			seen[addr] = true
			out = append(out, relayCandidate{Label: label, Addr: addr})
			break
		}
	}
	return out
}

func refreshDirectoryCache(ctx context.Context, cachePath string) *directory.Verified {
	fetchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := directory.Fetch(fetchCtx, directory.NewHTTPClient(3*time.Second), directory.DefaultURL)
	if err != nil || len(raw) == 0 {
		return nil
	}
	v, verr := directory.Verify(raw, directory.BuiltinRoots(), directory.State{}, time.Now())
	if verr != nil || v == nil {
		return nil
	}
	if cachePath != "" {
		_ = os.WriteFile(cachePath, raw, 0o600)
	}
	return v
}

// loadDirectoryCandidates 优先使用本地已验签缓存（并后台异步刷新，避免每次重连阻塞等待网络超时）；
// 仅在无有效本地缓存时同步拉取目录，最后回退内置直连节点。
func loadDirectoryCandidates(ctx context.Context, dataDir string) []relayCandidate {
	cachePath := ""
	if dataDir != "" {
		cachePath = filepath.Join(dataDir, "directory_cache.json")
	}

	if cachePath != "" {
		if cached, rerr := os.ReadFile(cachePath); rerr == nil && len(cached) > 0 {
			if v, verr := directory.Verify(cached, directory.BuiltinRoots(), directory.State{}, time.Now()); verr == nil && v != nil {
				if cands := extractActiveCandidates(v); len(cands) > 0 {
					go refreshDirectoryCache(context.Background(), cachePath)
					return cands
				}
			}
		}
	}

	if v := refreshDirectoryCache(ctx, cachePath); v != nil {
		if cands := extractActiveCandidates(v); len(cands) > 0 {
			return cands
		}
	}

	out := make([]relayCandidate, len(builtinDirectNodes))
	copy(out, builtinDirectNodes)
	return out
}

func dialSingleRelay(ctx context.Context, cfg Config, addr, label string) (*clientRelayConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	useTLS := true
	if cfg.UseTLS != nil {
		useTLS = *cfg.UseTLS
	}
	insecure := true
	if cfg.InsecureSkip != nil {
		insecure = *cfg.InsecureSkip
	}
	transport := strings.TrimSpace(cfg.Transport)
	if transport == "" || !client.ValidTransport(transport) {
		transport = client.TransportAuto
	}
	normAddr := client.NormalizeServerAddr(strings.TrimSpace(addr))
	c := client.NewClient(&client.Config{
		ServerAddr:   normAddr,
		UseTLS:       useTLS,
		InsecureSkip: insecure,
		P2PMode:      "disabled",
		MinProto:     cfg.MinProto,
		Transport:    transport,
	})
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-stopWatch:
		}
	}()
	err := c.Connect()
	close(stopWatch)
	if err != nil {
		c.Close()
		return nil, err
	}
	if ctx.Err() != nil {
		c.Close()
		return nil, ctx.Err()
	}
	tName := "tcp"
	if c.SupportsDatagram() {
		tName = "quic"
	}
	if label == "" {
		label = normAddr
	}
	return &clientRelayConn{c: c, transport: tName, addr: normAddr, label: label}, nil
}

// isLegacyWSRelayHost 识别此前误配为默认值的 WebSocket 反代域名（仅接受 HTTP Upgrade，不接受裸 TCP/QUIC）。
func isLegacyWSRelayHost(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "wss://")
	s = strings.TrimPrefix(s, "ws://")
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		s = s[:idx]
	}
	return strings.HasPrefix(s, "ws-") && strings.HasSuffix(s, ".ifly.qzz.io")
}

// raceDialCandidates 并行竞速拨号全部候选节点：
// 收到首个成功连接后立即 cancel 并返回，绝不等待慢/不可达节点超时；落败连接由各自协程立即关闭。
func raceDialCandidates(ctx context.Context, cfg Config, cands []relayCandidate) (RelayConn, error) {
	if len(cands) == 0 {
		return nil, errors.New("没有可用的中继节点")
	}
	raceCtx, cancel := context.WithCancel(ctx)

	var (
		mu      sync.Mutex
		claimed bool
		winner  *clientRelayConn
		lastErr error
		left    = len(cands)
		doneCh  = make(chan struct{})
	)

	for _, cand := range cands {
		go func(c relayCandidate) {
			conn, err := dialSingleRelay(raceCtx, cfg, c.Addr, c.Label)
			mu.Lock()
			if err == nil && conn != nil {
				if !claimed {
					claimed = true
					winner = conn
					close(doneCh)
					mu.Unlock()
					cancel()
					return
				}
				mu.Unlock()
				conn.Close()
				return
			}
			if err != nil {
				lastErr = fmt.Errorf("%s(%s): %w", c.Label, c.Addr, err)
			}
			left--
			if left == 0 && !claimed {
				claimed = true
				close(doneCh)
			}
			mu.Unlock()
		}(cand)
	}

	select {
	case <-doneCh:
		cancel()
		mu.Lock()
		w, err := winner, lastErr
		mu.Unlock()
		if w != nil {
			return w, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New("所有候选节点均无法连接")
	case <-ctx.Done():
		cancel()
		mu.Lock()
		if !claimed {
			claimed = true
			close(doneCh)
		}
		w := winner
		winner = nil
		mu.Unlock()
		if w != nil {
			w.Close()
		}
		return nil, ctx.Err()
	}
}
