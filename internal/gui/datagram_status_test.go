package gui

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// /api/status 的 datagram 字段必须来自 connect 返回的协商元数据；前端依赖它决定
// 自动帧率上限（数据报 60 / 可靠流 30）和状态面板通道显示。
func TestStatusReportsDatagramCapability(t *testing.T) {
	s := &Server{}
	raw := json.RawMessage(`{"content":[{"type":"text","text":"{\"connected\":true,\"proto_version\":\"3\",\"datagram\":true}"}]}`)
	s.mu.Lock()
	s.connected = true // handleConnect 在 recordConnectMetadata 前先置 connected
	s.recordConnectMetadata(raw, "ABCD-EFGH-IJKL", "relay:8443", false, "")
	s.mu.Unlock()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/status?probe=0", nil)
	s.handleStatus(rr, req)
	var got struct {
		OK           bool   `json:"ok"`
		ProtoVersion string `json:"proto_version"`
		Datagram     bool   `json:"datagram"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析 status 失败: %v (%s)", err, rr.Body.String())
	}
	if !got.OK || got.ProtoVersion != "3" || !got.Datagram {
		t.Fatalf("status 应报告 datagram=true: %+v body=%s", got, rr.Body.String())
	}

	// 旧版/未协商数据报的 connect 元数据必须得到 false。
	s2 := &Server{}
	old := json.RawMessage(`{"connected":true,"proto_version":"3"}`)
	s2.mu.Lock()
	s2.connected = true
	s2.recordConnectMetadata(old, "A", "", false, "")
	s2.mu.Unlock()
	rr2 := httptest.NewRecorder()
	s2.handleStatus(rr2, httptest.NewRequest("GET", "/api/status?probe=0", nil))
	var got2 struct {
		Datagram bool `json:"datagram"`
	}
	_ = json.Unmarshal(rr2.Body.Bytes(), &got2)
	if got2.Datagram {
		t.Fatal("未携带 datagram 的元数据应报告 false")
	}
}
