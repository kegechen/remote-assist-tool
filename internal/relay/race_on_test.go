//go:build race

package relay

// raceEnabled 表示测试在 -race 下运行。度量型用例（分配计数等阈值按不开 race 的速度定，
// race 检测器会让它们不可靠）在 -race 下跳过，避免 race 步骤误报。见 blocklist 包同名常量。
const raceEnabled = true
