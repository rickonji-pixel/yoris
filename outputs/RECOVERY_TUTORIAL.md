# 用一个具体任务理解恢复

假设用户要求“读取数据，计算月收入，保存报告并运行测试”，正常需要 10 个 step。step 是一次模型调用及其决定的工具批次，不是一个工具。

先读 [RECOVERY.md](RECOVERY.md) 的状态与边界；本篇只讲正常流程和三种故障。

## 执行到第 6 个 step

前 5 个 step 已结束。第 6 次模型回复准备调用两个工具：读取成本表、保存报告。state 的关键内容如下（示意省略完整历史）：

```text
status: running
completed_steps: 5
messages: 完整 system/user/assistant/tool 协议历史
current_step:
  number: 6
  phase: tools
  assistant_message_index: 本批 assistant 在 messages 中的位置
  calls:
    - call_id: read-cost
      tool: builtin__read_file
      arguments: {path: data/cost.csv}
      status: done
      result: 已读取的内容
    - call_id: write-report
      tool: builtin__write_file
      arguments: {path: output/report.md, content: 完整报告正文}
      status: inflight
      result: 无
```

state 始终一份，原子替换；不是 10 个 step 保存 10 个文件。变化的是当前 step/call 状态、计数和追加的 messages。执行工具前保存的是完整参数，不能只存名称。

SQLite 的 tasks 这时记录 `running / step=6 / phase=tools / reported_revision=N`，不会再存一份报告正文。模型恢复直接从 state 的 messages 重建请求。

## 故障一：读完了，结果也保存了

重启加载 state，看到 read-cost=done，不再读一次。随后处理 write-report。即使界面没收到最后几个流式事件，也不影响这里的判断；界面分片不是执行依据。

核心代码在 Runner：

```go
checkpoint.CompleteCall(id, response) // 同时写 done 和 tool 消息到内存状态
checkpoint.Save()                    // 整体原子保存，再推进
```

## 故障二：报告写完了，但结果还没保存，服务崩了

write-report 仍是 inflight。Runtime 不知道真实文件是否已写完，所以先运行恢复模块，不能直接再写。

恢复模型提议 read_file；内置核对工具限定为可信无副作用工具。读回完整 report.md 后，代码与原 write_file 参数中的 content 比较。完全相同，保存 recovery_verified 结果；不相同、文件不存在或读取失败，都不能假装成功。这是内置文件的确定性核对；外部 MCP 的通用核对由模型结合实际查询证据判断，并另标为 recovery_model。

两个调用都有确定的处置后，current_step 清空，completed_steps 变 6。第 7 次模型请求包含完整 assistant 和两条匹配的 tool 消息，于是继续分析/测试。

## 故障三：发通知过程中崩溃，无法查到对方结果

恢复模型先看原参数和同一 MCP 的完整工具列表。例如存在发送记录查询，就用本次请求的唯一编号核对，还可以顺着返回的记录编号继续查询；这些查询仍走审批、沙盒和持久化。查到明确终态后，可以记录带证据的模型恢复结论；查到仍在处理中，则暂停后再核对。查询不到记录或超时，不能直接推断“对方肯定没收到”。若没有足够依据且重复发送不安全，Runtime 创建 recovery 控制请求，用户选择：

- 重新执行：明确接受重复通知的可能，把原调用设回 pending，仍走正常审批和沙盒。
- 跳过：写入 SKIPPED_UNKNOWN，告诉后续模型结果仍未知，禁止绕过决定盲目重试。
- 暂不操作：task 保持 paused。

用户选择先保存到 SQLite。即使刚点完按钮就崩溃，下次恢复仍能读到；选择应用后再标记 applied。审批也是同样的顺序，只是 approve/reject 与具体 call 的冻结指纹绑定。

## 最后怎么上云

第 10 步输出最终答复，state 保存 completed；然后上传同一个 COS key，DB 确认 revision/hash。完成后本地文件缺失，可以按 DB 引用下载；本地执行到第 6 步却只有第 3 步旧归档时，不能拿旧文件冒充最新进度。

本轮不是每个 step 同步上云，因此正常进程崩溃可依靠本地盘恢复，但执行中节点连盘丢失仍可能丢失最新进度。SQLite 本身也需要持久保存。权限编号和后台命令内存不会因为保存了 state 而自动复活。

## 阅读与运行

建议顺序：taskstate/state.go → taskdb/db.go → harness/checkpoint.go → agent.go 的 Run → runner.go 的 Call → harness/recovery.go。不要一开始逐行读沙盒；这里复用其现有调用接口。

```sh
sh scripts/test.sh
# 有 Docker 时，测试真实容器恢复：
HARNESS_SANDBOX_TEST=1 go test ./internal/harness -run '^TestSandboxActualTaskRecovery$' -v
# 显式调用真实模型/COS，仅合成数据：
HARNESS_CONFIG="$PWD/config/service.local.json" HARNESS_RUNTIME_LIVE=1 \
  go test ./internal/harness -run '^TestLiveRuntimeRoundTrip$' -v -count=1
```

测试命令中的 Docker 和 Go 环境沿用本机配置；实测路径和日志见 RECOVERY.md。
