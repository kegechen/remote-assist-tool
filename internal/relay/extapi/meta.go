package extapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// metaFormat 是 meta.json 的格式版本；不认识的版本按损坏处理（新开日志）。
const metaFormat = 1

// metaFile 是 meta.json 的全部字段。丢弃区间最多保留 cfg.KeepDropIntervals 条，
// 更早的合并成一段 partial 区间。
type metaFile struct {
	Format        int                  `json:"format"`
	LogID         string               `json:"log_id"`
	ReservedUntil uint64               `json:"reserved_until"`
	Acked         uint64               `json:"acked"`
	Clean         bool                 `json:"clean"`
	NextSeq       uint64               `json:"next_seq"`
	LastTsMs      int64                `json:"last_ts_ms"`
	Drops         []dropInterval       `json:"drops,omitempty"`
	LateDrops     relayext.DroppedData `json:"late_drops"`
}

// metaPath 事件目录里元数据文件的路径。
func metaPath(dir string) string {
	return filepath.Join(dir, "meta.json")
}

// readMeta 读取并解析元数据。缺失、损坏或版本不认识都返回错误（调用方按「新开日志」处理）。
func readMeta(path string) (metaFile, error) {
	var m metaFile
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("meta %s is corrupt: %w", path, err)
	}
	if m.Format != metaFormat {
		return m, fmt.Errorf("meta %s has unknown format %d", path, m.Format)
	}
	return m, nil
}

// writeMetaAtomic 原子改名写元数据：同目录临时文件（0600）+ 改名。fsync 为 true 时
// 写完即 fsync——打开后 clean=false、预留序号块、关停收尾三处立即写并 fsync。
func writeMetaAtomic(path string, m *metaFile, fsync bool) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if fsync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := renameReplace(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// renameReplace 用临时文件替换目标。Windows 上目标被别的句柄短暂打开（读者读到一半、
// 杀毒扫描）时改名会 Access denied，短暂重试；Unix 上不需要。
func renameReplace(tmp, path string) error {
	for i := 0; ; i++ {
		err := os.Rename(tmp, path)
		if err == nil {
			return nil
		}
		if runtime.GOOS != "windows" || i >= 20 {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}
