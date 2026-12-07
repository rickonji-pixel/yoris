# yoris

`yoris` 是用 Go 编写的通用编码与办公 Agent，支持独立沙盒执行器（Docker）、标准 MCP（stdio）工具扩展、独立模型审核 + 人工兜底审批，以及基于 MySQL + 本地 WAL/封段 + COS 的持久化与跨进程故障恢复。

## 快速开始

需要 **Go 1.25+**，启用容器沙盒需要可用的 **Docker** 引擎。

```sh
sh scripts/build.sh
./outputs/yoris help
sh scripts/build-sandbox.sh
sh scripts/start.sh --home "$HOME/.yoris"
```

启动后按终端输出打开本地 Web 页面。运行任务前需配置模型凭据（二选一）：
- 环境变量：`HARNESS_MODEL_API_KEY`、`HARNESS_MODEL_BASE_URL`、`HARNESS_MODEL`
- 本地配置文件：`config/service.local.json`（或通过 `HARNESS_CONFIG` 指定路径；切勿提交密钥）

## 部署模式

- **单进程（默认）**：`yoris start` 在同一应用进程内同时运行 HTTP 接入与任务 worker，沙盒执行器作为同机子进程启动。设置 `HARNESS_MYSQL_DSN` 即可启用 MySQL 持久化；未设置时默认使用本地 SQLite。
- **多 Worker 独立扩容**：多个进程共用同一个 `HARNESS_MYSQL_DSN`（可选配 COS 归档实现跨机冷接管）：

```sh
./outputs/yoris serve
./outputs/yoris worker --id alpha --slots 2
./outputs/yoris worker --id beta --slots 2
```

接入层负责请求去重、入队、审批与状态查询；worker 按槽位领取任务并续租执行。

## 常用 CLI

```sh
./outputs/yoris project-create "my-project"
./outputs/yoris session-create "initial-session" --project <project_id>
./outputs/yoris run "分析并修复测试失败" --project <project_id> --session <session_id>
./outputs/yoris tasks --project <project_id> --session <session_id>
./outputs/yoris list                 # 查看已安装 MCP 插件
./outputs/yoris tools                # 查看已发现工具
```

## 文档

- [系统架构与代码导航](docs/architecture.md)：包职责、依赖方向、进程边界与审批/工具发现流程。
- [存储与恢复设计（v6）](docs/storage.md)：三层存储架构（MySQL 9 表 + 顺序 WAL/封段 + 离散大对象）、上下文压缩、主流程 `inflight` 恢复与跨机冷接管。
- [上下文压缩与前缀稳定性](docs/compaction.md)：Layer 0 工具限流/原生 `rg`、Layer 1 程序性可逆折叠（80% 触发 + 保护最近 6 轮 + 60% 余量门禁）及后续 Layer 2/3 规划。
- [Docker 沙盒与权限模型](docs/sandbox.md)：默认工作区隔离、常驻基础容器、动态权限申请（`request_permissions`）与受控出口代理。
- [MCP 插件协议与审批边界](docs/mcp-plugins.md)：stdio MCP 发现/调用、`plugin.json` 安装清单与审核规则。
- [演进路线（Roadmap）](docs/roadmap.md)：下一阶段 5 项核心目标（Eval、三层压缩与 Prompt Caching、Agentic 历史检索、Skills + Subagent、长期记忆）。
