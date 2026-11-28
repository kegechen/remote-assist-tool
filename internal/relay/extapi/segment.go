package extapi

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/remote-assist/tool/pkg/relayext"
)

// errSegGone 段已被标记删除，读者不能再打开。
var errSegGone = errors.New("extapi: segment is being deleted")

// errDegraded 落盘处于降级状态（尚未到重试点），本次写入按内存处理。
var errDegraded = errors.New("extapi: spill degraded")

// segName 段文件名：seg-<首序号 20 位>.jsonl。
func segName(first uint64) string {
	return fmt.Sprintf("seg-%020d.jsonl", first)
}

// segRun 是一个段在读者视图里的描述与引用计数。删除推迟到最后一个读者释放为止
// （Windows 上不依赖 FILE_SHARE_DELETE）。counts / fromTsMs / toTsMs 由写入者在写入
// 时维护，删段记账用，不再扫文件，只有写入者访问。last / size 读者也要读（锁外），
// 写入者在 mu 下更新，读者经 published / acquire 在 mu 下读；写入者自己可以直接读。
type segRun struct {
	first uint64 // 段内首序号（文件名的一部分），创建后不变
	last  uint64 // 已完整写入并发布的最后序号
	path  string
	size  int64 // 已提交的字节数（最后一条完整记录的结束偏移）

	counts   relayext.DropCounts
	fromTsMs int64
	toTsMs   int64

	mu         sync.Mutex
	refs       int
	pendingDel bool
	removed    bool
}

// published 返回已发布的最后序号与提交偏移（读者在锁外调用）。
func (r *segRun) published() (uint64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last, r.size
}

// acquire 打开段文件供读者读取，返回文件句柄与可读字节数（已提交偏移；活动段尾部的
// 半行不会被读到）。段已标记删除时失败。
func (r *segRun) acquire() (*os.File, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pendingDel {
		return nil, 0, errSegGone
	}
	f, err := os.Open(r.path)
	if err != nil {
		return nil, 0, err
	}
	r.refs++
	return f, r.size, nil
}

// release 读者用完释放；是最后一个读者且已标记删除时删掉文件。
func (r *segRun) release(f *os.File) {
	_ = f.Close()
	var remove bool
	r.mu.Lock()
	r.refs--
	if r.pendingDel && r.refs == 0 && !r.removed {
		r.removed = true
		remove = true
	}
	r.mu.Unlock()
	if remove {
		_ = os.Remove(r.path)
	}
}

// markDelete 由写入者调用：标记删除；没有读者时立即删文件。
func (r *segRun) markDelete() {
	var remove bool
	r.mu.Lock()
	r.pendingDel = true
	if r.refs == 0 && !r.removed {
		r.removed = true
		remove = true
	}
	r.mu.Unlock()
	if remove {
		_ = os.Remove(r.path)
	}
}

// segFile 是当前在写的活动段。
type segFile struct {
	f         *os.File
	run       *segRun
	committed int64 // 最后一条完整记录的结束偏移；写失败截回到这里
}

// openSegment 打开（或创建）活动段。段文件 0600。
func openSegment(dir string, first uint64) (*segFile, error) {
	path := filepath.Join(dir, segName(first))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &segFile{
		f:         f,
		run:       &segRun{first: first, path: path, size: st.Size()},
		committed: st.Size(),
	}, nil
}

// append 写入一行。成功后推进提交偏移、最后序号与按类计数；失败由调用方截回。
// 返回写入的字节数。
func (s *segFile) append(e entry) (int64, error) {
	n, err := s.f.Write(e.line)
	if err != nil {
		return 0, err
	}
	s.run.mu.Lock()
	s.run.size += int64(n)
	s.run.last = e.seq
	s.committed = s.run.size
	s.run.mu.Unlock()
	if s.run.fromTsMs == 0 {
		s.run.fromTsMs = e.ts
	}
	s.run.toTsMs = e.ts
	e.cls.add(&s.run.counts)
	return int64(n), nil
}

// rollback 把文件截回最后一条完整记录的位置（磁盘写失败时），并 fsync。
func (s *segFile) rollback() error {
	if err := s.f.Truncate(s.committed); err != nil {
		return err
	}
	s.run.mu.Lock()
	s.run.size = s.committed
	s.run.mu.Unlock()
	return s.f.Sync()
}

// sync 段轮换与关停时 fsync；不按条 fsync（掉电出现坏行由读者跳过并记 partial 缺口）。
func (s *segFile) sync() error { return s.f.Sync() }

// close 关闭活动段句柄。
func (s *segFile) close() error { return s.f.Close() }

// segFirstFromName 从段文件名解析首序号；不像段名就报错。
func segFirstFromName(name string) (uint64, error) {
	if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".jsonl") {
		return 0, fmt.Errorf("not a segment name: %s", name)
	}
	return strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".jsonl"), 10, 64)
}

// segScan 是 scanSegment 的结果。
type segScan struct {
	first, last    uint64 // 第一条与最后一条完整记录的序号（last=0 表示没有完整记录）
	counts         relayext.DropCounts
	fromTsMs       int64
	toTsMs         int64
	badRanges      []dropInterval // 段中间的坏行（序号按前后行推断，条数未知）
	completeOffset int64          // 最后一条完整记录的结束偏移
	tailIncomplete bool           // 文件尾部有半行（崩溃残留）
}

// scanSegment 扫描段文件：逐行解析信封，按类数出条数与首尾时刻。first 是文件名里的
// 首序号（坏行落在第一行时用它推断缺失的序号）。
func scanSegment(path string, first uint64) (segScan, error) {
	var s segScan
	s.first = first
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	offset := int64(0)
	prevSeq := uint64(0)
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			s.tailIncomplete = true // 崩溃残留的半行：不算记录
			break
		}
		line := data[:idx]
		if ev, perr := parseLine(line); perr == nil && ev.Seq > 0 {
			if s.last == 0 {
				s.first = ev.Seq
				s.fromTsMs = ev.TsMs
			}
			s.last = ev.Seq
			s.toTsMs = ev.TsMs
			classOfType(ev.Type).add(&s.counts)
			prevSeq = ev.Seq
		} else {
			// 坏行：缺失的序号按前一条推断（第一行用文件名的首序号），条数未知。
			seq := prevSeq + 1
			if prevSeq == 0 {
				seq = first
			}
			s.badRanges = append(s.badRanges, dropInterval{From: seq, To: seq, Partial: true})
		}
		offset += int64(idx) + 1
		data = data[idx+1:]
	}
	s.completeOffset = offset
	return s, nil
}

// attachSegment 把已有段的读者视图重新接为活动段（启动恢复用）。实际文件比已提交
// 偏移长（未截掉的崩溃残留半行）时截回。
func attachSegment(sr *segRun) (*segFile, error) {
	f, err := os.OpenFile(sr.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if st.Size() > sr.size {
		if err := f.Truncate(sr.size); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return &segFile{f: f, run: sr, committed: sr.size}, nil
}
