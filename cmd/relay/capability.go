package main

// extCapabilityMarker 是「这个 relay 支持扩展接口」的能力标记。外部工具在 relay 程序文件里
// 查找这个字面量（只解析文件、不执行），判断换上它之后，写了 ext_* 字段的服务配置能否启动
// ——不支持扩展接口的 relay 会因严格解析拒绝这样的配置。版本号比较不可靠（开发构建是
// git describe 串），所以单独设标记。
//
// 与扩展接口的协议版本无关（不用签名域标签：协议升级后旧标签会被淘汰，标记仍然成立）；值是
// 与外部工具之间的约定，不得修改。--version 输出引用它，保证链接器不会把它当作死代码删掉。
const extCapabilityMarker = "relay-ext-capable"
