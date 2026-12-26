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

修改 `server.yaml` 里的 `pull_targets`（增删目标、URL、密码、间隔）后，无需重启：发送 `kill -HUP <pid>` 即可热加载。新目标会重新绑定并立即开始拉取，旧目标协程会被取消并等待退出；`addr`、`data_dir`、`api_token` 是启动期不可变字段，改动会被拒绝且旧配置/旧目标继续运行；无效 YAML 或无法绑定的目标同样只报错不替换。加载结果会写到 stderr。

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

agent 启动后立即扫描一次，之后按 `interval` 周期扫描；只 export 并 push `time.updated` 有变化的会话，重试和去重见设计文档。`opencode_service_json` 默认就是 `~/.config/opencode/service.json`。每轮扫描前 agent 会用自身的 agent token 调 `GET /api/v1/agent/state`，把服务器索引中该机器各会话的最新 `time.updated` 只放入本轮内存态，用于跳过服务器已入库的会话；该查询失败时退回本地状态继续扫描，服务器端按 `(machine_id, hash)` 去重。本地状态文件只持久化本机 OpenCode 实际观测到的会话：如果某会话本地存在而服务器已有相同或更新版本，agent 只记录该本地观测、不重复 export；服务器对账得到的会话（例如机器合并或 token 重绑后服务器上属于目标机器、但本机 OpenCode 中并不存在的会话）永远不会写入本地状态文件，也不会成为删除候选，因此重启、状态文件丢失或机器合并后不会误删服务器上的其他会话。

**已删除会话的传播**：agent 的本地状态文件只包含本机 OpenCode 实际观测到的会话（服务器对账结果仅用于当轮跳过/更新判断，从不持久化）。agent 在成功拿到完整本地会话列表后，只对比这份本地观测状态；凡本地已不存在但本地状态里仍有的 session，会调用 `POST /api/v1/deletions`（agent token 鉴权，body `{"session_id":"..."}`）传播删除。成功后从本地状态文件移除并持久化；失败则保留状态、下次扫描重试，并在本轮返回包含失败数量的错误。本地状态文件丢失意味着更早的本地删除可能无法传播；状态文件新建时服务器上已有的会话不会进入本地状态，也不会被删除。服务器端把删除写成 `manifest.jsonl` 的追加 tombstone（`source:"delete"`、空 `hash`、`session_updated` 为删除时间）并移除索引中的 `sessions`/`messages`/`tool_calls` 与 FTS 行，因此列表、详情、搜索、统计和 MCP 不再显示该会话，但 `objects/` 原始归档与版本历史保留作备份，`repo verify` 仍会通过。之后同一会话若重新出现并可再次摄取，会恢复为 live 记录。pull 目标也做同样的事，但按来源归属限定范围：manifest 摄取记录新增可选 `source_id`（pull 为目标名，push 为空），索引 `sessions.source_owner` 据此记录 `pull:<target name>` 或 `push`，`repo rebuild` 从 manifest 完整恢复归属。只有在完整分页列表拉取成功后，源中缺失、索引中仍 live 且 `source_owner == "pull:<本目标名>"` 的会话才会被追加删除，后续轮询不会重复追加 tombstone；push 入库或其他 pull 目标拥有的会话永不被本目标删除。重命名 pull 目标会让旧目标名拥有的会话保持不动（目标名是归属键，避免误删）。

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

# 合并重复登记的机器：把 source 的数据/凭据/绑定并入 active target，并归档 source
./opencode-sync --data-dir /srv/opencode-sync machines merge "旧笔记本登记" "工作笔记本"

# 会话列表、按机器过滤、正文搜索、查看会话
./opencode-sync sessions list --host "我的笔记本" --limit 20
./opencode-sync sessions search "登录"
./opencode-sync sessions list --host "Web 服务器"
./opencode-sync sessions show ses_xxx --host "我的笔记本"
```

`machines list` 的 LAST_SEEN 以 RFC3339 显示（从未成功为 `-`）。远程 API/MCP 支持会话过滤与游标分页：`/api/v1/sessions` 接受 `machine`、`project_id`、`q`（标题关键词）、`from`/`to`（epoch 毫秒）与 `limit`/`offset`/`cursor`，有下一页时返回 `next_cursor`；`/api/v1/search` 接受 `q`、`machine`、`project_id`、`from`/`to`；搜索结果返回命中位置附近的有界片段（长消息不会整条返回，`get_session`/`/raw` 才是全文路径）。

`machines merge <source> <target>` 是本地管理命令：解析机器引用后要求 source/target 均为 active 且不同。它按顺序先向 `manifest.jsonl` 追加并 fsync 一条 `source:"merge"` 记录（含 `from_machine_id`/`into_machine_id`），再合并可重建索引，最后更新 `state.db`（agent token 与 pull_targets 绑定移到 target、pull/push 来源与 mode 取并集、source 置 `archived_at` 并保留历史行、名字可复用；还原审计 `restores` 保留原 `from_machine_id` 不随合并改写）。重复 `(machine_id, session_id)` 保留 `time_updated` 更新者（相等保留 target）并丢弃另一份 live 行，保留方的 `source_owner` 来源归属不变，较旧版本对象仍留在归档；FTS/搜索与统计同步更新。若中途失败会明确报告已完成到哪一步并提示重建索引。

归档校验、索引重建与诊断（本地命令，不需要 server 运行；重建不会碰 `state.db`；`repo rebuild` 会按 manifest 顺序重放普通摄取、删除 tombstone 与机器合并记录）：

```sh
./opencode-sync --data-dir /srv/opencode-sync repo verify
./opencode-sync --data-dir /srv/opencode-sync repo rebuild
./opencode-sync --data-dir /srv/opencode-sync doctor --service-json ~/.config/opencode/service.json
```

`doctor` 以 `ok:` / `warn:` / `error:` 行报告非破坏性检查：数据目录、manifest 可读性、`archive.Verify()` 对象哈希、`index.db` 可打开与 session 数、manifest 推断的 live session 数与索引是否一致（缺失 `index.db` 仅警告并提示 `repo rebuild`）、`state.db` 可打开与机器/token 数；可选 `--server` + `--token`（或环境变量）请求 `/api/v1/machines` 报告版本/机器数，不可达为 error；可选 `--config server.yaml` 复用其中 `data_dir`/`api_token`；本地 OpenCode 默认检查 `~/.config/opencode/service.json`（可用 `--service-json` 改路径），文件不存在只 `warn:` 跳过，存在则调用 `/api/info` 报告 hostname/version。任何 error 级检查失败都会以非零状态退出。

### 4. 还原会话

前提：目标机器上已有同一项目的代码副本（工具不搬运项目代码）。

```sh
# 还原到本机正在运行的 OpenCode（读取 ~/.config/opencode/service.json）
./opencode-sync --server "$OPENCODE_SYNC_SERVER" --token "$OPENCODE_SYNC_TOKEN" \
  restore ses_xxx --from "我的笔记本" --to local --location ~/proj

# 或还原到指定的 OpenCode HTTP 服务
./opencode-sync ... restore ses_xxx --from "我的笔记本" --to http://desktop:4096 --password ""
```

成功后 CLI 除了 `restored ...` 行，还会输出目标 OpenCode 返回的会话摘要（可用时打印 `target_id` / `target_title` / `target_parent_id`）供核对。若归档会话带 `parentID` 且导入失败，错误信息会附上提示：必须先还原父会话。若目标已存在同 ID 会话或目录不存在，OpenCode 返回的错误会原样报出；本工具不会自动删除或改会话 ID。`--from` 与 `--location` 两端空白会被去除；仅空白的 `--location` 视为未指定并沿用归档目录。还原审计记录优先使用服务器摘要中的规范 `machine_id`（摘要缺少时才回退到 `--from`）；审计写入失败只会向 stderr 打印 warning，不影响还原结果与退出码，导入失败路径的审计写入失败同样会警告。

### 5. Web 界面

浏览器打开 `http://192.168.1.10:8080/`，在右上角输入 `server.yaml` 里的 `api_token`（也就是 Ops Token），点击“保存并连接”。Token 保存在浏览器 `localStorage["opsToken"]`，后续 API 请求带 `Authorization: Bearer <token>`；遇到 401 会提示重新输入。

界面包含五个标签页：机器（display_name、machine_id、hostname、状态/失败次数、last_error、最近在线，并带“改名”按钮调用 `POST /api/v1/machines/{id}/rename`）、会话（按机器、标题关键词、project_id、起止时间过滤，列表显示标题/机器/session_id/更新时间/消息数，使用 `/api/v1/sessions?...&limit=50&cursor=` 游标分页：初始加载一页并记录 `next_cursor`，底部“加载更多 / Load more”按钮追加下一页，无下一页时禁用；更改机器/关键词/project/时间过滤会重置列表与游标，顶部显示已加载条数与空状态）、会话详情（标题、元信息、逐条消息类型与扁平化文本/工具调用）、搜索（关键词 + 机器过滤，显示片段结果）、统计（调用 `/api/v1/stats`，按机器/项目/模型聚合会话数、消息数、花费与 token）。机器筛选器（会话与搜索页）的选项值使用稳定的 `machine_id`，显示名仅作标签，避免同名机器或改名后歧义；遇到 409 歧义错误时错误提示会列出后端返回的 `candidates` 候选机器。界面是单个内嵌 HTML 文件，无外部 CDN/框架依赖。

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

如果 MCP 客户端只支持 stdio，可使用同一二进制的 `mcp` 子命令作为桥接：它连接服务器 `/mcp`（使用相同的 `--server`/`--token` 或 `OPENCODE_SYNC_SERVER`/`OPENCODE_SYNC_TOKEN`），把远端四个工具的名称、描述、输入 schema 注册到本地 stdio server 并原样转发参数、文本/图片等内容、`structuredContent` 与 `isError` 结果；stdout 只输出 JSON-RPC。客户端配置示例：

```json
{
  "mcpServers": {
    "opencode-sync": {
      "command": "opencode-sync",
      "args": ["mcp", "--server", "http://192.168.1.10:8080", "--token", "<OPS_TOKEN>"]
    }
  }
}
```

也可以改用环境变量 `OPENCODE_SYNC_SERVER` / `OPENCODE_SYNC_TOKEN` 而不在 args 里写 token。

## v0.0.1 已做 / 未做

**已做**

- 单二进制：`server`、`agent`、`machines`（add/rename/archive/merge/list）、`tokens`（create/list/revoke）、`sessions`、`restore`、`repo`、`doctor`、`mcp`（stdio 桥）命令。
- 两条采集路径：服务器端 pull 调度器（稳定 target→machine_id 绑定、按实际来源归纳 mode、完整分页列表后仅传播本目标 `pull:<target name>` 归属会话的删除、SIGHUP/`ReloadFromFile` 热加载 pull_targets）与各机器的 push agent（启动/每轮先与服务器索引状态在内存中对账、本地状态文件只持久化本机观测到的会话、本地删除传播且失败重试保留状态），共用同一摄取/归档/索引路径。
- 内容寻址归档（`objects/` + 追加式 `manifest.jsonl`，对象目录 fsync、撕裂尾部恢复与追加失败回滚；包含摄取记录、删除 tombstone 与机器合并记录）与可重建 SQLite 索引（`index.db`，按 manifest 顺序重放普通摄取/删除/合并）；运行状态单独存在 `state.db`。
- 运维 HTTP API（`/api/v1/...`，支持筛选、游标分页、机器改名、token 吊销立即生效、agent 删除上报 `POST /api/v1/deletions`）、只读 MCP（`/mcp`，含机器显示名与有界搜索片段）及 stdio MCP 桥（`mcp` 子命令，保留远端工具 schema 与结果）、内嵌单页 Web 界面（`/`，含机器/会话/详情/搜索/统计五页、改名、会话列表游标分页“加载更多”与筛选重置）。
- 中文/短词搜索（FTS5 trigram + 短查询 LIKE 回退，trim 与通配符转义）、会话还原（输出目标返回摘要、缺父会话提示）与还原审计记录。
- 还原遇到冲突（如 409 已存在）原样报错，不自动删改会话 ID。
- 诊断命令 `doctor`（数据目录/归档校验/索引与 manifest 一致性/state/server/本机 OpenCode，ok/warn/error 分级与非零退出）。
- 机器合并 `machines merge`（manifest 合并记录、索引按 `time_updated` 去重合并、state 凭据/绑定/模式并集与源机器归档，rebuild 可复现）。

**未做（v0.0.1 用户功能）**

- 无已知延后功能：v0.0.1 计划内用户功能均已实现。设计文档第 3 节列出的非目标（实时事件流、RBAC、TLS 终止、向 NAT 后机器自动推送还原任务等）仍不在本版本范围内。

## 安全说明

- **归档 JSON 未加密**：`objects/` 和 `manifest.jsonl` 保存的是 OpenCode 导出的完整会话原文，可能包含全部对话、代码片段、工具输入输出与命令结果。请限制数据目录和备份的访问权限。
- **Token 即凭据**：`server.yaml` 的 `api_token` 必填，可读取全部归档、调用改名/统计/还原审计等运维接口；agent token 只能向对应机器写入归档与读取该机器的 agent state。agent token 明文只在 `tokens create` 时显示一次，`state.db` 只存 SHA-256 哈希；`tokens list` 只显示 token_id、所属机器与创建/吊销时间，从不输出哈希或明文。泄露或机器下线后用 `tokens revoke <token-id>` 立即吊销（无需重启服务器，后续 ingest 请求返回 401）。不要提交 token 到 git，不要发到聊天/日志里。
- `api_token` 为空或 pull 目标缺少 `name`/`url` 时服务器拒绝启动；请使用足够长的随机 `api_token`。
- HTTP API/MCP/UI 默认走明文 HTTP。跨不可信网络请放在 TLS 反向代理或私有网络（如 WireGuard/Tailscale）之后，不要在公网裸露 `api_token`。
- 归档原文会被 Web 界面和 CLI 展示，服务端按不可信文本转义渲染；仍建议只给可信运维人员发放 Ops Token。
- **删除传播不等于物理擦除**：`POST /api/v1/deletions` 与 pull 删除只在清单追加 tombstone 并移除 live 索引行；`objects/` 与 `manifest.jsonl` 中的历史原文仍然保留，可被仍持有访问权的人或从归档恢复。需要真正清除敏感内容时应另行处理归档目录与备份。
- **机器合并的凭据影响**：`machines merge` 会把源机器的 agent token 与 pull_targets 绑定迁到目标机器并归档源机器；源机器原有未吊销 token 仍可用于向目标机器摄取/删除，吊销请用 `tokens revoke`。还原审计 `restores.from_machine_id` 保留历史 ID 不随合并改写。
