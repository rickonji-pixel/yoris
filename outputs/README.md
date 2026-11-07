# 第三题：Local Plugin Agent Harness

**通用CLI / 本地网页Harness与独立本机发现能力已通过真实验收，待用户复试。** 工作目录仅是相对路径基准，不是所有插件的访问边界。新增files插件让模型在用户授权范围自主发现目录/文件并读取分析，未把业务写进宿主。统一官方OpenRouter `deepseek/deepseek-v4.1-flash-1017`，开启reasoning；保持优化核心的参数精度、错误来源与效果未知保护。

当前三种实用能力：files负责本机目录/名称发现与读取；workspace是特定文档目录的关键词搜索/读取；reports批准后新建Markdown报告。echo是额外开发者模板。用户16:12已授权files根为/Users/rickon/learn/manus，原workspace/reports配置与用户报告未改；新设备安装发现插件没有默认授权。说明见 [DISCOVERY_GUIDE.md](DISCOVERY_GUIDE.md)，真实无需路径线索的第二题定位证据见 [DISCOVERY_EVIDENCE.md](DISCOVERY_EVIDENCE.md)。

2026-11-04 14:04 review 的四项改进及重复日志已修复，完整回归和新二进制真实模型验证通过，见 [REVIEW_FIXES.md](REVIEW_FIXES.md)。原 review 保留为历史快照。已有安装无需重新 setup；直接运行当前 outputs/harness，避免 setup 重新启用你已禁用的默认插件。

## 立即运行

已生成当前 macOS arm64 可执行文件 `outputs/harness`。需要 Python 3；自行构建另需 Go 1.23+。宿主与插件均只依赖标准库，没有 npm/pip 安装。CLI 不监听端口；网页只监听本题 `127.0.0.1:8763`。

### 推荐：本地网页

```sh
cd /Users/rickon/learn/manus/3
sh scripts/web.sh
```

打开 **http://127.0.0.1:8763**；已启动时直接打开，不重复占用端口。可以直接问“找到第二题任务说明，概括验收要求；我不知道位置，请自行查找，不写文件”。网页显示动作、实际结果与审批，不默认展示协议封装/内部ID。插件查看/配置/启停与ZIP导入保持；Key仅加载到宿主，已有安装无需重新setup。通用发现验收见 [DISCOVERY_GUIDE.md](DISCOVERY_GUIDE.md)，原网页交互和历史证据见 [WEB_GUIDE.md](WEB_GUIDE.md) / [WEB_EVIDENCE.md](WEB_EVIDENCE.md)。

### 保留：CLI

```sh
cd /Users/rickon/learn/manus/3

# 构建并安装/启用两个本题自带插件；已有插件不重复安装
sh scripts/setup.sh

# 只将已授权的私密配置加载给宿主，不会复制/打印密钥
set -a
source /Users/rickon/learn/manus/.secrets/openrouter.env
set +a

# 新文件名避免禁止覆盖规则阻断重复验收
REPORT="q3-review-$(date +%Y%m%d-%H%M%S).md"
./outputs/harness run "查找本地资料中第三题相关要求并读取原文，总结成三条可执行待办，保存为 $REPORT。"
```

模型会请求工具，终端显示工具名、参数与一次终态结果。写入时先展示插件 ID/版本、绝对 workspace、有效配置上下文，再展示完整参数和正文。root 是公开目录字段，其他配置值默认 [REDACTED]；真正执行使用完整配置。结果位于默认 root 的 `outputs/reports/`。没有必要先启动服务。

输入 `y` 或 `yes` 再回车批准；空行、`n`/其他输入或空 EOF 拒绝。不输入会等待，没有独立审批超时，但等待计入任务总时限；取消/总时限到达返回 CANCELLED。没有自动向 stdin 输入 n 的逻辑。Ctrl+C 可取消本次任务，并终止其正在执行的插件进程组。重复拒绝日志已经修复。

源码包移到其他目录时，先 `cd` 到解压根目录再运行；样例与产物 root 都是相对项目根的配置。上面的私密文件路径仅适用于当前设备，源码包不含凭据；其他电脑自行设置 OPENROUTER_API_KEY，不要把它写进插件或前端。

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

`--home <目录>` 或 HARNESS_HOME 设置独立注册表；`--workspace <目录>` 或 HARNESS_WORKSPACE 设置插件相对路径的根。默认为当前目录及其 `.harness/`。注册表的写入加短时锁、原子替换，并在提交前检查含换行的 1 MiB 限额，超限保留旧状态，不抢其他题资源。

`--trace .work/new-run.jsonl` 显式保存模型请求事件、工具参数与结果，不保存内部 reasoning 字段；文件存在时拒绝覆盖。它可能包含本地文本，默认不启用。

`--approve-writes` 明确授权本次调用/任务中已启用的确认类工具，适合使用无敏感样例的脚本验收；日常建议保留逐次人工批准。它不绕过插件的禁止覆盖或路径限制。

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
2. 执行上述自然语言任务。看到真实模型自主选择搜索/读取与报告保存，批准后打开实际新文件。真实验证时模型可返回多个调用，宿主会按顺序执行和回传，并不是宿主脚本编排。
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
5. 执行 `call workspace read '{"path":"../question.md"}'` 观察越界拒绝。再次尝试 save 已有报告，工具返回 FILE_EXISTS，原文件不修改；不批准写入则返回 USER_DENIED 且不创建文件。

首版真实报告样例为 `reports/q3-plan-mvp.md`，本轮新报告和运行证据见 [EVIDENCE.md](EVIDENCE.md) 与 REVIEW_FIXES。用户已初步试跑并反馈整体没问题，审批原因复试及最终验收仍待确认，不把自动测试等同于用户接受。

## 核心实现与阅读入口

先读 `cmd/harness/main.go`，了解命令、审批和终端事件；然后读 `internal/harness/agent.go`，只有一个直观循环：收集动态工具 → 请求模型 → 执行工具并反馈 → 继续或结束。assistant 的 reasoning/reasoning_details 只在内存历史中原样保留，不输出或落日志。

`internal/harness/manifest.go` 定义协议与小型平面 schema；`registry.go` 负责真实复制安装、配置和启停；`runner.go` 用独立子进程执行，校验输入/返回并控制超时、输出和回收。**宿主业务无 workspace/reports/echo 分支**，新增能力只需插件清单和入口。

业务在 `plugins/workspace/main.py` 与 `plugins/reports/main.py`，模板在 `examples/echo-plugin/`。开发者按 [PLUGIN_PROTOCOL.md](PLUGIN_PROTOCOL.md) 创建目录即可；不强制 Python，只要可用解释器和 stdin/stdout 协议匹配。

## 实际测试

```sh
cd /Users/rickon/learn/manus/3
sh scripts/test.sh
```

该脚本实际通过：Go `test -race`、`go vet`、24 项 Python 测试、真实 CLI 安装/配置/启停/读写/第三方扩展集成。构建缓存、临时文件和 Go 用户配置全部限定在本题 `.work/`，不会改动根目录或其他题。该测试不调用付费模型；模型单测使用内存 HTTP 响应，只验证循环，真实 OpenRouter 证据另外记录。

真实模型已验证四类情形：两插件多步读写、禁用写能力、新增 echo、自报告已存在错误。输出限额测试实际发现并修复了 bytes.Buffer 嵌入导致 io.Copy 绕过 Write 的问题，回归测试已通过。

## 限制和安全边界

**插件是可信本地代码，不是 OS 沙箱。** 宿主的权限声明、环境白名单、审批和路径检查降低误用风险，但恶意插件仍可能以当前用户身份读其他文件、读取私密配置或自行联网。不要安装未经检查的代码，不宣称绝对安全。

本地的是宿主和工具；模型在 OpenRouter，工具结果会发送过去。演示只使用 `examples/workspace/` 中明确标注的无敏感样例。API Key 不进入源码、注册表、插件请求、子进程环境、交付包或轨迹。

一次 run 默认最多 12 次模型请求、24 次工具调用，总时限 300 秒，可显式配置；每模型请求 60 秒，每工具10秒不变。stdout 1 MiB、stderr 16 KiB。网络错误、异常输出、length 或实际拒绝超额调用明确失败。超额调用本批各有匹配结果，然后以 CALL_BUDGET 非零中止，不再请求模型或输出成功结论；恰好用满额度后模型正常结束仍允许完成。轮次耗尽用 TURN_BUDGET 明确说明已有操作/文件保留、最终答复未完成。已发生工具副作用不自动回滚。不静默换模型、不自动重试付费请求。

`call` 的退出码 0 表示工具成功，失败为非零；`run` 的退出码 0 只表示模型正常结束，不保证用户目标成功，必须同时检查工具 ok/error 与最终说明。例如 FILE_EXISTS 或缺少工具时，模型可以正常说明未完成。模型可能产生不必要调用或对搜索结果过度推断，不保证其每句话无幻觉；可验证的执行事实以工具返回与实际产物为准。

每次 run 有完整工具历史，但不保存跨任务对话。工具列表是启动快照，新装/启用工具在下一次 run 出现。审批后紧邻启动前重查 enabled、配置和清单：禁用返回 PLUGIN_DISABLED，快照变化返回 PLUGIN_CHANGED，需重新发起，不悄悄替换配置。等待输入不算进程已开始、不持注册表锁；不消除检查后极短并发窗口，不强行中断已启动进程。没有长期插件会话、插件商店、升级/卸载、上下文压缩、长期记忆或第五题依赖。

宿主仅按工具名拦截已拒绝工具的重试，不跨不同工具做业务意图比对；模型提示要求不绕过拒绝，但这不是全面防绕过或防提示注入保证。

仅当前 macOS arm64 已实测，使用 POSIX flock/进程组与 Python dir_fd/O_NOFOLLOW；Linux 尚未实测，Windows 不支持当前实现。不能保证恶意进程自行 daemonize 逃出进程组后被回收；写入异常可清理，硬杀/断电仍可能残留部分文件。
