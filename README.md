# cloudFile

基于 123 网盘（WebDAV）的 macOS 文件管理器，Go + mygo 原生 UI。
左侧浏览本地文件，右侧浏览云端存储，双栏拖拽即传输；上传后可自动删除
本地副本腾出磁盘空间，云端目录全量缓存到本地（SQLite），下次打开秒出。

## 构建与运行

```sh
go build ./...                 # 编译
go run ./cmd/cloudfile         # 运行
deploy/build.sh pack           # 打包 macOS .app/.dmg + Windows 绿色版 exe（清缓存，成品到 dist/）
deploy/build.sh run            # 开发模式直接打开窗口测试
```

凭据在 `.env.local`（已 gitignore），首次启动自动导入 macOS Keychain。

## MCP：让 AI 代理操作你的网盘

应用内置 MCP（Model Context Protocol）服务端，本机的 AI 代理
（Claude Code、Claude Desktop、Cursor 等）可以通过它安全地浏览和
传输网盘文件。

### 1. 开启服务

应用工具栏 → **设置** → **扩展 → AI → 通过 MCP 连接的代理**：

1. 打开「允许 AI 代理连接」开关
2. 端口默认 `27879`，可修改，保存后即时生效

安全模型：仅监听 `127.0.0.1`，校验 Origin，连接令牌首次生成后持久化到
`~/Library/Caches/cloudFile/mcp-token`（0600，仅当前用户可读），跨启动
稳定——客户端配置一次即可，重启应用不失效。泄露时在设置面板点「重新
生成」主动轮换（旧令牌立即失效，新值自动进剪贴板）。

### 2. 给 Claude Code 安装

```bash
claude mcp add --transport http cloudFile "http://127.0.0.1:27879/mcp" --header "Mcp-Session-Id: $(cat ~/Library/Caches/cloudFile/mcp-token)"
```

### 3. 给 Claude Desktop / Cursor 安装

编辑 `claude_desktop_config.json`（Cursor 为 `~/.cursor/mcp.json`）：

```json
{
  "mcpServers": {
    "cloudFile": {
      "url": "http://127.0.0.1:27879/mcp",
      "headers": {
        "Mcp-Session-Id": "<运行 cat ~/Library/Caches/cloudFile/mcp-token 取得>"
      }
    }
  }
}
```

模板见 [deploy/mcp/cloudfile-mcp.json](deploy/mcp/cloudfile-mcp.json)。

> **提示**：令牌跨启动稳定，配置一次即可。令牌也可在应用设置
> （扩展 → AI → 连接令牌）里查看/复制；怀疑泄露时点「重新生成」，
> 然后更新客户端配置里的令牌。

### 工具清单

| 工具 | 参数 | 说明 |
| --- | --- | --- |
| `list_dir` | `path` | 列出云端目录（走本地缓存索引，未命中回源网盘；根传 `.`） |
| `get_file_info` | `path` | 查询文件/目录元数据（大小、修改时间、ETag） |
| `upload_file` | `local_path`, `remote_path` | 上传本地文件到云端 |
| `download_file` | `remote_path`, `dest_path` | 下载云端文件到本地（大小校验、CDN 截断自动重试） |
| `delete_path` | `path` | 删除云端文件/目录（递归，谨慎使用） |
| `make_dir` | `path` | 云端递归创建目录 |
| `search_files` | `query` | 按名称模糊搜索（本地缓存索引） |

### 使用示例

开启服务并安装后，可以直接对 AI 说：

- 「帮我把网盘里所有大于 100MB 的文件列出来」
- 「把桌面上的 report.pdf 传到网盘的 backup 目录」
- 「搜一下网盘里名字带 invoice 的文件，下载到下载目录」
- 「网盘根目录还有多少空间，帮我删掉 test 目录」

### 手动验证服务

```bash
TOKEN=$(cat ~/Library/Caches/cloudFile/mcp-token)
curl -s http://127.0.0.1:27879/mcp -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" -H "Mcp-Session-Id: $TOKEN" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

## 验收测试（打真实 123 网盘，跑完自动清理）

```sh
go run ./tests/m1test   # WebDAV 后端
go run ./tests/m2test   # 缓存层
go run ./tests/m3test   # 传输队列
go run ./tests/m5test   # 腾空间/回迁
```

## 结构

- `vfs/` — 统一文件系统接口（新后端只需实现 FS）
- `webdav/` — 123 网盘 WebDAV 后端
- `cache/` — SQLite 缓存（目录树 + 版本表）
- `transfer/` — 传输队列（进度/取消/批次删除/废纸篓）
- `mcp/` — 内置 MCP 服务端
- `config/` — 配置 JSON + Keychain
- `app/` — mygo UI 主窗口
- `deploy/` — 构建打包脚本与 MCP 安装配置

更多设计细节见 [docs/REQUIREMENTS.md](docs/REQUIREMENTS.md)。
