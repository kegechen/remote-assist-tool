// Package extapi 实现扩展接口的事件日志存储：生产端 sink、内存队列、磁盘段、元数据、
// 序号预留与崩溃恢复、读取与确认的存储层。不启动任何监听、不导入任何网络代码；
// HTTP 壳与鉴权在后续步骤接入。
//
// 依赖方向：本包 import internal/relay（生产端接口）与 pkg/relayext（线上类型）；
// relay 不 import 本包，由 cmd/relay 在扩展接口开启时装配。
package extapi
