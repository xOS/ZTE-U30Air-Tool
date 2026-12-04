# ZTE-U30Air-Tool

适配中兴 ZTE U30 Air（`U30Air`、`ums9620`、Android 13、arm64）。已验证的原厂固件为 `U30Air_ABSSV1.0.0B14`。

控制台通过中兴 Goform 和设备系统接口管理 U30 Air。登录使用中兴原厂管理员密码。Magisk 模块 ID 为 `ZTE-U30Air-Tool`，设置保存在 `/data/adb/ZTE-U30Air-Tool`。

## 构建

需要 Go 1.26.3 或更新版本、`zip`、`unzip` 和 `patch`，并提前将配套的 Android ARM64 OpenList 和 ARM64 Tailscale 可执行文件放在 `module/bin/`。独立 eSIM 管理所需的 ARM64 `lpac` 可通过 `sh scripts/build-lpac.sh` 构建，构建工具为 Zig、CMake 和 Python 3。

独立 Wi‑Fi Calling 隧道组件需要 JDK 17 或更新版本。构建脚本首次运行时下载并校验 Android 13 系统 API 桩和 D8。离线构建可用 `WFC_ANDROID_JAR` 和 `WFC_D8_JAR` 指定本地文件。

独立 Wi‑Fi 短信引擎使用固定版本的 [ims-go](https://github.com/damonto/ims-go)，安装包包含其源码、补丁和 GPL-3.0 许可证。离线构建可用 `WFC_IMS_SOURCE` 指定已缓存的源码归档。

```sh
go test ./...
sh scripts/build-module.sh
```

安装包生成在 `dist/`，版本号取自 `module/module.prop`。在 U30 Air 上通过 Magisk 安装，管理端口为 `8899`。厂商登录接口默认使用设备本机的 `127.0.0.1:8080`。

从 `KT-U30Air-Tool` 安装升级时，模块迁移原有设置、通知进度和浏览器会话，再停用旧模块。导出的旧版通知备份也可继续恢复。

## 适配范围

- B14 使用当前启用的热点配置生成二维码。热点名称、加密、客户端上限、休眠和 MAC 名单保存后回读原厂接口。名单的地址由中兴固件管理，设备名称作为本地备注。NFC 碰一碰连网沿用 B14 热点管理接口。实际信道与 Wi-Fi 带宽读自 Android 运行状态。安装适配补丁后可设置已验证的 5 GHz 固定信道。B14 热点驱动自动选择带宽，实测拒绝手动更改。
- 原厂 `network_information` 提供基站带宽、频段、PCI、ARFCN 和信号数据。Android 注册信息用于补充缺失值。蜂窝与基站卡片整合信号详情，按固件返回的 LTE / NR 能力显示可选频段。总览优先呈现本机指标，后台补充网络及流量。流量管理优先读取 Android 的蜂窝历史计数。每月流量额度使用原厂单位换算，每日额度保存在本模块配置里。
- 短信发送遵循 B14 原厂编码、时间格式和状态轮询。通话状态使用展锐基带和 Android 电话服务，拨号弹窗和通话任务列表共享 Telecom、电话注册和展锐基带确认的状态。来电、未接及通话结束分别发送 Bark 通知。系统诊断使用本机 Ping、ICMP 路径追踪、原厂网络状态和 Android 日志缓冲区。
- B14 在当前 SIM 或 Profile 已打开 Wi-Fi Calling 且上联已连接时，启动独立 Wi-Fi 短信服务。收件先持久保存，再写入 Android 短信库，沿用原有收件箱、已读、删除和 Bark 设置。成功提交的外发短信写入已发送，送达状态以运营商回执为准。每个 Profile 沿用原有 Wi-Fi Calling 开关设置，开机后自动应用。
- CPU 调速组按固件实际目录识别。硬件状态读取覆盖电池、平台温度、接口和 RGB 电池灯。充电状态交叉读取电量计、USB 和 BQ 充电驱动。短信及通话历史使用内置 SQLite。已读和未读操作同步更新 Android 短信及会话状态，删除通过中兴原厂接口并回读短信库。
- Bark、SSH／SFTP、Tailscale 和 OpenList 沿用现有模块。升级迁移本模块的设置和开机启动策略。设备上独立安装的服务仍由各自模块管理。Bark 配置后默认通知 Wi-Fi 热点新接入事件，包含在线数、名称、IP、MAC 和时间。终端详情有赖于设备和 DHCP 数据，可在「通知配置」中关闭。
- B14 的 VoLTE 读取和开关按已确认的固件指纹调用 Android 电话服务。IMS 短信状态采用系统当前报告的能力。电源键短按交给系统，按住至少 3 秒后松开关机，持续按住 5 秒重启。在「设备设置」分别配置电源键与 Wi-Fi 键。默认屏蔽双击切卡和 Wi-Fi 切频段。Wi-Fi 键默认只执行长按 5 秒重启，可单独停用。
- 「网络状态 → SIM 卡管理」通过内置 lpac 和 B14 基带自动读取 Profile。双安全芯片卡按 EID 分组，写入前回读目标 EID。新 SIM 或 Profile 默认关闭移动数据，已保存的开关按卡恢复。Wi-Fi Calling 使用所选卡槽当前活动订阅的系统设置，飞行模式单独设置。通话可用性由 Android IMS 报告，需要运营商开通服务。
- 系统工具提供原厂性能配置、重启和 Android 设备日志。备份、还原和固件升级入口已移除，设备日志仍可导出为 ZIP。
- 「SIM 管理」里的「验证隧道」使用 Android AOSP IKE/IPsec，通过上联 Wi‑Fi 完成 EAP‑AKA 鉴权并访问 IMS 代理。「验证注册」使用 ISIM 或 USIM 完成 IMS AKA，通过 ESP 保护的 TCP 完成临时 IMS 注册及注销，结束后关闭隧道。进度条显示当前卡槽和活动 SIM 最近的独立验证记录及时间。独立拨号、接听及双向音频仍待接入通话服务。
- B14 普通热点默认由 Android 分配 IPv4。设备列表可配置由 dnsmasq 接管的 DHCP 固定分配，生效后以实际租约确认。中继内置 DHCP 继续使用相同的设备绑定，续租时优先保留仍可用的动态地址，并检查其它终端的固定地址和未到期租约。
- 充电阈值通过 B14 电池电流投票控制。模块回读自己的投票确认暂停与恢复，USB 输入与其它原厂投票独立保留。外部电源或驱动状态无法确认时暂停策略交回系统。
- 网络增强默认开机恢复。指示灯设置统一在独立页面。默认方案中，热点开启且无终端时亮白灯，接入后蓝白交替。蜂窝灯统一配置。B14 在 SIM 就绪但数据不可用时用白灯双闪提示，联网空闲时亮蓝灯，有流量时按速率蓝白交替。B14 热点灯的两种颜色使用原厂 LDO1 和 LDO2 节点。退出自定义方案后交还原厂。单色模式和各颜色试亮仍可用。电池灯按严重高温、低电量、高温、充电和普通电量排序。默认 0–20% 红、21–60% 粉（红白混光）、61–100% 白，正常充电时蓝白交替。已识别的展锐 sc27xx 电量计以千分之一次累计充入的电量，总览和电池详情显示换算后的等效循环。电池详情保留驱动原始计数。电池灯由模块直接控制设备节点。退出自定义方案时恢复原有灯光驱动设置。
- 原厂更新默认屏蔽。Magisk 在中兴 OTA 应用的原厂路径挂载占位文件，控制台隐藏固件升级入口并拒绝固件上传。Tailscale 和 OpenList 各自的组件更新保持可用。
- ZTE 控制台通过设备本机地址直连 B14 原厂管理接口，独立建立管理员会话。后台月流量监控从原厂配置库读取限额，通过 Android 网络统计核算用量。
- 电池管理中的省电模式默认关闭。电池供电时限制 Wi-Fi 关闭后的后台扫描，熄灭常规指示灯并保留低电量和高温告警。可选用 Android 系统省电、限制诊断应用后台权限，或在空闲时暂停本模块的 OpenList。退出或接入外部电源时恢复原设置。
- B14 安装系统适配后，Android「设置 → Wi-Fi」可直接启用上联，扫描和保存的网络由 Android 管理。开机后台跟随系统 Wi-Fi 开关切换共享的 WLAN 接口，开启上联会停用正在使用该接口的热点，网页仍可通过 USB 管理。对已验证的 B14 热点框架，用 `scripts/patch-b14-station.py --apktool apktool_2.12.1.jar 原始JAR 输出JAR` 构建客户端补丁。用同一脚本的 `--system-bridge` 选项从本机 `services.jar` 构建网桥修复，将输出以 `services-client.jar` 安装到模块数据目录的 `wifi-b14` 子目录，设为 `0644` 和 `system_file` 上下文，再创建 `services-client.enabled`。模块在开机时校验并挂载，启动失败时取消此次挂载并自动回滚。
- B14 的无线参数卡片通过「开启热点」选择当前可用的模式。上联关闭时启动普通热点，上联已连接时启动同信道中继。中继使用系统 supplicant 的 Wi-Fi Direct 组主和独立的 IPv4 DHCP 网段，客户端只能从 Wi-Fi 上联出站。总览显示中继名称、信道、加密方式和网段，密码在 Wi-Fi 中继卡片查看。普通热点的带宽和无线模式显示 Android 回报的运行值。通过控制台关闭上联时，先让系统 Wi-Fi 服务断开并确认内核释放关联，再关闭无线接口，避免 WoWLAN 保留旧关联。
- 普通热点采用 WPA2 或 WPA2/WPA3 混合加密时，中继沿用它的名称和密码。中继密码保存后立即应用到中继，并在下次从控制台开启普通热点时同步。
- 中继默认沿用热点配置。选择自定义后可单独保存名称、密码、IPv4 网关和前缀、DHCP 地址池及 IPv4 DNS。DNS 留空时使用上联提供的服务器。两种模式切换时保留自定义配置，中继信道始终随上联。

后端接口参考 [UFI-TOOLS](https://github.com/kanoqwq/UFI-TOOLS) 和本机 B14 原厂网页实现。


## 跨型号固件参考

| 功能 | 其他型号提供的证据 | 当前适配 |
| --- | --- | --- |
| Wi‑Fi 上联和中继 | MU5001 的 Goform 具有独立上联开关、状态与分段扫描结果。F50/MU300 的 SC2355 实现仅提供普通 AP 或客户端单独运行。 | 原厂路径使用开关、SSID 和连接状态判断，保留扫描结果中的逗号并合并重复项。B14 使用 Android 上联和同信道 Wi‑Fi Direct 中继。普通热点并发仍取决于目标固件的 HAL。 |
| 固定 IPv4、DNS、UPnP、防火墙 | MU5120 文档公布了地址池、静态地址、UPnP 和防火墙的管理行为。手册的静态地址方案由终端自行配置。 | B14 普通热点用 dnsmasq 接管后可按 MAC 分配地址，中继由独立 DHCP 提供。DNS 映射、UPnP 和防火墙由本模块按当前网络接口管理。 |
| 基站、频段和信号 | MC801A／MC888 系列 Goform 使用不同的主载波及 NR 信道字段。F50/MU300 的展锐基带可提供额外测量。 | 兼容经对照的信道、频段和小区字段，保留 B14 当前活动卡槽、系统注册信息及展锐基带补充。QCI／5QI、速率和邻区以这台设备实际返回的数据为准。 |
| 短信、eSIM、通话及 Wi‑Fi Calling | F50/MU300 可用展锐短信接口。AOSP IWLAN 提供 ePDG 数据隧道。 | Android 短信库、lpac、原厂电话接口和独立 Wi‑Fi 短信引擎各自负责已验证的环节。独立语音会话、双向音频和代理实际承载 IMS 通信仍需验证。 |
| 电池、灯光、按键和 USB | 中兴公开的展锐电量计驱动给出了循环单位。F50、U30 Air 和 V50 的灯控、电源和 USB 节点存在差异。 | 可复用的电量计读数按已识别驱动换算。充电投票、灯光写入、按键、USB 模式和系统补丁仍按本机驱动或固件能力启用。 |
| 流量、启动策略和独立服务 | 同平台实现也用接口计数补充流量。SSH、Tailscale、OpenList 和通知有各自的服务接口。 | 保留系统网络统计、设备接口计数和开机配置。与原厂应用或 UFI-TOOLS 的生命周期独立。 |

参考资料：[MU5001 管理界面 Goform](https://gist.github.com/DarkNikGr/3c4ac5ad9cab5b639b608eeccc97e201) · [MU5120 官方手册](https://zte.com.au/Manuals/MU5120_Help.pdf) · [MC801A／MC888 Goform 实现](https://github.com/Kajkac/ZTE-MC-Home-assistant-repo) · [F50／U30 Air／V50 的实现和实测](https://github.com/dikeckaan/mu300-linux) · [中兴公开的 sc27xx 电量计驱动](https://github.com/dikeckaan/zte-ums9620-kernel-5.4.254/blob/main/drivers/power/supply/sc27xx_fuel_gauge.c) · [Android Wi‑Fi HAL](https://source.android.com/docs/core/connect/wifi-hal) · [AOSP IWLAN](https://android.googlesource.com/platform/packages/services/Iwlan/)
