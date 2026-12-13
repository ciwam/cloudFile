# MCP 工具测试用例

应用内置 MCP 服务端（扩展 → AI → 通过 MCP 连接的代理）的测试用例。
全部用例已实测验证，结果栏为 2026-12-12 真实运行输出。

测试前提：

1. 应用已运行，设置里已打开「允许 AI 代理连接」（默认端口 27879）
2. 取会话令牌：`TOKEN=$(cat ~/Library/Caches/cloudFile/mcp-token)`
3. 请求公共头：`Content-Type: application/json`、`Accept: application/json, text/event-stream`、`Mcp-Session-Id: $TOKEN`
4. 云端测试目录（`mcp-tc`、`mcp-conc`）跑完自动清理，不留残留

## 一、协议层用例

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-P01 initialize 握手 | POST initialize | 返回 protocolVersion/serverInfo，响应头带 Mcp-Session-Id | ✅ 通过，session 头为本次启动令牌 |
| TC-P02 无令牌请求 tools/list | 不带 Mcp-Session-Id | 拒绝 | ✅ `invalid session`（-32000） |
| TC-P03 错误令牌 | Mcp-Session-Id: deadbeef | 拒绝 | ✅ `invalid session`（-32000） |
| TC-P04 恶意 Origin | Origin: http://evil.example | 拒绝（防 DNS rebinding） | ✅ HTTP 403 |
| TC-P05 GET /mcp | GET 请求 | 不支持 SSE，返回 405 | ✅ HTTP 405 |
| TC-P06 未知 JSON-RPC 方法 | method: bogus/method | -32601 | ✅ `method not found` |
| TC-P07 未知工具 | tools/call no_such_tool | 工具级错误（isError） | ✅ `未知工具: no_such_tool`，isError=true |
| TC-P08 initialized 通知 | 无 id 的 notification | HTTP 202，无响应体 | ✅ HTTP 202 |
| TC-P09 tools/list 完整性 | tools/list | 返回 7 个工具 | ✅ delete_path / download_file / get_file_info / list_dir / make_dir / search_files / upload_file |

## 二、工具功能用例

### make_dir

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T01 递归创建 | make_dir `mcp-tc/parent/child` | 创建成功，返回 created 路径 | ✅ 通过（多层一次建出） |
| TC-T02 空路径 | make_dir `""` | 报错或幂等处理 | ⚠️ 返回 created:""（网盘侧视为根，无副作用）；建议调用方避免传空路径 |

### upload_file

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T03 正常上传 | 上传本地文件到 `mcp-tc/parent/child/tc.txt` | 返回 Path/Size/ETag，云端可查 | ✅ 通过，ETag 非空 |
| TC-T04 本地文件不存在 | local_path 指向不存在的路径 | 工具级错误，不上传 | ✅ `open ...: no such file or directory`，isError=true |
| TC-T05 覆盖上传 | 同路径再次上传（内容不同） | 覆盖成功，Size/ETag 更新 | ✅ Size 20→16，ETag 变化 |

### list_dir / get_file_info

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T06 列目录 | list_dir `mcp-tc/parent/child` | 返回子项数组（含 Name/Size/ModTime/ETag） | ✅ 通过，含刚上传的 tc.txt |
| TC-T07 列不存在目录 | list_dir `mcp-tc/no-such-dir` | 工具级错误 | ✅ `vfs: not exist`，isError=true |
| TC-T08 查文件元数据 | get_file_info tc.txt | 返回 Size/ModTime/ETag | ✅ 通过，与上传返回一致 |
| TC-T09 查不存在路径 | get_file_info `mcp-tc/ghost` | 工具级错误 | ✅ `vfs: not exist`，isError=true |

### download_file

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T10 正常下载 | 下载 tc.txt 到 /tmp | 返回 local_path+size，文件内容与上传一致 | ✅ 通过，内容逐字节一致（走传输队列，含 CDN 截断重试） |
| TC-T11 云端不存在 | remote_path 无效 | 工具级错误 | ✅ `vfs: not exist`，isError=true |
| TC-T12 下载目录 | remote_path 是目录 | 明确拒绝 | ✅ `mcp-tc 是目录，仅支持下载文件` |

### search_files

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T13 命中搜索 | query: tc.txt | 返回匹配路径列表 | ✅ 命中 `mcp-tc/parent/child/tc.txt`（走本地缓存索引） |
| TC-T14 无结果 | query: zzz-no-match-xyz | 空结果 | ⚠️ 返回文本 `null`（Go nil 切片序列化）；语义正确，客户端需容错 |

### delete_path

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-T15 删文件 | delete tc.txt | 返回 deleted 路径 | ✅ 通过 |
| TC-T16 递归删目录 | delete `mcp-tc`（含子目录） | 整树删除 | ✅ 通过 |
| TC-T17 删除后确认 | get_file_info 已删路径 | 报不存在 | ✅ `vfs: not exist`（~2s 最终一致性窗口后） |
| TC-T18 删不存在路径 | delete `mcp-tc-ghost` | 工具级错误 | ✅ `vfs: not exist`，isError=true |

## 三、并发与其他

| 用例 | 步骤 | 预期 | 实测结果 |
| --- | --- | --- | --- |
| TC-CT01 并发 5 个 make_dir（同时创建同名父目录） | 并行请求 | 全部成功或部分失败但服务不崩 | ⚠️ 2 成功 3 失败（HTTP 423 Locked，123 盘对同名目录并发加锁）；服务稳定，重试即成功。属网盘行为，非服务端 bug |
| TC-S01 ~~令牌随启动轮换~~（已废弃，2026-12-13 改为持久化） | 令牌首次生成后持久化，重启应用后旧令牌**仍然有效** | 客户端配置一次即可 | ✅ 跨启动复用（mcp/server_test.go TestEnsureTokenStable） |
| TC-S02 主动轮换 | 设置面板点「重新生成」 | 旧令牌立即失效，新值进剪贴板 | ✅ 单测 TestOldTokenRejected（旧 `invalid session`，新通过） |

## 四、已知的非缺陷行为

1. **~2s 最终一致性窗口**：写入/删除后立刻查询可能见旧值（123 盘行为），轮询即可
2. **search_files 无结果返回 `null` 文本**：JSON null 序列化，非错误
3. **make_dir 空路径**：返回 created:"" 且无副作用，调用方应避免
4. **并发创建同名目录**：可能收到 HTTP 423，属 123 盘加锁语义

## 附：手动复现命令模板

```bash
TOKEN=$(cat ~/Library/Caches/cloudFile/mcp-token)
curl -s http://127.0.0.1:27879/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_dir","arguments":{"path":"."}}}'
```
