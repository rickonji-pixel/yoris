# yoris 使用指南

当前宿主已接入标准 MCP stdio，以及自动通过 → 模型审核 → 人工兜底的审批链路。主任务与审批统一使用腾讯 TokenHub `ep-itcfepxk`，与恢复模型共用本服务 `config/service.local.json`（可由 HARNESS_CONFIG 指定）。HTTP 轮询游标、流式消息与人工确认继续使用原页面。

编码工具现由独立执行器提供，默认使用 Docker 沙盒：当前目录直接读写、默认断网，内置文件/命令工具和本地 MCP 均在容器内运行。`exec_command` 仍需独立模型审核；新增 `request_permissions` 在审批通过后实际配置附加目录和受控联网。启动、具体变更命令与真实容器验收见 [SANDBOX.md](SANDBOX.md)，工具/协议见 [EXECUTOR.md](EXECUTOR.md)。当前源码已接入 SQLite 元信息、单 task 快照、COS 归档、模型辅助恢复，以及 task 内上下文压缩和任务记忆，见 [RECOVERY.md](RECOVERY.md)。本机 8764 的旧沙盒进程尚未在本轮重启，不能据源码判断它已运行最新恢复逻辑。

已新增 `harness start` / `sh scripts/start.sh` 统一启动：同机独立执行器、常驻基础沙盒、Web多任务；额外权限和第三方MCP继续隔离。传入 `--workspace` 和工作区外的 `--home`，可加 `--sandbox-cpus` / `--sandbox-memory`，完整示例见SANDBOX.md。原 `scripts/web.sh` 保留连接已有执行器/旧兼容模式的行为；本机后台服务使用 `scripts/start.sh`。

新版默认安装目录为 `.harness-mcp`。已把本机三个内置插件的配置与启用状态迁移到独立目录，旧 `.harness` 与用户报告保留，新版活动目录已移出工作区，`.harness-mcp` 为兼容链接；不应让旧进程直接读取新版安装包。外部私有协议插件需先改造为 MCP，再安装。

源码按职责拆为 `harness`、`sandbox`、`approval`、`mcp`、`tool`，以及 `taskstate`、`taskdb`、`archive`、`recovery` 等模块；详细入口见 [代码导航](../internal/README.md)。快速复习与十个面试追问见 [Harness 关键设计笔记](HARNESS_KEY_POINTS.md)。

## 立即运行

已生成当前 macOS arm64 可执行文件 `outputs/harness`。需要 Python 3；自行构建需要 Go 1.25+，首次拉取 Go MCP SDK 依赖需要网络。内置 Python 服务不需要 pip 依赖。CLI 不监听端口；本机后台网页监听 `127.0.0.1:8764`。

### 项目、会话和数据库

网页左侧可新建项目或选择会话。首条消息自动创建会话；继续发送就在同一会话下新增任务。CLI 也走同一提交流程。

```sh
project_id=$(outputs/harness project-create '经营分析' | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
session_id=$(outputs/harness session-create '复购率口径' --project "$project_id" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
outputs/harness run '先梳理口径' --project "$project_id" --session "$session_id" --request-id "${session_id}-001"
outputs/harness tasks --project "$project_id" --session "$session_id"
```

示例用前两步返回的编号提交任务。重发同一条消息沿用它的请求编号，新的一问换一个编号。使用 MySQL 时，先准备一个独立的 MySQL 8.4 数据库，给运行服务设置 `HARNESS_MYSQL_DSN`（Go MySQL 驱动连接串，例如 `user:password@tcp(127.0.0.1:3306)/harness`），再用同一环境启动网页或 CLI。首启安装表结构。默认 SQLite 用于保留现有本地安装；SQLite 的旧记录继续留在原库。当前版本和云端目标的差异见[云端上下文设计](CLOUD_AGENT_CONTEXT.md)。

**已有 MySQL v1 库升级。** 在维护窗口先暂停接单，等待任务结束或保存检查点，停止所有连接该库的旧版网页和命令行进程，备份数据库。配置 `HARNESS_MYSQL_DSN` 后用新版运行 `outputs/harness projects`，它会核对工具参数并升级到 v2。可用 `SELECT version FROM taskdb_schema WHERE id=1` 确认结果为 2，再启动新版服务。迁移若中断可再次运行同一命令；若提示工具参数有分歧，按错误中的任务和调用编号核实旧数据后再试。要回退到旧程序，应配合恢复升级之前的数据库备份。

### 推荐：本地网页

```sh
cd /Users/rickon/learn/manus/3
sh scripts/service.sh status
# 页面已在后台运行，无需再启动。需要重启时：
sh scripts/service.sh restart
```

打开 **http://127.0.0.1:8764**；默认工作区是当前项目，可直接安排读取代码、修改和运行测试。跨工作区访问或联网需由 Agent 调用权限工具，经审核后执行。网页显示动作、实际结果与审批，不默认展示协议封装/内部ID。插件查看/配置/启停与ZIP导入保持；Key仅加载到宿主，已有安装无需重新setup。通用发现验收见 [DISCOVERY_GUIDE.md](DISCOVERY_GUIDE.md)，原网页交互和历史证据见 [WEB_GUIDE.md](WEB_GUIDE.md) / [WEB_EVIDENCE.md](WEB_EVIDENCE.md)。

本机的 8764 是已有的常驻进程。要试刚构建的版本，可以另外开一个临时工作区。终端打印的 `Local web` 就是这次实际监听的地址，按 Ctrl+C 结束该实例。

```sh
sh scripts/build.sh
trial=$(mktemp -d)
mkdir -p "$trial/workspace"
sh scripts/start.sh --workspace "$trial/workspace" --home "$trial/runtime" --addr 127.0.0.1:0
```

全新安装需准备可用的 Docker 引擎，首次用 `sh scripts/build-sandbox.sh` 构建镜像。模型可通过环境变量 `HARNESS_MODEL_API_KEY`、`HARNESS_MODEL_BASE_URL` 和 `HARNESS_MODEL` 配置；已明确配置的本地服务文件按原有优先级生效。

### MCP 管理

打开 http://127.0.0.1:8764/mcp，或从对话侧栏点击“MCP 服务”。可查看/筛选服务、检查连接与实际工具、修改配置、启停、上传 ZIP 预览并确认信任后安装。当前为 stdio 本地安装包，不支持直接粘贴远端 URL。检查连接只握手和发现工具，结束后关闭，不代表服务持续在线。一个服务故障不会挡住其它服务的管理。

可选浏览器验收：安装 Playwright 后设置 `PLAYWRIGHT_MODULE` 指向模块，再运行 `node tests/mcp_ui.test.cjs`（使用临时服务配置，不调用真实模型）。

### 保留：CLI

```sh
cd /Users/rickon/learn/manus/3

# 已有本机迁移目录无需重复 setup；新环境首次安装才运行：
# sh scripts/setup.sh

# 只将已授权的私密配置加载给宿主，不会复制/打印密钥
set -a
source /Users/rickon/learn/manus/.secrets/model.env
set +a

# 新文件名避免禁止覆盖规则阻断重复验收
REPORT="q3-review-$(date +%Y%m%d-%H%M%S).md"
./outputs/harness run "查找本地资料中第三题相关要求并读取原文，总结成三条可执行待办，保存为 $REPORT。"
```

模型会请求工具，终端显示工具名、参数与一次终态结果。需要人工审批时先展示插件 ID/版本、绝对 workspace、有效配置上下文，再展示完整参数和正文。root 是公开目录字段，其他配置值默认 [REDACTED]；真正执行使用完整配置。结果位于默认 root 的 `outputs/reports/`。没有必要先启动服务。

出现审批提示时，输入 `y` 或 `yes` 再回车批准；空行、`n`/其他输入或空 EOF 拒绝。不输入会等待，没有独立审批超时，但等待计入任务总时限；取消/总时限到达返回 CANCELLED。没有自动向 stdin 输入 n 的逻辑。Ctrl+C 可取消本次任务，并终止其正在执行的插件进程组。重复拒绝日志已经修复。

源码包移到其他目录时，先 `cd` 到解压根目录再运行；样例与产物 root 都是相对项目根的配置。上面的私密文件路径仅适用于当前设备，源码包不含凭据；其他电脑自行设置 HARNESS_MODEL_API_KEY、HARNESS_MODEL_BASE_URL、HARNESS_MODEL，不要把它们写进插件或前端。审批未配置时转人工。

## 主要命令

```sh
./outputs/harness help
./outputs/harness list
./outputs/harness show workspace
./outputs/harness config workspace root '"examples/workspace"'
./outputs/harness config reports root '"outputs/reports"'
./outputs/harness tools
./outputs/harness call workspace search '{"query":"第三题","limit":5}'
./outputs/harness call workspace read '{"path":"project-plan.md"}'
./outputs/harness disable reports
./outputs/harness enable reports
```

安装默认禁用。`install <目录> --trust` 表示信任本地代码，省略 --trust 会询问信任；同 ID 不允许覆盖安装。config 的值必须是 JSON，字符串需保留外层引号。禁用状态允许逐项填写必填配置；启用时完整校验；错误配置更新不覆盖旧值。

### 重要：默认搜索的是样例目录，不是整个项目

workspace.root 默认 examples/workspace，即3/examples/workspace中的project-plan.md和todo.txt，只有第三题演示资料。终端cd到3不会让插件自动搜索父目录的1～8题。scanned_files=2是本次配置范围内的扫描数；无命中只说明该范围未命中，不能推断整个项目不存在第二题。模型曾把这个范围说得过大，检索事实以配置和工具结果为准。

如果你选择读取实际第二题资料，可显式限定只读root到2；报告插件不变，仍写到3/outputs/reports。资料内容会发送到OpenRouter，请仅选择可发送的目录。本上下文没有自动替你改这个配置：

```sh
./outputs/harness config workspace root '"/Users/rickon/learn/manus/2"'
REPORT="第二题-$(date +%Y%m%d-%H%M%S).md"
./outputs/harness run "读取 TASK_BRIEF.md 中第二题的要求，整理待办并保存为 $REPORT。"

# 恢复原第三题样例范围（配置会持久化，需自行恢复）
./outputs/harness config workspace root '"examples/workspace"'
```

search是字面关键词搜索，第二题与第2题/第 2 题不是同一个字符串。已知来源路径时直接read更稳妥。若要读项目根question.md，应先明确选择项目根root；不建议不经考虑直接放宽到整个用户主目录。

`--home <目录>` 或 HARNESS_HOME 设置独立注册表；`--workspace <目录>` 或 HARNESS_WORKSPACE 设置插件相对路径的根。默认为当前目录及其 `.harness-mcp/`。注册表的写入加短时锁、原子替换，并在提交前检查含换行的 1 MiB 限额，超限保留旧状态，不抢其他题资源。

`--trace .work/new-run.jsonl` 显式保存模型请求事件、工具参数与结果，不保存内部 reasoning 字段；文件存在时拒绝覆盖。它可能包含本地文本，默认不启用。

### 审批方式（2026-11-08）

不需要逐工具配置规则文件。宿主原生注册表 `internal/harness/builtin.go` 中，工具显式配置 `ApprovalAuto` 才自动通过，其余默认 `ApprovalReview`。判断依据是宿主掌握的实现和边界，不根据工具名或 MCP 自报标记猜测。现有 7 个 MCP 工具全部交模型审核；`builtin` 是宿主保留命名空间，插件不可冒用。

需要审核时，冻结用户目标、工具说明、完整参数、MCP annotations 与执行环境，交独立模型返回 allow/ask/deny。allow 执行，deny 拒绝，ask 转人工；审核未配置、HTTP 失败或非法结果也转人工。destructive 仅为风险信息，模型结合任务授权、具体对象与影响范围判断，授权明确且范围受限可允许，不再因标记本身强制人工。参数错误、用户此前拒绝的相同调用、取消与工具自身权限限制不能被审批绕过。

无需模型的快速验收：`./outputs/harness call builtin current_time '{}'`。终端/事件中的 `approval_decision.source=program` 表示程序自动通过，model 表示模型决定，fallback 表示模型不可用等兜底，approved/source=user 表示本次人工批准。`--policy` 与 `--approve-writes` 已移除。

write 适用于可信工具的一般创建、编辑能力，不能把任意命令、资金操作或对外发送统一标为 write 来免审批。混合风险的通用执行工具暂按 unknown；工具声明不提供操作系统权限隔离，也不会取消插件自身的路径/禁止覆盖校验。

旧私有协议安装包由旧服务继续使用；本机内置包已迁移到新的 .harness-mcp，并保持原来的配置/启用状态。新包通过 MCP annotations 声明行为，普通 write 是否自动执行仍由审批模型结合具体请求判断。

用户拒绝只阻止同 task 内相同工具及完整参数；参数改动重新判断，JSON 字段顺序/空白、1/1.0 不算变化。用户批准只对当次调用有效；效果未知的写入仍禁止盲重试。approval_decision 事件记录模型审核/人工兜底/拒绝缓存对应的决定，approved 记录人工批准。

### 动态插件与信任边界

插件由 plugin.json 和入口脚本组成。安装目录或网页 ZIP 导入先检查结构与路径，明确确认信任后复制到 .harness-mcp/plugins/<id>，registry.json 记录配置/启用状态，默认禁用。安装不执行入口，也不代表做过代码安全审计。启用后，新的 task 自动把工具声明加入模型 tools；无需改宿主、重编译或重启。当前 task 的工具清单固定，禁用仍会在每次执行前生效。

task开始时启动启用的MCP服务，完成握手和tools/list，同一task复用连接。Docker执行器配置下，这些步骤全部在服务自己的沙盒容器内完成；未配置执行器的兼容模式仍为宿主可信代码执行。沙盒允许修改授权目录，不承诺其中数据无损，安装仍须确认信任。

### 运行预算（14:35 实测后调整）

默认已从 6轮/12次/180秒调为 **12轮模型请求、24次工具调用、5分钟总时限**。每次 run 开头显示生效预算；可在命令前后传正整数和正时长显式调整，例如：

```sh
REPORT="q3-budget-$(date +%Y%m%d-%H%M%S).md"
./outputs/harness run "读取第三题要求，整理三条待办并保存为 $REPORT。" \
  --max-turns 20 --max-calls 40 --timeout 10m
```

审批等待计入总时限，但不计入插件10秒执行时限；[result] 的耗时是含审批的调用总时间。最终答复也需要一轮模型请求，不能把工具轮次当成全部任务预算。TURN_BUDGET 表示最终答复没完成，不代表已保存文件丢失；错误会显示成功工具数量并明确产物保留。不会自动重试、覆盖或回滚已有报告；重测应使用新文件名。预算更大只提高允许上限，不会强制跑满，也可能增加实际费用和等待时间。

## 2～5 分钟验收

1. 执行 setup，list/show 查看两个不同插件，tools 应包含 workspace__search、workspace__read、reports__save；config 修改并查看 root。
2. 执行上述自然语言任务。看到真实模型自主选择搜索/读取与报告保存，完成后打开实际新文件（需要审批时先批准）。真实验证时模型可返回多个调用，宿主会按顺序执行和回传，并不是宿主脚本编排。
3. `disable reports` 后 tools 中只剩只读能力。直接调用 reports 被拒绝；运行“请保存一句话为 disabled-model.md，若无工具请明确说明”，模型不能完成写入。然后 enable 恢复。
4. **不改源码、不重编译**：

   ```sh
   ./outputs/harness install ./examples/echo-plugin --trust
   ./outputs/harness config echo prefix '"[第三方] "'
   ./outputs/harness enable echo
   ./outputs/harness call echo echo '{"text":"新能力"}'
   ./outputs/harness run '调用可用回显工具输出“新能力”，按工具实际结果回答。'
   ```

   如果 echo 已安装，跳过 install；想看完整首次安装可以用一个新的 --home 注册表。宿主从插件清单发现新增 echo__echo，不需代码名称分支。
5. 执行 `call workspace read '{"path":"../question.md"}'` 观察越界拒绝。再次尝试 save 已有报告，工具返回 FILE_EXISTS，原文件不修改；需审批的操作被拒绝时返回 USER_DENIED 且不创建文件。

首版真实报告样例为 `reports/q3-plan-mvp.md`，本轮新报告和运行证据见 [EVIDENCE.md](EVIDENCE.md) 与 REVIEW_FIXES。用户已初步试跑并反馈整体没问题，审批原因复试及最终验收仍待确认，不把自动测试等同于用户接受。

## 核心实现与阅读入口

先读 `cmd/harness/main.go`，了解命令、审批和终端事件；然后读 `internal/harness/agent.go`，只有一个直观循环：收集动态工具 → 请求模型 → 执行工具并反馈 → 继续或结束。assistant 的 reasoning/reasoning_details 只在内存历史中原样保留，不输出或落日志。

`internal/tool/manifest.go` 定义协议与小型平面 schema；`registry.go` 负责真实复制安装、配置和启停；`runner.go` 用独立子进程执行，校验输入/返回并控制超时、输出和回收。**宿主业务无 workspace/reports/echo 分支**，新增能力只需插件清单和入口。

业务在 `plugins/workspace/main.py` 与 `plugins/reports/main.py`，模板在 `examples/echo-plugin/`。开发者按 [PLUGIN_PROTOCOL.md](PLUGIN_PROTOCOL.md) 创建目录即可；不强制 Python，只要可用解释器和 stdin/stdout 协议匹配。

## 实际测试

```sh
cd /Users/rickon/learn/manus/3
sh scripts/test.sh
```

该脚本实际通过：Go `test -race`、`go vet`、53 项 Python 测试、真实 CLI 安装/配置/启停/读写/第三方扩展集成。构建缓存与临时文件放在本题 `.work/`，Go 依赖使用常规模块缓存，不覆盖 HOME/GOPATH。该测试不调用付费模型；模型单测使用内存 HTTP 响应，只验证循环，真实 OpenRouter 证据另外记录。

真实模型已验证四类情形：两插件多步读写、禁用写能力、新增 echo、自报告已存在错误。输出限额测试实际发现并修复了 bytes.Buffer 嵌入导致 io.Copy 绕过 Write 的问题，回归测试已通过。

## 限制和安全边界

**隔离是否生效取决于实际执行后端。** Docker后端实施文件/网络/进程隔离；显式trusted-host及未配置执行器的本地MCP模式没有这些保护。Docker任务目录内的文件包括秘密均可访问，不能把审批和容器解释为绝对安全。

本地的是宿主和工具；模型在 OpenRouter，工具结果会发送过去。演示只使用 `examples/workspace/` 中明确标注的无敏感样例。API Key 不进入源码、注册表、插件请求、子进程环境、交付包或轨迹。

一次 run 默认最多 12 次模型请求、24 次工具调用，总时限 300 秒，可显式配置；每模型请求 60 秒，每工具10秒不变。stdout 1 MiB、stderr 16 KiB。网络错误、异常输出、length 或实际拒绝超额调用明确失败。超额调用本批各有匹配结果，然后以 CALL_BUDGET 非零中止，不再请求模型或输出成功结论；恰好用满额度后模型正常结束仍允许完成。轮次耗尽用 TURN_BUDGET 明确说明已有操作/文件保留、最终答复未完成。已发生工具副作用不自动回滚。不静默换模型、不自动重试付费请求。

`call` 的退出码 0 表示工具成功，失败为非零；`run` 的退出码 0 只表示模型正常结束，不保证用户目标成功，必须同时检查工具 ok/error 与最终说明。例如 FILE_EXISTS 或缺少工具时，模型可以正常说明未完成。模型可能产生不必要调用或对搜索结果过度推断，不保证其每句话无幻觉；可验证的执行事实以工具返回与实际产物为准。

每次 run 有完整工具历史，但不保存跨任务对话。工具列表是启动快照，新装/启用工具在下一次 run 出现。审批后紧邻启动前重查 enabled、配置和清单：禁用返回 PLUGIN_DISABLED，快照变化返回 PLUGIN_CHANGED，需重新发起，不悄悄替换配置。等待输入不算进程已开始、不持注册表锁；不消除检查后极短并发窗口，不强行中断已启动进程。MCP只在任务内复用会话；没有插件商店、升级/卸载、跨任务长期记忆或第五题依赖。已支持 task 内水位压缩、任务笔记和文件登记；配置、恢复及真实验收见 [Harness 关键设计笔记](HARNESS_KEY_POINTS.md#压缩的最短验收)。AGENTS.md 加载暂未实现。

宿主仅按工具名拦截已拒绝工具的重试，不跨不同工具做业务意图比对；模型提示要求不绕过拒绝，但这不是全面防绕过或防提示注入保证。

当前实测为macOS arm64宿主和Linux arm64容器；裸机Linux/Windows未验证。Docker后端销毁独立执行容器，已验证停止脱离进程组的子进程；trusted-host仍只有进程组回收。硬杀执行器/断电后的处理交Runtime或部署层，已发生的文件副作用不会自动回滚。

## 本轮验收与阅读入口

- `internal/mcp/client.go`：握手、发现、分页、任务内连接复用及进程回收。
- `internal/approval/reviewer.go`：审核提示词、模型请求与失败转人工。
- `internal/harness/runner.go`：冻结、审批、复查与 tools/call；`approval.go` 保留决定类型和拒绝去重。
- `plugins/*/mcp_server.py`：内置独立 MCP 服务；`scripts/migrate-mcp.py`：旧内置配置迁移到独立目录，不覆盖旧目录。

运行 `sh scripts/test.sh`：Go race、vet、Python 工具测试、Node 页面回归、构建和真实 CLI 冒烟。若本机默认 Go 低于 1.25，可指定 `GO_BIN=/path/to/go1.25/bin/go`。本轮均通过；另已单独验证腾讯审批模型的三个合成场景。没有把仓库内容发送给审批服务，没有重新验证主模型的完整 task 效果。

## 原生文件工具与任务恢复

通用 list/find/grep/read_file/write_file 由宿主登记、自动审批、转发独立执行器执行（执行器 workspace 内、新建不覆盖），未配置执行器时不向模型暴露工作区工具、绝不本机回退；edit_file 与命令工具需审核；files/workspace MCP 在当前安装配置中禁用，业务 reports MCP 保留。Agent 任务自动保存完整state快照、SQLite控制信息，完成/暂停后归档至COS，支持 `harness resume <task-id>`，Web 侧栏可刷新“已保存的任务”后继续。结果未知时先由恢复模块核对，证据不足交用户选择重试或跳过；resolve保留为外部已核实结果的补充入口。详细示例、数据结构与故障场景见 [RECOVERY.md](RECOVERY.md)。
