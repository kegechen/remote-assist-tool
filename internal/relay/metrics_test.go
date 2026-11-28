package relay

import (
	"testing"
	"time"
)

// 进程指标：按需现算，不起常驻 goroutine。字段要齐、uptime 跟着 Server 创建时刻走、
// 暂停状态要如实反映；RSS 的平台差异在按平台的 metrics_*_test.go 里验证。

// TestProcessStatusFields 一次快照里各字段都有值；uptime 从 Server 创建时刻起算，
// 可用注入的时钟推演；JoinsPaused 如实反映暂停状态。
func TestProcessStatusFields(t *testing.T) {
	srv := newPauseTestServer(t)
	now := time.Unix(1_700_000_100, 0)
	srv.startedAt = now.Add(-90 * time.Second)

	st := srv.ProcessStatus(now)
	if st.TsMs != now.UnixMilli() {
		t.Fatalf("ts_ms = %d，应为 %d", st.TsMs, now.UnixMilli())
	}
	if st.Goroutines <= 0 {
		t.Fatalf("goroutines = %d，应大于 0", st.Goroutines)
	}
	if st.GoHeap <= 0 {
		t.Fatalf("go_heap = %d，应大于 0", st.GoHeap)
	}
	if st.UptimeSec != 90 {
		t.Fatalf("uptime_s = %d，应为 90（Server 创建于 90 秒前）", st.UptimeSec)
	}
	if st.JoinsPaused {
		t.Fatal("未暂停时 joins_paused 应为 false")
	}

	// 会话与连接计数不为负（初始都为 0，这里只验证字段被填了）。
	if st.Conns < 0 || st.Sessions < 0 {
		t.Fatalf("conns/sessions 不应为负：%d/%d", st.Conns, st.Sessions)
	}

	// 暂停之后快照要跟上（顺带覆盖到期惰性判断在查询路径上的表现）。
	srv.joinPause.now = func() time.Time { return now }
	srv.PauseJoins("维护窗口", time.Minute, 0)
	if st := srv.ProcessStatus(now); !st.JoinsPaused {
		t.Fatal("暂停期间 joins_paused 应为 true")
	}
	// 注入的时钟闭包捕获 now 变量本身，推进时钟要重新赋值。
	now = now.Add(2 * time.Minute)
	if st := srv.ProcessStatus(now); st.JoinsPaused {
		t.Fatal("到期后 joins_paused 应为 false（惰性恢复）")
	}
}

// TestProcessStatusNoStartedAt startedAt 未设置（理论上不会发生，防御一下）时
// uptime 为 0，其余字段照常。
func TestProcessStatusNoStartedAt(t *testing.T) {
	srv := newPauseTestServer(t)
	srv.startedAt = time.Time{}
	st := srv.ProcessStatus(time.Unix(1_700_000_100, 0))
	if st.UptimeSec != 0 {
		t.Fatalf("无创建时刻时 uptime_s 应为 0，得到 %d", st.UptimeSec)
	}
	if st.Goroutines <= 0 || st.GoHeap <= 0 {
		t.Fatalf("其余字段仍应有值：%+v", st)
	}
}

// TestProcessStatusCountsSessions 会话数反映当前活跃会话。
func TestProcessStatusCountsSessions(t *testing.T) {
	srv := newPauseTestServer(t)
	share := &ClientConn{ID: "share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("STAT000001", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	if st := srv.ProcessStatus(time.Time{}); st.Sessions != 1 {
		t.Fatalf("sessions = %d，应为 1", st.Sessions)
	}
}
