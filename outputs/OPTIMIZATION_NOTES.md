# 第三题优化上下文接手记录

首次接手14:59；用户15:33将工具参数/错误/扩展排在压缩前，16:01确认第三题完成并授权修复。16:02先保存独立完成基准，再实施工具/runtime边界修复。已落主DESIGN，实际交付/证据见TOOL_RUNTIME_FIXES.md；RUNTIME_ANALYSIS.md的压缩和预算建议仍未实施。本记录下文保留接手时事实，不把历史状态当当前版本。

## 接手时实现（14:59）

Go 标准库 CLI 宿主，Python 标准库独立插件；无后台服务或端口。安装复制清单与入口，默认禁用，支持查看、配置、启用/禁用、工具枚举、直接调用及真实 Agent run。插件业务不写死在宿主。

`workspace` 搜索/读取真实 UTF-8 .md/.txt，`reports` 审批后排他创建 Markdown，`echo` 是不改宿主即可安装的开发模板。指定模型为官方 OpenRouter `deepseek/deepseek-v4.1-flash-1017`，reasoning 开启；每次 run 保留完整消息与工具反馈历史，内部 reasoning 只在内存，不落 trace。

此前审查 R01～R04、拒绝重复日志与默认预算已修订。当前 12 轮/24 次工具/5 分钟，可显式覆盖。源码、交接和历史真实轨迹相互符合，但仍待用户最终验收。

## 阅读入口

| 文件 | 核心职责与注意点 |
| --- | --- |
| `cmd/harness/main.go` | 命令解析、人工审批、事件显示、JSONL、预算与模型入口约束 |
| `internal/harness/agent.go` | 动态工具清单 → 模型 → 工具 → 匹配 call_id 反馈；单任务消息历史 |
| `internal/harness/runner.go` | 冻结请求、审批上下文脱敏、启动前重查、进程组回收与协议/大小限制 |
| `internal/harness/registry.go` | 独立复制安装、原子状态保存、短时 flock、配置/启停、1 MiB 限额 |
| `internal/harness/manifest.go` | 协议 v1、严格未知字段校验、平面 schema 子集 |
| `plugins/workspace/main.py` | 字面关键词搜索、目录描述符/O_NOFOLLOW、文件与扫描限额 |
| `plugins/reports/main.py` | 简单文件名、排他创建、UTF-8 限额、失败清理 |
| `examples/echo-plugin/` | 无宿主导入、无模型依赖的最短开发示例 |
| `scripts/{test.sh,smoke.py,build.sh,package.py}` | 回归、CLI 实测、发布和白名单交付；test.sh 会重建/替换二进制 |

已读所有宿主实现与测试、三个插件及 Python 测试、脚本、设计/协议/使用说明、历史 review 与修订、HANDOFF 及近期预算和真实模型证据。

## 本上下文实际检查

在 `.work/optimization/onboarding-20261104-1458/` 使用独立 HOME、Go cache、GOPATH 与 TMPDIR：

- `go test -race -count=1 -v ./...` 通过；`go vet ./...` 通过。
- Python 24 项测试通过，5.211 秒。包含真实插件进程、路径/字节限额、六进程排他创建与失败清理。
- 当前已安装 workspace 真实直接搜索：第二题无命中，scanned_files=2，truncated=false；第三题搜索命令成功。
- 实际 workspace.root=`examples/workspace`，reports/workspace 当前启用；当前默认未安装 echo。历史 echo 验证使用过独立状态，不把历史安装记录当当前默认状态。
- 测试前后 `cmd/internal/plugins/examples/scripts/.harness` 文件、`outputs/harness` 与源码包逐文件 SHA-256 相同。测试未修改默认状态、安装副本、源代码或已有交付物。
- 当前交付二进制 SHA-256：`6a2d770ddf93732fb0a2759364e925ab3d56abb489c5ba274d86415cbe066c0b`，与原上下文预算版交接一致。

原始证据：专属目录的 `go-tests.log`、`go-vet.log`、`python-tests.log`、`workspace-state.json`、`search-scope.json`、`search-positive.json`、`before.sha256`、`after.sha256`、`integrity.txt`。

本轮没有调用模型、没有执行 setup、没有跑会覆盖原证据/二进制的 test.sh 或 smoke.py、没有重打包或录屏。没有新的真实 LLM 或人工验收证据；历史真实模型轨迹按已有 EVIDENCE 记载，不冒充本轮重测。

## Runtime 方向（15:16 用户确认；15:20 方案建议）

用户纠正：本上下文不以检索范围显示和外围摘要为主，而应负责单任务 runtime 核心。现有完整历史正确，但一直追加、无体积控制、无压缩；旧6轮已调12轮，单纯调高仍没有预算内收尾。

建议补单次RunState、固定任务信息/执行事实/旧摘要/最近完整轮次的上下文视图、阈值触发的同模型有界摘要、软收敛与硬预算、usage观测。压缩按完整assistant+全部tool回复分组，不改保留的reasoning；拒绝和已执行状态由宿主持有，不依赖摘要，不重放副作用。收尾和摘要都在总模型请求额度内，硬超额/取消后不额外请求。

32次模型/64次工具/10分钟与8192单次生成输出仅为候选试验值，未改默认。现有样例统计无相同工具+参数重复，未复现上下文溢出；不把这些当成死循环或压缩成功证据。详细分析及官方来源见outputs/RUNTIME_ANALYSIS.md，统计/来源存于.work/optimization/runtime-analysis-20261104-1516/。

## 协作与下一步

本轮修改harness/{json,manifest,registry,runner,agent}.go，新增核心/HTTP回归，保留所有公开方法与插件v1字段；未改网页产品代码、业务插件或默认配置。原上下文16:10继续讨论通用发现插件/网页纠偏，核心owner只最小改提示为各工具路径/权限契约，不新增发现能力、不扩权限；后续不抢写其新插件或界面。压缩/费用/长期状态仍未实施。

启动仍在3按README加载私密环境后使用新outputs/harness；不要再次setup重置默认状态。已有8763旧进程未重启，新核心下次启动生效，测试没有占用新常驻端口。独立基准outputs/mvp-baselines/mvp-baseline-20261104-160223.zip只读且SHA已校验，后续不改。默认12/24/5m不变；可信插件非OS沙箱。
