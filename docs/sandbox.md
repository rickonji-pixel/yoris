# Docker 沙盒与权限模型

沙盒层（`internal/sandbox`）负责执行隔离、文件/网络权限强制与子进程清理；任务持久化、审批决策与故障恢复由上层 Runtime（`internal/harness` + `internal/taskdb`）负责。

## 1. 工具运行位置

| 工具 | 运行位置与审批 |
| --- | --- |
| `list`, `find`, `grep`, `read_file`, `write_file`, `edit_file`, `mkdir`, `current_time` | Docker 沙盒内执行；按内置工具定义审批（`edit_file` 等写操作经独立模型审核） |
| `exec_command` | 默认复用常驻基础容器，携带 `permission_id` 时使用独立授权容器；始终经模型审核（`allow`/`deny`/`ask`） |
| `poll_command`, `stop_command` | 可信执行器控制面；`poll` 自动放行，`stop` 经审核 |
| `request_permissions` | 可信控制面；经同一审批链路批准后，由执行器真正创建带额外挂载/出口代理的隔离容器 |
| 本地 stdio MCP | `initialize`、`tools/list` 与 `tools/call` 全部运行在对应服务的独立容器内 |

> 未配置执行器的兼容模式会直接在宿主运行可信本地 MCP，不具备容器隔离，不要与沙盒模式混淆；启用 Docker 执行器后失败不会静默回退到宿主执行。

## 2. 默认权限与常驻基础容器

- **工作区挂载**：当前工作目录挂载至容器内 `/workspace`，可读写、删除与执行，修改直接作用于原目录。因此工作目录内的 `.git`、`.env` 等文件对任务可见，**请勿将 `--home`（运行状态、安装包、凭据）放在工作目录内部**（启动时会拒绝该配置）。
- **最小权限基线**：容器默认 `--network none`、`--read-only`、`--cap-drop ALL`、`--security-opt no-new-privileges=true`、非特权 UID/GID、受限 `--cpus`/`--memory`/`--pids-limit` 与可写 `/tmp` tmpfs；不挂载宿主父目录、SSH agent 或 Docker socket。
- **常驻基础容器与子进程回收**：普通文件/命令调用跨任务复用同一个基础容器，任务结束只清理本任务句柄，执行器退出时删除容器。容器内 worker 使用 Linux `subreaper` 收养并清理脱离进程组的后代进程（支持取消与超时回收）。同 UID 的多任务共享基础容器和工作区，**不适用于互不信任的多租户强隔离场景**。
- **MCP 发现顺序**：每个任务启动时，执行器为启用的 MCP 服务拉起独立容器并只读挂载其安装包，经 `docker exec -i ... yoris sandbox-mcp ...` 走 stdio 完成 `initialize` 与 `tools/list`。若某第三方 MCP 在握手阶段就需要额外网络或宿主机目录，当前版本不会在发现前动态扩权，发现将直接失败。

## 3. 动态权限申请（`request_permissions`）

当任务需要读取工作区外的目录或访问特定外网域名时，主模型需调用 `request_permissions`：

```json
{
  "reason": "读取相邻仓库的接口定义",
  "filesystem": [{"path": "/projects/shared-proto", "access": "read"}],
  "network": ["registry.npmjs.org:443"],
  "scope": "call",
  "ttl_seconds": 300
}
```

1. **审批与鉴权**：Runner 冻结参数并交给独立审批模型（不确定或异常转人工）；批准后通过鉴权 HTTP 提交给持有 Docker 控制权的执行器。
2. **目录授权**：执行器校验路径合法性（拒绝特殊文件、socket 与超限扫描），创建绑定挂载的新容器（只读挂载使用 `readonly`，不修改宿主文件权限），返回 `permission_id` 与容器内路径 `/extra/N`。
3. **受控联网**：授权容器仍保持 `--network none`，执行器在宿主侧起受控出口代理并挂载专用 Unix socket，容器内回环代理仅放行已批准的精确 `域名:80/443`，解析后拦截私网/回环地址并固定连接 IP（仅支持 HTTP/HTTPS 代理，不支持原始 TCP/UDP/SSH 或内网直连）。
4. **作用域与回收**：`scope=call` 单次消费后回收，`scope=task` 在任务内复用（最长 TTL 600 秒）；到期或任务结束时销毁对应容器与临时卷。

## 4. 构建与启动

```sh
sh scripts/build.sh
sh scripts/build-sandbox.sh
sh scripts/start.sh --workspace /path/to/repo --home /path/outside/repo
```

容器镜像定义见 [sandbox/Dockerfile](../sandbox/Dockerfile)（内置 Go、Python 3、Node/npm、Git、rg、curl）。
