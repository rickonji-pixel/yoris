# yoris

yoris 是用 Go 编写的通用 Agent，面向代码开发、调试和日常办公。它能在独立执行器里读写文件、运行命令，支持 Docker 沙盒、MCP 工具和人工审批。

## 快速开始

在仓库根目录执行。构建需要 Go 1.25 及以上，启动沙盒需要可用的 Docker 引擎。

```sh
sh scripts/build.sh
./outputs/yoris help
sh scripts/build-sandbox.sh
sh scripts/start.sh --home "$HOME/.yoris"
```

按启动输出打开本地网页。发送任务前，设置 `HARNESS_MODEL_API_KEY`、`HARNESS_MODEL_BASE_URL` 和 `HARNESS_MODEL`，或在本地填写 `config/service.local.json`。旧命令 `outputs/harness` 仍可使用。

接上 MySQL 时，给 `start` 设置 `HARNESS_MYSQL_DSN` 即可。默认部署只启动一个应用进程，里面同时运行 HTTP 接入层和领取任务的 worker。沙盒执行器由应用另起子进程。

## 需要独立扩容时

为两个进程配置同一个 `HARNESS_MYSQL_DSN`。分别在两个终端运行：

```sh
./outputs/yoris serve
./outputs/yoris worker --id alpha --slots 2
```

接入层登记请求、返回状态和接收审批。worker 按空闲槽位从 MySQL 领取任务并续租，可用不同的 `--id` 再起多个 worker。worker 需要模型配置，涉及工作区操作时还需配置对应的执行器。

## 运行与设计

- [运行指南](outputs/README.md)包含插件安装、命令行和 Web 使用方式。
- [设计文档](outputs/DESIGN.md)记录当前实现、最近讨论的结论和待实现方案。
- [当前存储与恢复方案 v6](outputs/SESSION_STORAGE.md)：项目、会话、任务、本地 WAL/封段与 COS 离散对象、MySQL 9 表引用、压缩、审批与故障恢复的完整流程及实际限制。
- [历史 MySQL 设计与双 worker 验收](outputs/CLOUD_AGENT_CONTEXT.md)：保留早期设计与验收入口，存储分工以 v6 为准。
- [沙盒](outputs/SANDBOX.md)和[工具恢复](outputs/RECOVERY.md)说明文件与网络权限、审批及外部调用结果未知时的处理。
