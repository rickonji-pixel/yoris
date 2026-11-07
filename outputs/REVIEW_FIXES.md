# 第三题 Review 处理记录

2026-11-04 14:04～14:15。用户授权修复重复日志并采纳本题 review 中的必要改进。原 [监督员 Review](../review/README.md) 保留不修改；它是修复前的只读审查快照，不等于当时已动态复现所有问题。先修订 DESIGN，再做最小实现和回归，没有重写架构或增加 UI/长期状态。

## 重复日志：已修复

旧路径中，Runner 对审批拒绝已经发出 tool_result；Agent 设置 denied 后又发 tool_rejected，CLI 把两个事件都显示成 result，因此同一调用出现两行。没有实际执行两次保存。

现在 Runner 处理过的调用只由 Runner 发一个终态；Agent 仅对未进入 Runner 的拒绝发事件。模型工具反馈仍逐调用一次。核心修改 `internal/harness/agent.go` 中的 runnerCalled 标记。

`TestReviewDeniedHasExactlyOneResult` 通过。真实指定模型的拒绝验收也通过：显式 stdin 输入 n 后，事件和终端均只有 **1 条 USER_DENIED 结果**，最终说明未保存，本地检查文件不存在。原始证据 `.work/review-denied-agent.jsonl`、`.work/review-denied-agent.log`。

## R01：审批执行上下文，已修复

审批现在先显示 plugin_id/version、绝对 workspace 与本次有效配置上下文，再显示完整 filename/content 等工具参数。通用目录字段 root 公开展示，其他第三方配置值默认 [REDACTED]；执行和快照比较使用完整真实配置。没有 workspace/reports/echo 业务名分支，也不假装宿主能推算所有未知插件的目标路径。root 是公开目录字段，配置仍不允许放密钥。

Runner 先序列化并冻结实际请求，再询问审批。测试 `TestReviewApprovalShowsEffectiveRootAndRedactsUnknownConfig` 在两个不同 root 上检查展示与实际子进程返回一致，并检查未知配置标记不会泄露；真实 CLI 集成检查审批显示 reports 版本、workspace 和配置 root。均通过。

真实模型主任务也验证了新上下文，生成 [新报告](reports/q3-review-fixed-20261104-141315.md)，1906 字节；目标路径与审批 root/workspace 一致。

## R02：超额调用中止语义，已修复

采用设计的明确失败合同：本批中额度内调用正常处理，超额项得到匹配 call_id 的 CALL_BUDGET 结果，处理完本批后立即失败中止，不再请求模型、不输出成功 final。可能已经产生的副作用保留且能从轨迹检查，不做自动回滚。恰好用满额度且之后模型正常结束不误判失败。

`TestReviewBudgetAcrossBatchStopsWithoutNextModelRequest` 设置 MaxCalls=1、首批两个工具：只有第一个实际进入 Runner，两个调用各一个结果，第二个预算错误；Run 返回包含 CALL_BUDGET 的 error，模型请求只有一次，没有成功 final。`TestReviewExactlyUsedBudgetCanFinish` 验证额度恰好使用后第二轮正常结束。均通过。使用内存 HTTP 模型边界，不消耗真实模型预算，不以此冒充 LLM 证据。

旧行为由源码路径确认；本轮没有为 R02 单独重跑旧版本，是修复后针对性回归，不称其为旧版动态复现。

## R03：审批后状态重查，已修复

等待审批不算子进程已启动。紧邻 cmd.Start 前重新 Get 当前插件：禁用则返回 PLUGIN_DISABLED；完整清单或配置不同于展示快照则返回 PLUGIN_CHANGED，要求重新发起，不悄悄更换配置执行。等待用户时不持注册表锁，不取消已启动进程，也不宣称重查能消除所有极短并发窗口。

`TestReviewApprovalChangesPreventProcessStart` 在审批回调中分别 disable、修改 root、修改清单、取消上下文。四种情形均返回预期错误，实际入口的执行标记文件没有出现。该回调里的 Store 修改能立即完成，未因等待审批持锁而阻塞。通过。

旧时序由源码可推导，本轮测试验证修复后的阻止行为，不宣称在用户默认注册表上动态制造过该问题。

## R04：注册表读写限额一致，已修复

load 和 mutate 共用 maxRegistryBytes=1 MiB。候选 JSON 先加实际末尾换行，检查大小后才创建临时文件；超限拒绝且保留旧文件。没有数据库、扩容或额外配置限制框架。

两条 `TestRegistryReview...` 在旧实现下实际失败（Configure 返回 nil），修复后通过：合法 string 超限写入失败、旧字节不变且 Get 可读；含换行恰好 1 MiB 可写可读，再多 1 字节拒绝且旧值保持。原始前后证据 `.work/registry-review-test.txt`。全量 race 回归也包含这两项。

## 审批输入疑问：规则未改，原个案原因待用户重试

没有给 stdin 自动写 n 的逻辑。确认函数保持原规则：y/yes（忽略大小写和外围空白）批准；空行、n/其他输入、空 EOF 拒绝；没有独立审批倒计时，等待计入 run 的 180 秒总时限。上下文总超时/取消现准确反馈 CANCELLED，而不是把取消称为用户主动拒绝。

新增三个 CLI 单测通过：全部输入分支；无输入等待 80ms 没有提前返回，之后 y 批准；上下文取消能退出等待。真实 CLI 集成在审批处保留开放 stdin，150ms 内进程未退出也未写文件，之后明确送 y 成功写入。没有复现无输入时立即自行拒绝。

这些检查不等于证明用户之前那次终端究竟输入了什么。0 ms 加后续正常模型回答仍不足以确定是空行、EOF 还是其他输入；不把猜测写成已查明原因，也不把本次脚本的 n 当成用户人工操作。

## 最终回归与新二进制

实际运行 `sh scripts/test.sh` 退出 0：Go test -race（含新增 cmd 审批测试、预算/日志/审批窗口、注册表边界）、go vet、Python 24 项、真实 CLI 插件安装/配置/读写/启停/第三方扩展和 SIGINT 回收均通过。Python 此次 4.878 秒。原始完整日志 `.work/review-verification.log`。

指定真实模型新主线：5 次模型请求、6 次工具执行（3 次搜索、2 次读取、1 次保存），新报告 1906 字节。模型在写入后另搜索了一次，但如实说明只读 root 不包含报告目录；本地另验证产物真实存在。另一条拒绝任务 2 轮结束，只有一次拒绝结果且无文件。原始 `.work/review-live-agent.*`、`.work/review-denied-agent.*`，汇总 `.work/review-live-results.json`。

本轮已验证并交付二进制 SHA-256：

```text
b28fbbaad08be0a8b0580b5480d06203901c54f9699970d2927e9f448306c441
```

首版 EVIDENCE 中 a753... 是历史动态扩展试验的同一二进制证明，不再代表当前 review 修订版哈希。构建使用工作目录候选文件再原子重命名交付，不终止用户正在试跑的旧进程。默认注册表及安装副本没有重置，没有重新执行 setup 打开启用状态。

## 保留边界与人工复验

插件仍是可信本地代码，不是 OS 沙箱；不加跨工具意图判定。宿主拦截同名已拒绝工具的重试，跨不同插件是否为同一被拒绝意图只受提示约束，不能宣称全面防绕过。没有新平台、跨任务对话、上下文压缩、MCP 桥接或自动密钥加载。

用户可直接用新 outputs/harness 重试，用新文件名避免禁止覆盖；无需再次 setup。看清 approval context，输入 y 后回车，或直接输入 n 验证单次拒绝。已有 key 环境继续使用，新终端按 README 加载。用户的最终逐题验收仍待确认。
