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
| `pkg/sftp`、`x/crypto` | SFTP、SSH 服务和认证。 |
| `insomniacslk/dhcp` | 扩展网卡 DHCP 客户端、热点固定 IP 和中继 DHCP 包处理。 |
| `ncruces/go-sqlite3` | Android 短信库、通话历史和 OpenList 的 SQLite 数据操作，含正在使用的 WAL 数据库。 |
| `nyaruka/phonenumbers/v2` | 主设备和扩展设备的国际号码解析及规范化。 |
| `quic-go` | Wi‑Fi Calling 代理的 QUIC、TLS 和 HTTP/3 传输。 |
| `skip2/go-qrcode` | Wi‑Fi 入网二维码，包含编码和纠错。 |
| `warthog618/sms` | 扩展设备的短信 PDU、编码和多段处理，IMS 引擎也使用它。 |
| `x/net`、`x/sys` | DNS 报文、BPF、Android 及 Linux 系统调用。 |

SSH 伪终端通过本地 PTY 接口创建和调整窗口，移除了 `creack/pty`。Wi‑Fi Calling 代理只使用固定路径的 CONNECT‑UDP 客户端、代理鉴权和 UDP 数据报。项目按 [RFC 9298](https://www.rfc-editor.org/rfc/rfc9298) 实现这些操作，移除了 `masque-go`、`uritemplate/v3` 和间接依赖 `httpsfv`。回环复用了已有 TUN 代码和系统工具。

IMS 引擎构建使用固定提交的 ims-go 源码和本地补丁，Android SDK 和 D8 仅在构建时使用。OpenList、Tailscale 和 lpac 是模块随包工具，分别负责文件服务、组网和 eSIM 管理。

## 全功能依赖取舍

| 功能 | 本地实现和外部边界 | 取舍 |
| --- | --- | --- |
| 控制台、会话、设备总览、流量计数、日志和电源调度 | 本机托管 HTML、CSS、JS、WASM 和 SVG。Go 读取系统统计、Android 服务及原厂本机接口。 | 保留随包 WASM 渲染器和纯本地资源。换渲染器需要迁移完整页面和交互，无法减少运行时远程访问。 |
| 热点／上联／中继、在线设备、固定 IP、扩展网卡 | 复用 Android Wi-Fi、dnsmasq、Linux 路由和网卡。Go 的 DHCP 客户端与中继处理 DHCP 协商、续租和释放。本机生成入网二维码。 | DHCP 模块同时服务三条路径，保留其协议解析和现有客户端。B14 实机没有 `udhcpc`，dnsmasq 负责服务端。保留本地二维码库可以离线生成且保持标准纠错。 |
| 防火墙、DNS、域名映射、UPnP、SideStore | 使用设备的 iptables、TUN、Android DNS 和 Go 的 HTTP、XML、DNS 包编码。 | 继续复用系统工具与现有 `x/sys`、`x/net`，无需新的守护进程。自定义 DNS 可使用用户选定的解析服务。 |
| SIM、频段、小区、AT／USSD、调试、充电、灯光、物理按键和 OTA | 主设备使用原厂本机接口、AT 和 Android 设置。扩展设备使用 USB/AT、QMI 等本机能力。 | 保留固件适配层，优先调用设备实际提供的功能。B14 的系统 Wi-Fi 补丁只在需要时构建，使用本机固件文件及本地 apktool。 |
| 短信、通话、通知队列和 OpenList 本地数据 | Go 读取 SQLite，支持 Android provider 的 WAL；短信已读更新含事务，WFC 入库复用 Android SQLite。外接模块短信使用 PDU 编解码。 | B14 没有系统 `sqlite3` 命令。保留共享的 SQLite 驱动、国际号码规则和短信 PDU 库，避免破坏正在使用的数据库、号码规范化及多段短信。 |
| eSIM 和 Wi‑Fi Calling | lpac 通过本项目的 APDU／HTTP 传输调用卡片；独立 IMS 引擎和 Android 桥接接入运营商 ePDG、IMS 及用户配置的代理。 | 保留小型 lpac 及 Go IMS 引擎，停用功能时无需启动这些路径。lpac 复用经校验的本地发行归档，以归档版本生成版本信息，并使用 Zig 自带的目标架构工具离线编译。eSIM 下载需要运营商配置服务器，Wi‑Fi Calling 需要运营商网络服务。 |
| SSH／SFTP | 本地 PTY、Go SSH、SFTP 协议与认证。 | 已本地化 PTY。保留 SSH、证书处理和 SFTP 协议库。 |
| Tailscale | 控制台通过 Unix 套接字从本机 daemon 读状态及节点。连接和路由操作沿用官方 CLI，核心按配置启用。 | 移除状态刷新时反复启动 CLI 的依赖。实机随包 daemon 不能直接兼作 CLI。保留两份官方核心以及更新、登录、出口节点和子网配置。对较旧核心保留 CLI 状态回退。 [官方 LocalAPI 客户端](https://raw.githubusercontent.com/tailscale/tailscale/v1.104.7/client/local/local.go) |
| OpenList | 数据与服务均在设备。SFTP 是独立功能，OpenList 还支持其各类存储后端和网页会话。 | 保留官方随包核心，确保离线安装后可直接开启。第三方网盘只有配置该仓库时才需要。 |
| Bark、外网测速和核心更新 | 通知发送到用户配置的 Bark 地址。公网测速访问选定测速节点。Tailscale 和 OpenList 在线更新访问各自官方分发源。 | 这些外部连接分别由通知策略或用户操作触发。保留自定义 Bark 服务、境内测速节点和独立核心更新。控制台自身的局域网访问仍只依赖设备。 |

主模块和 IMS 引擎共享底层功能方向，但分别编译为原生程序，IMS 引擎的 GPL 源码、补丁和组件许可证随包发放。常规构建可预先准备本地 Go 缓存、Android SDK、D8、IMS 和 lpac 源码；运行 `ZTE_OFFLINE=1` 复用这些输入。整包中的体积主要来自 OpenList 和 Tailscale 二进制，适配系统接口及少量 Go 封装只能降低主程序体积或运行时开销。
