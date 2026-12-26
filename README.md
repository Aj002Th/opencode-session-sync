# opencode-sync

把多台机器上的 OpenCode 会话归档到一个中心仓库，按机器/会话浏览与全文搜索，通过 CLI、MCP 或内嵌 Web 界面查询，并把任意归档会话还原到运行中的 OpenCode。

本版本为 **v0.0.1**，单二进制包含服务器、push agent、管理 CLI 和内嵌 Web 界面。

## 构建

需要 Go 1.25+。

```sh
go build -o opencode-sync ./cmd/opencode-sync
```

跑测试与静态检查：

```sh
go test ./...
go vet ./...
```

## v0.0.1 快速开始

下面按三台机器的一天（对应设计文档附录 B.6）走一遍：NAS 上跑服务器，台式机/笔记本跑 push agent，另有一台 Web 服务器由服务器 pull。

### 1. 服务器初始化（一次性）

在服务器主机上创建数据目录，并登记机器与 agent token。管理命令直接读写本机的 `state.db`，`--data-dir` 必须与稍后 `server.yaml` 里的 `data_dir` 一致：

```sh
mkdir -p /srv/opencode-sync

./opencode-sync --data-dir /srv/opencode-sync machines add --name "我的台式机"
./opencode-sync --data-dir /srv/opencode-sync machines add --name "我的笔记本"
./opencode-sync --data-dir /srv/opencode-sync machines add --name "Web 服务器"

# 打印 token_id 和 token（只显示这一次，抄进对应机器的 agent.yaml）
./opencode-sync --data-dir /srv/opencode-sync tokens create --machine "我的台式机"
./opencode-sync --data-dir /srv/opencode-sync tokens create --machine "我的笔记本"
```

`machines add` 会打印 `machine_id`，也抄进对应机器的 `agent.yaml`。

在服务器上写 `server.yaml`（`api_token` 是运维/查询 token，请换成足够长的随机串）：

```yaml
# server.yaml
addr: 192.168.1.10:8080
data_dir: /srv/opencode-sync
api_token: change-me-to-a-long-random-ops-token
pull_targets:
  - name: Web 服务器
    url: http://web-01:4096
    opencode_password: ""
    interval: 5m
```

启动服务器（监听 `addr`、启动 pull 调度、提供 API / MCP / Web 界面）：

```sh
./opencode-sync server --config server.yaml
```

按 Ctrl-C 或发送 SIGTERM 会优雅退出。

### 2. 有 agent 的机器（台式机/笔记本各一次）

在每台 push 机器上写 `agent.yaml`（`token` 与 `machine_id` 填各自对应的值）：

```yaml
# agent.yaml
server_url: http://192.168.1.10:8080
token: ocs_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
machine_id: <machines add 输出的 machine_id>
opencode_service_json: ~/.config/opencode/service.json
interval: 5m

# 可选：不读 service.json 时直接连 OpenCode HTTP 服务
# opencode_url: http://127.0.0.1:4096
# opencode_password: ""
# state_file: ~/.local/share/opencode-sync/agent-state.json
# hostname: ""
```

启动 agent：

```sh
./opencode-sync agent --config agent.yaml
```

agent 启动后立即扫描一次，之后按 `interval` 周期扫描；只 export 并 push `time.updated` 有变化的会话，重试和去重见设计文档。`opencode_service_json` 默认就是 `~/.config/opencode/service.json`。

### 3. 日常查询

远程命令需要 `--server` 和 `--token`（或环境变量 `OPENCODE_SYNC_SERVER` / `OPENCODE_SYNC_TOKEN`）：

```sh
export OPENCODE_SYNC_SERVER=http://192.168.1.10:8080
export OPENCODE_SYNC_TOKEN=<server.yaml 里的 api_token>

# 看机器状态（本地命令，读 data_dir）
./opencode-sync --data-dir /srv/opencode-sync machines list

# 会话列表、按机器过滤、正文搜索、查看会话
./opencode-sync sessions list --host "我的笔记本" --limit 20
./opencode-sync sessions search "登录"
./opencode-sync sessions list --host "Web 服务器"
./opencode-sync sessions show ses_xxx --host "我的笔记本"
```

归档校验与索引重建（本地命令，不需要 server 运行；重建不会碰 `state.db`）：

```sh
./opencode-sync --data-dir /srv/opencode-sync repo verify
./opencode-sync --data-dir /srv/opencode-sync repo rebuild
```

### 4. 还原会话

前提：目标机器上已有同一项目的代码副本（工具不搬运项目代码）。

```sh
# 还原到本机正在运行的 OpenCode（读取 ~/.config/opencode/service.json）
./opencode-sync --server "$OPENCODE_SYNC_SERVER" --token "$OPENCODE_SYNC_TOKEN" \
  restore ses_xxx --from "我的笔记本" --to local --location ~/proj

# 或还原到指定的 OpenCode HTTP 服务
./opencode-sync ... restore ses_xxx --from "我的笔记本" --to http://desktop:4096 --password ""
```

若目标已存在同 ID 会话或目录不存在，OpenCode 返回的错误会原样报出；本工具不会自动删除或改会话 ID。

### 5. Web 界面

浏览器打开 `http://192.168.1.10:8080/`，在右上角输入 `server.yaml` 里的 `api_token`（也就是 Ops Token），点击“保存并连接”。Token 保存在浏览器 `localStorage["opsToken"]`，后续 API 请求带 `Authorization: Bearer <token>`；遇到 401 会提示重新输入。

界面包含四个标签页：机器（display_name、machine_id、hostname、状态/失败次数、last_error）、会话（按机器过滤，列表显示标题/机器/session_id/更新时间/消息数）、会话详情（标题、元信息、逐条消息类型与扁平化文本/工具调用）、搜索（关键词 + 机器过滤）。界面是单个内嵌 HTML 文件，无外部 CDN/框架依赖。

### 6. MCP 客户端

服务器在 `http://<server>:8080/mcp` 提供 Streamable HTTP MCP（无状态），使用同一个 Ops Token 作为 Bearer token。示例客户端配置：

```json
{
  "mcpServers": {
    "opencode-sync": {
      "type": "http",
      "url": "http://192.168.1.10:8080/mcp",
      "headers": {
        "Authorization": "Bearer <OPS_TOKEN>"
      }
    }
  }
}
```

可用工具：`list_sessions`、`search_messages`、`get_session`、`session_stats`。

## v0.0.1 已做 / 未做

**已做**

- 单二进制：`server`、`agent`、`machines`、`tokens`、`sessions`、`restore`、`repo` 命令。
- 两条采集路径：服务器端 pull 调度器与各机器的 push agent，共用同一摄取/归档/索引路径。
- 内容寻址归档（`objects/` + 追加式 `manifest.jsonl`）与可重建 SQLite 索引（`index.db`）；运行状态单独存在 `state.db`。
- 运维 HTTP API（`/api/v1/...`）、只读 MCP（`/mcp`）、内嵌单页 Web 界面（`/`）。
- 中文/短词搜索（FTS5 trigram + 短查询 LIKE 回退）、会话还原与还原审计记录。
- 还原遇到冲突（如 409 已存在）原样报错，不自动删改会话 ID。

**未做（v0.0.1 明确延后）**

- `doctor` 诊断命令
- stdio MCP bridge（当前只有 Streamable HTTP MCP）
- pull target 配置热加载
- 已删除会话的传播/删除
- Web 界面分页（当前列表固定取前 100 条）
- 机器合并（machine merge）

## 安全说明

- **归档 JSON 未加密**：`objects/` 和 `manifest.jsonl` 保存的是 OpenCode 导出的完整会话原文，可能包含全部对话、代码片段、工具输入输出与命令结果。请限制数据目录和备份的访问权限。
- **Token 即凭据**：`server.yaml` 的 `api_token` 可读取全部归档并触发还原审计；agent token 可向对应机器写入归档。不要提交到 git，不要发到聊天/日志里；泄露后请更换。
- HTTP API/MCP/UI 默认走明文 HTTP。跨不可信网络请放在 TLS 反向代理或私有网络（如 WireGuard/Tailscale）之后，不要在公网裸露 `api_token`。
- 归档原文会被 Web 界面和 CLI 展示，服务端按不可信文本转义渲染；仍建议只给可信运维人员发放 Ops Token。
