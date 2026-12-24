# 开发与验证

- `internal/app/webui.go` 定义页面 API。原厂 HTTP 会话和 Goform 请求逻辑在 `zte_stock.go`。APN、AT、充电和热点分别在 `apn.go`、`at.go`、`charging.go` 和 `zte_hotspot.go` 中维护。
- `module/web/style.css` 提供控制台的主体布局、组件样式和响应式规则。`internal/app/assets/web/refresh-dom.js` 将 WebAssembly 返回的表单和页面内容接入控制台，并在挂载前移除已替换的界面节点。
- `internal/sms/` 用只读 SQLite 查询 Android 提供商的数据库，支持包含 WAL 的在用数据库。用户发出的已读和删除操作由现有 Android 内容提供商接口处理。
- `module/` 为独立的 Magisk 安装模板。构建时从源码生成主程序，三份可选服务核心放在 `module/bin/`，整个目录由 Git 忽略。

首次在新的检出目录构建时，运行 `sh scripts/build-lpac.sh`。随后运行模块构建。联网构建每次检查最新稳定版，校验官方 SHA-256，并确认 ARM64 文件格式。检查或校验失败时构建报错。离线构建可将已验证的 `openlist`、`tailscale`、`tailscaled` 和对应的 `core-bundle.json` 放入 `module/bin/`。[OpenList 官方发布页](https://github.com/OpenListTeam/OpenList/releases/latest) · [Tailscale 官方包](https://pkgs.tailscale.com/stable/)

运行 `go test ./...`、`go vet ./...` 和 `sh scripts/build-module.sh`。需要本地回环监听权限以运行 HTTP 和 SSH 测试。

IMS 引擎源码通过嵌套的 `go.mod` 与控制台包分开。构建脚本将源码复制到固定版本的 ims-go，生成 SQLite FTS3 WASM 后编译。GitHub Actions 使用 `WFC_IMS_TESTS=1` 在同一构建目录运行 IMS 测试。

核对已发布版本时，检出对应标签，并从 GitHub Releases 下载 ZIP 和 `checksums.txt`。将 ZIP 路径传给 `ZTE_REFERENCE_ZIP`，将清单中的 SHA-256 传给 `ZTE_REFERENCE_SHA256`，然后运行 `sh scripts/build-module.sh`。脚本核对 SHA-256、模块 ID 和版本，沿用该次发布的核心及对应源码，并从本地重新编译控制台。普通联网构建仍在每次运行时获取官方最新稳定版。

国内镜像成功上传安装包和更新清单后清理 R2 存储。保留 `update.json` 指向的版本和上一完整版本，清理 `zte-u30air-tool/` 下的其他正式版本目录。发布用的 R2 凭据需要有列出和删除对象的权限。

B14 实机验证使用 USB ADB。模块安装、读取 Android 私有消息库及写入 sysfs 需要设备 Magisk 允许 Shell。普通 Shell 可验证原厂公开 Goform、AT 查询和 Android arm64 可执行文件。

## SideStore 热点回环

控制台在热点或中继接口上为配置的 IPv4 地址设置一条专用路由。内置 Go 服务通过 Android 的 TUN 接口交换 IP 包的源和目的地址，保留端口和载荷，再发回原终端。两条路径均绕过连接跟踪。停用时移除专用规则和接口。升级时清理旧版本的 DNAT、SNAT 规则。实现沿用了 [loopbackviawifi 的地址交换方式](https://github.com/LitchiCherry/loopbackviawifi)，适配 B14 提供的 TUN 和 iptables。

页面的包数统计本次回环接口成功写回的 IPv4 包。验证时让客户端和接收端使用同一终端，分别通过 TCP 和 UDP 访问回环 IP，核对接收端看到的源地址是回环 IP、双向载荷一致、计数上升。客户端若将该地址路由到本地 VPN，热点将看不到请求。

## Wi‑Fi Calling 与依赖

主设备和扩展设备的常驻会话共用 Go 引擎 `zte-ims-sms`，用于 IKEv2、EAP‑AKA、用户态 IPsec、IMS SIP 注册、短信收发和来电信令。两类设备都通过 Go 的 AT/APDU 适配访问 USIM 或 ISIM。主设备按 Android 订阅和活动 Profile 校验卡槽，使用嵌入的 SQLite FTS3 将短信、会话和全文索引写在同一事务。扩展设备继续使用独立的消息记录。Go 引擎也执行独立的隧道和注册检测，隧道检测用 SIP OPTIONS 核实代理响应。

VoCat 把 AT、QMI、读卡器等 SIM 接口接到 Go 的协议层，并为经验证的 ZXIC 平台单独配置 AT 方言。Hideck 将 Go 的 SIM 适配接入 `vowifi-go`，分开跟踪 ePDG 隧道、IMS 注册和下行请求。两种做法都把 AKA 运算交给卡片。Hideck 的 AMR 转码还会加载系统原生库。[VoCat 的 ZXIC 适配](https://github.com/ui-beam-9/VoCat/blob/c9e22795f5f7093672b0b8b3407a233388233f4d/internal/vowifi/zxic_adapter.go) · [Hideck 的 SIM 鉴权](https://github.com/yibaiba/hideck/blob/d10d7769a7dc9f7370fdb29c9f48b204f83930a0/internal/sim/aka_provider.go) · [Hideck 的协议与下行恢复](https://github.com/yibaiba/hideck/blob/d10d7769a7dc9f7370fdb29c9f48b204f83930a0/docs/vowifi-protocol-alignment.md) · [Hideck 的原生编解码接口](https://github.com/yibaiba/hideck/blob/d10d7769a7dc9f7370fdb29c9f48b204f83930a0/internal/audiotranscode/native.go)

实机验证时分别记录 ePDG 握手、IMS 注册和实际收发结果。切换 Profile 后核对当前卡槽与鉴权使用的卡片，随后测试短信入库、重复短信去重、Bark 转发及来电。入站来电信令与双向音频是不同的验收项。

IMS 下行恢复会将运营商给出的 Retry-After 传给控制台。当前会话的较长等待期限会保留到后续重连，仍在线的会话继续按实况报告注册和收发状态。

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

IMS 引擎构建使用固定提交的 ims-go 源码和本地补丁。主设备短信归档所用的 FTS3 由固定 SQLite 源码编译为内嵌的 WebAssembly，再由 Go 引擎按需加载。OpenList、Tailscale 和 lpac 是模块随包工具，分别负责文件服务、组网和 eSIM 管理。

## 全功能依赖取舍

| 功能 | 本地实现和外部边界 | 取舍 |
| --- | --- | --- |
| 控制台、会话、设备总览、流量计数、日志和电源调度 | 本机托管 HTML、CSS、JS、WASM 和 SVG。Go 读取系统统计、Android 服务及原厂本机接口。 | 保留随包 WASM 渲染器和纯本地资源。换渲染器需要迁移完整页面和交互，无法减少运行时远程访问。 |
| 热点／上联／中继、在线设备、固定 IP、扩展网卡 | 复用 Android Wi-Fi、dnsmasq、Linux 路由和网卡。Go 的 DHCP 客户端与中继处理 DHCP 协商、续租和释放。本机生成入网二维码。 | DHCP 模块同时服务三条路径，保留其协议解析和现有客户端。B14 实机没有 `udhcpc`，dnsmasq 负责服务端。保留本地二维码库可以离线生成且保持标准纠错。 |
| 防火墙、DNS、域名映射、UPnP、SideStore | 使用设备的 iptables、TUN、Android DNS 和 Go 的 HTTP、XML、DNS 包编码。 | 继续复用系统工具与现有 `x/sys`、`x/net`，无需新的守护进程。自定义 DNS 可使用用户选定的解析服务。 |
| SIM、频段、小区、AT／USSD、调试、充电、灯光、物理按键和 OTA | 主设备使用原厂本机接口、AT 和 Android 设置。扩展设备使用 USB/AT、QMI 等本机能力。 | 保留固件适配层，优先调用设备实际提供的功能。B14 的系统 Wi-Fi 补丁只在需要时构建，使用本机固件文件及本地 apktool。 |
| 短信、通话、通知队列和 OpenList 本地数据 | Go 读取 SQLite，支持 Android provider 的 WAL。短信已读更新及 WFC 入库使用事务，WFC 写入 Android 的 FTS3 索引。外接模块短信使用 PDU 编解码。 | B14 没有系统 `sqlite3` 命令。保留 SQLite 驱动、国际号码规则和短信 PDU 库，以维护数据库、号码规范化及多段短信。 |
| eSIM 和 Wi‑Fi Calling | lpac 通过本项目的 APDU／HTTP 传输调用卡片。Go IMS 引擎和卡片适配接入运营商 ePDG、IMS 及用户配置的代理。 | lpac 和 Go IMS 引擎按配置启动。lpac 复用经校验的本地发行归档，以归档版本生成版本信息，并使用 Zig 自带的目标架构工具离线编译。eSIM 下载需要运营商配置服务器，Wi‑Fi Calling 需要运营商网络服务。 |
| SSH／SFTP | 本地 PTY、Go SSH、SFTP 协议与认证。 | 已本地化 PTY。保留 SSH、证书处理和 SFTP 协议库。 |
| Tailscale | 控制台通过 Unix 套接字从本机 daemon 读状态及节点。连接和路由操作沿用官方 CLI，核心按配置启用。 | 移除状态刷新时反复启动 CLI 的依赖。实机随包 daemon 不能直接兼作 CLI。保留两份官方核心以及更新、登录、出口节点和子网配置。对较旧核心保留 CLI 状态回退。 [官方 LocalAPI 客户端](https://raw.githubusercontent.com/tailscale/tailscale/v1.104.7/client/local/local.go) |
| OpenList | 数据与服务均在设备。SFTP 是独立功能，OpenList 还支持其各类存储后端和网页会话。 | 保留官方随包核心，确保离线安装后可直接开启。第三方网盘只有配置该仓库时才需要。 |
| Bark、外网测速和核心更新 | 通知发送到用户配置的 Bark 地址。公网测速访问选定测速节点。Tailscale 和 OpenList 在线更新访问各自官方分发源。 | 这些外部连接分别由通知策略或用户操作触发。保留自定义 Bark 服务、境内测速节点和独立核心更新。控制台自身的局域网访问仍只依赖设备。 |

主模块和 IMS 引擎分别编译为原生 Go 程序，IMS 引擎的 GPL 源码、补丁和组件许可证随包发放。离线构建可提前准备 Go 模块缓存、IMS 和 lpac 源码，再运行 `ZTE_OFFLINE=1` 复用这些输入。整包中的体积主要来自 OpenList 和 Tailscale 二进制。
