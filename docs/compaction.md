# 上下文压缩与前缀稳定性设计

本文描述 `yoris` 的分层上下文压缩方案，在**不破坏 v6 只追加日志（`active.jsonl` / `sealed_*.jsonl`）与 KV-Cache 前缀稳定性**的前提下，把长程任务的上下文成本与精度损耗降到最低。

> **当前实现状态**：**Layer 0（源头限流与工具改造）**、**Layer 1（单一触发线 + 保护最近 6 轮 + 余量门禁程序性可逆折叠）**、**Layer 2（6 段锚定结构化摘要 + Fork 前缀缓存复用 + 单次独立兼容回退）**以及 **双向 EMA 估算校准（`[0.35, 64.0]`）**均已实现并验收；**Layer 3（上游超限响应式兜底）**与显式 provider cache breakpoint 为后续升级项。

## 1. 设计原则

1. **先控源头，再做零成本可逆折叠，最后才做有损大模型摘要**：真实轨迹中 75%～90% 的 token 来自大体积 `role="tool"` 回执；直接用大模型做散文摘要会过早丢失精确行号、符号名与错误原文。
2. **日志真源与请求投影分离**：磁盘 WAL 与 `State.Messages` 永远保留原始回执、一行不改；仅在发送给大模型前通过纯函数 `contextmgr.ProjectMessages` 按水位实时投影，确保**完全可逆、零表结构变更、重启/冷接管前缀逐字节一致**。
3. **单一触发线 + 余量门禁，彻底杜绝缓存抖动**：平时（`< 80%`）绝不动旧前缀，吃满 KV-Cache；撞线时仅在能够保留最近 6 轮且腾出充足跑道（`<= 60%`）时才提交 Layer 1，否则绝不白吃一次 Cache Miss，当场升级走 Layer 2。

## 2. Layer 0：源头限流（工具级 + 系统级分工）

将“本身在磁盘上的工作区文件/可重查索引”与“一次性瞬态大输出”拆开处理，避免把工作区已有文件重复拷贝进 `objects/`：

| 类别 | 适用工具 | 限流与落盘策略 | 实现入口 |
| --- | --- | --- | --- |
| **工作区自限流工具**（不落 `objects/`） | `builtin__read_file` | 默认 `max_lines=250`（上限 `500`）、单页字节硬顶 `16 KiB`（超长单行按 UTF-8 安全截断），截断时返回 `next_start_line` 引导按行分页。 | `internal/sandbox/files.go`、`internal/tool/file_definitions.go` |
| **工作区自限流工具**（不落 `objects/`） | `builtin__grep` | 直接调用原生 `rg`（`--no-follow`、`--max-filesize=256K`、`--max-columns=300`、`--json`），支持 `glob`、`ignore_case`、`context_lines`（0–5）、`output_mode`（`content` / `files_with_matches` / `count`）与 `max_results`（默认 50，上限 200）；单次响应硬顶 `12 KiB`，超限取消子进程并标 `limited: true`。 | `internal/sandbox/files.go`、`internal/tool/file_definitions.go` |
| **工作区自限流工具**（不落 `objects/`） | `builtin__list`、`builtin__find` | 上限 100 项且总字节 `<= 12 KiB`，不落 `objects/`。 | `internal/sandbox/files.go` |
| **瞬态大输出**（系统级落 `objects/`） | `exec_command`、`poll_command`、第三方 MCP | JSON 回执超过 `ToolResultBytes`（默认 **`12 KiB`**）时，完整原文落 `objects/<sha[:2]>/<sha>`，给模型的预览采用**头尾预览**（默认头 ~1.5 KiB + 尾 ~2.5 KiB，随 `ToolResultBytes` 自适应缩放），优先保留末尾报错栈。 | `internal/harness/task_objects.go` |

## 3. Layer 1：程序性可逆折叠与升级门禁（已实现）

### 3.1 核心参数与水位

配置位于 `contextmgr.Config`（[internal/contextmgr/context.go](../internal/contextmgr/context.go)），水位持久化在 `taskstate.Context`（[internal/taskstate/context.go](../internal/taskstate/context.go)）：

- `InputBudget`：默认 `504K`（512K 窗口预留输出与安全余量，可按模型覆盖）。
- `Trigger`：**单一触发线 `0.80`（80%）**。
- `PruneKeepGroups`：保护窗口，默认 **`6`**——在 `yoris` 中 1 个 Group 严格对应 **1 个 step（1 轮 assistant 决策 + 该步全部 tool 调用回执）**，即永远不动最近 6 轮的全部工具输出。
- `PruneTarget`：`0.35`（35%，批量推进水位的优选目标线）。
- `PruneMinHeadroom`：`0.20`（最小余量要求，即折完必须压到 **`<= 60%`**，保证至少 20% 缓存安全跑道）。
- `PruneMinBytes`：`512` 字节（短回执保留原文）。
- 水位字段：MySQL 会话模式记 `PrunedToolThroughSeq`（全局单调 `seq`）；SQLite 单任务模式记 `PrunedToolThroughStep`（步号）。

### 3.2 决策与升级流程

```text
每轮发请求前估算投影后输入 token：
  ├─ < 80% ──▶ 不动旧前缀，直接发请求（100% 吃满 KV-Cache）
  └─ >= 80% ──▶ 试算 Layer 1（PlanPrune，严格保留最近 6 轮不动）：
                  ├─ 总轮数 <= 6，或全折完仍 > 60%（跑道不足）
                  │    ──▶ 放弃 Layer 1（不白吃 Cache Miss），当场升级 Layer 2 大模型摘要
                  └─ 可压至 <= 60%（二分寻找最早达到 <= 35% 的批切点）
                       ──▶ 一次性推进 PrunedToolThroughSeq 并落 checkpoint（0 LLM 费用）
```

### 3.3 工具差异化折叠规则（纯函数 `ProjectMessages`）

仅对处于水位之内且超过 `PruneMinBytes` 的 `role="tool"` 回执生效（通过同轮 `assistant.ToolCalls` 关联工具名与参数，不额外存元数据）：

- **永不折叠（硬保护）**：`source == "host"` 的拒绝类错误（`USER_DENIED`、`REVIEW_DENIED`）、`effects_unknown == true` / `code == "EFFECTS_UNKNOWN"`、`builtin__request_permissions` 授权结果。
- **1 行紧凑存根**：`read_file`（保留路径、起止行/总行数、字节数、seq）、`grep`/`find`/`list`（保留路径、query、条数、字节数、seq）、成功执行的 `exec_command`/`poll_command`（保留命令摘要、`exit=0`、字节数、seq）。
- **保留失败尾巴**：失败的 `exec_command`/`poll_command`（`!ok` 或非零退出码）保留命令摘要、退出码及**末尾 15 行（上限 1 KiB）错误输出**。
- **通用折叠**：其它 MCP/已外置回执保留工具名、成功标记、`object_id`（或 256 字节预览）、字节数与 `seq`。

### 3.4 估算倍率双向校准（EMA，`[0.35, 64.0]`）

`usageObserver`（[internal/harness/compaction.go](../internal/harness/compaction.go)）用上游真实返回的 `usage.prompt_tokens` 校准本地字符启发式估算，倍率范围放开至 **`[0.35, 64.0]`**（修复此前下限锁死 `1.0` 导致中文场景虚高 1.5～2 倍、提前压缩的问题）：
- 首轮拿到真实 `PromptTokens` 时立即校准到实际模型词表比例（例如中文场景直接降至 ~0.55）；
- 后续轮次采用非对称 EMA：实测偏大时快速上调（`0.4*old + 0.6*observed`）防爆窗，恢复正常后平滑回落（`0.7*old + 0.3*observed`）。

## 4. Layer 2：结构化锚定摘要 + Fork 前缀缓存复用（已实现）

当 Layer 1 无法在保留最近 6 轮的前提下压到 `<= 60%` 时，当场升级进入 Layer 2（核心入口：[contextmgr/context.go](../internal/contextmgr/context.go)、[harness/compaction.go](../internal/harness/compaction.go)、[harness/session_compaction.go](../internal/harness/session_compaction.go)）：

1. **二分选切点（Target = 30%，保最近完整尾部）**：按完整 `Group`（步）边界二分查找最早切点 `cut`，在压到 `<= 30%` 的前提下尽可能保留最多最近完整轮次原文，MySQL 模式下同时附带 `sessionFilesDigest`（任务笔记 + 文件/大对象清单）并固定未覆盖的 `PinnedGoal`。
2. **6 段锚定结构化模板**（`SummaryTokens` 默认提升至 `3072`，单摘要上限 `32 KiB`）：
   - `## 1. 原始目标与硬约束`（逐字保留，增量合并时只增不删）
   - `## 2. 已确认事实与结论`（带来源文件/命令，区分事实与推测）
   - `## 3. 已完成改动与产物`（精确路径、关键符号与测试状态）
   - `## 4. 失败尝试与已排除路径`（报错原文、根因与已排除方案）
   - `## 5. 待办与当前阻塞`（严禁将未执行计划写成已完成）
   - `## 6. 下一步直接动作`（精确到下一个文件或命令）
3. **Fork 前缀缓存复用（优先路径）**：
   - 当被切前缀 + 尾部压缩指令可装入单次 `InputBudget` 时，调用 `SummarizeFork` 复用**与上一轮完全一致的 `system` + `tools` + `wireMessages[:cutEnd]` 前缀**，仅在末尾追加 1 条 `ForkSummaryMessage` 并传 **`tool_choice: "none"`**，直接命中上游 KV-Cache。
4. **极简单次独立兼容回退（去掉历史 16 块二分滚动分块）**：
   - 借助 Layer 0 工具限流与每轮发请求前 80% 监控，被切前半段常规场景必然可单次装入 `InputBudget`，无需复杂的多块滚动状态机（也避免多块滚雪球失真）。
   - 仅当遇到不支持 `tool_choice: "none"` 的兼容模型商（HTTP 400/422）、模型无视约束输出 `tool_calls`、摘要超长/为空，或带 `tools` 的 Fork 恰好贴边超窗时，自动回退到**单次**不带 `tools` 的独立 `Summarize`；5xx 故障、取消与预算耗尽则直接失败，不浪费二次请求。
5. **与 Layer 1 衔接**：摘要落盘（覆盖更新 `sessions.summary` 与 `summary_covered_seq`）后，自动清理已被新摘要覆盖的旧 `PrunedToolThroughSeq` / `PrunedToolThroughStep`。

## 5. Layer 3（后续升级计划）

- **Layer 3（响应式兜底）**：捕获上游 `context_length_exceeded`，动态校准估算倍率后强制执行 `Layer 1 → Layer 2` 并重试本轮请求。
- **显式 Cache Breakpoint**：按主流模型商协议注入显式 cache breakpoint 标记。
