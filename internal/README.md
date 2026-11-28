# 代码导航

这里按职责分包。`harness` 保留任务编排；下层模块不反向依赖它。

| 目录 | 放什么 | 先看哪里 |
| --- | --- | --- |
| harness | Agent循环、Runner审批/调用编排、检查点、插件注册、执行器客户端 | agent.go、runner.go、mcp_runtime.go、executor_client.go |
| sandbox | 执行器HTTP服务、容器创建/销毁、权限挂载、出口代理、文件/命令和MCP运行 | server.go、manager.go、files.go、mcp_http.go、worker.go、proxy.go |
| serviceconfig / modelconfig | 服务JSON配置及主模型/审批/恢复统一模型配置 | config.go |
| contextmgr | 输入预算、完整 step 分组、摘要和压后上下文 | context.go |
| taskstate | 活动任务快照、记忆/历史引用、原子文件保存、协议恢复校验 | state.go、context.go |
| taskdb | 项目、会话、任务及用户决定；MySQL 模式下另存运行记录、恢复检查点和历史索引 | projects.go、schema.go、runtime_mysql.go |
| archive | 固定对象的COS归档与下载 | cos.go |
| recovery | 独立恢复模型的输入/动作协议与通用核对提示词 | model.go |
| approval | 独立审核模型、allow/deny/ask决定、人工审批请求与参数指纹 | reviewer.go、decision.go |
| mcp | stdio MCP握手、发现、调用、输出校验和进程连接清理 | client.go |
| tool | 工具/调用/结果契约，JSON校验、内置工具定义 | types.go、definitions.go、file_definitions.go、schema.go |
| webapp | 网页、HTTP界面、用户审批交互 | server.go、tasks.go |

依赖方向：`harness → sandbox/approval/mcp/tool`；`sandbox → mcp/tool`；`approval/mcp → tool`。`harness/api.go` 是原公开API的薄兼容层，主要为类型别名，不复制底层实现。`tool.Response.UnsafeToRetry` 只为跨包使用导出，`json:"-"` 保证不变成可由外部输入设置的协议字段。

集成测试仍放在harness，因为要检验Runner、审批、执行器和MCP的整条链路；审批HTTP单测在approval，MCP声明映射在mcp，出口规则单测在sandbox。根目录 `sandbox/Dockerfile` 是镜像构建文件，不是另一套Go实现。

## 代码包与运行进程的区别

`tool`是共享代码包，不是另一个进程。这里只放工具名称/说明/参数格式、审批模式声明、调用/结果结构和校验；`Definition`没有执行回调，文件工具的真正实现只在`sandbox/files.go`中。

```text
进程1：harness run / serve
  Agent、Runner、审批分流；把工具定义发给模型
  builtin调用绑定HTTP转发函数，不直接调用文件实现
       │ 鉴权HTTP
进程2：harness executor
  接收请求、管理容器、实施授权和停止
       │ docker exec
进程3：沙盒内 harness sandbox-worker / sandbox-mcp
  执行文件操作、shell命令或MCP服务
```

同一项目可以构建多个角色的入口；使用相同的可执行文件名不代表同一个操作系统进程。`tool`定义被Agent用于展示/校验，也被执行器用于再次校验，是代码复用。`request_permissions`、poll/stop是管理操作，实际由可信执行器实施；审批分流在Agent侧Runner中。仅未配置执行器的旧兼容模式保留控制侧current_time与可信本地MCP，该模式不能套用沙盒结论。

## 启动时怎样取得工具列表

1. `harness start`统一启动同机执行器子进程（`cmd/harness/start.go`）；执行器创建常驻基础容器，Web监听前执行一次工具发现。任务内`harness.Runner.Discover`读取安装注册信息，在现有基础容器上建立逻辑会话。
2. `harness.startSandboxMCP`把已安装服务包交给可信执行器；此时读取的是安装配置，并未在宿主启动服务。
3. `sandbox/mcp_http.go`中的处理函数创建该服务的独立容器，用 `docker exec -i ... harness sandbox-mcp ...` 在里面启动程序。
4. `mcp/client.go`中的`Start`通过标准输入/输出连接容器内程序，执行 `initialize` 和 `tools/list`。
5. 执行器返回真实工具定义；Runner把它们与内置工具合并，Agent才发送第一次模型请求。

MCP初始化失败会让本次发现失败，不回退宿主。需要额外网络/目录才能完成初始化的服务，目前缺少先申请权限再补发现的启动流程；这是现有能力边界，本次目录整理没有悄悄改成放行。

## 从审批到真正授权

`tool.PermissionDefinition`定义`request_permissions`参数 → `harness.Runner.Call`校验/冻结 → `approval.ReviewerFromEnv`建立的独立审核器决定 → 必要时调用人工审批回调 → `harness.executeRemote`经鉴权连接提交 → `sandbox.Server.ServeHTTP`路由 → `manager.grant/create`实际配置挂载/出口 → 返回permission_id。

管理端自己持有Docker控制权，任务容器不持有。普通工具调用的allow不增加目录或网络；只有权限申请成功后，后续调用引用同会话编号，才在对应权限范围内执行。文件权限由挂载强制，网络由出口代理强制，不靠模型自觉遵守。

详细参数、实际Docker命令和有效期规则见 [SANDBOX.md](../outputs/SANDBOX.md)。

普通命令/文件工具在常驻容器内由独立worker执行，`sandbox/supervisor.go`通过控制socket停止当前调用，`reaper_linux.go`收养并清理脱离进程组的后代；额外权限/MCP仍独立容器。Web多任务入口在`webapp/tasks.go`，审批/输出/取消各归自己的run，前端可切换活动任务。任务持久化已接入taskstate/taskdb/archive，恢复编排在harness/recovery.go；恢复模型输入、真实证据和持久核对调用在harness/recovery_context.go，复用Runner的审批与执行。完整流程与实际边界见outputs/RECOVERY.md。


### 项目、会话、任务和 MySQL

- 提交与归属见 `taskdb/projects.go`，持久化表结构见 `taskdb/schema.go` 和 `taskdb/runtime_mysql.go`。Web 使用 `webapp/hierarchy.go`、`tasks.go` 和 `saved_tasks.go`。
- 同会话下一轮选择前文见 `harness/session_history.go`；新会话的项目历史检索见 `harness/task_tools.go` 和 `taskdb/project_history.go`。恢复入口仍是 `harness/checkpoint.go`。
