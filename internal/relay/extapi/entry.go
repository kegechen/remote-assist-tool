package extapi

import (
	"encoding/json"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 事件类别：溢出丢弃与删段记账按类计数。系统事件（dropped、relay_started、
// relay_stopping）本身就是记账事件，没有类别，溢出丢弃时不计（否则会递归记账）。
type eventClass uint8

const (
	classNone eventClass = iota
	classSession
	classConn
	classTraffic
)

// classOfType 把事件类型映射到类别。
func classOfType(typ string) eventClass {
	switch typ {
	case relayext.EventSession:
		return classSession
	case relayext.EventConn:
		return classConn
	case relayext.EventTraffic:
		return classTraffic
	default:
		return classNone
	}
}

// add 把一个类别计进计数器。
func (c eventClass) add(counts *relayext.DropCounts) {
	switch c {
	case classSession:
		counts.Session++
	case classConn:
		counts.Conn++
	case classTraffic:
		counts.Traffic++
	}
}

// entry 是内存队列里的一条已编号事件。
type entry struct {
	seq  uint64
	ts   int64      // 信封 ts_ms
	cls  eventClass // 溢出丢弃记账用
	line []byte     // 完整 JSONL 行，含结尾换行
}

// buildLine 编码一条事件的 JSONL 行：信封 seq 在最前（读者按前缀取序号），行尾换行。
func buildLine(seq uint64, tsMs int64, boot, typ string, data any) ([]byte, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(relayext.Event{
		Seq:  seq,
		TsMs: tsMs,
		Boot: boot,
		Type: typ,
		Data: raw,
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// parseLine 解析一行信封；坏行返回错误。
func parseLine(line []byte) (relayext.Event, error) {
	var ev relayext.Event
	if err := json.Unmarshal(line, &ev); err != nil {
		return relayext.Event{}, err
	}
	return ev, nil
}
