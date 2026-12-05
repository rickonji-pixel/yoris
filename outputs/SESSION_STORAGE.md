# 会话原文真源存储 v6（极简终版）

2026-12-05 更新。本文描述当前实际实现，优先于 `DESIGN.md`、`CLOUD_AGENT_CONTEXT.md` 中更早版本的历史内容。本轮完成**“小而高频正文直存 MySQL + 全量对话流走本地 WAL/封段 + 仅大块（> 32 KiB）溢写 `objects/`”**的三层极简架构，并取消 `snapshot`、合并 `session_memory`、将中断工具恢复合入主流程。

## 0. 服务与对象关系

`project → session → task → step → tool call`：项目约束工作区与历史访问范围；会话串起连续任务；一次用户请求启动一个任务，执行中的用户消息是当前任务的补充（`steer`）；每轮模型决策与工具执行是一个 step。

默认 `yoris start` 把 HTTP 接入与 worker 放在同一个进程，二者通过 MySQL 交接任务；工具执行器和沙盒独立。也可以拆成独立 `serve` 与多个 `worker` 进程。

```mermaid
flowchart LR
  U["客户端"] --> A["HTTP 接入：去重、提交、提醒、取消、审批"]
  A --> D["MySQL 9 表：元信息、租约、小正文（goal/final/summary/steer/审批预览）"]
  W["worker：领取、续租、执行循环"] <--> D
  W <--> M["模型服务"]
  W <--> E["工具执行器 / 沙盒 / MCP"]
  W <--> L["本地 sessions WAL/缓存 与大对象 objects/"]
  L --> B["后台归档（本机局部扫描）"]
  B --> C["COS（100% 不可变对象）：logs/ 历史段 与 objects/ 大块"]
  B --> D
  C --> W
```

## 1. 三层极简分工

| 层级 | 保存什么 | 物理位置 |
|---|---|---|
| **① MySQL（9 表）** | 元信息、租约、水位、`session_segments` 索引 + 所有高频小正文（`tasks.goal`、`tasks.final_answer`、`sessions.summary`、`control_requests` 的 `steer` 与 1~2 KB 人工审批预览、`task_checkpoints` 含 `task_memory` 与日志区间 `{s, e}`） | MySQL |
| **② 顺序对话流** | 每轮模型思考、回复、常规工具调用与回执的完整流水（不存 `snapshot.json` / COS `snapshot/`） | 本地 `<home>/sessions/<sha256(session_id)>/`：`active.jsonl`（未封存热尾 WAL，写前按 `committed_seq` 截断脏尾与半行）、`sealed_<first>_<last>.jsonl`（已封段本地有界只读缓存，默认 16 段 / 16 MiB 最旧段优先淘汰）、`.lock`<br>COS `<prefix>/sessions/<session>/logs/part_<起止序号>_<哈希>.jsonl`（不可变） |
| **③ 离散大对象桶** | **仅存超过 32 KiB 阈值的大块载荷**：大 `tool_result`、超大调用参数 `call_input`、超大用户输入（日常普通任务几乎为空） | 本地 `<home>/objects/<前两位哈希>/<哈希>`<br>COS `<prefix>/objects/<前两位哈希>/<哈希>`（不可变） |

COS 上 **100% 是不可变只写对象**，不再覆写或删除旧快照文件。

## 2. MySQL v6 表结构（9 张表）

相比 v5（13 张表），删除 `entries`、`model_attempts`、`context_views`、`session_snapshots` 4 张表，同时删除 `sessions` 中的 `snapshot_*`/`summary_ref`/`memory_ref` 冗余列，保留 9 张精简表：

| 表 | 关键内容 | 读写说明 |
|---|---|---|
| `taskdb_schema` | 结构版本 6 | 启动校验；拒绝打开 v1–v5 或带旧列的遗留库 |
| `projects` | 项目归属与创建时间 | 接入创建；权限范围校验 |
| `sessions` | `committed_seq`、`archived_seq` + **唯一一份当前摘要**（`summary_version`、`summary_covered_seq`、`summary` 覆盖写，内含关键文件/对象清单） | 接入建会话；worker 推进 `committed_seq` 与摘要；后台推进 `archived_seq` |
| `tasks` | `goal`、`final_answer`（`<= 32 KiB` 直存明文，`> 32 KiB` 溢写 `objects/`）、租约、状态、`pause_reason VARCHAR(64)`、`first_seq`、`last_seq`、`gap_max_seq`（已闭合步数由 `(step, phase)` 实时推导） | 接入入队；worker 领取/续租/提交进度；列表/详情/历史直读 |
| `task_submissions` | 请求编号、输入摘要、归属任务 | 接入去重 |
| `control_requests` | 3 种控制指令（`approval`、`cancel`、`steer`）；`steer` 直存正文 + `applied_seq`（冷接管保序补回未封段提醒）；人工 `approval` 仅存 1~2 KB 截断展示预览 + 64 字符 `binding VARCHAR(255)` 防篡改签名 | 100% 纯 DB 读写，不碰 COS；自动审批（审批模型判 `allow`/`deny`）不写此表 |
| `task_checkpoints` | 瘦身版 `state.json`（每 task 1 行）：内联 `task_memory`（<=12 KiB）、短合成消息（如 `system` 提示词）、当前步控制状态与日志连续区间 `{s, e}`；**不再重复存 `summary` 和 `goal`** | 每个持久化边界乐观锁覆盖；恢复时通过 `JOIN sessions/tasks` 还原唯一真源 |
| `objects` | 仅登记超过 32 KiB 的大块溢写对象（大 `tool_result`、超大 `call_input` 等），以内容 SHA-256 为 `object_id` 按 `(task_id, object_id, kind)` 主键去重，记录 `archived`（0 待传 / 1 已确认 / 2 确认丢失） | 后台异步上传（超大有副作用调用派发前事务外同步上传） |
| `session_segments` | `[first_seq, last_seq]` → COS `logs/part_*.jsonl`、整段 SHA-256、字节数 | 封段校验后登记；顺序回读与副作用闭合证据核对 |

## 3. 核心执行、压缩与恢复规则

1. **接入与日常执行零 COS 依赖**：普通长度（`<= 32 KiB`）的提问 `goal`、插嘴提醒 `steer`、人工审批单、最终答复 `final_answer`、当前摘要 `summary`、任务笔记 `task_memory` 均直接落 MySQL，无需同步 COS IO。HTTP 接入不写 `active.jsonl`、不推进 `committed_seq`。
2. **后台封段**：默认阈值 `64 条 / 256 KiB / 600 秒`（可经 `session_archive.*` 配置），压缩与任务终态主动唤醒。定时扫描仅处理本机存在 `active.jsonl`（`HasActive`）或待传大对象的会话；封段校验后写 `session_segments` 并推进 `archived_seq`，落本地有界缓存 `sealed_*.jsonl` 并裁剪 `active.jsonl`。
3. **会话压缩（单摘要、无 `session_memory`、无 `history` 备份）**：运行时维护内存 `MessageSeqs`，O(1) 取得压缩切点 `seq`；压缩结果合并关键文件/大对象清单后覆盖写入 `sessions.summary`（全会话唯一 1 份），不再写独立 `session_memory` 字段或旧摘要 `history` 备份对象。
4. **工具中断恢复（`inflight`）合入主流程**：重启遇到 `inflight` 工具调用时，可信内置 `no_effect` / `idempotent` 工具自动重置为 `pending` 重试；其余有副作用或外部 MCP 调用直接以标准 `EFFECTS_UNKNOWN` 错误回执闭合（`effects_unknown=true`、`unsafe_to_retry=true`）并登记 `State.Uncertain[tool]=true`（阻止主模型盲目重放同一写工具），立刻回到主流程由主模型通过普通只读工具核对外部状态或向用户确认。不再维护独立的恢复模型状态机、`RecoveryProbe`、`Call.Recovery` 或 `control_requests(kind='recovery')`。
5. **跨机冷接管（无 `RecoveryNotice` 特例字段）**：
   - 优先通过 `session_segments` 校验历史副作用步骤是否完整闭合；若缺少副作用证据或存在未完成审批，直接暂停任务等待人工处理。
   - 若仅缺失普通未封段热尾：保留 `summary_covered_seq <= archived_seq` 的有效摘要（否则回退并按 `SessionTailAfter(..., 0)` 补读已归档前序任务），按 `session_segments` 与 `control_requests.applied_seq > archived_seq` 补回已封存记录和未封段提醒，在本地重建连续 `active.jsonl`（丢失行填 `missing: true`），并在末尾追加**一条普通日志消息**（节点切换提示，正常分配 `seq`），由 `CommitColdTakeover` 在同一事务中原子推进水位并覆写恢复后的 `task_checkpoints.payload`（确保紧接崩溃重启也不重复注入提示）。

## 4. 代码入口与验收

**2026-12-05 实际验收**：在隔离临时 MySQL 8.4.11（Unix socket）及空配置下，完成死代码与冗余列（`objects.body_sha`/`tasks.closed_step`）清理及冷接管原子写回加固后，全仓 `go test -race -p 1 -count=1 ./...`（13 个有测试包全通过，0 失败/0 竞态）、`go vet ./...`、Node UI 校验与 `.work/yoris-v6` 构建均通过；双 worker 强杀接管冒烟通过（5.93 秒接管，租约 1→2，工具回执与最终回复各 1 条，`tasks.final_answer` 明文落库）。未调用真实模型/COS，未重启既有服务。

| 阅读入口 | 内容 |
|---|---|
| `internal/sessionarchive/{local.go,archive.go,content.go}` | `active.jsonl` 脏尾截断、`sealed_*.jsonl` 有界淘汰、`objects/<sha[:2]>/<sha>` |
| `internal/taskdb/{schema.go,input_content.go,call_inputs.go,context_refs.go}` | 9 表 DDL、32 KiB 内联/溢写边界、1~2 KB 审批预览、5 字段 `compactCheckpoint` |
| `internal/taskdb/{runtime_mysql.go,session_context.go,session_archive.go,external_content.go}` | WAL 写盘与提交、单 `sessions.summary`、`CommitColdTakeover` |
| `internal/sessionpersist/{archive.go,takeover.go}` | 后台封段与本机局部扫描、冷接管普通消息提示与副作用门禁 |
| `internal/harness/{recovery.go,session_compaction.go,checkpoint.go,agent.go}` | 主流程 `inflight` 恢复、单摘要压缩、执行循环 |

复验命令（专用临时 MySQL 实例及空配置）：

```sh
TMPDIR="$PWD/.work/tmp" \
HARNESS_CONFIG=/tmp/empty.json \
TASKDB_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<test_db>?parseTime=true' \
TASKDB_MIGRATION_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<mig_db>?parseTime=true' \
go test -race -p 1 -count=1 ./...

go vet ./...
go build -o .work/yoris-v6 ./cmd/harness
python3 scripts/mysql_workers_smoke.py --mysql-socket <mysql.sock> --harness .work/yoris-v6
node --check internal/webapp/static/app.js && node tests/stream_ui.test.cjs
```
