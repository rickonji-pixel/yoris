# MCP 插件协议与审批边界

`yoris` 使用官方 Go MCP SDK（`github.com/modelcontextprotocol/go-sdk/mcp`），当前支持 **stdio** 传输：启动子进程并通过标准输入/输出交换 JSON-RPC 2.0 消息（暂未实现远端 Streamable HTTP、resources、prompts 或 sampling）。

## 1. 任务内调用生命周期

1. **启动与发现**：读取已启用的插件配置，在执行器容器（或无执行器兼容模式的本地子进程）中启动 MCP Server，执行 `initialize` → `notifications/initialized` → `tools/list`（支持分页）。
2. **工具冻结**：将发现的工具定义与内置工具合并（保留 `builtin` 命名空间）后发给主模型；同任务内工具快照固定，新任务重新发现。
3. **参数校验与审批**：主模型提出调用后，宿主校验 JSON Schema 并冻结参数；全部 MCP 工具均进入独立审批模型（返回 `allow` / `ask` / `deny`），仅 `ask` 或审批异常时转人工确认。
4. **执行与清理**：允许后发起 `tools/call` 并回传结果；任务结束、取消或超时时关闭会话并回收进程组，不自动重放有副作用调用。

## 2. 安装包清单（`plugin.json`）

`plugin.json` 是 `yoris` 的本地安装/启动清单（非 MCP 标准字段）：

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
  "config_schema": {"type": "object", "properties": {}, "additionalProperties": false},
  "default_config": {}
}
```

- `entry` 限定为 `[解释器名, 包内相对脚本]`；安装时需确认信任且默认禁用。
- 插件配置通过 `HARNESS_PLUGIN_CONFIG`、工作区通过 `HARNESS_WORKSPACE` 传入；主模型与审批模型密钥绝不传入插件子进程。
- 模型侧工具命名格式为 `插件ID__工具名`（必要时映射稳定别名，调用 MCP 时仍传原名）。
- 工具参数 schema 支持嵌套对象/数组与本地 `$ref`，禁止网络加载 `$ref`。

## 3. 审批与安全边界

- **Annotations 不可信**：MCP 工具声明的 `readOnlyHint` / `destructiveHint` / `idempotentHint` / `openWorldHint` 仅作风险参考，审批模型会结合用户目标、完整参数与执行环境综合判断，不因为声明只读而自动放行，也不因为声明破坏性而机械拦截。
- **审批不可篡改参数**：人工确认回调只能批准或拒绝已冻结的调用参数；同任务内已被人工拒绝的完全相同调用不再重复询问。
- **限额与故障语义**：发现握手上限 10 秒；每服务最多 256 工具、32 页；单行报文上限 1 MiB，会话 stdout 上限 16 MiB、stderr 上限 16 KiB。请求已发出而进程中断/超时时返回 `EFFECTS_UNKNOWN`，禁止主模型盲目重放。
- **隔离前提**：审批模型本身不是沙盒；仅在启用 Docker 执行器时，第三方 MCP 才受容器文件系统与无外网隔离约束。

标准参考：[MCP Tools](https://modelcontextprotocol.io/specification/2025-06-18/server/tools) · [MCP Lifecycle](https://modelcontextprotocol.io/specification/2025-06-18/basic/lifecycle) · [MCP Transports](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports)
