package extapi

import (
	"sort"

	"github.com/remote-assist/tool/pkg/relayext"
)

// dropInterval 是一段没有保留事件的序号区间：内存溢出丢最旧、删最旧段、崩溃区间
// （内存里没来得及落盘的事件，类别与条数未知）或坏行。
type dropInterval struct {
	From     uint64              `json:"from"`
	To       uint64              `json:"to"`
	Counts   relayext.DropCounts `json:"counts"`
	FromTsMs int64               `json:"from_ts_ms"`
	ToTsMs   int64               `json:"to_ts_ms"`
	Partial  bool                `json:"partial"` // 条数未知（崩溃区间、坏行、合并过的旧区间）
}

// add 合并一段区间进丢弃区间表：与相邻或重叠的区间合并成精确区间（条数相加、partial
// 取或、时刻取并集），保持按 From 升序、互不重叠，并收敛到保留上限（更早的合并成一段
// partial 区间）。调用方持有 l.mu。
func (l *EventLog) addDrop(in dropInterval) {
	for {
		merged := false
		for i := range l.drops {
			d := l.drops[i]
			if d.To+1 < in.From || in.To+1 < d.From {
				continue // 不相接也不重叠
			}
			if in.From < d.From {
				d.From = in.From
			}
			if in.To > d.To {
				d.To = in.To
			}
			d.Counts.Session += in.Counts.Session
			d.Counts.Conn += in.Counts.Conn
			d.Counts.Traffic += in.Counts.Traffic
			if in.FromTsMs != 0 && (d.FromTsMs == 0 || in.FromTsMs < d.FromTsMs) {
				d.FromTsMs = in.FromTsMs
			}
			if in.ToTsMs > d.ToTsMs {
				d.ToTsMs = in.ToTsMs
			}
			d.Partial = d.Partial || in.Partial
			l.drops = append(l.drops[:i], l.drops[i+1:]...)
			in = d
			merged = true
			break
		}
		if !merged {
			break
		}
	}
	l.drops = append(l.drops, in)
	sort.Slice(l.drops, func(i, j int) bool { return l.drops[i].From < l.drops[j].From })
	l.drops = mergeDrops(l.drops, l.cfg.KeepDropIntervals)
}

// mergeDrops 把区间表收敛到 keep 条以内：更早的合并成一段 partial 区间（合并了未知
// 条数的区间后整体条数不再可信，标 partial）。区间表按 From 升序、互不重叠。
func mergeDrops(drops []dropInterval, keep int) []dropInterval {
	if len(drops) <= keep {
		return drops
	}
	m := dropInterval{From: drops[0].From, To: drops[0].To, FromTsMs: drops[0].FromTsMs, ToTsMs: drops[0].ToTsMs, Partial: drops[0].Partial}
	for _, d := range drops[:len(drops)-keep+1] {
		if d.From < m.From {
			m.From = d.From
		}
		if d.To > m.To {
			m.To = d.To
		}
		m.Counts.Session += d.Counts.Session
		m.Counts.Conn += d.Counts.Conn
		m.Counts.Traffic += d.Counts.Traffic
		if d.FromTsMs != 0 && (m.FromTsMs == 0 || d.FromTsMs < m.FromTsMs) {
			m.FromTsMs = d.FromTsMs
		}
		if d.ToTsMs > m.ToTsMs {
			m.ToTsMs = d.ToTsMs
		}
		m.Partial = m.Partial || d.Partial
	}
	out := make([]dropInterval, 0, keep)
	out = append(out, m)
	return append(out, drops[len(drops)-keep+1:]...)
}

// gapFor 计算前导缺口 [from, to] 的上报视图：counts 按完全落在缺口内的丢弃区间求和；
// 有条数未知的区间（partial）或只与缺口部分重叠的区间时 Partial 为真（部分重叠按整段
// 计会多算、按比例拆又不准，不计条数）。调用方持有 l.mu。
func (l *EventLog) gapFor(from, to uint64) relayext.Gap {
	gap := relayext.Gap{From: from, To: to}
	if to < from {
		return gap
	}
	for _, d := range l.drops {
		if d.To < from || d.From > to {
			continue // 与缺口不相交
		}
		if d.From >= from && d.To <= to {
			gap.Counts.Session += d.Counts.Session
			gap.Counts.Conn += d.Counts.Conn
			gap.Counts.Traffic += d.Counts.Traffic
			gap.Partial = gap.Partial || d.Partial
			if d.FromTsMs != 0 && (gap.FromTsMs == 0 || d.FromTsMs < gap.FromTsMs) {
				gap.FromTsMs = d.FromTsMs
			}
			if d.ToTsMs > gap.ToTsMs {
				gap.ToTsMs = d.ToTsMs
			}
			continue
		}
		gap.Partial = true // 部分重叠
	}
	return gap
}
