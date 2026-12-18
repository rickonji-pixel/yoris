# 演进路线（Roadmap）

在 v6 存储/恢复与 Docker 沙盒底座稳固的基础上，下一阶段目标是对标一线通用 Agent（Claude Code / Codex / Manus / Antigravity），按以下 5 项核心能力逐一攻克（按优先级顺序推进）：

## 1. 三层上下文压缩 + Prompt Caching 与前缀稳定性工程（Layer 0 / 1 / 2 已落地，详阅 [compaction.md](compaction.md)）
- **三层漏斗**：
  1. **源头限流（已完成）**：`read_file`（250 行 / 16 KiB 分页）、原生 `rg` `grep`（glob / ignore_case / context_lines / files_with_matches / count / 12 KiB 上限）自限流且不落 `objects/`；`exec_command` / MCP 超 12 KiB 落 `objects/` 并返回头尾预览。
  2. **程序性可逆压缩（已完成）**：统一 `80%` 触发线 + 保护最近 6 轮（6 个 step 全部 tool）+ 必须压至 `<= 60%` 的余量升级门禁；通过 `State.Context.PrunedToolThroughSeq` + 纯函数 `ProjectMessages` 按工具差异化折叠，不修改 WAL，与 v6 存储正交；同步实现 `[0.35, 64.0]` 双向 EMA 估算校准。
  3. **大模型结构化摘要（已完成）**：6 段锚定结构化模板（`SummaryTokens=3072`）+ **Fork 前缀缓存复用**（复用 live 前缀与 `tools` + `tool_choice="none"` 命中 KV-Cache）+ 单次独立兼容回退（已移除过度设计的 16 块二分滚动分块）。
  4. **超限兜底与显式缓存标记（待做）**：上游 `context_length_exceeded` 响应式强压重试（Layer 3）与主流模型商显式 cache breakpoint 适配。

## 2. 评测体系（Eval）
- **定位**：验证并量化压缩、缓存、检索、记忆与工具链迭代的真实收益，避免盲改。
- **结构**：
  - **快评层**：压缩前后 token 削减率、KV-Cache 前缀命中率、关键事实/路径召回率，以及独立审批器边界准确率。
  - **端到端编码集**：精选真实仓库修 bug / 加功能 / 重构任务，在隔离 Docker 沙盒内以真实单测结果判定 Pass@1。
  - **端到端办公集**：CSV/Excel 数据整理与报告/文档生成，结合脚本硬断言（格式、数值、公式）与 Judge 质量打分。
- **核心观测指标**：`Pass@1`、总费用与 Cached Token 占比、步数与耗时、压缩次数、失败轨迹归因。

## 3. 历史上下文回溯检索（Agentic Search）
- **原则**：单 session 内历史回溯不引入重型 ES / 向量 RAG，采用**目录 + 精确/正则检索 + 按 `seq` 定点回读**，避免语义模糊与旧结论污染。
- **落地工具**：
  - `list_session_tasks`：读取当前会话任务时间线（`task_id`、`goal`、`status`、`first_seq..last_seq`）作为目录；
  - `search_session_history`：在当前会话的 `sealed_*.jsonl` + `active.jsonl` 上做关键词/正则扫描，返回带序号与角色的命中片段；
  - 复用既有 `read_history` 按精确 `seq` 区间回读原文。
- **远期扩展**：跨海量 session 或接入大型企业知识库时，基于 COS 不可变封段起异步索引消费者（BM25 为主、语义为辅），对外复用同一检索工具接口。

## 4. Skills（按需技能）+ Subagent（子 Agent 隔离）
- **Skills**：将代码规范、Excel/PDF/PPT 办公交付与验版流程、浏览器/领域操作沉淀为按需加载的 `SKILL.md` 技能包，保持基础 System Prompt 精简稳定。
- **Subagent**：支持派发短生命周期子上下文执行高噪声代码探索、并行检索或独立验证，仅将精炼结论返回主上下文，从源头缓解主对话膨胀。

## 5. 长期记忆（用户 / 项目）
- **双层作用域**：项目记忆（构建/测试坑点、架构与规范）与用户记忆（跨项目语言、代码与办公偏好）。
- **渐进披露**：System Prompt 仅注入轻量稳定的记忆目录索引（控制在 1～2 KiB），详细条目通过内置记忆读写工具按需读取与按 topic 覆盖更新，不写入临时任务状态或敏感凭据；不强依赖向量数据库。
