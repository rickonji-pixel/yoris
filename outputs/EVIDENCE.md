# 第三题 MVP 实际验收证据

当前通用CLI/Web、独立files发现和优化核心的集成证据见 [DISCOVERY_EVIDENCE.md](DISCOVERY_EVIDENCE.md)，待用户复试。此文保留首版、review、预算与旧网页的历史证据，旧哈希不等于当前发布版本；网页交互历史见 [WEB_EVIDENCE.md](WEB_EVIDENCE.md)。代码/交付在3，files按16:12授权读取项目根任务资料，不能将旧“未读其他题”当当前状态。无其他题修改或资源争用、未录屏。

## 14:35 预算实测反馈与调整

用户明确输入 y，报告.md 实际4777字节与成功工具返回一致；后续完整错误为 model turn budget exhausted，确认是轮次问题，不是保存失败。默认调整12轮/24次/300秒，CLI支持 --max-turns/--max-calls/--timeout 并展示本次生效值；没有自动重放报告或突破预算收尾。

完整 sh scripts/test.sh 退出0，Go race/vet、Python24项（4.824s）、CLI集成全通过。新增内存HTTP回归验证6轮工具后第7轮最终答复在默认预算内成功；显式1轮上限依然中止、TURN_BUDGET说明有1个成功工具、真实文件保留；默认/显式参数及零、负数、缺失、非数值、溢出等拒绝通过。此为控制流测试，不称为真实7轮LLM验收。

新CLI指定20轮/40次/10m的真实OpenRouter验收，模型两轮、一次echo工具后正常结束，预算横幅与 turn 1/20、2/20 正确。原始 .work/budget-live-agent.{jsonl,log}，全回归 .work/budget-verification.log。当前二进制SHA-256：6a2d770ddf93732fb0a2759364e925ab3d56abb489c5ba274d86415cbe066c0b。未重新制造用户保存任务或修改其报告；更复杂任务是否12轮足够仍取决于模型实际行为，可显式调整。

## 14:04 Review 修订后的验证

重复拒绝日志及 review/R01～R04 已处理，详见 [REVIEW_FIXES.md](REVIEW_FIXES.md)。完整 sh scripts/test.sh 退出0，Go race/vet、Python 24 项、注册表精确边界、预算/审批窗口、新 CLI 输入等待和生命周期集成通过。

指定模型新主线 5 次请求、6 次工具执行，展示审批 workspace/root 后生成 [新报告](reports/q3-review-fixed-20261104-141315.md)，1906 字节；另一次显式脚本输入 n 的真实模型验收中 USER_DENIED 结果只出现一次，拒绝文件不存在。不是用户人工输入记录，也不证明其之前个案的键盘/EOF 原因。新二进制 SHA-256 为 b28fbbaad08be0a8b0580b5480d06203901c54f9699970d2927e9f448306c441；原始 .work/review-live-results.json 及 review-* 轨迹保留。

以下保留首版历史证据，旧哈希只用于当时“扩展期间宿主没改”的证明，不代表当前修订后二进制。

## 真实模型主线：两个不同插件组合

使用官方 OpenRouter `deepseek/deepseek-v4.1-flash-1017`，reasoning.enabled=true；首轮及后续为 tool_choice=auto，没有 forced 具体工具，也没有宿主预设搜索/读取/写入脚本。

目标：“请查找本地资料中第三题相关要求并读取对应原文，然后总结成三条可执行待办，保存为 q3-plan-mvp.md。请基于实际读取内容，不要编造，最后告知保存结果。”

实际轨迹共 4 次模型请求、5 次工具执行：

1. 第一轮模型选择 workspace__search 两次，分别搜索“第三题”和“MVP”，读取真实样例匹配。
2. 第二轮模型选择 workspace__read 两次，读取 project-plan.md 与 todo.txt 原文。
3. 第三轮选择 reports__save，模型生成正文。宿主展示完整正文和文件名，本次自动验收使用 stdin 明确输入 y 后执行。
4. 插件真实创建文件，回传 `{path,bytes:2456}`。第四轮模型依据成功结果给出最终回答。

模型实际返回了多个 tool_calls，尽管请求设置 parallel_tool_calls=false。宿主正确按顺序执行全部调用，并逐项回传匹配 tool_call_id，没有丢掉第二个调用。

实际产物：[q3-plan-mvp.md](reports/q3-plan-mvp.md)，UTF-8 2456 字节，SHA-256：

```text
8578cb42438dc93ebfba7ec3b7799221ccd4a2f8de2509a50a58be9ed8106eea
```

原始事件和终端输出保存在开发目录 `.work/live-agent.jsonl` 与 `.work/live-agent.log`；这些事件仅使用无敏感样例，不记录内部 reasoning 字段。

## 禁用能力的真实模型验证

禁用 reports 后，tools 中只剩两个 workspace 只读工具；给模型的工具定义没有 reports__save。目标是保存一段文本为 disabled-model.md。

模型用了 2 次请求、2 次只读搜索，然后明确答“不能完成该保存操作”，没有写入调用。文件系统检查 `outputs/reports/disabled-model.md` 不存在；重新 enable 恢复。

原始证据 `.work/disabled-tools.json`、`.work/disabled-agent.jsonl` 与 `.work/disabled-agent.log`。不把模型对搜索范围的推断当作文件系统证明；“不存在”的结论另由本地检查确认。

## 第三方插件扩展：宿主不改、不重编译

先对已编译宿主取 SHA-256，再安装独立 `examples/echo-plugin/`，配置 prefix=`[第三方扩展] `、启用。然后使用同一宿主二进制发起新 run：“请调用可用的回显工具输出‘扩展机制验证’，使用工具实际返回的结果回答。”另在真实 CLI 集成中验证了新插件直接调用。

真实模型在 2 次请求内发现并调用新工具 echo__echo，返回 `[第三方扩展] 扩展机制验证`。宿主未添加 echo 名称分支，未修改代码，安装前后未执行构建；前后 SHA-256 相同：

```text
a753426ba77adaa4a0a12e25ea8df81f169b006b52861162fc9fa8810a4e5244
```

开发目录证据 `.work/extension-agent.jsonl`、`.work/extension-agent.log` 和 `extension-before/after.sha256`。首版交付二进制与该记录一致；review 修订后已重新构建，当前哈希与回归见本文件开头和 REVIEW_FIXES。

## 插件错误回传：已有文件不覆盖

真实模型尝试将固定文本保存为已存在的 q3-plan-mvp.md，指定只用该文件名、不改名/重试。本次自动验收通过 stdin 输入 y 后，插件返回 `ok:false, error.code=FILE_EXISTS`；宿主将错误原样反馈，第二轮模型如实说明保存失败并结束。这不是用户人工批准或验收记录。

原报告前后 SHA-256 相同，没有被修改。证据 `.work/error-agent.jsonl`、`.work/error-agent.log`、`.work/report-before.sha256` 和 `report-after.sha256`。

## 单测与真实插件集成

实际执行 `sh scripts/test.sh`，退出码 0，包含：

- Go `go test -race -v ./...` 全部通过，`go vet ./...` 通过。
- Python 24 项测试全部通过；一次记录耗时约 4.288 秒，后续交付回归同样通过。
- CLI 集成脚本 `scripts/smoke.py` 通过 7 组核心检查，真实安装独立副本、默认禁用、配置持久化/失败不覆盖、实际检索与读取、审批拒绝不写/批准实际写、已有文件拒绝覆盖、禁用/启用，以及第三方扩展不改二进制。

宿主必要测试覆盖 malformed stdout、多响应、错 call_id、缺失 ok、非零退出、stdout/stderr 超限、无密钥继承、schema 不支持字段、协议版本、安装 symlink 拒绝，以及超时后父/子进程不残留。模型单测使用内存 HTTP transport，没有监听端口；验证历史与 reasoning 私密保留、工具反馈与模型错误中止，不用它代替真实模型证据。

另外实际启动临时插件及其子进程，对正在执行的 CLI 发 SIGINT（与 Ctrl+C 同路径）；CLI 返回非零和 CANCELLED，父/子插件进程均消失。仅操作本次夹具的 PID，不终止其他题进程。此检查已加入 smoke.py。

Python 必要测试包含目录越界、隐藏/符号链接/特殊文件、UTF-8 和字节限额、扫描限额、排他创建、六进程竞争仅一个成功、覆盖拒绝、可捕获的部分写入/fsync 失败清理，以及独立复制运行。

实际回归曾发现 `bytes.Buffer` 类型嵌入会将 ReadFrom 暴露给 io.Copy，绕过自定义 Write 的输出限制。已改为私有 buffer 字段，重新跑 stdout/stderr 超限测试均通过，约几十毫秒内终止，race 检查通过。

最初 Go 工具尝试写全局遥测目录、模型单测尝试绑定临时端口，均被本机权限规则阻止；已将 Go HOME/缓存/临时文件移入本题 `.work/`，把不需要网络的模型单测改成内存 transport。最终测试不需这些额外权限。真实模型请求单独使用已授权的官方入口。

## 已验证与未验证的边界

已验证的是当前 macOS 上的真实插件机制、指定模型工具链、必要安全失败和资源回收。用户人工验收尚未完成；Linux/Windows、恶意插件 OS 隔离、跨任务状态恢复、长期插件会话、提示注入全面防御和大规模上下文未验证或不在 MVP 内。

可信插件不是沙箱。环境白名单阻止意外继承 API Key，但恶意同用户代码仍可能直接读私密文件。插件返回内容会发给 OpenRouter；演示数据非敏感。`run` 退出 0 只意味着模型正常结束，目标成功仍依据工具状态、实际产物与最终说明。

用户现场按 [README.md](README.md) 的 2～5 分钟步骤复现；全量本地原始日志留在 `.work/` 便于继续开发，源码交付包排除 `.work/`、运行状态和凭据，不把临时日志当作必需运行依赖。
