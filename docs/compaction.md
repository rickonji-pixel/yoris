# 上下文压缩与前缀稳定性设计

本文描述 `yoris` 的分层上下文压缩方案，在**不破坏 v6 只追加日志（`active.jsonl` / `sealed_*.jsonl`）与 KV-Cache 前缀稳定性**的前提下，把长程任务的上下文成本与精度损耗降到最低。

> **当前实现状态**：**Layer 0（源头限流与工具改造）**、**Layer 1（单一触发线 + 保护最近 6 轮 + 余量门禁程序性可逆折叠）**与 **EMA 估算校准**均已实现并验收；**Layer 2（Fork 缓存结构化摘要）**与 **Layer 3（超限响应式兜底）**为后续升级项。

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

### 3.4 估算倍率防膨胀修复（EMA）

`usageObserver`（[internal/harness/compaction.go](../internal/harness/compaction.go)）不再使用永久单调递增的 `math.Max`，改为非对称平滑更新：
- 实际 `PromptTokens` 高于当前倍率时快速上调（`0.4*old + 0.6*observed`），防爆窗；
- 恢复正常轮次后平滑回落（`0.7*old + 0.3*observed`），避免单次异常轮把倍率永久锁死导致过早压缩。

## 4. Layer 2 & Layer 3（后续升级计划）

- **Layer 2（大模型摘要升级）**：保留当前兜底链路，后续将 `SummaryPrompt` 升级为 6 段锚定结构化模板（原始目标与硬约束 / 已确认事实 / 已完成改动 / 失败尝试与死路 / 待办阻塞 / 下一步动作），并支持 **Fork 前缀缓存摘要**（复用主对话前缀 + `tool_choice: "none"` 命中 KV-Cache，失败回退独立请求）。
- **Layer 3（响应式兜底）**：捕获上游 `context_length_exceeded`，动态校准估算倍率后强制执行 `Layer 1 → Layer 2` 并重试本轮请求。
