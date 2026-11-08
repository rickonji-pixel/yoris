# 任务持久化与恢复

2026-11-08：本轮已实现 SQLite 控制信息、本地完整快照、COS 归档及模型辅助恢复，接入现有独立执行器和 Docker 沙盒。下面描述当前代码；旧 Journal/Pending/NextTool 结构已移除。

## 数据放在哪里

| 位置 | 内容 | 用途 |
| --- | --- | --- |
| `<home>/runtime.sqlite` | sessions、tasks、control_requests 三张表 | 查询任务、执行归属、用户取消/审批/恢复选择 |
| `<home>/tasks/<task_id>/state.json` | 完整模型协议消息、当前 step/calls、累计计数、拒绝记录、环境绑定 | 恢复执行与模型上下文 |
| 同目录 `lock` | 操作系统文件锁 | 单机同一 task 只有一个执行者 |
| COS `manus-project3-runtime/v1/<安装目录摘要>/tasks/<task_id>/state.json` | 冻结的完整 state 文件 | 任务结束/暂停后的归档；本地快照缺失时下载 |

不再写 events.jsonl。流式分片和游标只在当前 Web run 内，恢复产生新的 run_id 和从头计数的展示事件；旧 run 的游标不续用。完整 assistant/tool 消息已经在 state 中，模型恢复不依赖分片。快照不包含工作区文件，也不包含可复活的进程内存。

SQLite 是当前单控制服务的本地数据库，不是多 Pod 共享数据库；部署必须保留这个控制目录。COS 有任务快照不等于 SQLite 可以丢失。本轮 sessions 记录分组/标题，API 可按 session_id 查询 task；没有自动拼接同一 session 下前一个 task 的上下文。

## 最少的状态

- task：queued、running、paused、completed、failed、cancelled。暂停原因放 pause_reason；正常工具业务失败可交模型继续处理，不直接判 task 失败。
- 当前 step：Number 从 1 开始，phase 为 model 或 tools。历史 step 不维护第二套状态机。
- 当前批次的 call：pending 未发起；inflight 已保存意图、结果尚未可靠保存；done 已经处理完。
- done 的 result 再区分成功、业务失败、拒绝或 `SKIPPED_UNKNOWN`。done 不是恢复专用状态，也不等于操作成功。

Messages 保留完整 assistant（包括 reasoning、reasoning_content 和 reasoning_details 字段）与 tool 消息。当前批次用 assistant_message_index 指回原消息，不再复制一份 Pending。call 单独保存完整参数、冻结调用、结果、尝试次数和恢复核对记录。批次全部处理完后清空 current_step；历史结果仍在 Messages。

## 正常执行的保存顺序

1. 创建 task/session 元信息，持有 task 文件锁并登记执行 owner。
2. 模型请求前保存当前 phase=model 和累计请求次数；模型半截响应只用于展示。
3. 模型完整返回后，一次保存 assistant 消息及整批 pending calls。
4. 校验和审批通过后，将对应 call 置 inflight，保存成功才向执行器发请求。
5. 得到确定结果后，把 call 置 done，并追加对应 tool 消息，在同一份文件内原子保存。
6. 全批次结束，清空 current_step，累计 completed_steps；最后一条答复与 completed 同样先保存。

每次 Save 使用同目录临时文件、fsync、rename，再更新 SQLite 任务进度及 reported_revision。当前实现每个上述持久化边界都投影 DB；不会随每个流式 token 写 DB。先文件后 DB 可能导致 DB 落后，持有执行权的恢复者可以用较新的文件修复；文件落后于 DB 则拒绝。归属和用户决定始终以 DB 为准。

审批记录单独保存在 control_requests，关联 task_id、step_no、call_id 和冻结的调用指纹，payload 保留工具/参数。用户点击先更新 DB，再唤醒执行；实际结果已保存后标记 applied。恢复时不能因为审核模型再次返回 allow 就绕过原来待用户回答的问题，也不能丢掉用户已经提交的拒绝。

恢复与审批绑定稳定的执行目标身份，不把临时端口和进程实例算作永久授权对象；执行器在同一工作区重启、换端口后可继续。实际派发仍校验当前实例，调用记录保留实例信息。换工作区、改参数仍不能复用；旧 permission_id 也不会自动恢复。

## 恢复按什么流程走

```text
取得 task 文件锁 → 加载本地 state（缺失则核对 COS）→ 校验执行目标/版本/用户取消
    → 恢复完整 Messages
    → 处理当前批次：done 跳过、pending 正常调度、inflight 进入恢复模块
    → 补齐 tool 消息 → 继续主模型循环
```

inflight 的具体处理：

1. 先读 DB 中用户已提交的恢复选择。retry 把原调用改回 pending；skip 写入明确的 SKIPPED_UNKNOWN，不冒充成功；不选择就保持暂停。
2. 宿主明确声明 no_effect 的内置工具可以重新读取。MCP 自报只读不能走这条自动通道。
3. 其余调用交独立恢复模型，输入目标、工具说明、冻结参数、语义来源、MCP 声明及核对证据。它可以选择只读检查；实际核对仍经过同一个 Runner、审批和沙盒路径，禁止 shell 或额外授权。
4. 当前确定性核对适配只覆盖内置 write_file：读取相同路径的完整内容，与原参数逐字节匹配，才生成标记 recovery_verified 的结果。它表达“当前文件满足目标”，不伪造原请求返回。
5. shell、edit_file、第三方 MCP、资金或发送操作等，若没有可靠核对适配，不因模型说“可以重试”而自动执行。模型的建议和理由交给用户选择“重新执行（可能重复）”或“跳过（结果仍未知）”。选择后继续任务，仍经过原有工具校验与审批。

恢复模型每次最多 5 轮；每个调用最多保留 10 条计划/核对记录，跨恢复累计限制。已有待人工请求时不重复运行恢复分析。所有模型使用同一配置的 TokenHub 服务。execution_semantics 独立于 ApprovalMode：前者描述重复执行语义，后者决定是否先审核。

进入恢复不代表旧执行消失。执行器的 jobs 仍是实例/会话内存；只有知道 job_id、原实例和会话仍有效且记录未淘汰时才可能 poll。当前恢复会建立新沙盒会话，没有重接旧 job/permission 的完整能力；原 job_id、permission_id 可能失效。查询失败不证明未执行，不能凭缺记录重跑命令。运行时和执行器没有新增持久业务执行账本，也不保证任意工具“恰好执行一次”。

## COS 与停止/发布

正常完成、失败、用户取消和执行中断收尾时上传。归档先冻结字节，DB 写 uploading/revision/hash，再 PUT 固定 key，成功后写 archived。一个 task 串行上传；已存在的 key 后续复用。不依赖 COS 版本控制，也不是增量上传。

下载必须匹配 DB 的 revision 和 SHA-256；上传实际成功但 DB 尚未确认时，可核对待上传的版本与摘要后补记。读取任务列表只读快照，只有持锁的恢复者才把下载内容安装回本地。最新文件丢失而 COS 已落后时明确拒绝续跑。

上传失败不删除本地文件；Web 每 30 秒尝试重新归档已停止任务，CLI 可显式 archive。用户操作失败和归档失败分开呈现，不把“报告完成但归档暂时失败”改称业务失败。固定 key 无法靠本地锁隔离跨机器旧请求，摘要校验会拒绝不匹配快照，但不提供旧版本回退。

服务正常停止会取消当前执行上下文、等待任务保存/归档和执行器清理；没有写用户 cancel 决定的关服中断保存为 paused，可继续。真正的用户取消保存为 cancelled，不再 resume。计划迁移先 POST /api/drain，停止接新任务并触发收尾；再轮询 GET /api/drain，只有 active_tasks=0、unarchived_tasks=0 才返回 ready=true。上传失败不能通过此检查；服务的普通停止命令不代替这个发布门禁。这个信号只针对当前管理的任务快照，迁移仍必须保留SQLite和工作区。SIGKILL、节点丢失或强制删除本地盘仍可能损失未归档进度。

## 操作入口

默认 Web：侧栏“已保存的任务”→刷新→查看具体调用和参数→提交恢复选择→继续任务。

```sh
./outputs/harness tasks
./outputs/harness controls <task_id>
./outputs/harness decide <task_id> <request_id> retry   # 明确承担重复风险
./outputs/harness decide <task_id> <request_id> skip    # 保留未知，不冒充成功
./outputs/harness resume <task_id>
./outputs/harness cancel <task_id>
./outputs/harness archive <task_id>
```

上述命令使用同一 `--home` 和 `--workspace`。`run` 可通过 `--task-id` 指定标识；Web agent 自动生成。API：GET /api/tasks、GET /api/sessions、POST /api/task-controls、POST /api/runs（resume_id 或 session_id）；发布停止接单使用 POST /api/drain，GET /api/drain 查询 ready。`resolve` 保留给已通过外部事实核实结果的操作者，不作为默认恢复办法。

配置：`config/service.local.json`，或 HARNESS_CONFIG 指定文件；主模型、审批、恢复共享 model 配置，COS 独立配置节。脚本自动使用本服务配置；测试用空配置隔离真实请求。没有自动迁移 v1 的 Journal/Pending 检查点；明确报格式不兼容并保留原文件，不能把旧快照当新任务重跑。

## 代码与已验收事实

- 状态/原子文件：internal/taskstate/state.go；DB：internal/taskdb/db.go。
- 编排与保存：internal/harness/agent.go、runner.go、checkpoint.go。
- 恢复动作与核对：internal/harness/recovery.go；模型协议：internal/recovery/model.go。
- 云端：internal/archive/cos.go；页面/API：internal/webapp/saved_tasks.go、tasks.go。

已通过：实际子进程在写入后崩溃/结果保存后崩溃；已提交人工批准/拒绝后崩溃；陈旧/损坏归档拒绝；上传成功但响应丢失；本地缺失后的恢复；跨恢复取消；真实 Chrome 恢复选择写入 SQLite。真实 Docker 验证了文件调用完成、模型中断、重建 Runner 后恢复上下文且不重复写入。

真实 TokenHub 合成验收：流式工具循环、审批 allow、恢复模型读文件并核对成功。真实 COS：PUT、同 key 覆盖、删除本地快照后 GET、摘要/版本匹配。只用了临时合成内容，未发送用户仓库。

日志：.work/runtime-final.log（Go race/vet、53 Python、Node、CLI及执行器）；runtime-release-tests.log 与 runtime-protocol-tests.log；runtime-sandbox.log 与 runtime-sandbox-recovery.log；runtime-ui.log；runtime-live.log。容量/并发压力、跨机器部署、整机故障及旧任务自动迁移未验收。

最终 review 新增执行器换端口/实例后的恢复回归，覆盖已存结果不重放、已批准/已拒绝/待审批请求保留；修改前复现失败，修改后通过。最终代码再次通过全量本地回归及真实容器回归，日志 review-restart-before.log、review-restart-after.log、review-full.log、review-sandbox.log。
