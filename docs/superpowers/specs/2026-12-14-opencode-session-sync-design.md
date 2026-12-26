# OpenCode Session Sync — 设计文档（初版）

日期：2026-12-14
状态：初版，待确认

## 1. 意图与理由

多台机器上散落的 OpenCode 会话需要三件事：

1. **备份防丢**：机器或其本地数据库出问题时，会话内容还在别处。
2. **统一分析**：把所有机器的会话收拢到一处，方便检索和统计，也方便 AI 客户端通过 MCP 跨机器查询。
3. **无损还原**：能将会话完整写回任意一台机器的 OpenCode 数据库，并重新打开续用。

借鉴 Prometheus 的分层思路做变形：进程内状态对应 OpenCode 的会话存储，exposition format 对应官方 export 文档，scrape 对应 pull，Pushgateway 对应“本机导出后 POST 到中心”。中心或本机都可以发起收集，最终走同一条入库通道。

## 2. 已确认的事实（设计地基）

以下结论来自对本机 OpenCode 2.5.0 的实测与官方文档，不是推测：

- **归档单位是官方 export 文档**：`GET /api/experimental/session/{id}/export` 返回 `SessionTransfer.Data`，即 `{info, messages}`。`info` 含会话 ID、项目 ID、目录 `location.directory`、标题、模型、花费、token、时间；`messages` 按序含文本、推理、工具调用。
- **还原走官方 import**：`POST /api/experimental/session/import` 接收同一份文档（可另给 `location` 改挂目录），由目标机器正在运行的 OpenCode 写回其数据库。
- **压缩不丢原文**：本机一条被自动压缩的长会话（931 条消息、压缩点前 868 条）导出后消息 ID 与片段数与数据库完全一致，压缩记录本身也在导出内。压缩只影响发给模型的上下文，不删除存储。
- **写入时截断是另一回事**：工具输出过长时 OpenCode 可能在写入会话时标记 `truncated`（本机 8042 个片段中 89 个）。导出照原样带出已存版本；这是 OpenCode 的存储行为，不是同步丢的。
- **导出不带三样东西**（用户已确认不进归档）：slug、文件快照（`/undo` 用的工作区快照）、收件箱（未送达的待投输入）。
- **导出正文没有设备标识**：机器身份由收集侧外加（正文原样保存）。`GET /api/info` 的 `hostname` 与版本只是机器的显示属性，不是主键——hostname 会改名、会重复，见附录 A。
- **整个 SQLite 不是归档格式**：服务运行中拷文件可能拷到半截；多台机器的库也无法合成一个。整库备份解决不了跨机器汇总。

尚未验证、动工前必须用小实验确认的事项见第 10 节。

## 3. 目标与非目标

### 目标（v1）

- Go 实现，单个二进制 `opencode-sync`，子命令分角色：`server`、`agent`、操作类子命令（见第 6 节）。
- 两种收集能力都支持，并共用同一入库路径：
  - **pull**：服务器按配置定时去各台 OpenCode 拉取有变化的会话。
  - **push**：每台机器上的 agent 定时导出本机有变化的会话，POST 到服务器。
- 增量：按会话 `time.updated` 比对，没变的会话不重复导出。
- 服务器带 MCP（HTTP）和内嵌 Web 界面；CLI 能列举、搜索、查看会话，并能执行还原。
- 归档可独立于服务器存活：拷贝归档目录即可备份/搬迁；索引可从归档重建。

### 非目标（v1 不做）

- 同步 slug、文件快照、收件箱；同步项目文件本身（仓库、代码仍归用户自己的版本管理与备份）。
- 实时事件流同步（不订阅 `/api/event`；只做周期性拉/推）。
- 向 NAT 后、只能出站的机器自动推送还原任务（v1 的还原由操作者在能同时连通服务器与目标的 CLI 上发起；agent 轮询领任务的模式留待后续）。
- 覆盖/删除目标机器上已存在的同 ID 会话；多用户 RBAC；服务器自带 TLS 终止（留给反向代理）。
- sanitize/脱敏管道（export 支持 `sanitize=true` 仅作了解；归档须完整才能还原，v1 不生成脱敏副本）。

## 4. 备选方案：A、C 与融合版

A 与 C 不在同一层：A 回答“谁在跑、数据怎么流动”，C 回答“归档以什么形态存放”。因此第三行融合版不是和稀泥，而是把两层的最优选择各取一段。

| 方案 | 形态 | 优点 | 代价 / 风险 |
|---|---|---|---|
| A. 中心服务器（数据库为主） | 服务器把会话存入自己的 SQLite（正文也在库里），pull/push 双路入库，MCP 与界面读库 | 实现路径最短；查询、统计、全文搜索顺手；调度探活集中 | 真相源是数据库文件，备份/搬迁绑死在库格式上；库损坏或格式升级时，文件级备份不直观 |
| C. 文件仓库（无长驻服务） | 各机器把 export JSON 推到共享目录/Git/S3，另有工具建索引，MCP 与界面直接读文件 | 归档即文件，拷贝/rsync/Git 即备份；格式透明，几十年后还能读 | 没有常驻进程就没有 pull 调度、探活、重试；摄取接口、增量判断、冲突处理要另造；MCP/界面宿主仍要自己解决，最终还是会长出一个服务器 |
| **A+C 融合版（推荐）** | A 的运行时（server/agent/CLI、pull 调度、push 摄取、MCP、界面）+ C 的存储底座（原始 JSON 按哈希落盘 + 清单追加日志为真相源，SQLite 只作可重建索引） | 同时拿到两边的长处：有调度、有统一查询面；归档可脱离服务器备份搬迁；索引坏了可重建；摄取去重天然按内容哈希 | 多一层“真相源文件 + 派生索引”的同步维护（清单追加与索引更新的顺序要写对，见 5.3）；比纯 A 多少量代码 |

被直接否掉的变体：只有 pull 无 agent（NAT/关机机器拉不到）；逐台直连 OpenCode 做分析（统一查询不成立）；整库文件镜像（运行中拷贝不安全、无法汇总）。

## 5. 融合版架构

### 5.1 组件总览

```text
每台机器的 OpenCode（后台服务，持有会话库）
   │  export / import / list / info
   ├── (pull) 服务器调度器定时拉 ──────┐
   └── (push) 本机 agent 导出后 POST ──┤
                                       ▼
                              摄取服务 ingest()
                                       │
                    ┌──────────────────┴──────────────────┐
                    ▼                                     ▼
          归档仓库（真相源）                    SQLite 索引（派生，可重建）
          原始 JSON 按哈希 + 清单                机器 / 会话元数据 / 全文搜索 / 统计聚合
                    └──────────────────┬──────────────────┘
                                       ▼
                              服务器（opencode-sync server）
                              ├── HTTP API（界面与 CLI 用）
                              ├── MCP over HTTP（路径 /mcp）
                              └── 内嵌 Web 界面
操作 CLI（同一二进制）: list/search/show、machines、restore、repo、doctor
还原: CLI 取归档原文 → 目标机器 import
```

### 5.2 归档仓库布局（C 底座）

```text
<data-dir>/
  objects/<xx>/<sha256>.json   # export 的 data 部分原文，一字不改；按内容哈希寻址，相同只存一份
  manifest.jsonl               # 只追加的摄取日志（见下）
  index.db                     # SQLite 派生索引；可删除，用 repo rebuild 从 objects+manifest 重建
  state.db                     # 运行态：机器登记（含 display_name）、token 哈希、还原审计；不参与 rebuild
```

- `index.db` 只装可由归档重建的表：`objects`、`session_versions`、`sessions`、`messages`、`messages_fts`、`tool_calls`。
- `state.db` 装不能从归档重建的运行态：`machines`、`agent_tokens`、`restores`。`repo rebuild` 只重建 `index.db`，绝不动 `state.db`。

- `objects/` 里的每个文件就是可直接交给 import 的文档（`{info, messages}`）。服务器停机、索引丢失时，这批文件拷走仍是完整归档。
- `manifest.jsonl` 每行一条摄取记录：
  `{"hash": "...", "session_id": "ses_...", "machine_id": "...", "hostname": "...", "project_id": "...", "directory": "...", "session_updated": <毫秒>, "exported_at": <RFC3339>, "source": "pull"|"push", "agent_version": "..."}`
- 机器身份只进 manifest 与索引，不进 objects 正文。稳定标识是 `machine_id`（服务器登记的 UUID），`hostname` 只是当时的显示快照。这对应 Prometheus 在抓取端贴 `instance` 标签、不改指标正文的做法，但比 Prometheus 多一层：instance 是地址派生的，我们的机器身份必须跨地址、跨改名稳定（附录 A）。

### 5.3 摄取（pull 与 push 的汇合点）

- **共同入口**：`ingest(machineID, source, transferData) -> hash`。pull 调度器和 push 接口都只调它，不存在两套存储逻辑。
- **步骤**：校验最小结构（`info.id`、`info.projectID`、`info.location.directory`、`messages` 为数组）→ 计算 SHA-256 → objects 中已有则跳过写文件（去重）→ **先追加 manifest 并 fsync，再更新 SQLite 索引**（索引更新失败可由 rebuild 修复；反之清单缺记录则归档有洞）。
- **版本**：同一 `(machine_id, session_id)` 内容变化产生新 hash 并追加新清单行；“最新版”由索引按 `session_updated` 最大者维护。旧版本对象保留（天然去重，成本低），便于回看与防误删。
- **相同会话 ID 不同机器**：视为不同来源分别记录（索引主键含 machine_id）；还原时指明来源机器，含糊时 CLI 报错让操作者选。会话 ID 本身是随机生成的，全局不保证唯一，归档不依赖它唯一。
- **活动会话**：pull/push 都可能在会话运行中导出，拿到的是导出瞬间快照；下一周期 `time.updated` 变化会再拉新版。已结束会话以最终版为准。

### 5.4 pull（服务器调度器）

- 服务器配置登记目标列表（OpenCode 地址、可选 token、每目标间隔）。
- 每周期：`GET /api/info` 探活并刷新该机器的显示 hostname/版本（身份按配置中的 `target_id → machine_id` 绑定，不按 hostname 或地址匹配）→ 分页 `GET /api/session` 取列表 → 对每个会话比对 `time.updated` 与索引中该来源最新记录 → 变化才 export 并 ingest。
- 状态学 Prometheus 的 `up`：每台机器记录最后成功时间、连续失败次数、最近错误，界面与 `machines` 命令可查；失败不中断其他目标，退避重试。
- 会话列表默认只返回最新 50 条（官方 API 说明），调度器必须用游标把全部页拉完，不能只看第一页。

### 5.5 push（本机 agent）

- agent 在会话所在机器上运行，配置：服务器地址与摄取 token、本机 OpenCode 地址（或发现方式）、扫描间隔。
- 周期与 pull 相同逻辑：探活 → 列表 → 比对 → 只导出变化者 → `POST /api/v1/ingest {machine_id, hostname, source:"push", data:{...}}`，其中 `machine_id` 由服务器凭 agent token 解析，agent 自报的 hostname 只作显示刷新（附录 A）。
- 服务器不可达时本周期放弃并下周期重试；不做本地持久队列。理由：会话原文仍在本机 OpenCode 库里（库的下一步备份不在本工具职责内），export 幂等，下周期自然补齐；需要防“机器在推送前丢库”的场景，后续可加本地队列。
- agent 在本机的状态（各会话最后推送的 updated/hash）以服务器索引为准优先、本地状态文件兜底：重启后先向服务器查一次，避免全量重导出。

### 5.6 还原（restore）

- 命令：`opencode-sync restore <session-id> [--from <machine>] [--to <opencode-url>|local] [--location <dir>]`，其中 `<machine>` 按附录 A.1 的引用解析（display_name 优先）。
- 流程：从归档选定版本原文 → 目标 `POST /api/experimental/session/import`（默认沿用原文 `location.directory`；换机器目录不存在时可用 `--location` 改挂）→ 目标已存在同 ID 会话返回 409 时，CLI 原样报错，**不自动删、不自动改 ID**（改 ID 涉及父子会话与 fork 关系，v1 不猜）。
- 父子会话：import 要求父会话先存在。v1 遇到带 `parentID` 的会话若目标缺父会话则报错并提示先还原父会话；批量还原按依赖排序留待后续。
- 还原后不回写归档（归档已持有该版本）；CLI 输出目标返回的会话信息供核对。

### 5.7 服务器：API 与界面

- HTTP API（供界面/CLI，JSON）：机器列表与状态、会话列表（按机器/项目/时间/关键词过滤，游标分页）、会话原文、消息搜索、统计聚合（每台/每项目/每模型的 token 与花费）。
- Web 界面内嵌于二进制（`go:embed` 静态产物），v1 页面：机器状态、会话列表、会话详情（消息与工具调用展开）、全文搜索、统计概览。构建方式（前端框架与构建链）留给实现计划选定，原则是产物进仓库、服务器只管托管。
- 服务器监听地址可配（默认只绑本机或局域网地址由配置决定，见第 8 节）。

### 5.8 MCP（服务器，HTTP）

在服务器上以 Streamable HTTP 形式提供（路径 `/mcp`），工具面 v1 定为四个，全部读归档（索引 + 原文），不回查各机器：

| 工具 | 输入 | 返回 |
|---|---|---|
| `list_sessions` | machine（display_name/hostname/ID，按附录 A.1 解析）、project_id、时间范围、关键词、游标 | 会话摘要列表（标题、目录、时间、模型，均带机器显示名） |
| `search_messages` | 关键词、过滤条件 | 命中消息片段（带会话与时间定位） |
| `get_session` | session_id、来源 machine（同上解析） | 完整 export 文档 |
| `session_stats` | 时间范围、分组维度 | token 与花费聚合（按机器/项目/模型） |

可选：CLI 子命令 `mcp` 提供 stdio 桥（本机 MCP 客户端只支持 stdio 时用），转发到服务器 `/mcp`。是否进 v1 由实现计划按成本定，不阻塞主线。（已在 v0.0.1 实现，见附录 C。）

## 6. 命令行形态（同一二进制）

是的，客户端与服务器都由命令行直接启动，`opencode-sync` 一个二进制承担全部角色：

```sh
opencode-sync server  --config server.yaml      # 中心：pull 调度 + 摄取 + API + MCP + 界面
opencode-sync agent   --config agent.yaml       # 本机：push，或纯 pull 机器上的探活替身不装
opencode-sync sessions list --host <machine>              # <machine> = display_name / hostname / machine_id 前缀，见附录 A.1
opencode-sync machines rename <machine> "新名字"          # 改机器显示名，不断链
opencode-sync sessions search "<关键词>"
opencode-sync sessions show <session-id>
opencode-sync machines                          # 各机器最后成功时间与错误
opencode-sync restore <session-id> --to local   # 还原到本机 OpenCode
opencode-sync repo rebuild                      # 从 objects+manifest 重建索引
opencode-sync repo verify                       # 校验每个对象哈希与清单一致
opencode-sync doctor                            # 探活本机 OpenCode / 服务器连通性
```

配置用 YAML（服务器：监听、数据目录、token、pull 目标与间隔；agent：服务器地址/token、本机 OpenCode 地址、间隔），命令行 flag 与环境变量可覆盖关键项。默认数据目录放在用户数据目录下（如 `~/.local/share/opencode-sync/`），具体路径实现计划定。

## 7. 数据与隐私

- 归档含完整对话、推理与工具输出，敏感度等同于各台机器的会话库本身。服务器侧的访问控制默认见第 8 节；MCP 的 `search_messages` 只返回片段，`get_session` 才是全文。
- 索引库含全文搜索倒排（FTS），与原文同等敏感；`repo rebuild` 可重建，删除索引不等于销毁数据。
- 工具输出在源头被 OpenCode 截断（`truncated`）的部分，归档无法恢复，搜索结果可能不含被截断的尾部。

## 8. 安全模型（v1，故意做薄）

- 摄取接口、API、MCP 都要求 Bearer token：服务器一个运维 token（界面/CLI/MCP 用），agent 与 pull 目标各用独立 token 以便单台吊销。token 只存配置/环境变量，不进归档仓库。
- 监听默认绑 `127.0.0.1`；跨机器使用时由配置改绑局域网地址，并建议前置反向代理做 TLS（服务器自身不做 TLS 终止为 v1 非目标）。
- pull 目标的 token 若 OpenCode 需要认证则透传；具体认证方式依赖第 10 节实验结论。
- 不做用户体系、RBAC、审计日志。个人多机自用场景下这是合适的薄层；团队部署时再补。

## 9. 失败模式

| 情形 | 行为 |
|---|---|
| 某台 OpenCode 不可达（pull） | 该目标 `up=0` 式状态更新，退避；其他目标照常 |
| 会话运行中被导出 | 得到中间快照；下周期变化后自动补新版本 |
| 服务器宕机时 agent 推送 | 本周期失败，下周期重试；无本地丢失（原文仍在本机库） |
| 摄取中途崩溃 | 顺序保证：先落对象与清单（fsync）后更索引；索引缺失由 `repo rebuild` 修复，清单缺失不可能出现于“索引已有” |
| 对象文件损坏/被改 | `repo verify` 按哈希检出；该版本不可还原，CLI 明确报错 |
| 还原冲突（目标已存在） | import 返回 409，CLI 报错退出，不自动处理 |
| 会话所属目录在目标不存在 | 用 `--location` 改挂；不改挂时依赖 import 对目录的校验结果，报错透传 |

## 10. 动工前必须验证的实验（spike，进实现计划前）

1. **导入往返**：取一条已结束会话 export → 用独立 OpenCode 实例（独立端口/数据目录）import → 再 export，逐条核对消息 ID、片段类型与数量、info 关键字段。目标机器已存在同 ID 时确认 409 行为。
2. **大会话导入**：本机约 5.8MB 的已压缩长会话 import 是否有体积/超时限制；若有限制，设计需有分片或明确的失败提示。
3. **本机 OpenCode 的访问方式（agent 的关键未知）**：后台服务的发现与认证——直接 HTTP（端口与 token 来源）是否可行，还是 agent 必须借 `opencode api` 子命令完成 list/export（有子进程代价但稳）。two 条路各测一次再选。
4. **MCP 库选型**：Go 官方 MCP SDK 的 Streamable HTTP 支持与工具注册方式，确认与第 5.8 节工具面匹配（纯实现细节，选型结果进实现计划，不回改设计）。

实验 1、2 不通过则回到设计层重议（例如归档改走整库快照的混合路线）；3 影响 agent 实现形态但不改总体架构。

## 11. 测试要点（供实现计划展开）

- 摄取去重、版本追加、清单与索引一致性、`repo rebuild/verify` 往返。
- pull 调度器对假 OpenCode 服务器（分页列表、updated 变化、单目标故障）的行为。
- push agent 对假服务器的增量与重试；以及对真实本机 OpenCode 的冒烟（实验 3 选型后）。
- restore 往返集成测试：真 OpenCode 实例上“导出→归档→导入→再导出”消息级一致（本机真实环境跑，CI 可跳过并注明）。
- MCP 四个工具的契约测试；界面主要页面可用性冒烟。

## 12. 留给实现计划定的（builder 的决定，本文不锁死）

- 前端技术栈与构建方式（产物必须可 `go:embed`）；SQLite 驱动与 FTS5 用法；MCP 具体 SDK。
- 配置文件字段的最终命名与默认数据目录；日志格式。
- 会话原文在 objects 中的确切文件命名（哈希前缀目录深度）；清单行是否再加校验和。
- agent 与本机 OpenCode 的最终访问方式（由实验 3 结果决定，这是“已授权留白”，不是设计缺口）。

## 13. 与 Prometheus 的对应（理解锚点，非实现要求）

| Prometheus | 本方案 |
|---|---|
| 进程内注册表（指标当前值） | 各机器 OpenCode 的会话库 |
| exposition format 文本 | export 的 `{info, messages}` JSON |
| scrape（pull） | 服务器调度器 pull |
| Pushgateway 缓存 + 再被 scrape | agent 先 export 再 POST 到服务器摄取接口；不同的是本工具的“网关”直接落归档，没有“再被拉一次” |
| 抓取端贴 `job/instance` 标签 | 收集端外加 machine_id（稳定）+ hostname 快照（显示），不改会话正文 |
| `up` 健康指标 | 每台机器最后成功时间与错误状态 |

差别记牢：Prometheus 的指标是采样快照，丢一次可接受；会话归档要的是最终完整版，所以增量判断、版本保留与摄取幂等在本文里比 Prometheus 更受重视。

## 附录 A. 机器区分与 SQLite 索引表设计

### A.1 怎么区分上报机器

一台机器在归档里的身份是服务器登记的 **`machine_id`（UUID）**，不是 hostname、不是 IP、不是会话 ID。`machine_id` 只作内部主键，**不直接给人使用**；给人看和操作的一律是可自命名的 `display_name`（见下）。

| 标识 | 稳定性 | 作用 |
|---|---|---|
| `machine_id` | 稳定，终身不变 | 所有归档记录的机器主键；`(machine_id, session_id)` 唯一定位一份会话来源 |
| `hostname` | 会改名、会重复、会随容器变化 | 仅显示与筛选；每次摄取把当时的值记进 manifest 行，改名不断链 |
| agent token | 绑定一台机器，可吊销 | push 时服务器凭 token 解析出 `machine_id`，agent 自报的 hostname 不参与身份判定，只刷新显示名 |
| pull 的 `target_id` | 配置里的人工稳定名 | pull 目标在服务器配置中登记一次、绑定一个 `machine_id`；地址变了只改配置里的 URL，不换身份 |

登记方式（v1）：操作者在服务器上建机器时**必须给名**并生成 token（token 只存哈希，见 A.2 的 `agent_tokens`）：`server machines add --name "我的台式机"`、`server tokens create --machine "我的台式机"`。把 `machine_id + token + 服务器地址` 放进该机 agent 配置（agent 配置里另存一份 `display_name` 仅作本地提示，服务器记录为准）。pull 目标在 YAML 里写 `name: "Web 服务器"` 与 URL，target_id 即绑定到这个名字对应的 `machine_id`。agent 重装丢失配置即新建机器记录——初版不做机器合并，界面提示同 hostname 的重复登记（v0.0.1 后续已补 `machines merge`，见附录 C）。

改名：`opencode-sync machines rename <machine> "新名字"` 或界面上直接改；改的是 `display_name` 一行，不动 `machine_id`，历史会话记录跟随新名显示（清单里的 `hostname_snapshot` 保留当时 hostname，不保留旧显示名，需要考据以 hostname 快照和 ingest 时间为准）。

引用解析：所有要指明机器的操作入口（CLI `--host/--from`、MCP 的 `machine` 参数、界面的筛选器）接受同一个参数，解析顺序为：精确 `machine_id` → 精确 `display_name` → 精确 `hostname` → 唯一前缀；多义时报错并列出候选，不猜。界面始终以 `display_name` 为主标题、hostname 为副标题、`machine_id` 前 8 位为角标（三者一起出现，不靠 UUID 区分两台“未命名”机器）。

每行 manifest 与每行 `session_versions` 都同时带 `machine_id`（身份）与当时的 `hostname` 快照，因此事后能回答“这份内容当时是从哪台机器、它当时叫什么名字采来的”。

### A.2 SQLite 表（`state.db` 运行态 + `index.db` 派生索引）

约定：时间一律 INTEGER 毫秒；开启 WAL 与外键约束；pull 目标配置留服务器 YAML，token 明文只在创建时展示一次。`machines`、`agent_tokens`、`restores` 在 `state.db`（不可重建，运维数据）；其余表在 `index.db`（可删可重建，`repo rebuild` 只动它）。

**`machines`**（`state.db`）——机器登记册，一台机器一行。

| 字段 | 类型 | 说明 |
|---|---|---|
| `machine_id` | TEXT PK | UUID，身份主键（不给人用） |
| `display_name` | TEXT NOT NULL | 用户自命名的机器名（界面/CLI/MCP 的主标识，可改名）；未退役机器间唯一（下划线不敏感唯一索引实现于迁移中，退役后名字可复用） |
| `hostname` | TEXT NOT NULL | 最近一次从 `/api/info` 看到的系统主机名（不唯一，仅副标题） |
| `archived_at` | INTEGER | 退役时间，NULL=在役；退役机器不再出现在默认筛选里，名字可复用 |
| `opencode_version` | TEXT | 最近一次 `/api/info` 的版本 |
| `mode` | TEXT NOT NULL | `pull` / `push` / `both`，由实际摄取来源归纳 |
| `created_at` | INTEGER NOT NULL | 登记时间 |
| `last_seen_at` | INTEGER | 最后一次探活或摄取成功时间 |
| `last_error` | TEXT | 最近错误，成功时清空 |
| `consecutive_failures` | INTEGER NOT NULL DEFAULT 0 | 连续失败次数（探活退避与界面告警用） |

索引：`hostname`；`display_name` 的大小写不敏感唯一索引（仅 `archived_at IS NULL` 行）。

**`objects`**——归档对象登记，对应 `objects/<xx>/<hash>.json`。

| 字段 | 类型 | 说明 |
|---|---|---|
| `hash` | TEXT PK | 内容 SHA-256 |
| `bytes` | INTEGER NOT NULL | 文件字节数 |
| `created_at` | INTEGER NOT NULL | 首次落盘时间 |

**`session_versions`**——摄取流水，镜像 `manifest.jsonl` 一行一记录。

| 字段 | 类型 | 说明 |
|---|---|---|
| `ingest_id` | INTEGER PK AUTOINCREMENT | 清单顺序 |
| `hash` | TEXT NOT NULL FK→`objects.hash` | 内容 |
| `machine_id` | TEXT NOT NULL FK→`machines.machine_id` | 来源机器 |
| `session_id` | TEXT NOT NULL | 会话 ID（机器内唯一，不假设全局唯一） |
| `hostname_snapshot` | TEXT | 摄取当时该机的显示名 |
| `source` | TEXT NOT NULL | `pull` / `push` |
| `session_updated` | INTEGER NOT NULL | 该版本会话 `info.time.updated` |
| `exported_at` | INTEGER NOT NULL | 本次摄取时间（毫秒），清单行 RFC3339 与此对应 |
| `agent_version` | TEXT | 采集程序版本 |

唯一约束：`(machine_id, hash)`——同一机器同一内容不重复记流水。索引：`(machine_id, session_id, session_updated DESC)`、`(hash)`。

**`sessions`**——最新版指针加元数据，一 `(machine_id, session_id)` 一行；分析查询的主表。

| 字段 | 类型 | 说明 |
|---|---|---|
| `machine_id` | TEXT NOT NULL | 主键一半 |
| `session_id` | TEXT NOT NULL | 主键另一半 |
| `project_id` | TEXT | 来自 `info.projectID` |
| `directory` | TEXT | 来自 `info.location.directory` |
| `subpath` | TEXT | 子目录会话才有，可空 |
| `title` | TEXT | `info.title` |
| `parent_id` | TEXT | 父会话（subagent 子会话才有） |
| `agent` | TEXT | 会话主 agent |
| `model_id` / `model_provider` | TEXT | 拆自 `info.model` |
| `outcome` | TEXT | `succeeded/failed/interrupted` |
| `cost` | REAL NOT NULL DEFAULT 0 | 累计花费（美元） |
| `tokens_input` / `tokens_output` / `tokens_reasoning` / `tokens_cache_read` / `tokens_cache_write` | INTEGER NOT NULL DEFAULT 0 | 累计 token |
| `time_created` / `time_updated` / `time_busy` / `time_idle` / `time_viewed` / `time_archived` | INTEGER | 来自 `info.time`（毫秒） |
| `latest_hash` | TEXT NOT NULL FK→`objects.hash` | 最新版对象 |
| `message_count` / `part_count` | INTEGER NOT NULL DEFAULT 0 | 摄取时计数，校验与界面用 |
| `last_ingested_at` | INTEGER NOT NULL | 本行更新时间 |

索引：`(machine_id, time_updated DESC)`、`(project_id)`、`(directory)`、`(time_updated DESC)`。

**`messages`**——最新版消息展开，仅供搜索与统计，不存第二份真相。

| 字段 | 类型 | 说明 |
|---|---|---|
| `rowid` | INTEGER PK AUTOINCREMENT | 供 FTS 外部内容表绑定 |
| `machine_id` / `session_id` / `message_id` | TEXT NOT NULL | 唯一约束三者组合 |
| `seq` | INTEGER NOT NULL | 在会话中的顺序 |
| `type` | TEXT NOT NULL | `user/assistant/system/synthetic/compaction/...` |
| `time_created` | INTEGER | 消息时间 |
| `agent` / `model_id` | TEXT | 助手消息才有 |
| `text` | TEXT NOT NULL DEFAULT '' | 压平文本：user 全文、assistant 正文；工具消息压入工具名与输入摘要 |
| `has_tool` | INTEGER NOT NULL DEFAULT 0 | 是否含工具调用 |
| `cost` / `tokens_input` / `tokens_output` | REAL / INTEGER | 助手消息粒度的花费/tokens（细粒度统计用） |

新版本摄取时在同一事务内删除该 `(machine_id, session_id)` 的旧行再插入新行。索引：`(session_id, seq)`、`(machine_id, time_created)`。

**`messages_fts`**——FTS5 虚拟表（外部内容，指向 `messages.rowid`）：

`CREATE VIRTUAL TABLE messages_fts USING fts5(text, content='messages', content_rowid='rowid', tokenize='trigram')`（分词器选型为实现细节，中文检索优先选 trigram 类；以中文子串能搜到为准验收）。

**`tool_calls`**——工具粒度，供统计与界面展开；样板从最新版 content 中 `type=tool` 的片段拆出。

| 字段 | 类型 | 说明 |
|---|---|---|
| `machine_id` / `session_id` / `message_id` / `ordinal` | TEXT/TEXT/TEXT/INTEGER | 复合主键 |
| `tool_name` | TEXT NOT NULL | 如 `websearch`、`shell` |
| `status` | TEXT | `completed` 等 |
| `time_created` | INTEGER | 调用时间 |
| `truncated` | INTEGER NOT NULL DEFAULT 0 | 源头是否被 OpenCode 截断 |

索引：`(tool_name)`、`(machine_id, session_id)`。

**`agent_tokens`**（`state.db`）——push 凭据的哈希登记。

| 字段 | 类型 | 说明 |
|---|---|---|
| `token_id` | TEXT PK | 供 CLI 显示与吊销 |
| `machine_id` | TEXT NOT NULL FK→`machines.machine_id` | 绑定的机器 |
| `token_hash` | TEXT NOT NULL UNIQUE | token 的 SHA-256，明文只出现一次（交付时） |
| `created_at` | INTEGER NOT NULL | |
| `revoked_at` | INTEGER | 非空即吊销 |

摄取接口凭 token 解出 `machine_id` 后才放行；token 不进 manifest。

**`restores`**（`state.db`）——还原审计流水（操作类记录，与摄取无关）。

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | INTEGER PK AUTOINCREMENT | |
| `session_id` / `from_machine_id` / `hash` | TEXT | 还原了哪份内容 |
| `to_target` | TEXT NOT NULL | 目标 OpenCode 地址或 `local` |
| `time` | INTEGER NOT NULL | 操作时间 |
| `result` | TEXT NOT NULL | `ok` / 错误摘要 |

不设独立的 pull 状态表：每台 `pull` 机器的探活结果写回 `machines.last_seen_at/last_error/consecutive_failures`，目标清单与间隔在服务器配置（YAML）里，多一台机器改配置，不改表结构。

## 附录 B. 架构详解与完整使用流程

### B.1 部署拓扑（谁在哪、谁跟谁说话）

```mermaid
flowchart LR
    subgraph M1["机器 A · 台式机"]
        OC1["OpenCode 后台服务<br/>127.0.0.1:4096"]
        AG1["opencode-sync agent"]
    end
    subgraph M2["机器 B · 笔记本（NAT 后面）"]
        OC2["OpenCode 后台服务"]
        AG2["opencode-sync agent"]
    end
    subgraph M3["机器 C · Web 服务器（只装 OpenCode）"]
        OC3["OpenCode 后台服务"]
    end
    subgraph SRV["中心服务器 · NAS"]
        S["opencode-sync server<br/>拉取调度 / 摄取 / API / MCP / 界面"]
        R[("归档仓库<br/>objects/ + manifest.jsonl<br/>+ index.db")]
    end
    OC1 -->|list / export| AG1
    AG1 -->|"POST /api/v1/ingest（push）"| S
    OC2 -->|list / export| AG2
    AG2 -->|"POST /api/v1/ingest（push，只能出站）"| S
    S -->|"GET list / export（pull）"| OC3
    S --> R
    U["你：浏览器 / CLI / AI 客户端（MCP）"] -->|"界面 / 命令"| S
    S -->|"restore 时 POST import"| OC1
```

要点：pull 只有服务器能发出的那一跳（服务器 → 机器 C）；push 只有 agent 能发出的那一跳（机器 A/B → 服务器）。还原是操作者发起的第三跳（服务器或 CLI → 目标 OpenCode 的 import），不在周期调度里。

### B.2 服务器内部（一个进程，四个协作者共用 ingest）

```mermaid
flowchart TD
    PULL["pull 调度器<br/>定时探活 + 列会话 + 比对 updated"] --> ING
    PUSH["摄取接口 POST /api/v1/ingest<br/>凭 token 解析 machine_id"] --> ING
    ING["ingest() 共同入口<br/>校验 → 算哈希 → 写 objects → 追加 manifest → 更索引"] --> REPO[("归档仓库<br/>objects/ + manifest.jsonl")]
    ING --> IDX[("index.db<br/>machines / sessions / messages / FTS / tool_calls")]
    IDX --> API["HTTP API"]
    IDX --> MCP["MCP /mcp<br/>list_sessions 等四工具"]
    REPO -->|"get_session 原文"| MCP
    API --> UI["内嵌 Web 界面"]
    API --> CLI["CLI sessions / machines / restore"]
    RB["repo rebuild"] -.->|"从 objects+manifest 重建"| IDX
```

索引（`index.db`）随时可删，`repo rebuild` 按 manifest 顺序回放重建；原文文件从不被索引反向改写。

### B.3 pull 时序（服务器 → 机器 C）

```mermaid
sequenceDiagram
    participant S as 服务器调度器
    participant C as 机器 C OpenCode
    participant DB as index.db
    S->>C: GET /api/info（探活，取 hostname/版本）
    C-->>S: hostname, version
    S->>DB: 更新 machines 显示信息与 last_seen
    S->>C: GET /api/session（游标拉全量列表）
    C-->>S: 会话摘要（含 time.updated）
    loop 仅 updated 变了的会话
        S->>C: GET export
        C-->>S: {info, messages}
        S->>S: ingest(machine_C, pull, data)
    end
    Note over S,DB: 没变的会话不导出；失败只记该机状态，下周期退避重试
```

### B.4 push 时序（机器 B 的 agent → 服务器，NAT 后可用）

```mermaid
sequenceDiagram
    participant A as 机器 B agent
    participant B as 机器 B OpenCode
    participant S as 服务器
    loop 每轮扫描
        A->>B: GET /api/session（本地列表）
        B-->>A: 会话摘要
        A->>A: 与上次推送状态比对（本地状态 + 服务器 sessions 表）
        alt 有变化的会话
            A->>B: GET export
            B-->>A: {info, messages}
            A->>S: POST /api/v1/ingest（Bearer agent-token）
            alt token 有效且结构通过
                S->>S: ingest(machine_B, push, data)：落盘 + 清单 + 索引
                S-->>A: 200 {hash}
            else 服务器不可达或拒绝
                S-->>A: 失败
                A->>A: 本轮放弃，下轮重试（原文仍在本机 OpenCode 库）
            end
        end
    end
```

去重在服务器侧按 `(machine_id, hash)`，agent 侧状态只是省流量的优化；agent 状态丢了最坏是全量重 export 一次，服务器逐个比哈希跳过，不会写出重复归档。

### B.5 还原时序（在台式机上续用笔记本的会话）

```mermaid
sequenceDiagram
    participant U as 你在台式机
    participant CLI as opencode-sync CLI
    participant S as 服务器
    participant OC as 台式机 OpenCode
    U->>CLI: restore ses_xxx --from "笔记本" --to local --location ~/proj
    CLI->>S: 取该会话最新版原文（按来源机器）
    S-->>CLI: {info, messages}
    CLI->>OC: POST /api/experimental/session/import
    alt 导入成功
        OC-->>CLI: Session.Info
        CLI-->>U: 输出标题/目录，提示用原会话 ID 打开
    else 409 会话已存在 / 父会话缺失 / 目录不存在
        OC-->>CLI: 错误
        CLI-->>U: 原样报错并提示处理，不自动删也不自动改 ID
    end
```

### B.6 完整例子：三台机器的一天

设定角色：中心服务器在家里 NAS（`nas-01`，局域网地址 `192.168.1.10:8080`，绑该地址）；台式机 `我的台式机` 与笔记本 `我的笔记本` 各跑 agent（push），笔记本在公司 NAT 后；Web 服务器 `web-01` 只被服务器 pull。三台机器上的项目代码靠你平时的 Git 同步，**本工具不搬代码**。

**第 0 步（一次性，约 5 分钟）：建服务与三台机器**

```sh
# 在 NAS 上，首次启动并建机器+token（名字由你定）
opencode-sync server init --data-dir /srv/opencode-sync --addr 192.168.1.10:8080
opencode-sync server machines add --name "我的台式机"
opencode-sync server machines add --name "我的笔记本"
opencode-sync server machines add --name "Web 服务器"
opencode-sync server tokens create --machine "我的台式机"   # 打印 machine_id + token，抄进台式机配置
opencode-sync server tokens create --machine "我的笔记本"
opencode-sync server --config server.yaml   # 里面写 web-01 的 pull 目标 URL 与间隔
```

**第 1 步（每台有 agent 的机器，各一次）：装并启动 agent**

```sh
# 台式机与笔记本上分别执行（token 各自不同，machine_id 各自对应）
opencode-sync agent --config agent.yaml
# agent.yaml 含：server_url=http://192.168.1.10:8080、machine_id=<本机登记ID>、token=<本机token>、本机 OpenCode 地址、扫描间隔=5m
```

启动后任意一端执行 `opencode-sync machines` 应看到三台机器，后两台为最近推送/拉取成功状态。Web 服务器若为红色（`last_error` 非空），多半是地址或 token 配错，按 `doctor` 输出查。

**第 2 步（日常）：照常在各台机器用 OpenCode**

你在笔记本上开会话「修复登录 bug」，改了十轮。agent 每 5 分钟扫到 `time.updated` 变了就 export 推送；NAS 的归档里随即多出 `(我的笔记本, ses_xxx)` 的新版本。你换到台式机打开界面，机器筛选中选「我的笔记本」，能看到这条会话出现，点开能看到每条消息与工具调用。

**第 3 步（统一分析）：两种用法，任选**

- 界面/CLI：`opencode-sync sessions search "登录"` 搜正文；`sessions list --host "Web 服务器"` 只看该机；统计页看各机器 token 与花费。
- AI 客户端：如果你的 OpenCode 或别的 MCP 客户端支持远程 MCP，把服务器的 `http://192.168.1.10:8080/mcp` 加上运维 token 配进去，然后对它说“总结三台机器上和登录有关的会话，并比较各花了多少钱”——它会先 `search_messages` 再按需 `get_session` / `session_stats`，全程查 NAS 归档，不逐台连 OpenCode。

**第 4 步（还原续用）：在台式机上把笔记本的会话接着用**

前提：台式机上已有同一仓库的本地副本（代码不在归档里）。

```sh
opencode-sync restore ses_xxx --from "我的笔记本" --to local --location /home/aj002th/Work/myproj
```

CLI 输出目标返回的会话信息后，在台式机 OpenCode 里用同一个会话 ID 打开即可继续对话；发一条新消息验证上下文在（它能引用笔记本上聊过的内容）。若台式机上已有同 ID 会话，会 409 报错——先在台式机删掉那条再导，或改在别的机器上还原。

**第 5 步（故障时）：看哪台掉线、等它恢复**

`opencode-sync machines` 显示 `consecutive_failures` 与 `last_error`。机器关机只是这段时间没有新推送，期间的会话在它本机的库里，开机后 agent 下一轮自动补齐（按 updated 比对，只补变化）。Web 服务器被 pull 失败同理，恢复后自动续拉。真丢了本机数据库（如笔记本硬盘损坏），未推送的最后一轮可能不在归档里——这是 push 间隔决定的风险窗，间隔调小即减小窗口。

## 附录 C. Post-v0.0.1 additions（v0.0.1 后续补齐，原延后项）

v0.0.1 发布前，以下原列为“未做/可选”的用户功能均已实现并纳入测试与 README；它们不改变第 3 节非目标与第 8 节薄安全模型。

- **`doctor` 诊断**：新增 `opencode-sync doctor [--config server.yaml] [--service-json <path>]`（复用根 `--data-dir`/`--server`/`--token` 与环境变量）。非破坏性检查输出 `ok:`/`warn:`/`error:`：数据目录、manifest 可读性、`archive.Verify()` 对象哈希、`index.db` 可打开与 session 数、manifest 重放推断的 live session 数与索引一致性（缺 `index.db` 仅 warn 并提示 `repo rebuild`）、`state.db` 机器/token 数；给定 `--server`+`--token` 时 GET `/api/v1/machines` 报告版本/机器数（不可达 error）；本地 `service.json` 不存在仅 warn 跳过，存在则调 `/api/info` 报告 hostname/version。任一 error 级检查失败退出非零。`/api/v1/machines` 响应新增可选 `version` 字段。
- **stdio MCP 桥**：新增 `opencode-sync mcp`，用同一 Ops Token/`/mcp` 以 Streamable HTTP 连接远端，列举远端工具并把名称/描述/输入输出 schema 原样注册到本地 stdio MCP server，转发参数与 `CallToolResult`（文本/非文本 content、`structuredContent`、`isError`）；stdout 仅 JSON-RPC，清理时关闭远端会话。仅支持 HTTP MCP 的客户端配置不变，仅支持 stdio 的客户端可改为 `command: "opencode-sync", args: ["mcp", ...]`。
- **pull 目标热加载**：`Server.ReloadFromFile(path)` 受互斥保护地读取并校验 YAML，拒绝 `addr`/`data_dir`/`api_token` 变更，先绑定新 pull 目标，再在锁内替换并取消/等待旧 pull 生成、启动新生成；`server` CLI 捕获 SIGHUP 调用它并向 stderr 记录成功/失败。非法重载保持旧配置与旧目标继续运行，goroutine 不泄漏、与 HTTP 并发无数据竞争。
- **删除传播与来源归属**：manifest 新增追加式 tombstone（`source:"delete"`、空 `hash`、`session_updated`=删除时间），`Repo.AppendDeletion` 单行 fsync，`Verify` 忽略删除记录；`index.ApplyDeletion` 删除该 `(machine_id, session_id)` 的 `sessions`/`messages`（先删 FTS 外部内容行）/`tool_calls` 并清 tombstone 状态，`Latest` 返回不存在，后续重新摄取恢复；归档 objects 与 `session_versions` 历史保留。普通摄取记录新增可选 `source_id`（pull 为目标名；push 为空；`repo rebuild` 保留），索引 `sessions` 新增 `source_owner`（pull 为 `pull:<target name>`，否则 `push`；旧索引打开时自动补列），合并保留胜出会话的归属。pull 仅在完整分页列表（每页 `data` 必须存在且为 JSON 数组，缺失/`null`/非数组一律报错且零删除）成功后对比 live 会话，并且只删除 `source_owner` 等于本目标 `pull:<target name>` 的缺失会话，从不删除 push 或其他 pull 目标拥有的会话；重命名 pull 目标不会删除旧目标名拥有的会话；每轮不会重复追加 tombstone。agent 的持久化状态只记录本机 OpenCode 实际观测到的会话，`GET /api/v1/agent/state` 的服务器对账结果仅保存在当轮内存态用于跳过/更新判断，永不进入持久化状态或删除候选；本地存在的会话即使服务器已有相同/更新版本也只记录本地观测而不重复导出；服务器独有会话（含机器合并/token 重绑后出现者）不会被删除；本地状态丢失更早删除可能不传播。agent 对“本地观测记录但当前完整本地列表缺失”的会话调用 `POST /api/v1/deletions`（agent token、严格 JSON 解码拒绝未知字段与尾随 JSON），成功才从状态移除并持久化，失败保留重试并返回失败数量；`repo rebuild` 按 manifest 顺序重放删除记录且不打开 state.db。
- **Web UI 会话游标分页**：会话标签页按 `limit=50` 请求 `/api/v1/sessions`，保存响应 `next_cursor` 与加载状态；“加载更多 / Load more”按钮追加下一页并在无游标时禁用；机器/关键词/project/时间过滤变化重置列表与游标；显示已加载条数与空状态。搜索仍用固定分页上限。
- **机器合并**：本地管理命令 `machines merge <source> <target>`（引用解析、拒绝相同/已归档/无效机器）先追加 fsync manifest 合并记录（`source:"merge"` + `from_machine_id`/`into_machine_id`/时间戳），再执行 `index.ApplyMerge`（按 `time_updated` 保留重复会话较新者、平局保留 target，迁移 sessions/messages/tool_calls/session_versions 并处理唯一约束与 FTS 重建，清空 source 行），最后执行 `state.MergeMachines`（agent token 与 pull_targets 绑定迁移、machine_sources/pull/push mode 并集、source 记 `archived_at` 且保留历史行与可复用名字、restores 审计保持不可变）。索引/状态阶段失败会明确报告；`repo rebuild` 重放合并记录可复现同一合并结果。
- **deferred-minors 加固（不影响对外契约）**：`info.time.updated` 仅在该字段实际存在时允许 epoch 0（缺失仍拒绝）；state 导出 `ErrNotFound`/`ErrAmbiguous`/`ErrDuplicate` 哨兵，server 与 index 错误分类改用 `errors.Is`，token 吊销与机器健康记录改为带 RowsAffected 检查的单条原子 UPDATE；SQLite DSN 对路径中的 `?`/`#`/空白/`%` 做 URL 转义；`FlatMessage.PartCount` 随遍历传递避免索引重复解析 content；OpenCode import 拒绝 null info/messages 且原样拼接原始 info/messages 字节（不做 HTML 转义/重排），`~user/...` 路径通过 `os/user` 展开；未知 `/api/...` 路由与错误方法返回 JSON 404/405，restore 请求严格解码（拒绝未知字段与尾随 JSON），`X-Session-Summary` 上限约 4KB（超长标题被截断但保留 machine_id/session_id/latest_hash）；pull 在 context 取消时不记录失败、校验导出 `info.id` 与列表 ID 一致、传入已解析文档实现一次解析入库，且目标失败彼此隔离；agent 状态先写盘成功再替换内存状态、持久化后 fsync 父目录、hostname 发送前 trim、`New` 对空 StateFile 使用默认路径、配置 YAML 直接 `yaml.Unmarshal` 到带默认值的 Config（支持锚点/合并键并拒绝重复键）；apiclient 拒绝缺失/null `data` 并移除未用 `IsAPIError`；restore 审计失败统一 warning 到 stderr 且优先写规范 `machine_id`，`--from`/`--location` trim（仅空白 location 视为空）；MCP 补齐歧义候选、非法 `group_by`、空数组序列化为 `[]` 与完整原文回环测试；Web UI 机器筛选值使用稳定 `machine_id` 并在错误提示中展示 409 candidates。
