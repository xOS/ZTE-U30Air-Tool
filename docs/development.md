# 开发与验证

- `internal/app/webui.go` 定义页面 API。原厂 HTTP 会话和 Goform 请求逻辑在 `zte_stock.go`。APN、AT、充电和热点分别在 `apn.go`、`at.go`、`charging.go` 和 `zte_hotspot.go` 中维护。
- `module/web/style.css` 提供控制台的主体布局、组件样式和响应式规则。`internal/app/assets/web/refresh-dom.js` 将 WebAssembly 返回的表单和页面内容接入控制台，并在挂载前移除已替换的界面节点。
- `internal/sms/` 用只读 SQLite 查询 Android 提供商的数据库，支持包含 WAL 的在用数据库。用户发出的已读和删除操作由现有 Android 内容提供商接口处理。
- `module/` 为独立的 Magisk 安装模板。构建时从源码生成主程序，三份可选服务核心放在 `module/bin/`，整个目录由 Git 忽略。

首次在新的检出目录构建时，把 OpenList v4.2.10 官方 Android ARM64 可执行文件和 Tailscale 1.104.7 官方 ARM64 静态包中的两个可执行文件放入 `module/bin/`。[OpenList 官方发布页](https://github.com/OpenListTeam/OpenList/releases/tag/v4.2.10) · [Tailscale 官方包](https://pkgs.tailscale.com/stable/)

运行 `go test ./...`、`go vet ./...` 和 `sh scripts/build-module.sh`。需要本地回环监听权限以运行 HTTP 和 SSH 测试。

B14 实机验证使用 USB ADB。模块安装、读取 Android 私有消息库及写入 sysfs 需要设备 Magisk 允许 Shell。普通 Shell 可验证原厂公开 Goform、AT 查询和 Android arm64 可执行文件。
