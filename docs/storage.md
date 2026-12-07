# 存储与恢复设计（v6）

本文描述 `yoris` 当前实现的三层存储与故障恢复方案：**小而高频正文直存 MySQL + 全量对话流走本地 WAL/封段 + 仅超 32 KiB 大块溢写 `objects/`**，取消 `snapshot` 与独立恢复模型状态机。

## 1. 服务与对象层次

`project → session → task → step → tool call`：项目约束工作区与历史访问范围；会话串起连续任务；一次用户请求启动一个任务，执行中的补充消息为 `steer`；每轮模型决策与工具执行为一个 `step`。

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

## 2. 三层存储边界

| 层级 | 保存内容 | 物理位置 |
| --- | --- | --- |
| **① MySQL（9 表）** | 元信息、租约、水位、`session_segments` 索引 + 高频小正文（`tasks.goal`、`tasks.final_answer`、`sessions.summary`、`control_requests` 的 `steer` 与 1~2 KiB 人工审批预览、`task_checkpoints` 含 `task_memory` 与日志区间 `{s, e}`） | MySQL 8.4+ |
| **② 顺序对话流** | 每轮模型思考、回复、常规工具调用与回执的完整流水（无 `snapshot.json` / COS `snapshot/`） | 本地 `<home>/sessions/<sha256(session_id)>/`：`active.jsonl`（热尾 WAL，写前按 `committed_seq` 截断脏尾与半行）、`sealed_<first>_<last>.jsonl`（已封段本地有界只读缓存，默认 16 段 / 16 MiB 最旧段优先淘汰）、`.lock`<br>COS `<prefix>/sessions/<session>/logs/part_<first>_<last>_<sha>.jsonl`（不可变） |
| **③ 离散大对象桶** | **仅存超过 32 KiB 阈值的大块载荷**：大 `tool_result`、超大调用参数 `call_input`、超大用户输入（普通任务几乎为空） | 本地 `<home>/objects/<sha[:2]>/<sha>`<br>COS `<prefix>/objects/<sha[:2]>/<sha>`（不可变） |

COS 上 **100% 为不可变只写对象**，不再覆写或删除旧快照。

## 3. MySQL 表结构（9 张表）

启动时校验 `taskdb_schema` 版本为 6，并拒绝直接打开含旧列（`objects.body`/`storage_key`/`body_sha`、`tasks.archive_status`/`closed_step`、`sessions.snapshot_key`/`summary_ref`）的遗留库：

| 表 | 关键内容 | 读写说明 |
| --- | --- | --- |
| `taskdb_schema` | 结构版本 6 | 启动校验 |
| `projects` | 项目归属与创建时间 | 接入创建与权限范围校验 |
| `sessions` | `committed_seq`、`archived_seq` + **全会话唯一一份当前摘要**（`summary_version`、`summary_covered_seq`、`summary MEDIUMTEXT` 覆盖写，内含关键文件/对象清单） | 接入建会话；worker 推进 `committed_seq` 与摘要；后台推进 `archived_seq` |
| `tasks` | `goal`、`final_answer`（`<= 32 KiB` 直存明文，`> 32 KiB` 溢写 `objects/`）、租约、状态、`pause_reason VARCHAR(64)`、`first_seq`、`last_seq`、`gap_max_seq`（已闭合步数由 `(step, phase)` 按 `IF(phase='', step, GREATEST(step-1, 0))` 推导） | 接入入队；worker 领取/续租/提交；列表/详情/历史直读 |
| `task_submissions` | 请求编号、输入摘要、归属任务 | 接入幂等去重 |
| `control_requests` | 3 种指令（`approval`、`cancel`、`steer`）；`steer` 直存正文 + `applied_seq`；人工 `approval` 仅存 1~2 KiB 截断预览 + 64 字符 `binding VARCHAR(255)` 防篡改签名 | 100% 纯 DB 读写，不碰 COS；自动审批（`allow`/`deny`）不写此表 |
| `task_checkpoints` | 瘦身版运行检查点（每 task 1 行）：内联 `task_memory`（<=12 KiB）、短合成消息（如 `system` 提示词）、当前步控制状态与日志连续区间 `{s, e}`；**不重复存 `summary` 和 `goal`** | 乐观锁覆盖；恢复时通过 `JOIN sessions/tasks` 还原唯一真源 |
| `objects` | 仅登记超 32 KiB 的溢写对象，以内容 SHA-256 为 `object_id CHAR(64)` 按 `PRIMARY KEY(task_id, object_id, kind)` 去重，记录 `archived`（0 待传 / 1 已确认 / 2 确认丢失） | 后台异步上传（超大有副作用调用派发前事务外同步上传） |
| `session_segments` | `[first_seq, last_seq]` → COS `logs/part_*.jsonl`、整段 SHA-256、字节数 | 封段校验后登记；顺序回读与副作用闭合证据核对 |

## 4. 执行、压缩与故障恢复规则

1. **接入与常规执行零 COS 依赖**：`<= 32 KiB` 的 `goal`、`steer`、人工审批预览、`final_answer`、`summary`、`task_memory` 均直接落 MySQL。HTTP 接入不写本地 `active.jsonl`，也不推进 `committed_seq`。
2. **后台封段**：默认阈值 `64 条 / 256 KiB / 600 秒`（可经 `session_archive.*` 配置），压缩与任务终态主动唤醒。定时扫描仅扫描本机存在 `active.jsonl`（`HasActive`）或待传大对象的会话；封段校验通过后登记 `session_segments` 并推进 `archived_seq`，落本地有界缓存 `sealed_*.jsonl` 并裁剪 `active.jsonl`。
3. **分层上下文压缩（Layer 0 + Layer 1 + Layer 2，详阅 [compaction.md](compaction.md)）**：
   - **源头限流（Layer 0）**：工作区读工具（`read_file`/`grep`/`list`/`find`）自身限流分页且不重复落 `objects/`；瞬态大输出（`exec_command`/MCP > 12 KiB）落 `objects/` 并提供头尾预览。
   - **程序性可逆折叠（Layer 1）**：在 `State.Context` 记录 `PrunedToolThroughSeq` 水位，WAL 原文不改；达到 `80%` 触发线时优先在内存投影（`ProjectMessages`）中批量折叠早于最近 6 轮的旧工具输出，仅当能压至 `<= 60%` 时提交，否则当场升级 Layer 2，彻底避免缓存抖动。
   - **大模型兜底摘要（Layer 2）**：运行时维护内存 `MessageSeqs` O(1) 取切点，摘要合并关键文件/大对象清单后覆盖写入 `sessions.summary`，并清理已被摘要覆盖的旧折叠水位。
4. **工具中断恢复（`inflight` 合入主流程）**：
   - 重启遇到 `inflight` 工具调用时，可信内置 `no_effect` / `idempotent` 工具自动重置为 `pending` 重试；
   - 其余有副作用或外部 MCP 调用直接以标准 `EFFECTS_UNKNOWN` 错误回执闭合（`effects_unknown=true`、`unsafe_to_retry=true`）并登记 `State.Uncertain[tool]=true`（阻止主模型盲目重放同一写工具），立刻回到主流程由主模型通过普通只读工具核对外部状态或向用户确认。
5. **跨机丢盘冷接管（选型 A，无特例字段）**：
   - 先通过 `session_segments` 校验历史副作用步骤是否完整闭合；若缺少副作用证据或存在未完成人工审批，直接暂停任务等待人工核对。
   - 若仅缺失普通未封段热尾：保留 `summary_covered_seq <= archived_seq` 的有效摘要（否则回退，并经 `SessionTailAfter(..., 0)` 补读已归档前序任务）；按 `session_segments` 与 `control_requests.applied_seq > archived_seq` 补回已封存记录与未封段提醒，在本地重建连续 `active.jsonl`（丢失行标 `missing: true`），并在末尾按**一条普通用户日志消息**追加节点切换提示（正常分配 `seq`）。
   - `CommitColdTakeover` 在同一事务内原子推进 `committed_seq` / `gap_max_seq`、标记丢失大对象（`archived=2`）、必要时回退摘要，并**直接覆写重建后的 `task_checkpoints.payload` 与 `tasks.step/phase`**，确保紧接崩溃重启时也不会重复触发冷接管或重复追加提示。

## 5. 已知边界

- 离散 `objects/` 本地缓存淘汰与上传失败孤儿对象的全局 GC、历史原文全文检索以及 v1–v5 离线迁移工具尚未实现。
- 跨机冷接管恢复的是对话上下文与执行控制状态，不等同于跨机同步容器工作区文件或后台子进程。
