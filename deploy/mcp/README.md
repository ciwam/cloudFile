# cloudFile MCP 服务

应用内置的 MCP（Model Context Protocol）服务端，让本机的 AI 代理
（Claude Code、Claude Desktop、Cursor 等）安全地操作你的 123 网盘文件。

## 开启

应用菜单/工具栏 → **设置** → **扩展 → AI → 通过 MCP 连接的代理**：

1. 打开「允许 AI 代理连接」开关
2. 端口默认 `27879`，可修改，保存后即时生效

## 安全模型

- 仅监听 `127.0.0.1`，外部机器无法访问
- 校验 Origin（防 DNS rebinding）
- 会话令牌每次应用启动重新生成，写入
  `~/Library/Caches/cloudFile/mcp-token`（0600，仅当前用户可读），
  客户端需在 `Mcp-Session-Id` 头携带该令牌

## 给 Claude Code 安装

```sh
claude mcp add --transport http cloudFile \
  "http://127.0.0.1:27879/mcp" \
  --header "Mcp-Session-Id: $(cat ~/Library/Caches/cloudFile/mcp-token)"
```

注意：应用每次重启令牌会变，需要重新执行上面命令更新。

## 给 Claude Desktop / Cursor 安装（手动）

编辑 `claude_desktop_config.json`（Cursor 为 `~/.cursor/mcp.json`）：

```json
{
  "mcpServers": {
    "cloudFile": {
      "url": "http://127.0.0.1:27879/mcp",
      "headers": {
        "Mcp-Session-Id": "<mcp-token 文件内容>"
      }
    }
  }
}
```

参考模板见 [cloudfile-mcp.json](cloudfile-mcp.json)。

## 工具清单

| 工具 | 说明 |
| --- | --- |
| `list_dir` | 列出云端目录（走本地缓存索引，未命中回源网盘） |
| `get_file_info` | 查询文件/目录元数据（大小、修改时间、ETag） |
| `upload_file` | 上传本地文件到云端 |
| `download_file` | 下载云端文件到本地（带校验重试） |
| `delete_path` | 删除云端文件/目录（递归，谨慎） |
| `make_dir` | 云端递归建目录 |
| `search_files` | 按名称模糊搜索（本地缓存索引） |

## 手动验证

```sh
TOKEN=$(cat ~/Library/Caches/cloudFile/mcp-token)
curl -s http://127.0.0.1:27879/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```
