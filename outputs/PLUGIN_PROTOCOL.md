# MCP 插件接入

当前宿主使用官方 Go MCP SDK v1.6.0，只接入 **stdio**：宿主启动本机子进程，通过标准输入/输出交换 JSON-RPC 2.0 消息。没有实现远端 Streamable HTTP、resources、prompts 或 sampling；不要向服务声明尚未实现的能力。

## 一次 task 的流程

1. 原生内置工具由宿主注册（Auto 才免审核，默认 Review），保留 `builtin` 命名空间，MCP 不能注册同名服务。下述 MCP 工具全部进模型审核。读取启用的安装包，校验本地配置并启动对应 MCP Server。
2. `initialize` 协商协议版本/能力，再发送 `notifications/initialized`。
3. 调用 `tools/list` 获取实际工具名、说明、JSON Schema 与可选 annotations，处理分页。
4. 将工具列表交给主模型；主模型提出调用，宿主校验参数并冻结操作快照。
5. 审批模型返回 `allow`（允许）、`ask`（人工确认）或 `deny`（拒绝）。破坏性标记交模型结合授权、对象与影响范围综合判断，不额外强制人工。ask 或审核异常/未配置转人工；deny 不执行。
6. 允许后调用 `tools/call`；将结果/错误送回主模型。task 内复用会话，结束时关闭进程。

`tools/list`、`tools/call` 是 JSON-RPC 方法名，不是 HTTP URL。声明 tools 能力的服务器需要实现工具方法；只提供资源的 MCP Server 不必声明 tools。`notifications/tools/list_changed` 是可选能力，本项目固定 task 开始时的工具快照，新 task 重新发现。

## 安装包与标准协议的分工

`plugin.json` 是本项目的安装/启动配置，**不属于 MCP 标准**。保留 `protocol_version: 1` 作为安装包版本；线上的 MCP 版本另由 initialize 协商，内置 Python 服务为 `2025-06-18`。

```json
{
  "protocol_version": 1,
  "transport": "stdio",
  "id": "my_server",
  "name": "我的 MCP 服务",
  "version": "1",
  "description": "本地工具服务",
  "entry": ["python3", "main.py"],
  "permissions": [],
  "config_schema": {"type":"object","properties":{},"additionalProperties":false},
  "default_config": {}
}
```

当前入口格式限定为 `[解释器名, 包内相对脚本]`。接入现有 stdio 服务可提供启动包装脚本；不要求第三方服务采用私有请求格式。安装时确认信任，安装后默认禁用。包内 `tools` 可省略；内置 Python 服务用它生成 tools/list，宿主始终以服务实际返回为准。配置通过 `HARNESS_PLUGIN_CONFIG`、工作区通过 `HARNESS_WORKSPACE` 提供；第三方包装脚本可将配置转换为服务需要的环境或参数。主模型与审批模型密钥不传给子进程。

工具 schema 支持嵌套对象/数组及本地引用；禁止网络加载 `$ref`。配置表单仍只支持扁平字段。模型侧工具名采用 `插件__工具`；不符合模型命名要求的名称使用稳定别名，调用 MCP 时仍使用原名。

## 审批与边界

annotations 是工具作者的可选声明，包括 `readOnlyHint`、`destructiveHint`、`idempotentHint`、`openWorldHint`。审批模型同时看声明、完整参数、用户目标、工作区与脱敏配置。声明不可信：只读标记与删除参数冲突时应按实际操作判断；缺失标记本身不等于需要拒绝。

审批服务未配置、超时、HTTP 错误或结果无法解析时回到人工；同 task 内已被用户拒绝的同一工具和完整参数不再重复询问，参数修改后重新审批。批准后再次检查插件启用/配置/清单与取消状态。审批回调不能修改最终冻结参数。

**MCP 和模型审批均不是沙盒。** 发现工具必须先启动服务，恶意进程可能在 tools/call 之前就作恶；当前只运行用户信任的代码。目录边界由内置业务工具检查，外部进程尚未受操作系统文件/网络隔离，不能据此声称能安全运行任意插件。

发现握手最多 10 秒；每服务最多 256 工具、32 页；报文每行 1 MiB、会话 stdout 合计 16 MiB、stderr 合计 16 KiB。取消/超时关闭会话并回收进程组，不自动重连或重放调用。请求已发出而结果未知时保留副作用未知提示，写操作不能盲重试；杀进程不能回滚远端效果。

标准参考：[工具](https://modelcontextprotocol.io/specification/2025-06-18/server/tools)、[生命周期](https://modelcontextprotocol.io/specification/2025-06-18/basic/lifecycle)、[传输](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports)。
