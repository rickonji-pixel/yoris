## 2026-12-05 存储极简化（v6 终版）与恢复合入主流程

最新整体方案见 [SESSION_STORAGE.md](outputs/SESSION_STORAGE.md) 与 [DESIGN.md](outputs/DESIGN.md)，优先于下方所有旧版记录。取消“MySQL 绝对零正文”限制并去除历史叠加包袱，收敛为极简三层存储 + 主流程恢复：
- **MySQL 9 表**：`sessions` 保留水位与唯一 1 份 `summary`（覆盖写，合并文件清单；删掉 8 个 `snapshot_*` 列、`summary_ref`、`memory_ref` 及独立 `session_memory`/`history`）；`tasks.goal` / `tasks.final_answer` 小正文（<=32 KiB）直存明文、超阈值再溢写 `objects/`（并删去冗余列 `tasks.closed_step` 与 `objects.body_sha`，收紧 `pause_reason`/`binding` 列型）；`task_checkpoints` 内联 `task_memory` 与短合成消息、不再重复存 `summary`/`goal`；`control_requests` 精简为 `approval`（1~2 KB 截断展示预览 + 64 字符 `binding` 哈希，100% 纯 DB）/ `cancel` / `steer`（直存正文 + `applied_seq`）。
- **顺序日志与 COS（无 snapshot）**：彻底删除 `snapshot.json` 与 COS `snapshot/`；本地仅 `active.jsonl` + 有界缓存 `sealed_*.jsonl`（最旧段优先淘汰）+ 仅大块 `objects/<sha[:2]>/<sha>`，COS 上 100% 为不可变只写对象。默认封段阈值 `64 条 / 256 KiB / 600 秒`。跨机丢盘冷接管取消 `RecoveryNotice`/`RecoveredMessages` 特例字段，直接按普通日志消息追加节点切换提示，并由 `CommitColdTakeover` 原子回写重建后的 `task_checkpoints.payload`（紧接崩溃重启不重复注入提示）。
- **中断工具恢复合入主流程与死代码清理**：删除独立恢复模型包 `internal/recovery`、`RecoveryProbe`、`Call.Recovery`、`control_requests(kind='recovery')` 以及 4 个死文件与残余无用辅助函数；重启时内置 `no_effect`/`idempotent` 调用重置为 `pending`，其余 `inflight` 调用闭合为标准 `EFFECTS_UNKNOWN` 并登记 `Uncertain` 阻止盲目重放，直接回到主流程由主模型只读核对或询问用户。

验收：隔离临时 MySQL 8.4.11 下，全仓 `go test -race -p 1 -count=1 ./...`（全部 13 个有测试包通过，0 失败/0 竞态）、`go vet ./...`、Node UI 校验与构建 `.work/yoris-v6` 均通过；双 worker 进程强杀接管冒烟通过（5.93 秒接管，租约 1→2，工具回执不重复，`tasks.final_answer` 明文落库，2 任务完成）。未调用真实模型/COS，未重启既有服务。

## 2026-12-04 v6 存储架构重构（顺序 WAL 切段 + 离散对象分桶 + 9 表）

最新整体方案见 [SESSION_STORAGE.md](outputs/SESSION_STORAGE.md) 与 [DESIGN.md](outputs/DESIGN.md)，优先于下方 v5 及更早记录。按路线 1 将 v5 重构为分层存储：普通顺序对话流只写 `<home>/sessions/<sha256(session_id)>/active.jsonl`（按 `sessions.committed_seq` 截断脏尾），后台封段传 COS 并落有界本地缓存 `sealed_<first>_<last>.jsonl`（默认 16 段 / 16 MiB 最旧段优先淘汰）+ 单文件 `snapshot.json`；仅离散交接/随机读对象（`goal`/`steer`/审批恢复正文/副作用冻结参数/大工具结果/摘要/笔记/探针/`final_answer`）进 `objects/<sha[:2]>/<sha>`。MySQL 从 13 表精简为 9 表，删除 `entries`、`model_attempts`、`context_views`、`session_snapshots`，水位/摘要/快照并入 `sessions`，任务边界与最终答复引用并入 `tasks`，已消费提醒序号记入 `control_requests.applied_seq`。

同步修复 v5 遗留缺陷：接入层不写 WAL、不推进 `committed_seq`，禁止 `reported_revision=0` 排队任务发布空快照或冷接管清空前序有效摘要；压缩切点改为运行时 `State.MessageSeqs` O(1) 直取，消除丢尾 + `RecoveryNotice` 后 SQL `OFFSET` 错位；修复 `ClaimNext` SQL 括号；大工具结果改为本地落盘异步传 COS；`PublishSnapshot` 返回精确被替换旧对象；补齐 `ControlMetadata`/`ControlsMetadata` 使审批轮询/决定/取消全面脱离正文与 COS；定时归档改为本机 `HasActive` 局部扫描。

阅读入口：`internal/sessionarchive/{local.go,archive.go,content.go}`、`internal/taskdb/{schema.go,migration_mysql.go,runtime_mysql.go,context_refs.go,archive_reader.go,session_archive.go,session_context.go,session_recovery.go}`、`internal/sessionpersist/{archive.go,takeover.go}`、`internal/harness/{checkpoint.go,session_compaction.go,task_objects.go}`。

验收：隔离临时 MySQL 8.4.11 下，全仓 `go test -race -p 1 -count=1 ./...`（13 个有测试包全通过，0 失败/0 竞态）、`go vet ./...` 与构建 `.work/yoris-v6` 均通过；双 worker 真实进程强杀接管冒烟通过（`alpha` SIGKILL 后 `beta` 5.92 秒接管，租约代次 1→2，复用原回执，`active.jsonl` 工具回执与最终回复各 1 条、`final_answer_ref` 非空，2 任务完成）。日志 `.work/v6-full-tests.log`、`.work/v6-vet.log`、`.work/v6-workers.log`。未调用真实模型/COS，未重启既有服务，源码未提交。v6 要求新库并拒绝直接打开 v1–v5；离散 `objects/` 本地淘汰、孤儿对象全局 GC 及历史检索尚未实现。

## 2026-12-01 v5 存储与恢复修复

最新整体方案见 [SESSION_STORAGE.md](outputs/SESSION_STORAGE.md)，优先于下方旧版记录。正文在本地/COS，MySQL 保存控制状态与引用；默认接入与 worker 同进程，独立执行器不变。已修复：冷接管遗漏已消费提醒、派发前上传阻塞续租、已封段正文跳过本地、取消依赖COS、完整回执因步骤计数滞后被误判缺失。

阅读入口：`internal/taskdb/call_inputs.go`（事务外发布参数）、`archive_reader.go`（本地优先）、`session_recovery.go` 与 `internal/sessionpersist/takeover.go`（有序补回及副作用证据）、`TaskMetadata`（控制不读正文）。正式回归包含慢上传与取消/换owner/参数变化、提醒不漏不重、证据缺失不重做、离线同盘恢复及HTTP/CLI取消。

隔离 MySQL 8.4.11 的全仓 Go race、vet、构建通过。两个真实 worker 并发领取、强杀、接管验收通过，5.95 秒接管且工具回执不重复。运行入口 `.work/yoris-v5-fix`；复验设置专用 `TASKDB_TEST_MYSQL_DSN`、`TASKDB_MIGRATION_TEST_MYSQL_DSN` 和空 `HARNESS_CONFIG` 后运行 `go test -race -p 1 -count=1 ./...`，双进程用 `scripts/mysql_workers_smoke.py`。日志 `.work/v5-fix-*.log`。

未调用真实模型/COS，未重启现有服务，源码未提交。v5 仍要求新数据库，没有 v1–v4 离线迁移；历史搜索、本地正文自动淘汰和孤儿对象回收仍未实现。不要将共享持久目录进程接管等同于沙盒工作区或后台进程自动换机恢复。

## 2026-11-24 运行审查与真实交付验收

修复了取消与完成并发时的状态冲突、审批写入失败误记拒绝、大整数恢复及网页展示、SQLite 取消后的补档和归档队列阻塞。修正新会话刷新串任务、返回活动会话时未接回事件、环境变量单独配置时启动失效，以及发布包缺少沙盒构建文件、示例插件沿用旧包。真实 Chrome、MySQL、SQLite、Docker 和真实 COS 读回均有验收。原 8764 常驻服务保留，隔离启动见[运行说明](outputs/README.md)。

真实模型完成小型代码修复、同会话复述和 CSV 汇总。pflag 万行代码样本的业务修复正确，但新增测试错误，原任务和明确引导的跟进任务均耗尽预算，交付目录的全套测试未通过。全套回归日志在 `.work/full-review/`，独立工作区验收在 `.work/review-live-1124/`。

## 2026-11-24 MySQL v2 精简与升级

MySQL 从 13 表 82 列精简到 12 表 72 列。步骤通过任务与消息的步号查询；工具明细表在 `call_json.arguments` 保存一份调用参数；六个整份快照归档字段只留在 SQLite。字段、读写时机和上线操作见[表清单](outputs/CLOUD_AGENT_CONTEXT.md#mysql-inventory)与[升级说明](outputs/README.md)。

已在真实 MySQL 8.4.11 上用旧程序制造有工具回执的暂停任务，再用新版升级、重发、换运行目录恢复并追问，工具共执行一次。完整项目回归和 MySQL Go 回归通过。模型回复为本机合成数据。现有后台服务和业务库未切换。

## 2026-11-21 项目、会话与 MySQL 执行记录

网页与 CLI 可建项目、开会话、连续提问和恢复任务；提交编号防止重复执行，同时发往同一会话的新任务返回冲突。配置 `HARNESS_MYSQL_DSN` 后原话、步骤、请求、工具回执、压缩版本及最新检查点入 MySQL；已完成问答可按项目跨会话搜索。既有 SQLite 安装升级项目层级。详见[实际读写与恢复顺序](outputs/CLOUD_AGENT_CONTEXT.md)与[验收用例](outputs/CLOUD_AGENT_CONTEXT.md#accept-projects)。

独立 MySQL 实例、测试子进程和真实 Chrome 已验收；新测试中的模型与 COS 回包为合成数据。现有后台服务、用户工作区及历史任务未迁移到测试数据库。上线多用户需要增加身份/项目授权；自动领取、工作区换机恢复和附件正文索引另列在目标设计中。

## 2026-11-09 上下文压缩、任务记忆与历史归档（已实现）

后续参数调整：按用户要求改为 512K 窗口预留 8K、80%/30%；仅更新默认值与本地服务配置，压缩/恢复定向测试通过，二进制重建成功，未重复真实模型或 COS 调用。

按用户授权先做不加载 AGENTS.md 的版本。新增 contextmgr 管输入估算、闭合 step 分组和摘要；state v3 区分活动 messages、task_memory、current_step、history_segments/objects。用户随后指定按 512K 窗口预留 8K，默认输入预算改为 504K、80% 触发、目标 30%（软目标）；摘要同用配置模型、计入 ModelCalls、不增加 step。当前总请求/工具/时间预算沿用原实现，未承诺无限长任务。

文件引用由 Runtime 根据结构化 artifacts、内置写文件结果及模型显式登记保存；笔记更新不改旧前缀，下次压缩才刷新快照。大结果外置、旧历史不可变保存；先写历史再提交新 state，COS 先上传对象再覆盖 state。恢复直接使用压后的 messages，先处理原未完调用；v2 只允许任务工具增量签名迁移，其它环境变化仍拒绝。核心阅读：internal/contextmgr/context.go → internal/harness/compaction.go → task_tools.go/task_objects.go → internal/taskstate/context.go。设计正文、简短笔记、README 和恢复说明已同步。

验收：完整 scripts/test.sh 通过（Go race/vet、53 Python、Node、真实 CLI/独立执行器；.work/context-regression.log）。新增连续压缩/模型中断恢复、摘要漏地址、记忆前缀稳定、摘要失败/取消/写盘失败、v2 迁移、依赖归档失败/对象损坏检查通过。真实 TokenHub 合成编码任务压缩 3 次、8 step、11 模型请求（含 3 次摘要）、4 文件登记；生成并运行 Python，独立复跑 PASS 42；删除临时本地 state/历史后从真实 COS 恢复通过（context-live.log）。该项为 trusted-host 临时执行器、固定测试审批器，只发送合成数据。

真实 Colima/Docker 的文件/权限、MCP、任务恢复及共享容器进程清理通过（context-sandbox.log）；公网 example.com 的 Proxy CONNECT timeout 未解决，重启既有 DNS 适配服务后单项重跑仍失败（context-sandbox-network.log），不能声称容器整套全通过。未改网络实现，未用 mock 代替。没有做模型最大窗口压力测试或压缩提交瞬间断电实验。二进制已重建，8764 原进程未重启。源码尚未提交；保留此前 DESIGN 中完成判断与 AGENTS.md 后续讨论。复跑命令见 outputs/HARNESS_KEY_POINTS.md 的“压缩的最短验收”。

## 2026-11-09 可信内置语义与通用 MCP 恢复（已实现）

用户确认：内置工具信任宿主语义，no_effect/idempotent直接回pending；外部MCP由恢复模型综合原调用、服务与全部工具定义寻找查询路径。本轮已实现，未写退款/邮件等逐业务恢复适配。独立恢复模型可多次inspect，再决定use_result/retry/wait/ask/skip；恢复业务结论标为recovery_model并附真实证据，保留内置write_file的recovery_verified核对。原参数重试仍走正常审批。

核对走同一个Runner/审批/执行器/沙盒，host_purpose=recovery_inspection限制为观察已有操作；缺少readOnlyHint也可审核，不能通过inspect重做原调用。current_step.recovery_probe保存核对调用自身的pending/inflight/done与父call，查询审批仍入DB，已保存结果恢复后复用，不混入主模型tool_call配对。外部查询自身结果未知则转人工，不递归重放。证据绑定原执行次数；重派发后旧证据不再输入恢复模型；wait后恢复必须新查状态。

核心入口：internal/tool/semantics.go、internal/recovery/model.go（提示词）、internal/harness/recovery.go和recovery_context.go。已同步DESIGN、RECOVERY、简短面试笔记和恢复教程。全量Go race/vet、53 Python、Node、CLI/执行器通过（.work/recovery-mcp-full.log）；新增恢复中断/旧证据测试通过（recovery-mcp-final-targeted.log）。真实TokenHub恢复与审批模型自行找到合成MCP两级查询路径，确认结果无重复执行（recovery-mcp-live.log）；真实Docker中查询也只发生在执行器工作区（recovery-mcp-sandbox.log）。仅发送合成任务给模型，未发送用户仓库；未重复COS测试。

用户随后授权最终review与提交：复核MCP声明不能绕过审批、核对调用跨中断恢复、真实证据与执行次数绑定、主模型消息配对，未发现新的阻断问题。提交前全量回归再次通过（.work/recovery-commit-review.log），真实Docker的MCP核对与原任务恢复均通过（recovery-commit-sandbox.log）。本次review未改变运行代码，未重复调用真实模型/COS。二进制已重建，现有8764进程未重启。提交仅包含本轮恢复和标签说明；DESIGN中其他上下文的完成判断讨论保留在工作区。

## 2026-11-08 最终 review 与提交验收

用户已授权 review、修复、commit，并要求简短笔记及约十个面试追问。重点复核审批决定与恢复衔接、state/DB/COS 的保存顺序、执行器与沙盒边界。修复执行器重启换临时端口导致恢复签名不匹配，以及实例变化使已保存审批失联的问题：恢复/审批绑定稳定目标，单次派发仍绑定当前实例。新回归先复现失败，再验证已存结果不重跑、批准/拒绝/待审批保留、真实目标变化仍拦截。

最终验证：.work/review-full.log（Go race/vet、53 Python、Node、CLI及独立执行器）；review-restart-before.log / review-restart-after.log（故障复现及修复）；review-sandbox.log（真实容器文件/权限、网络、取消、MCP、到期清理、任务恢复、共享容器进程清理）。最终二进制与Docker镜像已重建，镜像543efac220a6；未重启现有8764服务，未在本轮重复真实模型/COS付费验证。此前实测记录见下文。简短笔记含10问答：outputs/HARNESS_KEY_POINTS.md；README和RECOVERY已同步。

## 2026-11-08 SQLite、COS与模型辅助恢复（当前源码与交付）

本轮已接入既有沙盒链路，新增taskstate/taskdb/archive/recovery/serviceconfig模块；harness只负责接线与编排。DB三表、单task一个state文件、pending/inflight/done调用状态、逐边界原子保存、结束/暂停归档到固定COS key已实现。events.jsonl不再持久化。审批归属到step中的具体call，用户批准/拒绝/恢复选择先存SQLite，恢复后仍有效；服务关闭时待审批保留pending，不当成拒绝。

未知结果恢复先处理DB选择；可信no_effect可重新读取；其它交同一个TokenHub模型提出只读核对。当前确定性核对适配仅覆盖write_file全文匹配，并检查权限编号一致；其它操作证据不足转用户承担重复风险重试或跳过，不把模型建议当执行事实。只读核对仍走原审批和沙盒。协议保留reasoning、reasoning_content、reasoning_details，不进入公开展示事件。

本服务配置按用户授权写在config/service.local.json（已忽略，不打印/打包），HARNESS_CONFIG可覆盖；主模型/审批/恢复共用ep-itcfepxk。COS使用独立manus-project3-runtime/v1前缀；实测只上传合成内容。新API有/api/tasks、/api/sessions、/api/task-controls、/api/drain；drain先停止接新任务、触发收尾，再轮询ready，未归档或还有执行归属均不能报告就绪。SQLite与工作区仍须另行保留。

核心阅读：internal/taskstate/state.go → taskdb/db.go → harness/checkpoint.go → agent.go/runner.go → harness/recovery.go。完整运行与边界见outputs/RECOVERY.md，10步任务例子见outputs/RECOVERY_TUTORIAL.md。CLI新增tasks/controls/decide/cancel/archive，保留resume/resolve。

验收：runtime-final.log记录全量Go race/vet、53 Python、Node、CLI/执行器通过；runtime-release-tests.log记录最终恢复模块回归；runtime-protocol-tests.log记录思考字段完整回传/不泄露；runtime-sandbox.log其余容器组通过，新增容器恢复测试修正夹具后单独通过（runtime-sandbox-recovery.log）；runtime-ui.log真实Chrome批准/取消与恢复选择入SQLite通过；runtime-live.log真实主模型流式工具循环、审批、恢复读文件、COS覆盖/下载/摘要版本校验通过。均未发送用户项目内容。

此阶段完成时尚未commit；随后用户授权最终review与提交，见本文顶部记录。已保留此前代码和另一个沙盒任务的修改。outputs/harness与Docker镜像重新构建，现有8764服务未在本轮重启，因此旧进程尚不具有这轮恢复能力。上一个任务的8764部署记录见下节，勿混淆。

边界：单机SQLite+文件锁，不是跨Pod数据库/租约；执行中连盘丢失可能损失未归档进度；云端只归档state，不备份工作区和SQLite。session_id用于分组，未自动继承前task消息。旧job/permission会话不保证恢复；无任意外部副作用恰好一次保证。旧v1检查点拒绝自动转换且保留原文件。直接工具调试模式不等于可恢复Agent task。尚未验证容量、跨机部署或旧格式迁移。

## 2026-11-08 本机部署就绪与统一模型（最新状态）

8764 已切换为 `com.localharness.manus3` 用户后台服务，登录自动启动；脚本自动拉起专用 Colima 虚拟机、独立执行器、常驻基础沙盒并发现 13 个工具。已完成虚拟机关闭后的后台冷启动，未整机重启。实际机器8核/24GB，VM4核/6GiB/30GiB，容器4核/4GiB。Docker CLI与镜像已安装；不需用户手动配置Docker。命令 `sh scripts/service.sh status|restart|stop`，配置/日志在 `~/Library/Application Support/LocalHarness/manus-3`。

用户最新要求覆盖旧OpenRouter默认：主模型与审批模型统一腾讯TokenHub `https://tokenhub.tencentmaas.com/v1`、`ep-itcfepxk`。凭据已保存到工作区外 `/Users/rickon/learn/manus/.secrets/model.env`（0600），旧文件仅转发；共享偏好文档和个人记忆已更新。不要再要求提供OpenRouter凭据，也不要输出密钥。`internal/modelconfig/config.go`共用配置；TokenHub不发送OpenRouter专有reasoning参数。Runtime活动目录已移出工作区，`.harness-mcp`兼容链接；审批配置链接也指向外部控制目录，沙盒内不可读。

完整回归与最终真实容器测试通过；真实TokenHub主模型与审批在8764完成合成Python修复和测试闭环。模型首次超限参数被拒绝后自行修正，无人工代批；具体测试退出码说明见SANDBOX.md。系统提示已明确命令在容器`/workspace`执行，避免把宿主路径用于cd。日志在`.work/ready`，运行说明见outputs/SANDBOX.md。现有未提交修改未提交/清理，Runtime恢复代码保持原有职责。

以下旧记录描述当时状态，“8764未重启”“主模型未验收”等已被本节替代。

## 2026-11-08 常驻共享沙盒与多任务（最新，已实现）

用户明确批准开发。执行器启动即创建一个基础容器，普通文件/命令跨task复用；任务结束清理自己的调用/权限/MCP但保留基础容器，执行器正常关闭删除它。额外授权和第三方MCP继续独立容器，MCP不共用有状态连接或凭据。Web移除单活动任务限制，保留所有活动任务；审批/输出/取消按run分开，相同持久任务重复恢复仍拒绝。任务持久化/恢复/预算/排队仍由原Runtime负责，未另建系统。

新增统一入口 `harness start` / `sh scripts/start.sh`，自动生成私密管理令牌，通过管道等待同机独立执行器就绪，Web监听前在沙盒中发现MCP工具，探测实例随后关闭。主模型/审批密钥不传执行器。Mac的执行器暂存默认/tmp，可用HARNESS_SANDBOX_TMPDIR覆盖；--home必须在workspace之外。原serve/web.sh保留连接已有执行器/旧兼容模式，不自动改现有配置。统一入口默认4核/4GiB可用--sandbox-cpus/--sandbox-memory调整；独立executor默认2核/4GiB可用--cpus/--memory调整。

普通命令和文件工具各有worker，Linux subreaper收养脱离进程组的后代，Unix控制通道取消，核对原子完成标记后报告停止；绝不删除共用容器。进程控制文件仅临时保存并回收，不是持久账本。共享同UID任务不能互为恶意代码安全边界，worker遭恶意终止或无法清理会报告未确认，不能宣称强隔离；文件/Git修改仍共享。保留4并行命令/容器资源上限，移除8会话限制；64条结果满时淘汰已结束的旧结果，不阻断后续新命令。

入口：cmd/harness/start.go；internal/sandbox/manager.go、supervisor.go、reaper_linux.go；internal/webapp/tasks.go和static/app.js。运行/验收命令在outputs/SANDBOX.md，主设计同步修订outputs/DESIGN.md。已有8764服务未重启、业务MCP配置未变、未提交。全量回归与真实容器、浏览器证据以本次shared-*.log为准，后续下方旧记录为当时版本。

本轮验收事实：Go race/vet、53项Python、前端渲染与CLI/独立执行器回归通过（.work/shared-full.log）；最终镜像5组真实容器集成与1组权限/出口规则测试通过（.work/shared-sandbox.log），含12个逻辑会话共用基础容器、A关闭/B继续、setsid超时与取消、双重fork正常退出清理、权限/网络/MCP原有边界。7项任务同时等待审批且决定/取消互不串任务、同一持久任务重复恢复拒绝、70条已结束命令不会被64条结果上限阻断，均有测试。统一应用真实进程验收通过（.work/shared-app-smoke.log）：Web监听前完成MCP发现、独立执行器、并发人工审批、取消A/完成B、任务后基础容器不变、应用退出无容器残留。真实Chrome多任务切换与审批/取消验收通过（.work/shared-ui.log），无前端异常。未调用付费模型，未做容量/满负载压测。交付二进制和镜像已重建，原8764未切换。

## 2026-11-08 目录拆分与执行器边界

用户要求整理harness并说明MCP发现/授权；后续明确追问tool与进程关系。本轮已拆为internal/harness（编排/Runtime/注册/HTTP客户端）、sandbox（执行器与容器、文件/命令实现）、approval（独立审批模型）、mcp（协议通信和子进程环境）、tool（共享定义/契约/校验）。tool没有文件操作实现、没有执行回调；harness/builtin.go只把内置工具绑定到HTTP转发。沙盒内worker使用sandbox/files.go。安装清单读取位于harness/plugin_manifest.go。旧公开类型在harness/api.go用别名/薄转发兼容；底层包不反向依赖harness。

当前进程关系仍是Agent/Runner进程→鉴权HTTP→独立执行器进程→容器worker/MCP进程；代码包共用不代表进程合并。读取安装配置在管理侧，MCP initialize/tools/list在容器内完成，取得工具定义后才首次请求模型。request_permissions先经过Runner冻结/独立审核/必要时人工，再交沙盒管理端实际docker create/start；返回同会话permission_id，后续调用引用，readonly挂载和出口代理负责强制，没有chmod宿主或自动重放失败调用。

现有边界已明确写入文档：若MCP握手阶段就需要额外目录/网络，发现会失败，目前没有先申请再补发现的启动流程；本次没有暗改放行或恢复逻辑。兼容的无执行器模式仍可运行可信本地MCP，不能套用Docker隔离结论。

阅读入口：internal/README.md（目录/进程/调用链），outputs/DESIGN.md最新节，outputs/SANDBOX.md（具体授权命令）。测试脚本test-sandbox.sh已同时覆盖harness集成与sandbox出口单测。测试从读取私有状态改为检查真实执行器收到的授权请求数（拒绝/待人工必须为0），跨任务权限使用真实第二会话验证。全量Go race/vet、53Python、Node/CLI回归通过，日志.work/refactor-full.log；4组实际容器集成与1组出口规则测试通过，日志.work/refactor-sandbox.log。outputs/harness与localharness-sandbox:dev重新构建；未重启8764、未提交、未修改用户Runtime恢复语义。

## 2026-11-08 工具执行与沙盒（本轮最新）

用户确认：只做沙盒，不新增Runtime持久化/恢复/业务记账。先修订outputs/DESIGN.md，再实现Docker后端、request_permissions、受控联网、全部内置工具与动态本地MCP的沙盒执行。默认当前真实目录读写（含隐藏文件），默认断网；权限工具沿用模型allow/deny/ask，批准后实际建环境，返回permission_id，不改宿主chmod。命令仍需审核。每条命令/每个MCP独立容器，取消/超时清理含setsid的后台进程，MCP到期也强制停止。审批上下文包含执行后端和已落实授权；服务只挂自身只读插件包。

代码入口：internal/sandbox/manager.go（挂载/环境/权限/资源/销毁）、sandbox_worker.go（工具）、sandbox_proxy.go（强制出口）、sandbox_mcp.go（MCP）、commands.go（命令）、runner.go（原审批接入）。12个内置工具和启动说明见outputs/EXECUTOR.md、outputs/SANDBOX.md。新增sandbox/Dockerfile、scripts/build-sandbox.sh、scripts/test-sandbox.sh。默认docker；trusted-host必须显式选择。未配置执行器的旧本地MCP仍无沙盒，不混淆。

实际环境：Homebrew安装Docker/Colima，专用profile harness-sandbox，未切换全局context；socket ~/.colima/harness-sandbox/docker.sock，空客户端配置.work/docker-config，镜像localharness-sandbox:dev。虚拟机因UDP DNS不通，临时harness-test-dns.service经已有宿主8118代理做HTTPS DNS，Docker daemon拉镜像同用该代理；具体边界见SANDBOX。不把代理地址/账号凭据传给工作容器。

验收：真实容器测试含文件读写/只读附加目录、拒绝/人工兜底、单次/跨任务/到期授权、批准公网/阻断绕行、内核cgroup配置、后台进程取消与超时、MCP初始化隔离及长调用到期终止；日志.work/sandbox-real.log。全量Go race/vet、53Python、Node、CLI和独立执行器流程通过，.work/sandbox-full.log；未调用真实模型。最终4组真实容器测试及1组权限/出口规则测试全部通过，另实测Python失败测试→rg定位→审批修改→通过、Go编译/运行、Node/Git可用；Go临时目录已明确exec/nosuid/nodev，缓存写/tmp。插件挂载收紧后已复验。

本轮没有提交、没有重启现有8764服务或修改已安装业务配置；outputs/harness重新构建。任务目录内的秘密仍在授权范围；Runtime home必须移出工作区。每容器2核/4GiB/256进程，跨容器任务总资源预算及真实目录磁盘配额尚不支持；不声称已验证裸机Linux/其他架构/Windows、OOM压测、真实模型端到端或恢复。后续运行按SANDBOX.md启动新端口，不把旧网页误认为已切到新后端。

## 2026-11-08 独立执行器与核心编码工具（本轮完成）

原有未提交恢复修改全部保留，本轮未 commit、未重启既有 8764 服务、未改已安装业务 MCP 配置。新增 harness executor 独立进程；通过鉴权 HTTP/JSON 连接，固定目录/身份，Server 无本地回退。list/find/grep/read_file/write_file 迁移，grep 实用 rg；新增 edit_file/mkdir/exec_command/poll_command/stop_command，current_time 控制侧。命令默认关闭、--allow-commands 显式启用，审核仍在 Server；不宣称 OS 沙盒。

入口：internal/sandbox/server.go（通信/身份）、executor_serve.go（进程启动）、files_builtin.go（受限文件与rg）、commands.go（命令会话/进程组）、runner.go（审批/检查点/路由）。启动与11工具清单：outputs/EXECUTOR.md。构建产物 outputs/harness，验收 python3 scripts/executor_smoke.py。独立进程两个目录实证失败测试→审批修改→测试成功、拒绝不改、断线无回退。完整 Go race/vet、53Python、Node及MCP/CLI回归通过，.work/executor-full.log；追加执行目标恢复、参数边界与取消清理测试见 .work/executor-final-targeted.log。可控模型完成工具链，没有调用真实模型或上传仓库。旧任务因工具定义变化不能直接续跑；同版本仅Server重启且执行器实例不变可恢复，执行器重启保守拒绝旧任务。远程TLS/隧道接法已支持配置但未跨机实测；无自动反向穿透、交互终端和操作系统沙盒。

## 2026-11-08 原生工具与持久恢复

第一阶段已提交 9c6ecbb（包含此前 MCP/审批改动及本轮通用工具）。原生 list/find/grep/read_file/write_file 均限 workspace；新建不覆盖。当前 files/workspace MCP 已禁用，reports 保留。后续恢复实现仍在工作区，未另行提交。

恢复入口：CLI run --task-id / resume / resolve；Web 侧栏已保存任务（刷新后选择继续），GET /api/tasks、POST /api/runs 的 resume_id。checkpoint.go 原子检查点及文件锁，agent.go 保存完整上下文/预算/批次位置，runner.go 先持久 intent 再执行并落结果。未知结果阻断，人工核对后 resolve；旧批准不跨进程复用。完整解释和限制在 outputs/RECOVERY.md，当前读 checkpoint 上限64MiB。UI事件单独JSONL，执行以检查点为准。

已通过实际子进程崩溃的两种窗口、人工核对登记后恢复、Web Server 重建和私有推理字段隔离测试；Go race/vet、53Python、CLI/Node及Chrome管理页回归通过。日志 .work/recovery-full.log、recovery-final-targeted.log、recovery-browser.log。8764 服务已重启到本轮恢复实现；无真实模型或付费工具测试。

# 第三题交接

## 2026-11-08 MCP 管理页与审批方案

已实现 /mcp 独立管理页，聊天侧栏入口；单服务连接检查、真实 tools/list、配置/启停、ZIP 预览/信任安装与故障隔离。Go race/vet/build、原页面回归及独立 Chrome 实际交互/窄屏测试通过；测试结果见 .work/mcp-page。正常服务地址 http://127.0.0.1:8764/mcp。

用户已授权审批分流，已完成并验证：宿主原生注册工具显式 ApprovalAuto 才免审核，默认 Review；现有所有 MCP 一律模型审批。allow 执行，deny 拒绝，ask/模型异常转人工。destructive 只是风险信息，由模型综合用户授权、具体对象与影响范围判断，不再强制转人工；提示词已同步。新增原生 current_time 并实测自动通过路径，插件不能冒用 builtin 命名空间。必要的参数冻结、拒绝去重、配置复查和取消检查保留。Go race/vet、53 Python、Node、CLI 与 Chrome 通过；真实审核合成案例证明已授权 destructive 可 allow、越权 destructive 为 deny。整体审查还修正模型工具别名冲突、旧 UI 审批提示、面板直调插件描述混入用户授权的问题；清单与上下文处理记录见 .work/approval-review.md。

## 2026-11-07 MCP 与模型审批（当前）

已用官方 Go SDK v1.6.0 迁移到 MCP stdio，任务内复用服务进程，工具以 tools/list 为准。独立审核使用腾讯 TokenHub ep-itcfepxk；凭据在被忽略的 .secrets/reviewer.env，web.sh 加载，不能输出或打包。annotations 完整交模型参考，不可信；破坏性声明交模型综合判断，模型不可用/结果非法转人工。拒绝去重、冻结参数、批准后复查和副作用未知保护保留。

默认 .harness-mcp 与旧 .harness 隔离，迁移内置配置/启用状态；旧服务未重启。新页面启动：sh scripts/web.sh --addr 127.0.0.1:8764。阅读 MCP/审批分别从 internal/mcp/client.go、reviewer.go、runner.go 入手；接入文档见 outputs/PLUGIN_PROTOCOL.md。此轮仍未实现操作系统沙盒或远端 MCP HTTP。

实测：三个 Go 包全量 race、vet、构建；53 个 Python 测试；Node 流式回归；真实 CLI 安装/动态扩展/审批/取消与进程清理；独立官方 SDK 服务器、嵌套参数和连接复用均通过。真实腾讯审核的合成读取允许、越权删表拒绝、窃取凭据拒绝通过。没有重跑主模型完整任务，不把审核测试冒充主 Agent 能力验收。未提交 Git。

## 2026-11-07 审批简化（历史，已被 MCP 与模型审批替代）

按用户要求删除 Policy/Rule、--policy 及规则样例；审批入口为 internal/approval/decision.go。read/write 自动执行，destructive/unknown 询问。拒绝仍按同 task 内工具名和完整参数去重，未知写入结果保护、冻结及执行前复查保留。旧 requires_confirmation=true 转 unknown 保留人工确认，false 转 read。已安装副本不改：本机 reports 仍为旧标记，需确认；新源插件 write 自动执行。未实现沙盒或 MCP 接入，不可信插件无法靠自报 effect 保证安全。动态插件流程、信任边界和后续建议已修订 DESIGN 与 README。

本轮不提交、不重启已有服务。最终验证结果见 DESIGN 当前节。

本轮实测：三个 Go 包全量 go test -race ./...、go vet、构建通过；Node 语法与流式页面回归通过。真实 CLI 插件集成验证普通 write 无审批写入、高风险拒绝不写入/批准写入、同名文件不覆盖、启停、动态安装扩展及取消父子进程回收通过。HTTP 测试验证 write 自动完成，destructive/unknown 等待且拒绝后无文件；旧标记转换、相同参数拒绝和写入结果未知保护均通过。未调用真实模型，本轮未重复未改动的 Python 插件测试，也未新增浏览器人工验收；已有服务、安装副本与用户配置不变。

## 2026-11-07 第一阶段审批实现与长期目标更新

用户已明确未来三天目标：通用编码 Agent 处理常见中型仓库的开发/调试/测试，并覆盖大部分日常办公。已写入本项目 AGENTS.md、现有 DESIGN 和用户要求的记忆更新笔记；不把目标描述为已完成。

本轮审批改为宿主 Policy 的 allow/ask/deny 三态，CLI/Web 共用 --policy 文件。effect（read/write/unknown）独立描述副作用；默认 read 允许、其他询问。规则精确匹配工具、参数/配置子集与工作目录，deny > ask > allow。allow 规则须绑定绝对 workspace，详细样例和启动方式见 outputs/README.md。人工拒绝只缓存相同工具与完整参数；更改参数可以重新审批，纯 JSON 排版/同值数字不能绕过。效果未知的写工具继续阻止盲重试。

清理：移除 --approve-writes 整批放行、运行时 RequiresConfirmation、Agent 整工具拒绝表、Web 中转 approval 缓存、前端闲置的事件标题表和 detail 函数。旧插件清单只在读取入口转换，新旧字段同时出现拒绝；不覆盖实际安装副本或用户配置。ApprovalRequest 直接传给审批回调，规则决定与人工批准都记录事件。无审核模型、无持久审批、无强制沙盒。未自动提交本轮代码。

阅读顺序：internal/harness/policy.go → runner.go 的冻结/策略/审批分支 → internal/webapp/tasks.go 的 approve → internal/harness/agent.go 的效果未知保护。流式阅读：agent.go 的 CompleteStream → stream.go 的 readCompletionStream / textBatch → Agent.Run 的完整消息回填；游标不在本轮重复展开。

实测（2026-11-07）：三个 Go 包的全量 race 测试、go vet、构建通过；Node 语法/流式页面测试通过；Python 插件 24 项、文件工具 29 项通过。新增规则测试覆盖默认策略、规则优先级及工作区/参数/配置范围、精确拒绝与改参重新审批、跨 task 清空拒绝、拒绝优先于规则放行、未声明效果默认询问和旧清单转换；CLI/Web 集成用真实插件验证自动允许会写入、拒绝/等待审批不会写入。真实 CLI 冒烟验证安装、配置、读写、审批、动态扩展及 SIGINT 回收父子进程通过。首次冒烟的取消夹具未声明 effect，按新默认值等待审批，补齐 write 声明和明确批准后通过，未放宽生产策略。流式协议与实际供应商本轮未新增联机验收；此前 OpenRouter 返回 401（User not found），不能当作真实模型通过。已有服务未重启，旧配置、安装副本与 MVP 基准未修改。

运行：sh scripts/web.sh --addr 127.0.0.1:8764；不加 --policy 使用默认审批。要启用规则，按 examples/approval-policy.json 填写真实 workspace 后加 --policy /绝对路径/policy.json。源码和 outputs/harness 已更新，新进程使用新版本，现有进程不自动更新。

## 2026-11-07 审批学习开始

已基于当前源码梳理触发条件、Web 等待/恢复执行、拒绝与配置变化、CLI 预授权，以及与 Codex Auto-review 的区别，记录于 outputs/DESIGN.md 顶部。此轮没有新增自动审批策略；现状仍是工具级布尔标记，命令行 --approve-writes 为整次运行预授权，网页逐次确认。审批定向 race 测试在三个 Go 包通过。当前源码作为仓库首份基线提交；运行数据、密钥、二进制与历史归档留在本地，不纳入版本库。

## 2026-11-07 对话界面与流式验收

已改为最近任务侧栏、对话正文、底部输入框和独立设置弹窗。正文增量追加，完成时渲染常用 Markdown；原始 HTML 不执行，链接仅允许 http/https。工具过程按 call_id 归并折叠，审批仍展示完整操作及生效目录。新增 GET /api/runs 列出服务内存中的最近五个任务，快照带原始 goal；刷新恢复页面事件，不重执行工具。每次发送仍是独立 task，尚不支持跨 task 连续上下文、服务重启恢复或持久历史。

修复一个流式停顿问题：原短时合并只有后续分片到达才触发排空，现在首片立即发布，后续由 200ms 定时器发布；Close 等待最后发布完成，保证正文事件不会晚于终态。HTTP 约 650ms 轮询与原游标格式保持不变。

验证：全 Go race 测试 / go vet / 构建、Node 语法与渲染安全测试通过；浏览器验证逐步展示、执行中刷新、取消、断流、批准/拒绝及真实文件、历史切换、设置、换行与 390px 窄屏。浏览器使用隔离的可控模型替身，真实插件照常执行。真实 OpenRouter 探测返回 HTTP 401（User not found），未进入模型；供应商实测尚未通过，勿误称已验证。

主要阅读入口：internal/harness/stream.go 的 textBatch；internal/webapp/tasks.go 的 listRuns / runRoute；static/app.js 的 renderEvent / poll；static/chat-render.js。复现浏览器测试：设置 HARNESS_BROWSER_URL_FILE 为临时 JSON 路径后运行 go test -run '^TestBrowserFixture$' -timeout 30m ./internal/webapp；服务持续最多 25 分钟，URL 和隔离工作区写到该 JSON。默认 go test 会跳过此手工浏览器夹具。

启动仍用 sh scripts/web.sh（可传 --addr 127.0.0.1:8764）；本轮更新源码和 outputs/harness，不中断已有服务。旧进程仍运行旧版本，需新建进程使用新版。未改用户插件配置、旧 MVP 包或密钥。界面验收截图：outputs/chat-ui-preview.jpg（合成测试内容）。

## 2026-11-07 第 0 项：模型流式与 HTTP 游标兼容

实现模型 SSE 流式读取、正文增量事件与前端按消息合并；原 HTTP 轮询、审批及模型配置保留。工具调用只在模型响应完整正常结束后执行。reasoning 仍不进入展示事件。未实施后续持久化、沙盒、预算或多 Agent。源码阅读入口：internal/harness/stream.go、agent.go 的 CompleteStream 与 task 循环、internal/webapp/static/app.js 的 renderEvent。设计与学习大纲见 outputs/DESIGN.md 顶部。

验证：Go 全包 race 回归、go vet、构建通过；新增测试覆盖首片在响应完成前可见、工具参数分片组装、reasoning 私密回传、断流不执行工具、取消打断读取、HTTP 游标续读，以及普通 JSON 兼容。Node 语法检查与实际 renderEvent 函数的 DOM 模拟测试通过，验证增量渲染、全文校准不重复、事件回放和中断状态。临时副本首次测试缺少 examples/echo-plugin 样例，补齐原有样例后通过；没有修改对应业务逻辑。未调用真实 OpenRouter 模型，未做浏览器人工验收；已有服务未重启，新建进程才使用新版本。

可重复验证：go test -race ./...；go vet ./...；node --check internal/webapp/static/app.js；node tests/stream_ui.test.cjs。macOS 下使用真实路径的 TMPDIR，避免 /var 符号链接触发插件路径拒绝。

## 2026-11-07 通用 Agent 提示词更新

按用户确认方案替换 internal/harness/agent.go 的 systemPrompt，通用任务执行定位与工具能力/执行环境分开，保留审批和错误协议约束。设计记录已先更新到 outputs/DESIGN.md。

验证：Go 三个包的现有回归测试通过，重新构建成功，已原子替换 outputs/harness；agent.go 的功能代码未改，仅替换系统提示词及其注释。首次测试因 macOS 默认临时路径经过 /var 符号链接，被插件路径检查拒绝；改用 /private/tmp 下的真实临时目录后全部通过，未放宽路径校验。未做真实模型效果评测，也未重启已有服务；新提示词在新进程中生效。

更新时间：2026-11-04 16:32（本机资料发现纠偏与集成发布）。所有代码/交付仅位于3，不修改根目录或其他题。用户16:12明确授权项目根只读发现/任务资料分析，已真实读取第二题说明；不能再把历史“未读取其他题/默认配置不变/不重启8763”当当前状态。旧workspace/reports配置、用户报告和MVP基准仍不改。

## 状态

**现为真实通用CLI + Go本地网页，含优化核心和独立files发现插件，待用户复试。** files.root=/Users/rickon/learn/manus按授权新增、启用；网页移除全局scope与开发者展示，保留真实动作/内容/结果/审批及隐私风险。16:24真实模型自主找到2/TASK_BRIEF.md并分析，6次请求/5工具成功，无写入；原24+新29 Python、全Go race/vet、CLI/SIGINT/动态扩展回归通过。旧workspace=examples/workspace、reports=outputs/reports不改。当前服务 http://127.0.0.1:8763；主线与最新版本说明见outputs/DISCOVERY_GUIDE.md / DISCOVERY_EVIDENCE.md。

用户 14:04 授权：修复重复日志，仔细读取 review 并改进。已完整读取原 `review/README.md`，保留它为历史只读审查快照；先修订 `outputs/DESIGN.md`，后最小实现。逐项处理记录 `outputs/REVIEW_FIXES.md`。

14:54用户查询第二题无命中：默认workspace.root仍为examples/workspace，真实直接search第二题返回matches空/scanned_files=2；这些是第三题样例，不是整个项目。只确认2/TASK_BRIEF.md存在，未读取其内容或发送给模型。模型“整个工作区不存在第二题”的结论过度泛化；本轮澄清设计/README，提供用户显式配置root=2及恢复样例的命令，没有修改代码、默认状态或安装副本。字面关键词与第2题/第 2 题不等价，已知TASK_BRIEF路径建议直接read。下一步取决于用户实际想开放的资料范围。

## 已实现与关键决策

Go标准库宿主，CLI/Web共享Store/Agent/Runner；通用清单与独立进程协议，安装/配置/启停/动态工具/run/serve闭环。Python标准库插件：files本机目录与名称发现/读取，workspace特定文档检索，reports批准后新建不覆盖；echo额外模板。files默认无root授权，当前设备按用户明确授权配置，其他设备导入需显式设置。工作目录只为相对路径基准，Go核心不按插件名写死业务；CLI不监听，网页仅127.0.0.1:8763，无Manus托管。

模型固定官方 OpenRouter `deepseek/deepseek-v4.1-flash-1017`，reasoning.enabled=true、tool_choice=auto。完整单任务历史和 reasoning/reasoning_details 私密保留，不落日志。多个工具调用顺序执行、匹配 tool_call_id 回传。无模型自动重试/静默替换。

### 本轮改进

- 重复日志：Runner 已执行的调用只由 Runner 发一个终态；Agent 只为未进入 Runner 的拒绝发结果。审批拒绝不再重复显示。
- R01：审批显示插件 ID/版本、绝对 workspace 和有效配置上下文；通用公开目录 root 展示，其他配置值默认 REDACTED。先冻结实际调用请求再询问，不把脱敏值用于执行。
- R02：真正拒绝超额调用后完成本批必要结果，CALL_BUDGET 失败中止，不再请求模型/输出成功 final；恰好用满额度后模型正常结束允许成功。已发生副作用不自动回滚。
- R03：紧邻进程启动处再次 Get；已禁用拒绝，清单/配置变化返回 PLUGIN_CHANGED 要求重新发起。等待输入不算进程已开始，不持注册表锁；不宣称纳秒级线性化，不中止已启动进程。
- R04：读写共用 1 MiB 注册表限额，最终 JSON 含换行，写临时文件前拒绝超限，旧文件不变。
- 审批按键规则不变：y/yes 批准；空行、n/其他输入或空 EOF 拒绝。不输入等待，无独立审批倒计时，计入 run 总时限（当前默认300秒）；取消/总超时准确返回 CANCELLED。没有向 stdin 自动输入 n 的代码。
- 构建候选完成后原子重命名交付，不截断正在运行的旧二进制。没有重新 setup、修改用户默认注册表或安装副本，没有终止用户试跑。
- 14:35预算修订：默认12轮模型/24次工具/5分钟，CLI --max-turns、--max-calls、--timeout 可覆盖为正值，开跑展示有效值。模型60秒/插件10秒单次限时不变。轮次耗尽TURN_BUDGET显示成功次数、产物保留和最终答复未完成；不隐式加收尾轮、不重放保存。用户报告.md未改。

## 核心源码阅读入口

1. `cmd/harness/main.go`：命令、confirm 输入、审批上下文显示、一次结果与 aborted 状态、可选 JSONL。
2. `internal/harness/agent.go`：动态 tools→模型→Runner→反馈→继续；runnerCalled 消除重复事件；budgetExceeded 明确中止。
3. `internal/harness/runner.go`：冻结 Invocation、脱敏 ApprovalContext、启动前重新检查、独立进程组与限额/回收。
4. `internal/harness/registry.go`：安装副本、原子配置、maxRegistryBytes、短锁、启停。
5. `internal/tool/manifest.go`：严格清单和平面 schema。
6. `plugins/workspace/main.py`、`plugins/reports/main.py` 和 `examples/echo-plugin/`：独立业务。插件源码/安装副本本轮未改。
7. 新测试：`cmd/harness/main_test.go`、`internal/harness/review_regression_test.go`、`registry_review_test.go`；CLI 实测 `scripts/smoke.py`。

## 立即运行与最短验收

已安装状态不需 setup；不重置用户可能手动禁用的插件。实际状态以 list/show 为准。私密配置仍由当前终端加载，未增加自动密钥加载。

```sh
cd /Users/rickon/learn/manus/3
set -a
source /Users/rickon/learn/manus/.secrets/openrouter.env
set +a
REPORT="q3-review-$(date +%Y%m%d-%H%M%S).md"
./outputs/harness run "查找本地资料中第三题相关要求并读取原文，总结三条待办，保存为 $REPORT。"
```

看清 approval context 中的 workspace/root，再输入 y 回车，打开新文件。另一次输入 n 观察只一条 USER_DENIED、没有文件。想排除模型因素可直接 `call reports save`；不要复用已有文件名导致 FILE_EXISTS。完整流程见 outputs/README.md。`sh scripts/build.sh` 仅重建不改插件状态；`sh scripts/test.sh` 做本题隔离测试；首次解包可 setup。

## 实际测试结果

最新预算修订 `sh scripts/test.sh` 退出0，Go race/vet全通过，Python24项全通过（4.824s），真实CLI集成/SIGINT回收通过。新增两个budget_test.go：6轮工具后第7轮答复默认可完成；显式1轮仍中止并保留真实文件、显示成功数。CLI测试默认12/24/5m、覆盖20/40/10m及非法输入。单测是内存模型，不当作真实7轮LLM验证。真实指定模型用20/40/10m参数成功两轮echo，横幅和turn x/20正确。证据 .work/budget-verification.log 与 budget-live-agent.{jsonl,log}。用户原报告未重试/覆盖。

下列为14:04 review修订时的历史结果，当时sh scripts/test.sh也通过，Python24项4.878s。

新增回归通过：同一审批拒绝仅一个事件；MaxCalls=1 首批两调用的超额中止且仅一次模型请求；恰好用满后正常结束；不同 root 展示与实际执行一致、未知配置不公开；审批回调中禁用/改配置/改清单/取消均不启动；注册表恰好 1 MiB 可读写，再多 1 字节拒绝且旧文件不变。R04 两测试旧版实际失败、修复后通过，证据 `.work/registry-review-test.txt`。R02/R03 原路径静态确认、修复后回归，未单独在用户状态上运行旧版复现。

输入测试：无输入 80ms 不返回，随后 y 批准；真实 CLI 保持 stdin 开放 150ms，不退出/不写，之后显式 y 写入；输入分支和上下文取消通过。未证明用户原个案实际输入，待其自行重试。

新二进制真实模型主线：5 次模型请求、6 次工具执行（3 search、2 read、1 save）；审批显示正确 root/workspace，生成 `outputs/reports/q3-review-fixed-20261104-141315.md`，1906 字节。模型写入后多搜索一次，并如实说明报告不在只读 root 中；本地另验证文件存在。显式脚本输入 n 的真实模型任务 2 轮结束，USER_DENIED 事件/终端结果仅一次、文件不存在。不是用户人工批准记录。

当前预算修订二进制SHA-256：`6a2d770ddf93732fb0a2759364e925ab3d56abb489c5ba274d86415cbe066c0b`。review版本b28fbbaad08be0a8b0580b5480d06203901c54f9699970d2927e9f448306c441及首版a753...是历史验证，不代表当前版本。

本轮原始证据 `.work/review-tests.txt`、`.work/review-verification.log`、`.work/review-live-results.json`、`.work/review-live-agent.{jsonl,log}`、`.work/review-denied-agent.{jsonl,log}`、`.work/registry-review-test.txt`；首版轨迹 `.work/{live,disabled,extension,error}-agent.*`。所有模型单测仅验证控制流，不当作真实模型证明。

## 限制与下一步

CLI加本地Web，无桌面客户端。网页一次只运行一个任务、事件最多5个历史任务/每任务1000条或8MiB、服务重启历史丢失，不是跨任务聊天。可信插件不是OS沙箱；恶意同用户代码仍可能读凭据或逃出进程组。工具内容会发送给OpenRouter。同名拒绝硬阻止，跨工具意图只受提示，不能宣称全面防绕过；run 0/网页正常结束不替代工具状态与产物检查。

仅 macOS arm64 实测，Windows 不支持、Linux未测。schema 为平面 object/原始类型/enum，无远程安装、升级卸载、持久插件会话、跨任务对话、上下文压缩或第五题依赖。取消/异常清理不保证硬杀断电后无部分文件。审批后检查不能彻底消除最后检查后的极短竞态。

下一步由用户最终试跑网页并验收；无新增阻断，本上下文冻结新功能。runtime核心分析/后续实现由优化上下文负责，保持公开接口兼容；本轮没改它认领的Agent/Runner/插件核心。考试实际截止以用户/平台为准。

## 交付与演示素材

交付：outputs/harness、outputs/harness-source.zip、outputs/README.md、outputs/PLUGIN_PROTOCOL.md、outputs/DESIGN.md、outputs/EVIDENCE.md、outputs/REVIEW_FIXES.md、新旧真实报告。源码包显式白名单、CRC/密钥排除校验；脚本 scripts/package.py，校验 .work/package-check.json。原始 review 保留并纳入包，运行状态/.work/.secrets 排除。

演示入口：新 .work/review-live-agent.log（审批上下文和真实报告）、review-denied-agent.log（单次拒绝）、首版 extension-agent.log（新插件不改宿主），报告文件。未录屏，避免争用；录制不显示私密文件内容、环境变量值、内部 reasoning 或私密文本。

## 优化上下文接手（2026-11-04 14:59）

用户14:56确认原上下文负责MVP、本上下文负责优化；所有工作限定3。已熟读宿主/插件/测试/脚本、设计、交接、历史review和近期真实证据，分工记录在outputs/DESIGN.md；详细接手与候选建议见outputs/OPTIMIZATION_NOTES.md，具体新功能尚未选定，未改核心代码。

优化专属实测 `.work/optimization/onboarding-20261104-1458/`：Go race强制重跑、vet通过，Python24项通过（5.211s），当前已安装workspace两次直接真实search成功；第二题空结果/scanned_files=2、有效root仍examples/workspace。当前默认reports/workspace启用、echo未安装；历史第三方扩展证据不代表当前默认状态。

测试前后源码/脚本/样例/.harness及二进制/源码包逐文件SHA-256相同，当前二进制6a2d...与原交接一致。没有setup、重建发布、重打包、模型请求或录屏，原始证据和默认状态未覆盖。本轮只更新主设计分工、追加本交接、另存优化接手记录；原上下文的MVP状态不变。下一步由用户选优化方向，涉及共用文件先明确归属，再更新设计与实施。

## Runtime 核心分析（2026-11-04 15:20）

用户15:16明确本上下文负责基本上下文组织、压缩和合理预算，先分析；另一上下文负责MVP/CLI/Web。主DESIGN已修订分工与分析建议，outputs/OPTIMIZATION_NOTES.md不再以外围体验优化为优先。完整分析outputs/RUNTIME_ANALYSIS.md；所有候选算法/默认值仍未实施。

核心判断：当前12轮已替代旧6轮，但仍无上下文体积控制/压缩/usage观测和预留收尾；建议单次RunState、固定信息+宿主事实+旧摘要+近期完整轮次、闭合工具批次压缩、软收敛+硬预算。摘要和无工具收尾计入同一总额度，拒绝/副作用不交给摘要决定。32/64/10m和8192输出仅候选，当前默认未改，现有超额中止合同保持。

本轮只读最新核心/网页接口约定、查官方OpenRouter合同及统计无敏感历史轨迹；没有新测试、真实模型请求、上下文溢出或死循环复现。统计和来源在.work/optimization/runtime-analysis-20261104-1516/，历史主线无相同工具+参数重复；可见历史字节下界不等于token或完整上下文。下一步待用户确认最小runtime方案，再在agent.go及新增context/budget模块和测试实施；保留Agent.Run/ModelClient.Complete兼容，不抢写cmd/harness/main.go、internal/webapp/、Runner、插件或发布物。

## 本地网页增量交付（2026-11-04 15:55）

用户15:12选择普通本地Go服务+浏览器。先修订DESIGN，之后独立internal/webapp/服务/API与原生前端完成，CLI新增serve，scripts/web.sh为本机启动。网页复用公开Store/Runner/Agent接口，无模型/插件假动作；没有修改Agent.go、Runner.go或业务插件。前端独立子任务只写index/app/style，完成后主上下文集成测试。

当前服务为本题resident job `job_4VZW7qK4`，终端session=q3-web-user-service，127.0.0.1:8763，使用默认3/.harness；已健康检查及浏览器只读调用成功，不应等待服务结束。原专用验收服务已结束，没有停止其他题进程。用户可直接打开页面；再次启动用 `sh scripts/web.sh`，已有服务不重复启动。脚本环境无Key时只读取已授权根.secrets/openrouter.env，不打印/打包或发送Key给网页。

源码入口：cmd/harness/main.go的serve；internal/webapp/server.go（embed/同源令牌/插件API）、tasks.go（后台任务/事件游标/审批ID/取消/范围提示）、imports.go（实际ZIP校验/预览/信任安装）、static/app.js（原生API界面）。保留CLI按键审批规则；网页批准通过唯一审批ID，重载恢复pending，错误ID/重复ID拒绝，等待中改配置沿用Runner快照保护。

最终二进制SHA-256 cd9a47e03adacb4b1d532dea68ac14a6affdf9e7a751e91b5f8846a1aa7ceada。15:49完整scripts/test.sh（Go race/vet、Python24、真实CLI集成/SIGINT）通过，node --check和sh -n通过。网页安全/ZIP限额与执行位、事件限额新增测试通过。当前12/24/5m，以页面有效参数为准。

真实浏览器证据：4次模型请求/5次工具成功，网页批准后报告2673字节；ZIP原生上传→预览不安装→信任安装默认禁用→启用→改prefix→动态调用echo成功，导入期间宿主SHA157ff...不变；重载后同一pendingID恢复并拒绝不写、页面取消不写。最后cd9a版本只读工具实际成功，零模型，摘要正确区分直接工具。主线先在157ff前驱版本验证，后续仅ZIP执行位和直接任务摘要/限额测试修订，未把历史哈希当当前版本。详情outputs/WEB_EVIDENCE.md，原始.work/web/browser-*.json和final-verification.log。

新增交付outputs/WEB_GUIDE.md、WEB_EVIDENCE.md、plugins/echo-plugin.zip、reports/web-e2e-20261104-1527.md（与原测试报告SHA相同）。打包白名单包含网页源码/静态依赖、指南、证据和独立ZIP，也保留优化分析附件；仍排除密钥、.work和.harness。

默认状态保持workspace=examples/workspace、reports=outputs/reports、均启用、echo未安装；GUI导入测试只用.work/web/demo-state，用户报告.md未改。当前entry仍必须[解释器名,相对脚本]；单项原生二进制入口不支持，本上下文不偷改核心。根范围提示有改善且用户可在网页显式改root，但字面检索不是语义检索，不保证模型所有推断；用户最终网页人工验收与录屏尚未完成。

## 通用定位纠偏讨论（2026-11-04 16:10，MVP/Web上下文）

用户16:03指出Harness应通用，读取项目只是插件，不能把运行目录3作为所有能力边界。已重读原题/简报、当前Agent/Store、网页scopedGoal及资料插件，立即修订outputs/DESIGN.md总状态/范围正文/样例定位和新增纠偏节。事实：Store支持不同workspace、资料插件支持绝对root；但默认样例工具、缺少目录发现/名称查找及网页全局scope提示让产品实质偏成文档助手，之前只建议手改root不够。

最小候选：新增独立files插件(scope/list/find/read)，一次授权可读范围后让Agent自己定位目录文件再分析；互联网搜索如需也是独立插件。代码/交付仍只3，访问范围与代码位置分离，隐藏/密钥默认排除，不默认开放整个主目录。搜索类型与初始可读范围待用户回复，目前没有安装新插件、改默认注册表、读其他题资料或发送这些资料给模型，没有新测试/重建/重打包/重启8763。运行网页仍旧版，不宣称已修复。

优化上下文16:02已保存独立基准并认领harness核心，MVP不修改该基准或agent/runner/registry/manifest.go。网页层将去掉通用任务的项目特定scope断言、改为插件契约；建议核心owner将systemPrompt的workspace专属路径句改为各工具自身路径/权限契约，需协调。本轮新能力若获用户选择由MVP只在新插件目录/其测试和网页适配中实现，保持公开接口兼容。界面同时遵循最新USER_PREFERENCES第8条，仅做必要去开发者化，不重设计。

## 工具/runtime 优化交付（2026-11-04 16:14）

用户16:01表示第三题完成、授权开始优化并要求重读。16:02先保存outputs/mvp-baselines/mvp-baseline-20261104-160223.zip（56项独立内容，CRC/逐文件核验，SHA e82d1083a2ee0c1bf066cb3ac3eef36acd3c422c6b0c44f8aa038e27c0cc9ca7），再改主DESIGN和代码；基准只读且最终SHA相同，排除密钥/运行状态/缓存，不修改旧包。

完成：harness/json.go精确数字/重复键/UTF8/嵌套限额；manifest.go全部字段通过后规范整数、数值enum、拒绝空enum；runner.go附宿主生成source和effects_unknown；agent.go只按真实宿主USER_DENIED拒绝，确认类工具效果未知后同Run阻止同工具含改参数重放，仍每call_id反馈一次。registry.go跳过禁用坏插件发现、启用坏插件明确诊断、Get配置规范化保持审批快照、安装复制前后清单一致性及实际字节限额。公开方法与插件v1字段不变，原始业务插件/默认状态未改。

核心提示按16:03已确认的通用定位最小纠偏：遵循各工具自身路径/权限契约，workspace是相对路径基准，不是全局访问边界，不新增或扩大能力；MVP上下文的新files/网页纠偏仍独立待完成，不把本轮工具边界修复当成它的实测。

实际验证：基准独立副本三组旧边界失败→新版Go race强制重跑全题通过、vet通过；核心新增9测试+HTTP新增1，Python24通过4.350s；真实CLI安装默认禁用/审批/写入拒绝与批准/禁止覆盖/第三方扩展/父子SIGINT回收全通过。数字配置审批不伪报变化；脚本模型+真实写标记夹具证明坏响应后不重放、改参数也被拦、不同Run不串状态；只读错误仍可调整。官方指定DeepSeek reasoning开启的真实错误修正3轮通过，两次搜索先limit=21失败再limit=2成功。没有新浏览器人工点击/截图，也没有动态并发源修改复现。

证据.work/optimization/tool-fix-20261104-1602/{before-fix-tests,boundary-tests,all-go-tests,final-go-tests,python-tests,cli-smoke,live-errors}.log及相应JSON；最终真实模型回归另外保存final-live-*。完成说明outputs/TOOL_RUNTIME_FIXES.md；旧review保留，协议正文已同步。二进制outputs/harness SHA ad6a2395be71f0f9db30c272d00138a023799c9593efd82c0be885154dc18d9a，原子替换；源码包更新时保留新说明并不递归含基准。

默认3/.harness逐文件SHA不变；8763旧resident服务未重启，仍是原网页进程，新核心下次启动生效。没有启动新常驻端口；可用新outputs/harness做CLI验收，或私密环境加载后serve --addr127.0.0.1:8764在独立端口查看。保护仅同名确认工具本次Run，不识别跨工具业务意图，直接call/新Run由用户核对后控制；管理List损坏项仍明确整体报错，disable可恢复健康工具。未做压缩/费用预算/新插件能力，不重设计UI。

16:18发布隔离补充：另一上下文已开始改tasks.go/server_test.go并新增plugins/files，故未从活动目录生成本轮标准源码包、未改其代码。独立outputs/harness-tool-runtime（二进制同ad6a版本）及outputs/harness-tool-runtime-source.zip（60项，30个cmd/internal/plugins文件逐项对照最终测试哈希，CRC通过）使用完成基准网页代码加本轮核心修改，排除尚未验收的files/网页新变更。根源码不回退，标准harness-source.zip留给MVP上下文后续集成发布；本轮归档SHA见独立.zip.sha256。本轮核心可直接读取当前internal/harness；新功能后续回归应复用tool_boundary_test.go，不覆盖完成基准。

## 16:35 通用发现纠偏集成交付（MVP/Web上下文）

用户16:12确认本机资料发现并授权项目根。先修订DESIGN，再独立开发plugins/files/{plugin.json,main.py,README.md}与tests/test_files.py；MVP未改优化上下文认领的任何harness核心文件。网页tasks.withRuntimeContext取消全局scope假设，static页面去考试编号/全局工作目录/协议封装/内部ID与模型调试消息，保留实际内容、授权范围、执行目录/脱敏配置审批、效果未知警告和外发隐私说明。

实际默认注册表新增files：安装默认禁用/config={}→按明确授权root=/Users/rickon/learn/manus→启用。workspace/reports完整show与安装前一致；未重跑setup，用户报告/其他题代码未改。其他设备独立ZIP无默认授权。安装前后候选3a0fc3…和原ad6a…宿主SHA不变，插件业务未写进主程序。

16:24真实浏览器只给第二题任务说明目标、不提供路径，指定模型reasoning自主scope/list根/list2/read2/TASK_BRIEF/readEXAM_PLAN，6请求/5成功工具/中文收尾，原文2207字节，未保存。CLI另在目录1实际find名称返回5项并明确截断；禁用后能力消失/直接拒绝，重新启用恢复；授权外与.secrets拒绝。两棵不相关临时树的29项新测试通过，最终原24+新29 Python、全Go race/vet、真实CLI安装/审批/不覆盖/动态扩展/SIGINT及node语法通过，日志.work/discovery/final-verification.log。

当前发布outputs/harness SHA=e848847e5cd792850e344cef12d002b9aabcc5d9e07d3d92b5959971e992ae95。真实模型主线在3a0fc3…前驱，后仅去掉模型调试消息，没有伪称又做一次付费模型测试。基准e82d1083…不变。优化core完整合入并经过全部原边界回归，另一个上下文的独立runtime归档也不改。

旧job_4VZW7qK4和前驱job_7hLqx72I均结束，当前本题resident服务job_0FAIsFIL，session=q3-discovery-final-service，127.0.0.1:8763/default3/.harness。最终HTTP模型就绪/授权/JS资源/基准健康检查通过，.work/discovery/final-health.json；上次未带network被政策拒绝，显式申请本机网络后通过。16:34浏览器观察到用户正在旧页面输入“你好”且有旧连接错误，不擅自清空、提交或重放用户输入；新服务已恢复，需用户刷新获取新页面/API令牌。原服务已完成任务的事件不会跨重启保留，原始浏览器文本证据已保存。

交付：outputs/DISCOVERY_GUIDE.md、DISCOVERY_EVIDENCE.md、plugins/files-plugin.zip、最新harness-source.zip。代码阅读：files.main.execute→open_root→list/find/read；webapp.tasks.withRuntimeContext；static.app renderEvent/renderApproval/pluginCard。启动sh scripts/web.sh，已有服务不重复启动。当前12/24/5m；只读名称/目录发现，不是语义索引、互联网搜索、压缩或持久状态；可信代码非OS沙箱，名称筛选非DLP、不防硬链接，仅macOS/POSIX实测。真实网页复试/演示录屏待用户；不要修改旧基准或误回滚到隔离runtime旧网页包。
