# AGENTS.md

本项目 `yoris` 是用 Go 编写的通用编码与日常办公 Agent。本文件面向 Coding Agent，只保留长期稳定的协作约束、目录导航与验收命令。

## 目标与协作约定

1. **项目目标**：面向互联网常见中型代码仓库的高质量代码开发、调试与测试（不覆盖 UE、Windows 源码等超大型工程），同时复用代码执行能力覆盖常见日常办公任务（文档、表格、数据整理、报告生成）；办公能力按文件格式与输出质量分别验收。
2. **简洁与克制**：优先简洁清晰、便于阅读的实现，避免无必要抽象、分层、冗余字段与死代码。
3. **结论同步文档**：每次形成架构或设计决策后，直接修订 `docs/` 中受影响的现行文档（以 [docs/architecture.md](docs/architecture.md) 与 [docs/storage.md](docs/storage.md) 为真源），区分已确认决策与实测事实，不堆积历史过程日志。
4. **交付说明**：每轮实现后简明说明完成了什么、核心实现/阅读入口、验收命令与实际测试结果；聚焦必要单测与高风险路径，不追求覆盖率数字。

## 目录结构

| 路径 | 职责 |
| --- | --- |
| `cmd/harness/` | CLI、统一启动 `start`、`serve`、`worker`、`executor` 入口 |
| `internal/harness/` | Agent 主循环、Runner 审批与调度、检查点、上下文压缩、主流程 `inflight` 恢复 |
| `internal/taskstate/` | 运行时状态与消息协议校验 |
| `internal/taskdb/` | MySQL 9 表 / SQLite 存储、租约、控制请求、检查点编解码与历史回读 |
| `internal/sessionarchive/` | 本地 `active.jsonl` WAL、有界 `sealed_*.jsonl` 缓存、大对象 `objects/` 与 COS 客户端 |
| `internal/sessionpersist/` | 后台归档封段器与跨机冷接管 `RecoverLeased` |
| `internal/taskworker/` | MySQL worker 槽位领取与租约续期 |
| `internal/sandbox/` | 独立执行器 HTTP 服务、Docker 容器管理、权限挂载、出口代理与文件/命令 worker |
| `internal/approval/` | 独立模型审批器（`allow`/`ask`/`deny`）与参数指纹 |
| `internal/mcp/`、`internal/tool/` | stdio MCP 客户端与共享工具契约/Schema 校验 |
| `internal/webapp/` | Web UI 与 HTTP API（含 `static/app.js`） |
| `docs/` | 现行架构、存储、沙盒与 MCP 插件文档 |

## 常用验证命令

```sh
# 1. 编译、静态检查与前端校验
go build ./...
go vet ./...
go build -o .work/yoris-v6 ./cmd/harness
node --check internal/webapp/static/app.js && node tests/stream_ui.test.cjs

# 2. 全仓 Go race 回归（连接隔离临时 MySQL 8.4；macOS 需显式指定真实路径 TMPDIR 避开 /var 软链）
mkdir -p .work/tmp && printf '{}' > /tmp/empty-config.json
TMPDIR="$PWD/.work/tmp" \
HARNESS_CONFIG=/tmp/empty-config.json \
TASKDB_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<test_db>?parseTime=true' \
TASKDB_MIGRATION_TEST_MYSQL_DSN='root@unix(<mysql.sock>)/<mig_db>?parseTime=true' \
go test -race -p 1 -count=1 ./...

# 3. 双 Worker 真实进程强杀接管冒烟
python3 scripts/mysql_workers_smoke.py --mysql-socket <mysql.sock> --harness .work/yoris-v6
```

## 红线与注意事项

- **严禁提交凭据或本地临时产物**：不要提交 `config/service.local.json`、`.env`、`.work/`、本地压缩包或真实 API Key。
- **隔离测试环境**：不要触碰用户已有运行服务、生产/个人数据库或工作区数据；运行 `--home` 必须位于工作目录之外。
- **变更打包清单时同步 `scripts/package.py`**，确保打包校验不引用已删除路径。
