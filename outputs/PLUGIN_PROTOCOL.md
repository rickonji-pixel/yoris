# 本地 Harness 插件协议 v1

插件是一个可复制的目录，至少包含 `plugin.json` 和入口脚本。宿主读取清单、安装整个目录，并通过 stdin/stdout JSON 调用入口。业务能力由插件提供，宿主不内置 workspace、reports 或 echo 的实现，也不按插件名分支。

## 最短开发路径

复制本题 `examples/echo-plugin/` 到一个新目录，修改清单的 id、工具说明和 Python 业务逻辑，再安装。无需改宿主源码、无需重编译。三个已有插件目录都独立，仅依赖 Python 标准库，不依赖安装目录外的公共代码。

```sh
cd /Users/rickon/learn/manus/3
./outputs/harness install ./examples/echo-plugin --trust
./outputs/harness config echo prefix '"[自定义] "'
./outputs/harness enable echo
./outputs/harness call echo echo '{"text":"插件协议已运行"}'
```

如果 echo 已安装，重复安装会失败；可以通过 `--home .work/my-developer-state` 使用新的注册表验证，不必删除其他状态。

## 清单

`plugin.json` 是严格 JSON，未知字段/不支持的 schema 关键词会失败，协议版本目前只接受 1：

```json
{
  "protocol_version": 1,
  "id": "echo",
  "name": "Configurable Echo",
  "version": "0.1.0",
  "description": "Return input text with a configured prefix.",
  "entry": ["python3", "main.py"],
  "permissions": [],
  "config_schema": {
    "type": "object",
    "properties": {"prefix": {"type": "string"}},
    "required": ["prefix"],
    "additionalProperties": false
  },
  "default_config": {"prefix": "[echo] "},
  "tools": [{
    "name": "echo",
    "description": "Echo text with a prefix.",
    "requires_confirmation": false,
    "input_schema": {
      "type": "object",
      "properties": {"text": {"type": "string"}},
      "required": ["text"],
      "additionalProperties": false
    }
  }]
}
```

id 和工具名：以小写字母开头，只含小写字母、数字、下划线，不含双下划线；宿主合成模型函数名 `<id>__<tool>`，总长最多 64 字符。一个注册表中的 id 不可重复，插件内工具名不可重复。name/version/description 必须非空。

entry 当前仅支持两个 argv：`[解释器名, 相对入口脚本]`，如 `python3 main.py`。不通过 shell 拼接运行。脚本必须是插件目录内的普通文件，不得越界。解释器从宿主 PATH 查找；缺失时工具返回 PROCESS_START。安装拒绝符号链接与特殊文件，限制最多 256 个文件、总计 4 MiB。

permissions 是告知用户的声明，不是 OS 权限执行器。安装需要人工确认可信代码或显式 `--trust`。工具的 requires_confirmation=true 会触发宿主审批；默认 false，开发者应诚实标记所有有副作用的工具。`--approve-writes` 是调用者对本次运行中已启用确认类工具的明确预授权，不是覆盖文件或提权授权；只对检查过的插件使用。

## 支持的 schema 子集

顶层只能为object，必须有properties和additionalProperties=false；required可省略。属性只支持string、integer、number、boolean，可带description和非空同类型enum。integer按原始精确数字判断，接受数学整数5、5.0、5e0并在传给插件前规范为整数5；不接受5.0000000000000001、超安全整数、字符串数字或bool。number保留原始数字且要求有限；数值表示最多128字符、十进制指数范围-308～308，拒绝超大指数避免资源消耗。已有程序内float64参数仍支持。

不支持嵌套对象/数组、`$ref`、minimum、maxLength、default 或通用 JSON Schema。这些需要在插件业务中检查，不能把未知关键词放进清单让宿主忽略。宿主检查必填、类型、enum 和未知字段；插件再次检查业务语义，例如路径、字节数和搜索数量。

default_config 只能包含 schema 已知字段。安装允许必填配置尚未填写，插件默认禁用；禁用状态可逐项配置，启用时要求必填配置完整。已启用插件的配置更新要求完整有效。注册表整体含换行最多 1 MiB，候选状态写入前检查；无效或超限配置更新不替换旧文件，原值保持。

宿主严格JSON要求有效UTF-8，拒绝各层重复成员、多个JSON值和超过128层嵌套；包括清单、模型工具参数、插件返回和HTTP输入。单个CLI配置值可为标量，工具arguments必须是object。校验成功后统一规范整数，审批与实际执行使用同一取值，不在解析前舍入。

## 调用与返回

每次调用启动一个新进程，cwd 为安装副本目录。宿主向 stdin 写一个 JSON 对象后关闭，插件读取到 EOF。相对 root 必须基于请求中的 workspace，不能基于安装目录。

```json
{
  "protocol_version": 1,
  "call_id": "example-1",
  "tool": "echo",
  "arguments": {"text": "hello"},
  "config": {"prefix": "[custom] "},
  "workspace": "/absolute/path/to/3"
}
```

stdout 恰好一个 JSON 对象，末尾允许空白或换行。成功和业务失败都退出 0：

```json
{"protocol_version":1,"call_id":"example-1","ok":true,"result":{"text":"[custom] hello"}}
```

```json
{"protocol_version":1,"call_id":"example-1","ok":false,"error":{"code":"INVALID_ARGUMENTS","message":"text must be a string"}}
```

成功必须有 result，不能有 error；result 可为任意 JSON，包括 null。失败必须有非空 error.code/error.message，不能有 result。call_id 必须原样回传，protocol_version 必须为 1，ok 必须存在且为布尔值。不允许将业务日志写入 stdout；诊断写 stderr。

非零退出视为 PROCESS_EXIT，即使 stdout 看似有效也不视为业务成功。无结果、非法 JSON、多对象、日志混入、版本/call_id 不匹配和缺失字段，均为 PROTOCOL_ERROR。宿主将标准成功或错误对象反馈给模型；插件无需知道模型协议或调用 LLM。

插件仍只返回上述v1字段。宿主交给模型/事件的响应另附source=host或plugin；source与effects_unknown只能由宿主生成，插件不可伪造。插件的业务USER_DENIED代码不会当成宿主用户拒绝；真正审批拒绝仍阻止同工具在当前Run重试。

## 生命周期与运行边界

每次调用是无状态进程，只保存明确约定的业务产物。配置随每次请求传入，修改后下一次生效。插件默认 10 秒限时，stdout 上限 1 MiB、stderr 16 KiB，宿主请求上限 512 KiB。超时、取消或输出超限会停止本次进程组并回收，返回 TOOL_TIMEOUT、CANCELLED 或 OUTPUT_LIMIT。不要 fork/daemonize 逃离进程组；恶意进程脱离组不在这个可信协议保证内。

进程已启动后发生宿主退出/超时/协议错误，effects_unknown=true：错误不证明没有副作用。确认类工具出现该状态后，当前Run阻止该工具再次执行（包含改参数），返回RETRY_UNSAFE，允许只读核对并要求用户确认后另开任务；不自动重放或回滚。状态只在本次Run内，直接call仍由用户控制是否重发；未声明确认的第三方副作用不能被完整识别，仍依赖可信插件诚实声明。明确业务失败继续回传供模型修正，不一律中止。

子进程不继承宿主完整环境，只接收 PATH、LANG、LC_ALL、TMPDIR 以及 Python 编码/禁字节码选项。OPENROUTER_API_KEY 不传入环境、请求或配置。插件不能依赖 HOME 或宿主其他环境变量；必要业务配置写入 config，但不在 config 存密钥。

审批事件补 plugin_id/version、绝对 workspace 和本次配置上下文。仅通用公开目录字段 root 展示原值，其他第三方配置值默认 [REDACTED]；完整参数按工具合同展示。宿主不替未知插件计算目标业务路径。实际请求在审批前序列化冻结；执行和比较仍使用完整配置，不用脱敏值替换业务参数。

启用状态既决定模型可见工具，也在执行前及审批后紧邻启动处重查。已禁用返回 PLUGIN_DISABLED，清单/配置与快照不同返回 PLUGIN_CHANGED，需重新发起而不悄悄改用新值。等待审批不算子进程已开始，不持锁等待输入；不承诺消除最后检查后的极短窗口，不中止已经启动的进程。Agent 工具列表是启动快照，新装/启用工具在下一次 run 出现。

工具发现跳过注册表中的禁用项，不加载其损坏清单，健康工具仍可运行；启用中的损坏项明确报插件ID和disable隔离建议，不静默消失。管理list/网页插件列表暂仍完整校验，损坏时明确报错，不显示假健康状态。安装将初始与复制后清单比较，变化拒绝并清理；按实际复制字节实施4MiB总限额，但不是OS沙箱、代码签名或对恶意同用户文件修改的完整防护。

## 两个主要插件的业务合同

workspace.root 默认 `examples/workspace`。search(query,limit=5) 返回 matches，包含 path/line/text，以及 scanned_files/truncated；limit 范围 1～20。read(path) 返回 path/content/bytes。支持 UTF-8 `.md`/`.txt`，单文件最多 256 KiB、最多扫描 200 个文件。拒绝越界、隐藏路径、符号链接、非普通文件。truncated 表示限额导致提前停止，不保证一定还有更多匹配。

reports.root 默认 `outputs/reports`。save(filename,content) 返回绝对 path 与 UTF-8 bytes。filename 必须为非隐藏、无目录分隔符或 `..` 的简单 `.md` 文件名。最多 128 KiB，排他创建不覆盖，拒绝符号链接（包括输出目录的祖先）。可捕获的写入/fsync 失败会清理本次未完成文件；硬杀或断电不能保证自动清理。

echo.prefix 可配置，echo(text) 返回 prefix+text；它是协议模板，不计入两个主要实用插件。

## 安全声明

**本协议不是安全沙箱。** 信任提示、环境白名单、路径检查和审批降低误用风险，不能限制恶意插件以当前用户权限自行读文件或联网。权限声明不是 OS 授权。工具内容会经宿主发送到官方 OpenRouter，AI 运行不完全离线。只安装检查过的本地插件，只向模型提供可发送的资料。

当前平台验证为 macOS arm64；宿主使用 POSIX flock/进程组，插件使用 dir_fd/O_NOFOLLOW，未承诺 Windows。没有远程商店、升级/卸载、后台服务或持久插件会话。
