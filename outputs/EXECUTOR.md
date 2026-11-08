# 独立执行器与编码工具

Server 负责模型循环、任务状态、审批和调度。执行器负责工作区文件与命令；两者是两个进程，可以在不同机器。内置表示工具由项目维护、审批策略由 Server 登记，不表示同进程执行。

## 已实现的工具

模型工具名前缀为 `builtin__`。命令行调用形式为 `harness call builtin <工具名> '<JSON参数>'`。

| 工具 | 参数与用途 | 审批 |
| --- | --- | --- |
| list | `path`：列目录直接子项 | 自动 |
| find | `path, query`：按名称包含文本找文件/目录 | 自动 |
| grep | `path, query, regex?`：实际调用 rg，默认字面搜索，可用正则，返回路径/行号/片段 | 自动 |
| read_file | `path, start_line?, max_lines?`：按行分页读取，行号从1开始 | 自动 |
| write_file | `path, content`：新建文本文件，拒绝覆盖 | 自动 |
| edit_file | `path, old_text, new_text`：原文必须唯一匹配，保留权限并原子替换 | 模型审核，必要时人工 |
| mkdir | `path`：新建单层目录，父目录须存在 | 自动 |
| exec_command | `command, timeout_seconds?, yield_ms?`：在执行器目录运行 shell，返回命令编号和输出 | 模型审核，必要时人工 |
| poll_command | `job_id, cursor?, wait_ms?`：增量取输出与退出码 | 自动 |
| stop_command | `job_id`：Docker模式停止对应worker的后代；额外权限命令删除独立容器 | 模型审核，必要时人工 |
| current_time | `{}`：Docker模式读取沙盒时间；未配置执行器时读取控制侧时间 | 自动 |
| request_permissions | `reason, filesystem?, network?, scope?, ttl_seconds?, mcp_server?`：批准后实际创建权限环境，返回permission_id和路径映射 | 模型审核，必要时人工 |

Docker模式的文件/命令/时间工具可携带同会话 `permission_id` 使用已批准环境；省略则只使用默认工作区。

Git 状态、差异、提交、构建、测试、格式化、依赖安装、脚本、下载、移动/删除文件和多文件补丁复用 `exec_command`，每次审核具体命令，不根据“Git工具”名称自动授权。没有另造同义工具。小改动优先 `edit_file`；目前没有独立的通用 patch 解析器、交互终端或 stdin 会话。办公文件可经脚本处理，但各格式输出质量仍须分别验收。

## 本机启动

默认Docker后端的完整启动、镜像构建、控制目录外置和具体权限变更命令见 [SANDBOX.md](SANDBOX.md)。需要Go 1.25+（构建）、Docker引擎及镜像。`--allow-commands`仅启用命令能力，不跳过Server审批；`--backend trusted-host`显式选用旧宿主模式，不能称为沙盒。已有8764服务未重启。

令牌至少32字节，两个进程配置同一份；实际部署通过私密环境文件注入，不写命令行、模型上下文、前端或仓库。Server没有配置执行器时仅提供时间和旧可信本地MCP；执行器配置错误/断连会明确失败，不退回Server目录操作。

Docker模式下，工作区由执行器固定；Server的--home必须在它外面。本地MCP与原生编码工具均路由到沙盒，初始化/发现也受隔离；远端HTTP MCP尚未实现。基础容器随执行器常驻，普通工具跨任务共用；每次CLI call独立建立和关闭逻辑会话，长期job/权限编号应在同一个Agent/Runner会话内使用。

## 分机连接

执行器原生监听只允许回环地址。Server 支持 `https://executor.example.com`（部署可信 TLS 反向代理）或回环 HTTP 隧道；验证证书，禁用重定向及环境代理。

云端执行器：在云端工作区运行执行器，由 Server 通过 HTTPS 或受控隧道连接。

云 Server 访问用户本机执行器：用户在自己的电脑运行执行器并主动建立 SSH 反向隧道，例如：

```sh
# 在用户电脑运行；cloud-host 替换成已有 SSH 主机配置
ssh -N -o ExitOnForwardFailure=yes -R 127.0.0.1:18770:127.0.0.1:8770 cloud-host
# 云端 Server 配置 HARNESS_EXECUTOR_URL=http://127.0.0.1:18770
# 两端安全配置同一令牌及 HARNESS_EXECUTOR_ID，不通过命令参数传密钥。
```

这是已有端点协议加用户管理的隧道接入，不含自动联网穿透、设备注册或多租户路由；本轮实际验收为同机两个独立进程，不声称已在真实云端/用户网络实测。

## 执行边界

- 同一鉴权边界提供GET `/v1/info`、POST `/v1/call`、`/v1/session`、`/v1/mcp`。调用包含固定身份/实例、会话和参数，不接受模型传入workspace或approved。单执行器面向受信任Runtime/账户；不是公网多租户服务。
- 请求512KiB、响应1MiB、最多8个普通在途调用。旧执行器的内存重复请求拒绝逻辑保留；本轮未增加持久账本或恢复逻辑。令牌错误、浏览器Origin、未知字段、绑定变化和非法参数拒绝。
- 文件工具用os.Root限定路径；Docker模式包含隐藏文件，trusted-host保留旧隐藏/凭据路径过滤。写入/编辑最多256KiB，读文件最多8MiB、每页256KiB/2000行。扫描5000项，grep累计16MiB/100匹配，返回limited/skipped；不能把截断解释为全仓无匹配。
- 命令默认120秒/最多600秒，最多4个运行中/64个保留结果；完成结果最多保留10分钟，容量满时先淘汰已结束的旧结果。总输出256KiB、每页32KiB，超限停止。工具ok=true只表示拿到了执行状态，命令是否成功需检查exit_code。
- Docker使用真实目录挂载、无网络工作容器和受控出口，每条命令/每个MCP服务独立容器。正常退出、取消和超时均清理对应容器；清理无法确认会报告错误。CPU/内存/进程/临时目录限制及尚未支持的能力见SANDBOX。
- trusted-host的shell拥有执行器账户权限，文件工具过滤不约束shell；这一路径仅用于显式兼容/测试。不能套用Docker隔离结论。
- 持久化和恢复沿用Runtime。沙盒会话/活动授权是临时执行状态，不在此实现跨进程恢复；断连、执行器强杀、结果未知交Runtime或部署系统处理，不自动重新执行。旧恢复文档见 [RECOVERY.md](RECOVERY.md)，不能把旧宿主模式的恢复测试当成沙盒恢复验收。

## 复现验收

```sh
# 无模型、无真实密钥：两个实际进程和两个隔离目录
python3 scripts/executor_smoke.py  # 显式trusted-host的兼容模式
sh scripts/test-sandbox.sh         # 真正的Docker隔离验收

# 全量回归，需要允许本机临时回环端口
env -u GOROOT GOTOOLCHAIN=local GOPROXY=off \
  GO_BIN=/Users/rickon/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.13.darwin-arm64/bin/go \
  sh scripts/test.sh
```

实测通过：合成Python程序失败→拒绝修改后保持原状→批准精确修改→测试通过；Server目录无产物；rg搜索、审批、路径越界/符号链接/覆盖拒绝、命令取输出/停止、断线无回退。Go测试另覆盖写成功后丢响应、已存结果复用、目标变化阻断恢复、取消/超时/输出上限和子进程组清理。可控模型完成开发工具链；未调用真实模型，不以此证明真实模型在任意仓库自主开发的质量。上述旧兼容模式证据为 `.work/executor-full.log`、`.work/executor-final-targeted.log`；最新全量为 `.work/sandbox-full.log`，实际Docker边界及开发修复流程为 `.work/sandbox-real.log`。

阅读顺序：`internal/tool/definitions.go`定义 → `internal/harness/runner.go`审批编排 → `internal/harness/executor_client.go`发送 → `internal/sandbox/server.go`鉴权路由 → `internal/sandbox/manager.go`容器/权限 → `internal/sandbox/files.go`文件/rg 或 `internal/sandbox/commands.go`命令。启动入口为`internal/sandbox/serve.go`；MCP通信在`internal/mcp/client.go`，容器接入在`internal/sandbox/mcp_http.go`。完整依赖与调用链见 [代码导航](../internal/README.md)。
