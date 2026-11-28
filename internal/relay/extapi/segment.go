package extapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// 时维护，删段记账用，不再扫文件。可变字段由内部 mutex 保护（读者与写入者并发）。
type segRun struct {
	first uint64 // 段内首序号（文件名的一部分）
	last  uint64 // 已完整写入并发布的最后序号
	path  string
	size  int64 // 当前文件字节数

	counts   relayext.DropCounts
	fromTsMs int64
	toTsMs   int64

	mu         sync.Mutex
	refs       int
	pendingDel bool
	removed    bool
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
	s.run.size += int64(n)
	s.committed = s.run.size
	s.run.last = e.seq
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
	s.run.size = s.committed
	return s.f.Sync()
}

// sync 段轮换与关停时 fsync；不按条 fsync（掉电出现坏行由读者跳过并记 partial 缺口）。
func (s *segFile) sync() error { return s.f.Sync() }

// close 关闭活动段句柄。
func (s *segFile) close() error { return s.f.Close() }
