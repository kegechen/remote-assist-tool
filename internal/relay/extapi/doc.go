// Package extapi 实现扩展接口：事件日志存储（生产端 sink、内存队列、磁盘段、元数据、
// 序号预留与崩溃恢复、读取与确认）、共享密钥文件（热换、权限校验、生成）、HMAC 签名
// 鉴权、HTTP 路由与服务（只监听 loopback，见 CheckListen），并由 Host 装配成
// relay.ExtHost。
//
// 依赖方向：本包 import internal/relay（生产端接口与服务方法）与 pkg/relayext（线上类型
// 与签名算法）；relay 不 import 本包，由 cmd/relay 在扩展接口开启时构造 Host 并
// SetExtHost。
package extapi
