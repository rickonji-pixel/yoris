# 会话原文真源存储 v6

2026-12-04 更新。本文描述当前 v6 实际实现，优先于 `DESIGN.md`、`CLOUD_AGENT_CONTEXT.md` 中 v1–v5 的历史内容。本轮完成**顺序对话流走本地 WAL 切段 + 离散交接对象走内容寻址分桶**的分层重构，不实现召回检索。

## 0. 服务与对象关系

`project → session → task → step → tool call`：项目约束工作区与历史访问范围；会话串起连续任务；一次用户请求启动一个任务，执行中的用户消息是当前任务的补充；每轮模型决策与工具执行是一个 step，一个 step 可有多个工具调用。没有独立的 `steps`/`tool_calls`/`entries` 全量日志表，步号与日志序号区间用于记录坐标及当前执行断点。

默认 `yoris start` 把 HTTP 接入与 worker 放在同一个进程，二者仍通过 MySQL 交接任务；工具执行器和沙盒独立。也可以拆成 `serve`、多个 `worker` 进程，空闲 worker 自行领取任务，不由接入指定某个 worker。

```mermaid
flowchart LR
  U["客户端"] --> A["HTTP 接入：去重、提交、提醒、取消、审批"]
  A --> D["MySQL 9 表：任务租约、会话水位/摘要/快照、控制状态"]
  A --> O["COS objects：goal / steer / 审批正文"]
  W["worker：领取、续租、执行循环"] <--> D
  W <--> M["模型服务"]
  W <--> E["工具执行器 / 沙盒 / MCP"]
  W <--> L["本地 sessions WAL 与 objects 分桶"]
  L --> B["后台归档（本机局部扫描）"]
  B --> C["COS：历史段 logs/、当前快照 snapshot/、离散 objects/"]
  B --> D
  C --> W
```

图中工作目录是工具产物，正文目录是运行时持久数据，两者生命周期不同。上下文恢复不会自动恢复沙盒进程或工作目录。

## 1. 本地与云端文件分工

**正文放文件及 COS；MySQL 只保留元信息、坐标水位与执行控制。** 不含对话、模型思考、工具参数/结果、摘要、任务笔记或冻结请求的正文列。

物理文件明确拆成两类：
1. **顺序对话流（WAL + 封段）**：普通用户/助手/工具消息按顺序追加到会话本地 `active.jsonl`，后台按阈值封段上传 COS 并落有界本地缓存 `sealed_<first>_<last>.jsonl`，不再把每条普通消息拆成独立哈希文件或逐条插数据库。
2. **离散交接对象（内容寻址分桶）**：仅跨进程交接或随机读的不可变对象放入 `objects/<sha[:2]>/<sha>`（任务 `goal`、中途提醒 `steer`、审批/恢复正文、有副作用工具派发前冻结参数、大工具结果、任务笔记、摘要/记忆文本、恢复探针回执、最终答复及极少数合成消息如系统提示词/`RecoveryNotice`）。

| 位置 | 保存什么 | 作用 |
|---|---|---|
| `<home>/sessions/<sha256(session_id)>/active.jsonl` | 未封存热尾 WAL（每行一条带 `seq` 的 JSONL） | worker 刷盘先于 MySQL 推进 `committed_seq`；按 `committed_seq` 截断脏尾与半行，同盘重启直接读回 |
| 同目录 `sealed_<first>_<last>.jsonl` | 已封存历史段的本地有界缓存 | 离线同盘恢复与顺序回读优先命中本地并校验哈希；单会话默认上限 16 段 / 16 MiB 按最旧段优先自动淘汰 |
| 同目录 `snapshot.json` | 最新当前上下文快照的单文件缓存 | 校验数据库中已发布快照的哈希与字节数，有效则直接复用 |
| 同目录 `.lock` | 本机单会话文件互斥锁 | 保护 `active.jsonl` 追加、截断、封段裁剪与 `sealed_*.jsonl` 淘汰 |
| `<home>/objects/<前两位哈希>/<哈希>` | 离散交接与大对象正文（原子写盘） | 审批参数、任务笔记、摘要、大工具结果等单件随机读与后台异步上传 |
| `<COS前缀>/sessions/<session>/logs/part_<起止序号>_<哈希>.jsonl` | 不可变的已封存历史段 | 跨机顺序恢复、历史日志导出；压缩后仍完整保留 |
| `<COS前缀>/sessions/<session>/snapshot/<代次>_<哈希>.jsonl` | 当前上下文快照 | MySQL `sessions` 只指向最新有效快照（`revision > 0`），切换后尝试删除被替换的旧对象 |
| `<COS前缀>/objects/<前两位哈希>/<哈希>` | 离散对象云端副本 | 跨机领取、审批核对、冷恢复按需取回并校验哈希 |

```mermaid
flowchart LR
  R["模型 / 工具返回"] --> W["追加并 fsync active.jsonl（离散大对象写 objects/）"]
  W --> D["MySQL 提交：committed_seq / last_seq / checkpoint"]
  D --> B["后台读 active.jsonl (archived_seq, committed_seq]"]
  B --> S["封段上传 COS logs/ 并下载验哈希"]
  S --> P["登记 session_segments，推进 sessions.archived_seq"]
  P --> C["落本地 sealed_*.jsonl（超限淘汰）并裁剪 active.jsonl"]
```

## 2. MySQL v6 表结构（9 张表）

相比 v5（13 张表），v6 **删除 `entries`、`model_attempts`、`context_views`、`session_snapshots` 4 张表**，保留 9 张表：

| 表 | 每行及关键内容 | 何时写、谁读取 |
|---|---|---|
| `taskdb_schema` | 当前结构版本 6 | 启动校验；拒绝直接打开 v1–v5 或遗留旧表，保护原库 |
| `projects` | 项目归属、工作区路径、创建时间 | 接入创建；页面与访问范围校验读取 |
| `sessions` | 会话基础信息 + 合并水位与视图：`committed_seq`、`archived_seq`、`summary_version`、`summary_covered_seq`、`summary_ref`、`memory_ref`、`snapshot_*` | 接入建会话；worker 推进 `committed_seq` 与摘要；后台推进 `archived_seq` 与快照指针 |
| `tasks` | 任务归属、会话顺序、`goal_ref`、状态/阶段、修订号、租约 + 新增 `first_seq`、`last_seq`、`closed_step`、`gap_max_seq`、`final_answer_ref` | 接入入队；worker 领取/续租/提交进度；页面/历史直读最终答复 |
| `task_submissions` | 请求编号、输入指纹、归属任务 | 接入去重；同请求重发返回原归属 |
| `control_requests` | 审批/恢复/取消/提醒绑定、决定、应用状态、详情正文哈希 + 新增 `applied_seq` | 用户提交与执行前后更新；轮询与决定只读元信息不读正文；冷接管按 `applied_seq` 补回未封段提醒 |
| `task_checkpoints` | 每 task 一份最新执行断点：日志区间 `SeqRanges`、离散消息引用、步号/调用状态与参数哈希、预算等 | 每个持久化边界覆盖；接管与恢复读取 |
| `objects` | 离散对象的哈希、大小、归属与归档状态 `archived`（0 待传 / 1 已确认 / 2 确认丢失）；去除 `storage_key`，统一按 `objects/<sha[:2]>/<sha>` 寻址 | 离散对象登记；后台归档与跨任务领取门禁读取 |
| `session_segments` | 会话连续序号范围 `[first_seq, last_seq]`、COS 路径、整段 SHA-256、字节数 | 历史段上传校验成功后登记；顺序回读与副作用闭合证据核对 |

流式碎片继续用于界面推送（内存 / Redis），不逐片写入上述真源。真源只保存已接纳的完整协议消息。

## 3. 写入、封段与跨机职责分离

1. **接入（只发布离散输入，不碰 WAL）。** `Submit`/`SubmitOrSteer` 先去重，再写本地 `objects/`（配置 COS 时同步上传并验哈希），随后短事务写 `tasks`/`control_requests`。**接入进程不写 `active.jsonl`、不推进 `sessions.committed_seq`**，因此独立 `serve` 节点无需与 worker 共享本地会话日志盘，排队中的 `reported_revision=0` 任务也不会劫持或覆盖快照。
2. **领取与前序门禁。** 空闲 worker 短事务加锁领取并递增租约代次。配置 COS 时，后继任务在同会话前序任务满足 `prior.last_seq > sessions.archived_seq` 或仍有未归档离散 `objects`（`archived=0`）时暂不领取，状态中说明等待归档；一旦已有 `reported_revision > 0`（已开始执行的恢复任务）则跳过前序门禁直接可接管。
3. **执行与检查点。** 模型返回或工具完成时，worker 先把新消息追加并 `fsync` 到本地 `active.jsonl`（若之前有崩溃脏尾 `seq > committed_seq` 或半行，会在写前自动截断），再在短事务内推进 `sessions.committed_seq`、更新 `tasks.first_seq/last_seq/closed_step/final_answer_ref`、`control_requests.applied_seq` 和 `task_checkpoints`。大工具结果 `writeObject` 仅先落本地 `objects/` 并标 `archived=0`，由后台异步上传，不阻塞 `CompleteCall`。
4. **副作用派发。** 保持事务外冻结并上传准确调用参数至 COS `objects/`、短事务复核租约/取消/参数哈希后提交派发标记的顺序；上传期间不占任务行锁，续租和取消正常生效。
5. **后台封段与快照发布。** 默认阈值 16 条 / 32 KiB / 600 秒，压缩与终态主动唤醒。定时扫描采用**本机局部扫描**：若本机无 `active.jsonl`（`HasActive == false`）且 `committed_seq > archived_seq`，跳过该会话不与其他持有该盘的 worker 互相争锁或触发无效读取。封段校验成功后写 `session_segments` 并推进 `archived_seq`，落本地 `sealed_*.jsonl` 并裁剪 `active.jsonl`。快照仅对 `reported_revision > 0` 的任务发布，`PublishSnapshot` 返回事务内实际被替换的旧快照用于精确清理。
6. **控制路径不读正文。** `TaskMetadata`、`ControlMetadata`、`ControlsMetadata` 仅查 MySQL 元信息；worker 150ms 控制轮询、提交审批/恢复决定、取消、重入队、加载检查点与归档调度均不加载正文、不依赖 COS 可用。

## 4. 压缩与原文配合

压缩只更新模型当前输入前缀，不删历史段。运行时在内存直接维护与 `State.Messages` 一一对应的 `MessageSeqs` 切片，计算摘要切点时直接读取被压缩前缀最后一条消息的 `seq`（O(1)，不再做 SQL `OFFSET` 查询），因此即使经历冷机丢尾并插入合成 `RecoveryNotice`，切点序号依然准确、不会错位或触发压缩失败。

摘要覆盖到 `summary_covered_seq` 并连同 `summary_ref`、`memory_ref` 写入 `sessions`。后续任务通过 `SessionTail` 拼接固定提示 + 当前摘要 + 覆盖边界之后的新原文；`SessionTail` 仅在所有符合条件的前序任务均已终态且无未提交尾时复用快照加速，并按 `[first_seq, last_seq]` 还原任务归属。

## 5. 故障恢复边界

| 故障 | 处理 |
|---|---|
| worker 进程退出，原持久目录仍可访问 | 新持有者按最新 `task_checkpoints`、本地 `sealed_*.jsonl` 与 `active.jsonl` 恢复；脏尾按 `committed_seq` 自动裁净，离线不依赖 COS |
| 原卷永久丢失，仅缺失未封存普通对话热尾 | 读最新已发布快照（不覆写数据库中更新的执行状态），补回快照后已封存段与 `control_requests.applied_seq` 对应的未封段提醒（COS `objects/` 可读）；本地补齐连续 `active.jsonl`（缺失行写 `missing: true` 占位）并登记 `tasks.gap_max_seq`；保留 COS 中已归档且仍有效的会话摘要，向模型附 `RecoveryNotice` 后从新 step 继续 |
| 原卷丢失且缺少有副作用调用的完整证据 | `HasClosedStepEvidence` 检查已封存 `session_segments` 覆盖范围；仍缺证据、存在未知结果或绑定了未完成审批/恢复的调用直接暂停任务，等待恢复原卷或人工核对后终止，绝不自动重做 |
| 已发布对象缺失、哈希损坏或 COS 故障 | 快照损坏时回退原始历史段重建；必需正文损坏/缺失返回明确错误，不归入普通丢尾；控制路径（取消/审批提交/状态查询）仍可在 COS 故障时工作 |

## 6. 部署与当前边界

- 生产将 `<home>` 挂到 PVC；接入与 worker 配置同一 MySQL、COS bucket/region/prefix（专用前缀）。无 COS 的 MySQL 本地模式仅适用于共享持久目录，不用于跨机部署。
- v6 仅支持新库初始化，明确拒绝打开 v1–v5 旧库（保护原数据），不提供离线迁移工具。
- 本地已封存段缓存 `sealed_*.jsonl` 已实现单会话容量/数量最旧段优先自动淘汰；离散 `objects/` 本地缓存淘汰与失败上传孤儿对象的全局 GC 尚未实现。
- 历史原文关键词/语义检索仍未实现；沙盒进程与工作目录仍独立于上下文存储生命周期。

## 7. 代码入口与验收

**2026-12-04 v6 实际验收。** 在 macOS 隔离临时 MySQL 8.4.11（Unix socket）及空服务配置下完成：
- `go vet ./...`（`.work/v6-vet.log`）与 `go build -o .work/yoris-v6 ./cmd/harness` 通过。
- 全仓 `go test -race -p 1 -count=1 ./...` 全部 13 个有测试包通过（0 失败、0 数据竞态，日志 `.work/v6-full-tests.log`），覆盖 9 表建库与 v1–v5 拒绝、库内零正文扫描、`active.jsonl` 脏尾截断、`sealed_*.jsonl` 离线复用与最旧段优先淘汰、排队任务冷接管保留已归档摘要、冷丢尾 + `RecoveryNotice` 后正常触发会话压缩、大工具对象本地落盘异步上传、控制路径零正文/零 COS 依赖及副作用防重。
- 双 worker 进程冒烟（`scripts/mysql_workers_smoke.py`，日志 `.work/v6-workers.log`）通过：`alpha`/`beta` 并发领取，强杀 `alpha` 后 `beta` 5.92 秒接管，租约代次 1→2，复用原工具回执，本地 `active.jsonl` 校验工具回执与最终回复各 1 条、`final_answer_ref` 落库，两任务完成（共享持久目录、未启用 Redis）。
- 未调用真实模型/COS，未重启既有服务，源码未提交。

| 阅读入口 | 内容 |
|---|---|
| `internal/sessionarchive/local.go`、`archive.go`、`content.go` | `active.jsonl` 脏尾截断与封段裁剪、`sealed_*.jsonl` 有界 LRU 缓存、`snapshot.json`、`objects/<sha[:2]>/<sha>` 离散对象 |
| `internal/taskdb/schema.go`、`migration_mysql.go` | v6 9 表 DDL 与 v1–v5 拒绝校验 |
| `internal/taskdb/runtime_mysql.go`、`context_refs.go`、`archive_reader.go` | WAL 先刷盘后推进 `committed_seq`、`SeqRanges` 精简检查点、`sessionLogReader` 统一回读 |
| `internal/taskdb/session_archive.go`、`session_context.go`、`session_recovery.go` | 段/快照发布、精确旧快照返回、`SessionTail`、`UnsealedConsumedSteering`、`HasClosedStepEvidence` |
| `internal/taskdb/db.go`、`queue.go`、`queue_ready.go`、`external_content.go` | `ControlMetadata`/`ControlsMetadata`、`ClaimNext` 前序门禁、`RestoreSessionView` 摘要保留 |
| `internal/sessionpersist/archive.go`、`takeover.go` | 直接从 `active.jsonl` 封段、本机局部定时扫描、冷接管连续占位与副作用暂停 |
| `internal/harness/checkpoint.go`、`session_compaction.go`、`task_objects.go`、`agent.go` | 运行时 `MessageSeqs` O(1) 压缩切点、大对象异步上传、控制轮询脱正文 |

复验命令（使用专用临时 MySQL 实例及空配置，避免读写真实凭据或旧库）：

```sh
TMPDIR="$PWD/.work/tmp" \
HARNESS_CONFIG=/tmp/empty.json \
TASKDB_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<test_db>?parseTime=true' \
TASKDB_MIGRATION_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<mig_db>?parseTime=true' \
go test -race -p 1 -count=1 ./...

go vet ./...
go build -o .work/yoris-v6 ./cmd/harness
python3 scripts/mysql_workers_smoke.py --mysql-socket <mysql.sock> --harness .work/yoris-v6
```
