# AGENTS.md

本项目 `yoris` 目标是打造领先的通用编码与日常办公 Agent（对标 Claude Code、Codex、Manus、Antigravity 等一线产品）。本文件仅保留长期稳定的协作约定、验收命令与红线；模块细节见 [docs/architecture.md](docs/architecture.md) 与 [docs/storage.md](docs/storage.md)，阶段演进目标见 [docs/roadmap.md](docs/roadmap.md)。

## 协作约定

1. **简洁与克制**：优先简洁清晰、便于阅读的实现，避免无必要抽象、分层、冗余字段与死代码。
2. **结论同步文档**：每次形成架构或设计决策后，直接修订 `docs/` 中受影响的现行文档，区分已确认决策与实测事实，不堆积历史过程日志。
3. **交付说明**：每轮实现后简明说明完成了什么、核心实现/阅读入口、验收命令与实际测试结果；聚焦必要单测与高风险路径，不追求覆盖率数字。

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
- **变更核心文档或打包清单时同步 `scripts/package.py`**，确保打包校验与实际文件一致。
