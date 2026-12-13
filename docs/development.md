# 开发与验证

- `internal/app/webui.go` 定义页面 API。原厂 HTTP 会话和 Goform 请求逻辑在 `zte_stock.go`。APN、AT、充电和热点分别在 `apn.go`、`at.go`、`charging.go` 和 `zte_hotspot.go` 中维护。
- `module/web/style.css` 提供控制台的主体布局、组件样式和响应式规则。`internal/app/assets/web/refresh-dom.js` 将 WebAssembly 返回的表单和页面内容接入控制台，并在挂载前移除已替换的界面节点。
- `internal/sms/` 用只读 SQLite 查询 Android 提供商的数据库，支持包含 WAL 的在用数据库。用户发出的已读和删除操作由现有 Android 内容提供商接口处理。
- `module/` 为独立的 Magisk 安装模板。构建时从源码生成主程序，三份可选服务核心放在 `module/bin/`，整个目录由 Git 忽略。

首次在新的检出目录构建时，把 OpenList v4.2.10 官方 Android ARM64 可执行文件和 Tailscale 1.104.7 官方 ARM64 静态包中的两个可执行文件放入 `module/bin/`。[OpenList 官方发布页](https://github.com/OpenListTeam/OpenList/releases/tag/v4.2.10) · [Tailscale 官方包](https://pkgs.tailscale.com/stable/)

运行 `go test ./...`、`go vet ./...` 和 `sh scripts/build-module.sh`。需要本地回环监听权限以运行 HTTP 和 SSH 测试。

B14 实机验证使用 USB ADB。模块安装、读取 Android 私有消息库及写入 sysfs 需要设备 Magisk 允许 Shell。普通 Shell 可验证原厂公开 Goform、AT 查询和 Android arm64 可执行文件。

## SideStore 热点回环

控制台在热点或中继接口上为配置的 IPv4 地址设置一条专用路由。内置 Go 服务通过 Android 的 TUN 接口交换 IP 包的源和目的地址，保留端口和载荷，再发回原终端。两条路径均绕过连接跟踪。停用时移除专用规则和接口。升级时清理旧版本的 DNAT、SNAT 规则。实现沿用了 [loopbackviawifi 的地址交换方式](https://github.com/LitchiCherry/loopbackviawifi)，适配 B14 提供的 TUN 和 iptables。

页面的包数统计本次回环接口成功写回的 IPv4 包。验证时让客户端和接收端使用同一终端，分别通过 TCP 和 UDP 访问回环 IP，核对接收端看到的源地址是回环 IP、双向载荷一致、计数上升。客户端若将该地址路由到本地 VPN，热点将看不到请求。

## Wi‑Fi Calling 与依赖

Go 负责控制台、网络选择和中继、代理传输、状态汇总和独立 IMS 引擎管理。Android Java 组件负责系统订阅和 SIM 鉴权、系统 IKE/IPsec 隧道、Android 短信数据库访问以及可调用的系统语音编解码。扩展设备还有一条由 Go 引擎直接调用 SIM 和 IMS 协议的路径。

现阶段保留 Android 桥接。统一为 Go 仍需实现 Android Binder 访问，或另行接管 IKEv2、EAP‑AKA、IPsec、SIM 鉴权及媒体接口。迁移需重新验证主设备与扩展设备的注册、接入切换、收发短信和通话。

| 主模块直接依赖 | 用途和保留原因 |
| --- | --- |
| `creack/pty` | SSH 交互终端的创建、控制终端和窗口调整。虽只有一个文件引用，替换仍需维护 Android、Linux、macOS 的 PTY 分配和进程控制。 |
| `pkg/sftp`、`x/crypto` | SFTP、SSH 服务和认证。 |
| `insomniacslk/dhcp` | 扩展网卡 DHCP 客户端、热点固定 IP 和中继 DHCP 包处理。 |
| `ncruces/go-sqlite3` | Android 短信库、通话历史和 OpenList 的 SQLite 数据操作，含正在使用的 WAL 数据库。 |
| `nyaruka/phonenumbers/v2` | 主设备和扩展设备的国际号码解析及规范化。 |
| `quic-go`、`masque-go`、`uritemplate/v3` | Wi‑Fi Calling 的 HTTP/3 CONNECT‑UDP。URI 模板的直接调用很少，MASQUE 本身也引用同一包。 |
| `skip2/go-qrcode` | Wi‑Fi 入网二维码，包含编码和纠错。 |
| `warthog618/sms` | 扩展设备的短信 PDU、编码和多段处理，IMS 引擎也使用它。 |
| `x/net`、`x/sys` | DNS 报文、BPF、Android 及 Linux 系统调用。 |

主模块的 `go mod tidy -diff` 无变更。IMS 引擎构建使用固定提交的 ims-go 源码和本地补丁，Android SDK 和 D8 仅在构建时使用。OpenList、Tailscale 和 lpac 是模块随包工具，分别负责文件服务、组网和 eSIM 管理。回环复用了已有 TUN 代码和系统工具。
