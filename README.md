# opencode-sync

把多台机器上的 OpenCode 会话归档到一个中心仓库，按机器/会话浏览与全文搜索，通过 CLI、MCP 或内嵌 Web 界面查询，并把任意归档会话还原到运行中的 OpenCode。

本版本为 **v0.0.1**，单二进制包含服务器、push agent、管理 CLI 和内嵌 Web 界面。

## 构建

需要 Go 1.27.5+（与 `go.mod` 中的 `go 1.27.5` 一致）。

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

`machines add` 会打印 `machine_id`，也抄进对应机器的 `agent.yaml`。默认 `--mode push`；也可显式指定 `--mode pull|push|both`，实际入库后服务器会按观察到的 pull/push 来源自动归纳 mode。机器名的修改命令 `machines rename <machine> <new-name>` 或 Web 界面“改名”按钮都不会改变 `machine_id`，历史会话与 pull 目标绑定保持稳定。

token 管理（查看元数据不会输出明文或哈希；吊销立即生效）：

```sh
# 列出全部 token，或只看某台机器
./opencode-sync --data-dir /srv/opencode-sync tokens list
./opencode-sync --data-dir /srv/opencode-sync tokens list --machine "我的台式机"

# 吊销某个 token（用 tokens create 输出的 token_id）
./opencode-sync --data-dir /srv/opencode-sync tokens revoke <token_id>
```

在服务器上写 `server.yaml`（`api_token` 必填，请换成足够长的随机串；为空时服务器启动即报错）：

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
    # 可选：绑定已登记的 machine_id；省略时按 name 确保机器并建立稳定绑定
    # machine_id: <existing-machine-id>
```

`api_token` 为空或 pull 目标缺少 `name`/`url` 时，`server.New`/启动阶段直接失败。每个 pull target 首次启动时会在 `state.db` 建立稳定的 `target name -> machine_id` 绑定；之后修改机器显示名或重启服务器不会换绑（YAML 里旧 target name 仍对应同一 `machine_id`），已归档的机器会在 pull 时明确报错。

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

agent 启动后立即扫描一次，之后按 `interval` 周期扫描；只 export 并 push `time.updated` 有变化的会话，重试和去重见设计文档。`opencode_service_json` 默认就是 `~/.config/opencode/service.json`。每轮扫描前 agent 会用自身的 agent token 调 `GET /api/v1/agent/state`，把服务器索引中该机器各会话的最新 `time.updated` 与本地状态文件按较大值合并（服务器索引优先、本地兜底）；该查询失败时退回本地状态继续扫描，服务器端按 `(machine_id, hash)` 去重。重启或本地状态文件丢失不会全量重推未变化的会话。

### 3. 日常查询

远程命令需要 `--server` 和 `--token`（或环境变量 `OPENCODE_SYNC_SERVER` / `OPENCODE_SYNC_TOKEN`）：

```sh
export OPENCODE_SYNC_SERVER=http://192.168.1.10:8080
export OPENCODE_SYNC_TOKEN=<server.yaml 里的 api_token>

# 看机器状态（本地命令，读 data_dir）；裸 machines 等价于 machines list
./opencode-sync --data-dir /srv/opencode-sync machines
./opencode-sync --data-dir /srv/opencode-sync machines list

# 改名（也可在 Web 界面机器表里点“改名”）
./opencode-sync --data-dir /srv/opencode-sync machines rename "我的笔记本" "工作笔记本"

# 会话列表、按机器过滤、正文搜索、查看会话
./opencode-sync sessions list --host "我的笔记本" --limit 20
./opencode-sync sessions search "登录"
./opencode-sync sessions list --host "Web 服务器"
./opencode-sync sessions show ses_xxx --host "我的笔记本"
```

`machines list` 的 LAST_SEEN 以 RFC3339 显示（从未成功为 `-`）。远程 API/MCP 支持会话过滤与游标分页：`/api/v1/sessions` 接受 `machine`、`project_id`、`q`（标题关键词）、`from`/`to`（epoch 毫秒）与 `limit`/`offset`/`cursor`，有下一页时返回 `next_cursor`；`/api/v1/search` 接受 `q`、`machine`、`project_id`、`from`/`to`；搜索结果返回命中位置附近的有界片段（长消息不会整条返回，`get_session`/`/raw` 才是全文路径）。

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

成功后 CLI 除了 `restored ...` 行，还会输出目标 OpenCode 返回的会话摘要（可用时打印 `target_id` / `target_title` / `target_parent_id`）供核对。若归档会话带 `parentID` 且导入失败，错误信息会附上提示：必须先还原父会话。若目标已存在同 ID 会话或目录不存在，OpenCode 返回的错误会原样报出；本工具不会自动删除或改会话 ID。

### 5. Web 界面

浏览器打开 `http://192.168.1.10:8080/`，在右上角输入 `server.yaml` 里的 `api_token`（也就是 Ops Token），点击“保存并连接”。Token 保存在浏览器 `localStorage["opsToken"]`，后续 API 请求带 `Authorization: Bearer <token>`；遇到 401 会提示重新输入。

界面包含五个标签页：机器（display_name、machine_id、hostname、状态/失败次数、last_error、最近在线，并带“改名”按钮调用 `POST /api/v1/machines/{id}/rename`）、会话（按机器、标题关键词、project_id、起止时间过滤，列表显示标题/机器/session_id/更新时间/消息数）、会话详情（标题、元信息、逐条消息类型与扁平化文本/工具调用）、搜索（关键词 + 机器过滤，显示片段结果）、统计（调用 `/api/v1/stats`，按机器/项目/模型聚合会话数、消息数、花费与 token）。界面是单个内嵌 HTML 文件，无外部 CDN/框架依赖。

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

可用工具：

- `list_sessions`：`machine`、`project_id`、`query`（标题关键词）、`from`/`to`（epoch 毫秒）、`limit`、`cursor`；返回会话摘要（含 `machine_display_name`/`machine_hostname`）与 `next_cursor` 游标分页。
- `search_messages`：`query`（自动 trim）、`machine`、`project_id`、`from`/`to`、`limit`；返回有界消息片段与机器显示名。
- `get_session`：`session_id`、`machine`；返回完整 export 文档与机器显示名（全文路径）。
- `session_stats`：`from`、`to`、`group_by`（`machine`/`project`/`model`）；按机器分组时 `key` 为机器显示名，并保留 `machine_id` 与 `machine_display_name`。

## v0.0.1 已做 / 未做

**已做**

- 单二进制：`server`、`agent`、`machines`、`tokens`（create/list/revoke）、`sessions`、`restore`、`repo` 命令。
- 两条采集路径：服务器端 pull 调度器（稳定 target→machine_id 绑定、按实际来源归纳 mode）与各机器的 push agent（启动/每轮先与服务器索引状态对账），共用同一摄取/归档/索引路径。
- 内容寻址归档（`objects/` + 追加式 `manifest.jsonl`，对象目录 fsync、撕裂尾部恢复与追加失败回滚）与可重建 SQLite 索引（`index.db`）；运行状态单独存在 `state.db`。
- 运维 HTTP API（`/api/v1/...`，支持筛选、游标分页、机器改名、token 吊销立即生效）、只读 MCP（`/mcp`，含机器显示名与有界搜索片段）、内嵌单页 Web 界面（`/`，含机器/会话/详情/搜索/统计五页与改名/筛选）。
- 中文/短词搜索（FTS5 trigram + 短查询 LIKE 回退，trim 与通配符转义）、会话还原（输出目标返回摘要、缺父会话提示）与还原审计记录。
- 还原遇到冲突（如 409 已存在）原样报错，不自动删改会话 ID。

**未做（v0.0.1 明确延后）**

- `doctor` 诊断命令
- stdio MCP bridge（当前只有 Streamable HTTP MCP）
- pull target 配置热加载
- 已删除会话的传播/删除
- Web 界面游标分页（当前列表固定取前 100 条；API/MCP 已支持游标分页）
- 机器合并（machine merge）

## 安全说明

- **归档 JSON 未加密**：`objects/` 和 `manifest.jsonl` 保存的是 OpenCode 导出的完整会话原文，可能包含全部对话、代码片段、工具输入输出与命令结果。请限制数据目录和备份的访问权限。
- **Token 即凭据**：`server.yaml` 的 `api_token` 必填，可读取全部归档、调用改名/统计/还原审计等运维接口；agent token 只能向对应机器写入归档与读取该机器的 agent state。agent token 明文只在 `tokens create` 时显示一次，`state.db` 只存 SHA-256 哈希；`tokens list` 只显示 token_id、所属机器与创建/吊销时间，从不输出哈希或明文。泄露或机器下线后用 `tokens revoke <token-id>` 立即吊销（无需重启服务器，后续 ingest 请求返回 401）。不要提交 token 到 git，不要发到聊天/日志里。
- `api_token` 为空或 pull 目标缺少 `name`/`url` 时服务器拒绝启动；请使用足够长的随机 `api_token`。
- HTTP API/MCP/UI 默认走明文 HTTP。跨不可信网络请放在 TLS 反向代理或私有网络（如 WireGuard/Tailscale）之后，不要在公网裸露 `api_token`。
- 归档原文会被 Web 界面和 CLI 展示，服务端按不可信文本转义渲染；仍建议只给可信运维人员发放 Ops Token。
