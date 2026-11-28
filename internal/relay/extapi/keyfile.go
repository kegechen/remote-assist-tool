package extapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的共享密钥文件（方案 §4.1）：
//
//   - 格式：恰好 64 个十六进制字符（允许结尾一个换行），解码成 32 字节；其余一律无效，
//     绝不接受空密钥或短密钥（relayext.ParseKeyFile）。
//   - 热换：每次鉴权前距上次读取超过 DefaultKeyReload 就重读，按内容比较（不依赖
//     mtime / size）；新内容无效时继续用上一份有效密钥并记一次日志；从未读到有效密钥时
//     所有请求 401。
//   - 权限：Unix 上对已打开的文件句柄做 fstat（不是先 stat 路径再 open，避免 TOCTOU），
//     要求普通文件、属主为 relay 自身用户、mode & 0o037 == 0（允许属组只读）；每次重读都
//     复查，不满足按无效处理。Windows 上继承数据目录的受保护 DACL，只要求普通文件。
//   - 生成：同目录临时文件（0600）写入并 fsync，再用「目标不存在才成功」的方式改名到位
//     （Unix link + unlink，Windows MoveFileEx 不带 REPLACE_EXISTING）。

// DefaultKeyReload 是密钥文件的重读间隔：每次鉴权前距上次读取超过它就重读一次。
const DefaultKeyReload = time.Second

// maxKeyFileBytes 是读取密钥文件的字节上限：合法内容最多 66 字节，更大的直接按无效处理，
// 不把任意大的文件读进内存。
const maxKeyFileBytes = 1 << 10

var errKeyFileTooLarge = errors.New("file too large")

// keyStore 持有扩展接口的共享密钥并负责热换。并发安全：重读在锁内进行（文件很小），
// 同一时刻最多一个请求在读文件。
type keyStore struct {
	path   string
	clock  func() time.Time
	reload time.Duration

	mu         sync.Mutex
	key        relayext.Key
	valid      bool      // 读到过有效密钥
	raw        []byte    // 上一次读到（且句柄检查通过）的原始内容
	haveRaw    bool      // raw 有意义
	rawProblem string    // raw 的解析结论：空 = 有效
	readAt     time.Time // 上一次读取的时刻；零值 = 还没读过
	problem    string    // 当前问题描述；空 = 正常。同一问题只记一次日志
}

// newKeyStore 构造密钥存储；第一次 snapshot 时读文件。clock 为 nil 用 time.Now，reload ≤ 0
// 用 DefaultKeyReload。
func newKeyStore(path string, clock func() time.Time, reload time.Duration) *keyStore {
	if clock == nil {
		clock = time.Now
	}
	if reload <= 0 {
		reload = DefaultKeyReload
	}
	return &keyStore{path: path, clock: clock, reload: reload}
}

// snapshot 返回当前密钥的快照；ok=false 表示从未读到有效密钥（所有请求 401）。距上次读取
// 超过重读间隔（或时钟回拨）时先重读。一次请求只取一次：校验请求与签响应用同一份密钥，
// 热换窗口里不会出现「按新密钥验过、按旧密钥签名」。
func (s *keyStore) snapshot() (relayext.Key, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if s.readAt.IsZero() || now.Sub(s.readAt) > s.reload || now.Before(s.readAt) {
		s.readAt = now
		s.reloadLocked()
	}
	return s.key, s.valid
}

// reloadLocked 重读密钥文件。调用方持有 s.mu。
func (s *keyStore) reloadLocked() {
	data, err := readKeyFile(s.path)
	var problem string
	switch {
	case err != nil:
		problem = err.Error()
	case s.haveRaw && bytes.Equal(data, s.raw):
		problem = s.rawProblem // 内容没变：结论不变，不再解析
	default:
		s.raw, s.haveRaw = data, true
		k, perr := relayext.ParseKeyFile(data)
		if perr != nil {
			// ParseKeyFile 的错误不含文件内容，可以进日志。
			s.rawProblem = "invalid content: " + perr.Error()
		} else {
			s.rawProblem = ""
			if !s.valid || s.key != k {
				log.Printf("ext api: key file %s loaded", s.path)
			}
			s.key, s.valid = k, true
		}
		problem = s.rawProblem
	}
	s.setProblemLocked(problem)
}

// setProblemLocked 记录当前问题；与上次不同时记一条日志。调用方持有 s.mu。
func (s *keyStore) setProblemLocked(problem string) {
	if problem == s.problem {
		return
	}
	s.problem = problem
	switch {
	case problem == "":
		log.Printf("ext api: key file %s usable again", s.path)
	case s.valid:
		log.Printf("ext api: key file %s unusable (%s), keeping the previous key", s.path, problem)
	default:
		log.Printf("ext api: key file %s unusable (%s), all requests are rejected until it is fixed", s.path, problem)
	}
}

// readKeyFile 打开密钥文件、对已打开的句柄做检查（checkKeyFileHandle），再读内容。
func readKeyFile(path string) ([]byte, error) {
	f, err := openKeyFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkKeyFileHandle(f); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxKeyFileBytes {
		return nil, errKeyFileTooLarge
	}
	return data, nil
}

// renameNoReplaceFn 是「目标不存在才成功」的改名；测试替换它来模拟竞争与不支持硬链接。
var renameNoReplaceFn = renameNoReplace

// ensureKeyFile 在密钥文件不存在时生成一个（32 字节随机数，64 个小写十六进制 + 换行）。
// 返回 generated=true 表示本次生成；文件已存在（含别人抢先生成）时返回 false、不覆盖。
//
// 改名失败分原因：目标已存在 → 别人已经生成，删掉自己的临时文件、用它的；文件系统不支持
// 硬链接 → 退回 O_CREAT|O_EXCL 直接创建（读者可能读到半截，按格式无效处理、下次重读即好）；
// 其他错误返回给调用方（扩展接口照常起，所有请求 401，日志记原因）。
func ensureKeyFile(path string) (generated bool, err error) {
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	key, err := relayext.NewKey()
	if err != nil {
		return false, err
	}
	data := relayext.EncodeKeyFile(key)

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, fmt.Errorf("create temp key file: %w", err)
	}
	tmpName := tmp.Name()
	// 改名成功后临时名已不存在（Unix 的 link 之后也已删掉），这里的删除只清理失败路径。
	defer os.Remove(tmpName)
	if err := writeSyncClose(tmp, data); err != nil {
		return false, fmt.Errorf("write temp key file: %w", err)
	}

	err = renameNoReplaceFn(tmpName, path)
	switch {
	case err == nil:
		syncDir(dir)
		return true, nil
	case errors.Is(err, fs.ErrExist):
		log.Printf("ext api: key file %s was created concurrently, using it", path)
		return false, nil
	case linkUnsupported(err):
		log.Printf("ext api: no-replace rename unsupported for %s (%v), creating it in place", path, err)
		return createKeyFileExclusive(path, data)
	default:
		return false, err
	}
}

// createKeyFileExclusive 直接以 O_CREAT|O_EXCL 创建目标并写入、fsync。目标已存在（别人
// 抢先）时返回 false、不覆盖。写失败时删掉半截文件（下次启动重新生成）。
func createKeyFileExclusive(path string, data []byte) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := writeSyncClose(f, data); err != nil {
		_ = os.Remove(path)
		return false, err
	}
	syncDir(filepath.Dir(path))
	return true, nil
}

// writeSyncClose 写入、fsync 并关闭文件；任何一步失败都关闭文件并返回错误。
func writeSyncClose(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
