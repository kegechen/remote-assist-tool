package extapi

import "time"

// 可注入时长与阈值的默认值。生产代码全部用默认值；测试注入假时钟并调短时长，避免真等。
const (
	// DefaultOpenTimeout 是存储初始化的时间上限：超时放弃磁盘，事件日志退化为纯内存。
	DefaultOpenTimeout = 10 * time.Second
	// DefaultQueueDepth 是常规投递通道的容量：满了由投递方丢弃并按类计数，之后补一条 dropped。
	DefaultQueueDepth = 4096
	// DefaultReserveBlock 是序号预留块的大小：发出 >= reserved_until 的序号前，先把
	// reserved_until 增加这么多写进元数据，保证崩溃后不重用序号。
	DefaultReserveBlock = 4096
	// DefaultReserveRetry 是预留失败（元数据写失败）后的重试间隔；期间停发新序号。
	DefaultReserveRetry = 60 * time.Second
	// DefaultSpillRetry 是落盘降级（磁盘写失败）后的重试间隔；期间按只用内存处理。
	DefaultSpillRetry = 60 * time.Second
	// DefaultSegmentMax 是单个段文件的字节上限，超过即轮换新段。
	DefaultSegmentMax = 4 << 20
	// DefaultMetaInterval 是元数据常规写的限频间隔；立即写（打开后、预留、关停）不受它约束。
	DefaultMetaInterval = time.Second
	// DefaultKeepDropIntervals 是元数据里保留的丢弃区间条数，更早的合并成一段 partial 区间。
	DefaultKeepDropIntervals = 64
	// DefaultAckWait 是关停时封口之后等确认追到 head 的上限（只在最近有过读取时等）。
	DefaultAckWait = 3 * time.Second
	// DefaultRecentRead 是「最近有过读取」的判定时长：关停时据此决定要不要等确认。
	DefaultRecentRead = 60 * time.Second
)

// Config 是事件日志的配置。BufferBytes / SpillBytes 对应 --ext-buffer-mb / --ext-spill-mb
// 换算成字节后的值（SpillBytes 为 0 表示不落盘）；StateDir 为空表示只用内存（不写任何
// 文件，每次启动新 log_id）。各时长与阈值取零值时用默认值，可注入假值供测试使用。
type Config struct {
	StateDir    string
	BufferBytes int64 // 内存队列的字节上限（>0）
	SpillBytes  int64 // 落盘字节上限；0 = 不落盘
	Version     string
	BootID      string // 事件信封的 boot（进程启动标识）
	StartedAtMs int64  // relay_started 事件的 started_at_ms
	// Clock 是墙钟：信封时间戳、限频与重试间隔的判断基准。nil = time.Now。
	Clock func() time.Time

	OpenTimeout       time.Duration
	QueueDepth        int
	ReserveBlock      uint64
	ReserveRetry      time.Duration
	SpillRetry        time.Duration
	SegmentMax        int64
	MetaInterval      time.Duration
	KeepDropIntervals int
	AckWait           time.Duration
	RecentRead        time.Duration
}

// normalized 补齐零值字段。
func (c Config) normalized() Config {
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.OpenTimeout <= 0 {
		c.OpenTimeout = DefaultOpenTimeout
	}
	if c.QueueDepth <= 0 {
		c.QueueDepth = DefaultQueueDepth
	}
	if c.ReserveBlock <= 0 {
		c.ReserveBlock = DefaultReserveBlock
	}
	if c.ReserveRetry <= 0 {
		c.ReserveRetry = DefaultReserveRetry
	}
	if c.SpillRetry <= 0 {
		c.SpillRetry = DefaultSpillRetry
	}
	if c.SegmentMax <= 0 {
		c.SegmentMax = DefaultSegmentMax
	}
	if c.MetaInterval <= 0 {
		c.MetaInterval = DefaultMetaInterval
	}
	if c.KeepDropIntervals <= 0 {
		c.KeepDropIntervals = DefaultKeepDropIntervals
	}
	if c.AckWait <= 0 {
		c.AckWait = DefaultAckWait
	}
	if c.RecentRead <= 0 {
		c.RecentRead = DefaultRecentRead
	}
	return c
}
