package gui

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/remote-assist/tool/internal/client"
	"github.com/remote-assist/tool/internal/proto"
)

// defaultEmbeddedRelayServer 与 cmd/remote/main.go 的默认公网中继保持一致，
// 当未显式指定 --server / REMOTE_RELAY_SERVER 且节点列表不可用时作为兜底。
const defaultEmbeddedRelayServer = "23.95.78.14:8443"

func parseMergedEnvMap(extraEnv []string) map[string]string {
	merged := mergeChildEnv(os.Environ(), extraEnv)
	out := make(map[string]string, len(merged))
	for _, kv := range merged {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		out[strings.ToUpper(k)] = v
	}
	return out
}

func splitEmbeddedCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// buildEmbeddedBootstrap 按与 `remote-assist-cli help --mcp-stdio` 完全一致的参数与环境变量语义
// 装配进程内 HelpMCPBootstrap：支持自动节点列表、QUIC、P2P 直连、数据报与前端能力位透传。
func buildEmbeddedBootstrap(args, extraEnv []string, stderr io.Writer) (*client.HelpMCPBootstrap, error) {
	envMap := parseMergedEnvMap(extraEnv)
	envServer := strings.TrimSpace(envMap["REMOTE_RELAY_SERVER"])

	fs := flag.NewFlagSet("help", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "")
	insecure := fs.Bool("insecure", true, "")
	caFile := fs.String("ca", "", "")
	trustNewCert := fs.Bool("trust-new-cert", false, "")
	plain := fs.Bool("plain", false, "")
	transport := fs.String("transport", client.TransportAuto, "")
	p2pMode := fs.String("p2p", "auto", "")
	stunServer := fs.String("stun", "", "")
	bindIP := fs.String("bind-ip", "", "")
	minProto := fs.String("min-proto", "", "")
	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("parse embedded help args: %w", err)
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional args: %v", fs.Args())
	}

	serverSet := false
	insecureSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "server":
			serverSet = true
		case "insecure":
			insecureSet = true
		}
	})

	if !client.ValidTransport(*transport) {
		return nil, fmt.Errorf("invalid transport %q", *transport)
	}
	normMinProto, err := proto.NormalizeMinProto(*minProto)
	if err != nil {
		return nil, fmt.Errorf("invalid min-proto %q: %w", *minProto, err)
	}
	if *caFile != "" {
		if insecureSet && *insecure {
			return nil, fmt.Errorf("--ca conflicts with --insecure=true")
		}
		*insecure = false
	}

	explicit := serverSet || envServer != ""
	auto := !explicit && !*plain

	effectiveServer := strings.TrimSpace(*server)
	if !serverSet {
		effectiveServer = envServer
	}
	if effectiveServer == "" {
		effectiveServer = defaultEmbeddedRelayServer
	}
	effectiveServer = client.NormalizeServerAddr(effectiveServer)

	effectiveSTUN := strings.TrimSpace(*stunServer)
	if effectiveSTUN == "" && !auto {
		effectiveSTUN = client.RelaySTUNAddr(effectiveServer)
	}
	effectiveP2P := *p2pMode
	if !auto && effectiveP2P == "auto" && client.IsLANServer(effectiveServer) {
		if stderr != nil {
			fmt.Fprintf(stderr, "P2P: server %s 为私网/loopback，relay 已 LAN 直连，跳过 P2P（auto→disabled）\n", effectiveServer)
		}
		effectiveP2P = "disabled"
	}

	cfg := &client.Config{
		ServerAddr:           effectiveServer,
		InsecureSkip:         *insecure,
		CAFile:               *caFile,
		UseTLS:               !*plain,
		P2PMode:              effectiveP2P,
		STUNServer:           effectiveSTUN,
		BindIP:               *bindIP,
		TrustNewCert:         *trustNewCert,
		MinProto:             normMinProto,
		Transport:            *transport,
		FrontendCapabilities: splitEmbeddedCSV(envMap[strings.ToUpper(frontendCapsEnv)]),
	}
	boot := client.NewHelpMCPBootstrap(cfg)
	if stderr != nil {
		boot.SetStderr(stderr)
	}
	switch {
	case auto:
		boot.UseNodeList("")
	case !*plain:
		boot.LearnNodeList("")
	}
	return boot, nil
}

// newEmbeddedMCPClient 在当前 WebUI 进程内直接启动 Go HelpMCPBootstrap（通过内存 io.Pipe 对接
// 标准 MCPClient），用于用户仅下载了 remote-assist-webui 而本地未放置 remote-assist-cli 时的
// 满血原生回退（保留 P2P、QUIC、数据报与节点目录全部能力）。
func newEmbeddedMCPClient(args, extraEnv []string, onStderr func(line string)) (*MCPClient, error) {
	var stderrW io.Writer = os.Stderr
	if onStderr != nil {
		stderrW = newLineCallbackWriter(os.Stderr, onStderr)
	}
	boot, err := buildEmbeddedBootstrap(args, extraEnv, stderrW)
	if err != nil {
		return nil, err
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	serveCtx, serveCancel := context.WithCancel(context.Background())
	inprocDone := make(chan struct{})

	c := &MCPClient{
		stdin:        inW,
		outCloser:    outR,
		nextID:       1,
		pending:      make(map[int64]chan rpcResponse),
		streamQs:     make(map[int64]chan chunkMsg),
		done:         make(chan struct{}),
		inprocCancel: serveCancel,
		inprocClose:  boot.Close,
		inprocDone:   inprocDone,
	}
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	c.out = sc

	go func() {
		defer close(inprocDone)
		defer outW.Close()
		defer inR.Close()
		_ = boot.Serve(serveCtx, inR, outW)
	}()
	go c.readLoop()
	return c, nil
}
