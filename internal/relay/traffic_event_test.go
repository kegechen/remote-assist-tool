package relay

import (
	"testing"
	"time"
)

// 分钟流量样本：trafficReporter 汇总各会话相对上次的增量作为这一分钟的全局流量，并列出
// 有变化的会话；两次采样之间结束的会话由 SessionManager 留下最终值，增量不丢。关停收尾
// 把最后不足一分钟的样本并进 FinalBatch 直写，不占常规投递。

// addTestTraffic 在会话计数器上记一笔上行（share 发出）。
func addTestTraffic(session *TunnelSession, n int) {
	session.traffic.addTCP(true, n)
}

// testSampleNow 返回一个落在整分钟内 90 秒处的采样时刻（分钟边界 + 90s）。
func testSampleNow() time.Time {
	return time.Unix(1_800_000_060+90, 0)
}

// TestTrafficReporterMinuteDelta 同一会话两次采样只带增量；没有变化就不出样本。
func TestTrafficReporterMinuteDelta(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	srv.sessions.EnableTrafficCounters()
	rep := newTrafficReporter()

	share := &ClientConn{ID: "share-t-1", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("TRAFCODE1", share, time.Minute, "", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	addTestTraffic(session, 100)
	addTestTraffic(session, 30)

	now := testSampleNow()
	sample := rep.collect(srv, now)
	if sample.Minute != (now.Unix()-1)/60*60 {
		t.Errorf("样本分钟起点应为 floor((now-1)/60)*60，实际 %d", sample.Minute)
	}
	if sample.Total.TCPUp != 130 {
		t.Errorf("全局增量应为 130，实际 %d", sample.Total.TCPUp)
	}
	if len(sample.Sessions) != 1 || sample.Sessions[0].SessionID != session.ID || sample.Sessions[0].Bytes.TCPUp != 130 {
		t.Fatalf("样本应携带该会话的累计值: %+v", sample.Sessions)
	}

	// 没有变化：不出样本。
	if again := rep.collect(srv, now.Add(time.Minute)); !trafficSampleEmpty(&again) {
		t.Errorf("无变化时样本应为空: %+v", again)
	}

	// 再来一笔增量：只带新增部分。
	addTestTraffic(session, 50)
	sample = rep.collect(srv, now.Add(time.Minute))
	if sample.Total.TCPUp != 50 {
		t.Errorf("第二次采样应只带增量 50，实际 %d", sample.Total.TCPUp)
	}
}

// TestTrafficRetiredSessionFinalBytes 采样间隔内结束的会话：最终值并入下一次采样，不丢增量。
func TestTrafficRetiredSessionFinalBytes(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	srv.sessions.EnableTrafficCounters()
	srv.sessions.trackRetired = true
	rep := newTrafficReporter()

	share := &ClientConn{ID: "share-t-2", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("TRAFGONE1", share, time.Minute, "", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	addTestTraffic(session, 200)

	// 采样前会话结束：最终值留给下一次采样。
	srv.sessions.CloseSession(session.ID)
	sample := rep.collect(srv, testSampleNow())
	if sample.Total.TCPUp != 200 || len(sample.Sessions) != 1 || sample.Sessions[0].SessionID != session.ID {
		t.Fatalf("结束会话的最终值应并入采样: %+v", sample)
	}
	if again := rep.collect(srv, testSampleNow().Add(time.Minute)); !trafficSampleEmpty(&again) {
		t.Errorf("最终值只应出现一次: %+v", again)
	}
}

// TestFlushTrafficDeliversWhenSink 开了投递口时 flushTraffic 每次有变化投一条；没变化不投。
func TestFlushTrafficDeliversWhenSink(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	srv.sessions.EnableTrafficCounters()
	sink := &recordingSink{}
	srv.eventSink = sink
	srv.trafficReporter = newTrafficReporter()

	share := &ClientConn{ID: "share-t-3", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("TRAFFLSH1", share, time.Minute, "", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	addTestTraffic(session, 64)

	now := testSampleNow()
	srv.flushTraffic(now)
	_, _, traffic, _ := sink.snapshot()
	if len(traffic) != 1 || traffic[0].Total.TCPUp != 64 {
		t.Fatalf("flushTraffic 应投递一条带 64 字节的样本: %+v", traffic)
	}

	// 没有变化：不再投递。
	srv.flushTraffic(now.Add(time.Minute))
	_, _, traffic, _ = sink.snapshot()
	if len(traffic) != 1 {
		t.Fatalf("无变化不应投递，实际 %d 条", len(traffic))
	}
}

// TestFlushTrafficWithoutSinkOrReporter 未装配投递口或采样器时：不投递、不 panic，
// 最终样本为 nil（默认关停路径只多一次 nil 判断）。
func TestFlushTrafficWithoutSinkOrReporter(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	srv.sessions.EnableTrafficCounters()

	share := &ClientConn{ID: "share-t-4", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("TRAFNIL01", share, time.Minute, "", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	addTestTraffic(session, 10)

	srv.flushTraffic(testSampleNow()) // sink 与 reporter 都为 nil
	if _, _, traffic, _ := (&recordingSink{}).snapshot(); len(traffic) != 0 {
		t.Fatalf("不应有投递: %+v", traffic)
	}
	if final := srv.collectFinalTraffic(testSampleNow()); final != nil {
		t.Errorf("未装配采样器时最终样本应为 nil，实际 %+v", final)
	}
}

// TestCollectFinalTrafficPartialMinute 关停收尾：自上次采样以来的增量作为最后（不足
// 一分钟的）样本返回一次；之后没有新字节就返回 nil。
func TestCollectFinalTrafficPartialMinute(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	srv.sessions.EnableTrafficCounters()
	srv.eventSink = &recordingSink{}
	srv.trafficReporter = newTrafficReporter()

	share := &ClientConn{ID: "share-t-5", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("TRAFFNL01", share, time.Minute, "", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	addTestTraffic(session, 77)

	now := testSampleNow()
	final := srv.collectFinalTraffic(now)
	if final == nil || final.Total.TCPUp != 77 || len(final.Sessions) != 1 {
		t.Fatalf("最终样本应带 77 字节: %+v", final)
	}
	if again := srv.collectFinalTraffic(now.Add(time.Second)); again != nil {
		t.Errorf("没有新字节不应再有最终样本: %+v", again)
	}
}
