package main

import (
	"io"
	"testing"

	"github.com/remote-assist/tool/pkg/relayext"
)

// listenSettings 是外部工具推导 relay 监听端口时用到的四项设置。
type listenSettings struct {
	listen string
	quic   string
	stun   string
	plain  bool
}

func relayextListenDefaults() listenSettings {
	return listenSettings{
		listen: relayext.DefaultListenAddr,
		quic:   relayext.DefaultQUICAddr,
		stun:   relayext.DefaultSTUNAddr,
		plain:  relayext.DefaultPlain,
	}
}

func optionsListenSettings(opts relayOptions) listenSettings {
	return listenSettings{listen: opts.listenAddr, quic: opts.quicAddr, stun: opts.stunAddr, plain: opts.plain}
}

// 不带任何参数时，命令行的监听默认值必须等于 relayext 导出的常量（唯一来源）。
func TestParseRelayOptionsListenDefaultsMatchRelayext(t *testing.T) {
	opts, err := parseRelayOptions(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := optionsListenSettings(opts), relayextListenDefaults(); got != want {
		t.Fatalf("command line listen defaults = %+v, want relayext constants %+v", got, want)
	}
}
