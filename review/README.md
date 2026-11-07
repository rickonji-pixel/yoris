# 第 3 题 Local Plugin Agent Harness — 监督员 Review

审查日期：2026-11-04，约 13:51～13:55（UTC+8）。用户要求沿用第 2 题方式：审查并将细节保存到本题 review 目录。

**边界：只读审查源码、设计、原始测试证据及交付包；仅新增本 review。未修改设计、源码、运行状态或插件安装副本，未启动服务、执行插件、重跑测试、调用付费模型或争用浏览器。** 所有下文复现步骤均供第 3 题上下文执行，不是监督员已动态复现的结果。

## 结论与优先级

**真实核心 MVP 成立，没有发现需要改语言、重写 Agent 循环或推翻插件协议的阻断性问题。** 宿主以 Go 标准库实现通用注册/执行协议，两个独立 Python 插件分别提供真实搜索/读取与审批后创建报告；真实模型自主组合工具；新装 echo 后宿主二进制不变。不是只管理插件的空壳，也不是写死工作流。

| ID | 分类 | 静态审查结论 | 建议优先级 |
| --- | --- | --- | --- |
| R01 | 审批信息不足 | 展示了 filename/content，却没展示该次调用的 workspace、有效 root/config；自定义目录下用户无法从审批直接确定写到哪里 | P2，小幅补透明度，是否采纳由用户决定 |
| R02 | 运行预算的设计/实现不一致 | 第 13 次工具被拒绝后仍可继续请求模型，模型 stop 时 run 可退出 0；文档却承诺超预算明确失败/中止 | P2，明确行为并补一条预算回归 |
| R03 | 禁用生效的审批时间窗口 | Get/Enabled 在询问审批前，审批返回后到进程启动前没有重查；等待批准期间 disable 后仍可执行该调用 | P2，先明确“已开始”语义，建议补启动前重查 |
| R04 | 注册表读写限额不对称 | load 拒绝超过 1 MiB，mutate 写入时不检查序列化大小，合法操作可提交下次打不开的注册表 | P3，边界问题，非当前演示阻断 |

R01 的信息缺失、R02/R04 的代码路径均可直接确认；R03 是源码可推导的时序问题，其是否违反合同还涉及“已开始调用”的定义。**未执行动态复现，不能宣称这些情形在用户机器上已经实测失败。**

本记录是监督建议，不等于用户批准全部修改。依第 6 条规则，采纳结论后由本题负责上下文先修订现有 [outputs/DESIGN.md](../outputs/DESIGN.md) 的受影响正文，再做最小实现与必要检查。监督员不越界改设计。MVP 不扩成 OS 沙箱、复杂状态框架、完整 MCP 桥接或跨任务记忆。

## R01 — 写入审批缺少生效目录上下文

### 源码依据

[internal/harness/runner.go](../internal/harness/runner.go) 第 64～88 行已取得当前插件、配置并校验；第 92～98 行发 `approval_required` 并调用 Approve；第 99 行实际请求包含 `p.Config` 与 `Store.Workspace`。

[cmd/harness/main.go](../cmd/harness/main.go) 第 259～260 行只显示工具名和完整 `e.Arguments`。Approve 回调第 269～275 行也只问“Approve this operation?”。对于 reports，arguments 只有 filename/content，不含 root。没有显示该次调用生效的配置目录、workspace 或插件版本。

[plugins/reports/main.py](../plugins/reports/main.py) 第 39～42 行用 `abspath(join(workspace, root))` 决定目标目录；配置允许绝对 root，测试也明确验证了这一点。因此相同 `{"filename":"new.md","content":"..."}` 可以写到不同目录，审批画面却一样。

原始主线 [.work/live-agent.jsonl](../.work/live-agent.jsonl) 第 16 行审批事件也只有正文与 filename，直到成功返回第 18 行才看到绝对产物路径。并非审批时已经展示绝对路径。

### 风险与边界

正文和文件名确实完整显示了，不能说当前完全没有审批。自定义 root 是用户显式配置，并非模型能自行修改；报告也不覆盖已有文件。这不是已发现的越界写入漏洞，而是可配置执行器的审批上下文不够清楚。默认样例 root 下通常不影响闭环。

### 复现建议（未执行）

在本题 `.work/` 使用独立 --home 和两个不同测试输出目录。分别将 reports.root 配成这两个目录，用相同 filename/content 直接调用，比较批准前终端提示与成功后的实际路径。确认提示不能区分目录，且不要向项目外或真实用户目录写测试文件。

### 最小建议与回归

以通用协议形式给审批事件补 workspace、插件身份/版本及本次有效配置上下文，不在宿主加入 reports 名称分支。通用宿主不必替每个未知业务计算目标路径；能让用户结合 filename 和 effective config 明确知道此次执行位置就足够。已有协议要求 config 不放密钥，但仍不要为补透明度无条件打印第三方秘密配置；只显示可展示/脱敏的上下文。

批准应对应展示过的参数与配置快照。检查两个不同 root 的提示可区分；默认拒绝仍无文件；批准后路径与展示上下文一致；不影响插件通用扩展。

## R02 — 工具预算拒绝后仍可正常结束，违反当前失败承诺

### 源码依据

[internal/harness/agent.go](../internal/harness/agent.go) 第 158～165 行默认 6 轮模型、12 次工具；第 190～192 行在 calls >= maxCalls 时产生 CALL_BUDGET，之后第 202 行继续计数，第 209～212 行将错误加入 tool 历史。

外层没有记录“发生过调用超预算”并终止/返回失败的分支。下一轮仍请求模型；第 178～180 行只要模型没有 tool_calls，就发 final 并返回 nil error。因此：尝试第 13 个工具 → 得到 CALL_BUDGET → 模型 stop → CLI 可以退出 0，甚至原样显示模型声称完成的文本。

**不会真的执行超过 12 个工具。问题是失败/退出语义，不是执行限额完全失效。** 恰好执行了 12 个且没有额外请求，也不应因此判失败；应区分“额度用完”与“实际拒绝了超额调用”。

[outputs/DESIGN.md](../outputs/DESIGN.md) 第 216 行承诺预算耗尽明确失败/中止、不输出完成；[outputs/README.md](../outputs/README.md) 第 99 行也写“超预算明确失败”。第 101 行又说明普通业务失败可能由模型正常解释后退出 0，但没将 CALL_BUDGET 作为这一例外明确列出。

### 为什么已有测试没发现

[internal/harness/agent_test.go](../internal/harness/agent_test.go) 现有三组测试验证工具历史/reasoning、HTTP/length/空回复以及重复调用已拒绝工具，不验证调用预算耗尽或多工具响应跨预算的结果。真实主任务 5 次调用、4 轮请求没有达到此边界。

### 最小复现/回归设计（无需真实模型费用）

沿用现有内存 HTTP transport，在 Agent 测试令 MaxCalls=1。首轮返回两个不同 ID 的合法调用：第一个执行，第二个 CALL_BUDGET；若继续请求模型，返回 stop 和一条文本。断言实际执行次数、第二条错误以及最终 Run error/CLI 语义。

另检查：恰好 1 次调用后模型正常结束，不应被误判超额；一次多 tool_calls 中超预算项仍有对应 call_id 的结果事件，不丢调用响应。

### 最小建议

先选定统一合同。建议一旦真正拒绝超额调用，处理完该批必要错误事件后明确返回预算失败，不继续付费请求，不输出成功结论；已发生副作用可以从轨迹检查，不自动回滚或重试。若用户选择允许模型补充解释，则保留“本任务因超预算中止/可能部分完成”的独立状态与非零退出，不让普通模型 stop 吞掉预算事实。

若决定将预算拒绝也当成可正常解释的工具业务错误，应修订设计/README，明确 run 0 的含义；不要保留现有互相矛盾的承诺。

## R03 — 等待审批期间禁用插件，可能仍启动它

### 源码依据与时序

[internal/harness/runner.go](../internal/harness/runner.go) 第 64～70 行 Get 并检查 Enabled；第 92～98 行等待 Approve；第 99～136 行使用此前加载的 p 构造请求并启动进程，中间没有再次查询当前 Enabled。

可推导时序：A 调用 reports.save → 通过 Enabled 检查 → 在人工审批处等待；B 用同一注册表 disable reports，返回成功；A 输入 y → 仍以此前 p 启动写插件。此时插件子进程在 disable 时尚未启动。

设计第 160 行和协议第 102 行写“执行前重查”“禁用会拒绝之后执行”，并说明不取消“已开始”调用。这一实现可以被解释为整个 Call 一进入就算已开始，但用户看到审批时一般理解为尚未执行，合同目前不够明确。因此此项应先统一语义，不直接声称发生安全绕过。

### 当前测试覆盖与缺口

[harness_test.go](../internal/harness/harness_test.go) 第 83～91 行是在 Call 之前先 disable，所以确实返回 PLUGIN_DISABLED；没有覆盖 Get 之后、Approve 期间的窗口。

### 最短安全复现（未执行）

使用本题 `.work/` 的独立注册表/输出 root。A 直接调用新的 reports 文件并停在审批；B disable 同一注册表的 reports；A 批准。观察是否仍创建文件。不要使用当前默认运行状态干扰用户演示。

更短的 Go 回归：使用已有确认型 fixture，在 Approve 回调里先 Store.Enable(id,false)，再返回 true；断言调用是否还执行。无需联网。

### 最小建议

建议审批返回后、cmd.Start 前再检查当前插件可用状态；若已禁用就拒绝，若影响行为的配置/清单与展示快照不同，应失败或重新确认，不悄悄改用新配置执行。不要在等待人工输入期间持有 registry 锁，也不用建立全局任务协调器。

无法靠一个 recheck 消除所有纳秒级并发窗口，因此不要升级成绝对“disable 成功后任何执行都不可能开始”的线性化承诺。明确提供实用的审批后检查，并继续保留不取消已启动进程的边界即可。若用户明确选择调用入口即为已开始，必须同步文档并注明等待批准中的调用也属此例外。

## R04 — 注册表可被合法操作写到自身读取上限之外

### 源码依据

[internal/harness/registry.go](../internal/harness/registry.go) 第 49～58 行 load 读取后拒绝大于 1 MiB 的 registry.json。

同文件第 92～113 行 mutate 将候选状态序列化并原子替换，但没有对应 len(data) 上限检查。schema 的字符串没有 maxLength 限制，注册表也没有总插件数量/配置字节限制。安装副本的 4 MiB 和 manifest 的 128 KiB 限制不能自动保证整个注册表小于 1 MiB。

因此可以从正常状态经合法配置/多插件安装提交过大文件，操作本身返回成功，下一次 list/show/config/disable/load 失败为 registry too large。原子写入防止了半截 JSON，不防止写入宿主自己拒绝读取的有效 JSON。

### 优先级与最小建议

当前两个默认插件远未到达边界，所以非现场主线阻断，列 P3，不据此扩容或做数据库。

最小处理是在写入/重命名前检查序列化后的大小（含实际末尾换行），失败保留旧 registry，返回清楚错误。用 Store 的小测试给一个允许的字符串配置设置到超过阈值，或用多条配置构造超限候选，确认拒绝且旧值仍可读取；不必用付费模型或生成数千插件做压测。监督员未执行这个边界测试。

## 已确认的核心设计与实现优点

### 1. 插件确实动态扩展，不按业务名称写死

[registry.go](../internal/harness/registry.go) 安装目录副本并保存配置/启停状态；[manifest.go](../internal/harness/manifest.go) 读取通用清单；[agent.go](../internal/harness/agent.go) 将启用工具合成模型函数；[runner.go](../internal/harness/runner.go) 用 manifest.Entry 执行独立代码。未见 workspace/reports/echo 业务名分支。

真实安装副本的 workspace/reports main.py 和 plugin.json 在审查时均与源目录逐字节一致。第三方 echo 主机 SHA-256 前后一致，真实模型也调用了 echo__echo；不是仅在源码里定义一个插件但未加载。

### 2. Agent 是真实模型循环

官方模型、reasoning.enabled=true、tool_choice=auto 由源码与真实事件共同支持。主线是 4 次模型请求、5 次工具执行（2 search、2 read、1 save），不是宿主预编排；每个 tool_call_id 与反馈匹配，多个 tool_calls 顺序执行。

assistant reasoning/reasoning_details 保留在内存历史，不发到用户事件或轨迹。模型 HTTP 错误、length、空答明确中止；官方 URL/指定模型在 CLI 层校验，不静默切换。工具错误可回给模型，FILE_EXISTS 实测后模型如实解释。

### 3. 进程生命周期和失败控制有实际实现与测试

无 shell 字符串拼接；独立进程组、超时/取消回收；有 stdout/stderr 限额及 WaitDelay。以前发现 Buffer.ReadFrom 绕过限额已修复，当前私有 buffer + Write 控制限额。最小环境不继承 API Key，有真实子进程检查。

workspace 通过 dir_fd、O_NOFOLLOW 和普通文件检查处理真实读取；reports 排他创建、不覆盖，UTF-8 字节限额，部分写入/fsync 的可捕获异常会清理自己的文件。六进程竞争只有一个创建成功，有测试证据。不要为了上述小问题重写这些部分。

### 4. 第 5 题接入不是第三题当前缺陷

设计明确第一版独立于第 5 题，不做通用 MCP 桥接或终端插件。这符合原题和用户最小 MVP 要求；没有接入第 5 题不能算第三题未完成。下一轮若用户选择再做，不在本 review 擅自扩大范围。

## 测试与交付证据核验

| 证据 | 本次核对结论与限制 |
| --- | --- |
| [.work/go-tests.txt](../.work/go-tests.txt) | 9 个顶层 Go 测试及其子测试通过，race 日志无失败；cmd 包无单测，CLI 用 smoke 验证 |
| [.work/plugin-tests.txt](../.work/plugin-tests.txt) | Python 24 项通过，3.762 秒；包含真实复制、路径、UTF-8、文件限额、并发排他创建与失败清理 |
| [.work/smoke-results.json](../.work/smoke-results.json) | 7 组真实 CLI/插件检查通过，另标明 SIGINT 父/子回收成功；real_llm_test=false，如实区分 |
| [.work/live-agent.jsonl](../.work/live-agent.jsonl) | 真实主线 4 请求/5 调用；实际新报告路径与 bytes=2456，审批来自验收脚本 stdin y，不是用户人工验收 |
| [.work/extension-agent.jsonl](../.work/extension-agent.jsonl) | 同一已编译宿主真实调用新装 echo；2 请求/1 工具调用 |
| [.work/error-agent.jsonl](../.work/error-agent.jsonl) | FILE_EXISTS 回给真实模型后说明失败，未重试 |
| [outputs/EVIDENCE.md](../outputs/EVIDENCE.md) | 主线、禁用、新扩展与已有文件错误分别记录；人工验收仍待完成 |
| [.work/package-check.json](../.work/package-check.json) | 31 项源码包白名单与 CRC 校验通过记录；本次额外只读确认 ZIP 条目不含 .work/.harness/.secrets |

本次二进制核验：`outputs/harness` 与 `.work/harness` 相同，并与真实 echo 扩展验证记录的 SHA-256 相同：

```text
a753426ba77adaa4a0a12e25ea8df81f169b006b52861162fc9fa8810a4e5244
```

已有测试可信，不用质疑为假联机/假模型；但不能声称覆盖本 review 的预算或审批期间时序。监督员未执行新的 go vet/test、插件调用、模型请求、Linux/Windows 或提示注入检查。

## 已有边界，不能夸大也不用为此重写

可信插件不是 OS 沙箱。permissions 只是声明，requires_confirmation 依赖插件开发者诚实标注；恶意同用户代码仍可自行读文件/联网/逃离进程组。工具结果会送 OpenRouter，这不是完全离线产品。当前文档基本明确了这些边界。

Agent 的 denied 表按工具名阻止同名工具重试，不跨不同工具识别“同一被拒绝操作”。当前主要插件只有一个写工具，此限制不影响已演示的拒绝路径；将来多写插件不能宣称宿主层已全面阻止换工具绕过。system prompt 是约束建议，不是对所有业务意图的执行级安全证明。MVP 无需做通用意图判定，只要保留诚实说明。

工具列表是 run 启动快照，新装/启用工具下一次 run 可见，符合已定范围；当前不做升级/卸载、有状态插件会话、跨任务对话或上下文压缩。macOS arm64 实测、Windows 不支持、Linux 未测也已写清，不能作为要求临时增加跨平台工程的理由。

setup 会 build 并 enable 两个默认插件，现有禁用状态会因此被开启，文档已经说明是安装/启用脚本；验收 disable 后不要误跑 setup 再声称禁用失效。源码修改后已安装副本不会自动更新，用户/负责上下文应明确同步策略，不要只改源插件却演示旧副本。无需因此加升级系统。

## 建议最短处理与人工验收

先明确 R02/R03 的合同并更新 DESIGN，再小修回归；R01 补审批上下文是小而有价值的透明度改进；R04 若时间允许补写入限额。不要因为四条 review 启动新一轮长规划。

人工验收建议用当前 README 新文件名方式，走真实自然语言搜索→读取→批准报告，打开检查新产物；再拒绝一次确认，证明无文件；disable 后证明工具消失；新装 echo 修改 prefix 后用同一二进制调用。模型 `run` 退出 0 仍不能替代实际产物检查。

复现本 review 特殊路径时使用本题 `.work/` 中独立 --home/输出目录，不影响默认插件状态和其他题。代码有修改则重建二进制；插件有修改则同步安装副本；重新打包并更新 TEST/EVIDENCE/HANDOFF 的实际结果。原 review 保留发现快照，负责上下文可在本目录另建处理记录，按 R01～R04 写复现、决定、修复与证据。

## 源码快照（2026-11-04 13:53，只用于版本识别）

| 文件 | SHA-256 |
| --- | --- |
| cmd/harness/main.go | `af081b1ade9b7fafdca1726daadd2e70e4e41b645b0bef064aad2677f6ad9565` |
| internal/harness/agent.go | `80a0f9394c69e57ecfeaf5514d5d9f506ac3295425ba68678002f6aadbd02885` |
| internal/harness/runner.go | `646dd8c1a3c6fa29d60199842307292dcd8fef9f47e46cb2b3c33ece9a7fd46f` |
| internal/harness/registry.go | `0150023d7ad39a814e15865e340a822330e3259cf938a3d7416a5dc3808e07c6` |
| internal/harness/manifest.go | `45bce923c66bf9dbdea0d7c3075aa74db3309be50ba7b9248889eed43ba464bb` |
| plugins/workspace/main.py | `931996d99b56da6025ca29fa72302580f79d7ba9a5fb84a13dc1b57ecfdbb992` |
| plugins/reports/main.py | `efe0148b5ca895f2b33509f3c8bdf1ea0e76b20a29914773968cffe8ee74c94f` |

**最终判断：可以进入用户真人验收。主要要收紧运行状态与审批语义，不需要推翻核心架构，也不要求现在接入第 5 题。**
