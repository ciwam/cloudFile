# cloudFile

基于网盘（WebDAV）的 macOS 文件管理器，Go + mygo 原生 UI（package `ui`，无 webview）。
需求文档见 docs/REQUIREMENTS.md。

## 构建与运行

```sh
go build ./...                 # 编译
go run ./cmd/cloudfile         # 运行（首次启动从 .env.local 导入凭据进缓存库加密存储）
deploy/build.sh pack           # 打包 .app + .dmg（清缓存，只留 dmg 到 dist/）
deploy/build.sh run            # 开发模式直接打开窗口测试（退出后清理）
deploy/build.sh clean          # 仅清理缓存与产物
```

凭据在 `.env.local`（已 gitignore）：`WEBDAV_123_URL` / `WEBDAV_123_USERNAME` / `WEBDAV_123_PASSWORD`。
凭据（地址/账号/密码）AES-GCM 加密后存缓存库 meta 表，密钥存系统级存储（macOS Keychain，service 为应用名）——见 credentials/ 包。

## 验收测试（tests/ 下，全部打真实 123 网盘，跑完自动清理云端测试目录）

```sh
go run ./tests/m1test   # WebDAV 后端：CRUD/冲突策略/大文件
go run ./tests/m2test   # 缓存层：全量索引/写穿/级联重命名/搜索
go run ./tests/m3test   # 传输队列：批量上传/下载校验/取消/删本地
go run ./tests/m5test   # 腾空间：批次删除语义/回迁
```

## 结构

- `vfs/` — 统一文件系统接口（新后端只需实现 FS）
- `webdav/` — 123 网盘 WebDAV 后端（HTTP/1.1 强制、ETag 校验、冲突语义）
- `cache/` — SQLite 缓存（parent_id 树 + 版本表，modernc.org/sqlite 无 CGO）
- `transfer/` — 传输队列（进度/取消/批次删除语义/废纸篓）
- `config/` — 配置 JSON（无敏感信息）
- `credentials/` — 凭据加密存取（AES-GCM + 系统级密钥）
- `temp/` — 临时下载目录（空间预检/清理）
- `app/` — mygo UI 主窗口
- `cmd/cloudfile/` — 主程序入口
- `tests/` — 真机验收测试（m1/m2/m3/m5）
- `deploy/` — 构建打包脚本（build.sh）
- `docs/` — 需求文档

## 约定

- mygo：view 是主线程构建，跨 goroutine 改状态用 `win.Update`；build 值不存字段
- 凭据不进 git、不明文落盘（密文入库 + 系统级存储存密钥）
- 提交信息：Conventional Commits 中文（`feat: 描述`）
- 缓存与云端冲突以云端为准；删除本地副本必须走废纸篓
- 123 盘已实测行为见 docs/REQUIREMENTS.md M0 节（最终一致性窗口 ~2s、GET 302 CDN、Depth: infinity）
