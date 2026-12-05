# 系统架构与代码导航

`yoris` 按职责拆分为低耦合模块，`internal/harness` 负责顶层编排，下层包不反向依赖 `harness`。

## 包职责一览

| 包路径 | 职责 | 关键入口 |
| --- | --- | --- |
| `cmd/harness` | CLI、统一启动 `start`、独立 `serve` / `worker` / `executor` 入口 | `main.go`, `start.go`, `serve.go`, `worker.go` |
| `internal/harness` | Agent 执行循环、Runner 审批与调用分发、检查点保存、上下文压缩、主流程 `inflight` 恢复 | `agent.go`, `runner.go`, `checkpoint.go`, `recovery.go`, `session_compaction.go` |
| `internal/taskstate` | 运行态 `State`、消息与工具调用协议校验 | `state.go`, `context.go` |
| `internal/taskdb` | MySQL 9 表 / SQLite 持久化、任务租约、控制请求、检查点编解码与会话回读 | `schema.go`, `runtime_mysql.go`, `context_refs.go`, `external_content.go`, `session_context.go` |
| `internal/sessionarchive` | 本地 `active.jsonl` WAL、`sealed_*.jsonl` 有界缓存、`objects/` 与 COS 对象存储 | `local.go`, `archive.go`, `content.go` |
| `internal/sessionpersist` | 后台封段归档与跨机丢盘冷接管 | `archive.go`, `takeover.go` |
| `internal/taskworker` | MySQL worker 多槽位任务领取、心跳续租与调度 | `worker.go` |
| `internal/sandbox` | 独立执行器 HTTP 服务、Docker 容器生命周期、动态权限挂载、出口代理、容器内文件/命令与 MCP worker | `server.go`, `manager.go`, `files.go`, `worker.go`, `mcp_http.go`, `proxy.go` |
| `internal/approval` | 独立审批模型客户端（`allow`/`ask`/`deny`）与参数指纹 | `reviewer.go`, `decision.go` |
| `internal/mcp` | stdio MCP 握手、工具发现、调用与进程清理 | `client.go` |
| `internal/tool` | 工具定义、语义声明、JSON Schema 校验（纯契约，无执行回调） | `types.go`, `definitions.go`, `file_definitions.go`, `schema.go` |
| `internal/contextmgr` | token 预算估算、完整 step 分组与摘要压缩逻辑 | `context.go` |
| `internal/serviceconfig` / `internal/modelconfig` | 服务配置与统一模型凭据加载 | `config.go` |
| `internal/liveevents` | 实时事件流分发（本地或 Redis） | `events.go` |
| `internal/webapp` | Web 控制台、项目/会话/任务/审批 HTTP API 与前端静态资源 | `server.go`, `tasks.go`, `hierarchy.go`, `static/app.js` |

依赖方向：`harness → sandbox / approval / mcp / tool / taskdb / taskstate / contextmgr / sessionpersist`；`sandbox → mcp / tool`；`approval / mcp → tool`。

## 进程模型

同一可执行文件包含多个运行角色，但在运行时分属不同操作系统进程：

```text
进程 1：yoris start / serve / worker
  HTTP 接入、Agent 循环、Runner 审批分流、MySQL/WAL 持久化
  builtin 文件/命令调用通过鉴权 HTTP 转发给执行器
       │ 鉴权 HTTP（携带管理令牌）
进程 2：yoris executor
  校验路径/网络规则、管理 Docker 容器、创建/撤销权限挂载与出口代理
       │ docker exec
进程 3：容器内 yoris sandbox-worker / sandbox-mcp
  实际执行文件操作、shell 命令或第三方 stdio MCP Server
```

> `internal/tool` 是被 Agent 与执行器复用的共享契约包，不直接操作文件系统或进程；真正的文件读写在容器内的 `internal/sandbox/files.go` 执行。

## 工具发现与审批主链路

1. **工具发现**：`yoris start` 先启动执行器并拉起常驻基础容器，Web 监听前执行一次探测；每个任务开始时在独立容器中启动启用的 MCP Server，通过 stdio 执行 `initialize` 与 `tools/list`，与内置工具合并后再发起首次模型请求。
2. **工具调用与审批**：
   - 主模型提出工具调用 → `Runner.Call` 校验并冻结参数。
   - 内置 `Auto` 类只读工具自动放行；其余内置写/执行工具及全部 MCP 工具交由独立审批模型判定 `allow` / `deny` / `ask`。
   - 仅当审批模型返回 `ask`（或审批服务异常/未配置）时，才写入 `control_requests(kind='approval')`（含 1~2 KiB 精简展示预览 + 64 字符 `binding` 防篡改签名）等待人工确认。
3. **动态扩权**：模型调用 `request_permissions` 经审批通过后，由执行器实际创建带附加挂载或受控出口代理的独立容器，并返回 `permission_id` 给后续调用引用。详情见 [Docker 沙盒与权限模型](sandbox.md)。
4. **中断恢复**：`inflight` 工具调用恢复已合入主流程——可信内置 `no_effect`/`idempotent` 调用直接重置为 `pending` 重试，其余有副作用或外部 MCP 调用以标准 `EFFECTS_UNKNOWN` 回执闭合并登记 `Uncertain` 阻止盲目重放，交回主模型通过普通只读工具核对或向用户确认。详情见 [存储与恢复设计（v6）](storage.md)。
