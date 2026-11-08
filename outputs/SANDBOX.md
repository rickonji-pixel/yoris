# 沙盒运行与权限变更

2026-11-08：已实现并完成真实 Linux 容器验收，宿主为 macOS arm64 + Colima。沙盒只做隔离、权限强制、执行和停止；没有新增持久化、恢复或业务记账。Runtime（任务运行层）继续负责这些事情。

## 本机已部署（2026-11-08）

直接打开 **http://127.0.0.1:8764**。已安装 Docker CLI 29.9.1、Colima 0.10.3、专用 `harness-sandbox` 虚拟机和镜像 `localharness-sandbox:dev`，无需手动配置 Docker 环境。实际机器为 8 核/24GB；虚拟机 4 核/6GiB/30GiB，基础容器上限 4 核/4GiB。普通任务共用一个常驻容器，额外授权与 MCP 独立隔离。

macOS 用户后台服务 `com.localharness.manus3` 已运行并设置登录自动启动。启动脚本会拉起已停止的专用虚拟机，检查镜像，启动独立执行器，再完成 MCP 工具发现后提供网页。已经实测从虚拟机关闭状态启动成功，未执行整机重启测试。

```sh
sh scripts/service.sh status   # 查看后台服务
sh scripts/service.sh restart  # 重启（执行中的任务会被取消）
sh scripts/service.sh stop     # 停止 Agent 和容器；虚拟机仍保留
```

本机非秘密配置：`~/Library/Application Support/LocalHarness/manus-3/local.env`；Runtime 状态目录：同目录 `runtime`，原 `.harness-mcp` 链接至此；日志：同目录 `logs`。统一模型配置已由本轮Runtime改为本服务 `config/service.local.json`，主模型/审批/恢复都使用 TokenHub `ep-itcfepxk`，web.sh自动加载。旧环境文件仅为兼容；执行器子进程不继承模型凭据环境变量。工作区文件的可读范围仍按目录授权，不能把环境变量过滤理解为整个工作区没有凭据。

本机虚拟机当前共享项目目录与 `/private/tmp`。其它宿主路径除工具审批外，还须位于虚拟机可挂载范围；不在此范围时权限工具会失败，不会静默获得访问。网络适配依赖这台机器已有的 8118 本地代理：Docker 拉镜像及虚拟机 DNS 使用它，任务仍默认断网，只通过获批出口访问指定域名。启动脚本自动重启 DNS 适配服务，已验证冷启动后解析和受控网络可用。

最终验收：完整 Go 竞态/静态检查、53 项 Python 测试、前端与 CLI 回归通过；最终镜像的文件、权限、联网、MCP、共享容器/取消清理测试通过。在正式 8764 上使用真实主模型和审批模型完成 Python 读文件→失败测试→修复→通过测试，3 次审核均由模型允许，无人工代批。模型曾给出超限 `yield_ms`，宿主拒绝后模型改为合法参数完成；测试命令用 `EXIT_CODE` 显示子测试退出码 1/0，外层 shell 退出码均为 0，不能混称二者。另一次真实任务直接取得测试退出码 1/0，但曾因旧提示使用宿主路径报错；已明确容器路径并在正式任务复验。证据在 `.work/ready/model-full.log`、`final-sandbox.log`、`final-live.log`、`deployment.json`。真实 Chrome 已验证正式对话页连接与 MCP 管理页显示，无脚本错误，见 `online-ui.log`。

## 实际运行位置

| 工具 | 运行位置与审批 |
| --- | --- |
| list、find、grep、read_file、write_file、edit_file、mkdir、current_time | Docker 沙盒；沿用内置工具审批定义，edit_file 需模型审核 |
| exec_command | 默认共用常驻容器，附带额外权限时使用独立容器；始终需模型审核，allow 直接执行，deny 直接拒绝，ask 或审核失败才转人工 |
| poll_command、stop_command | 可信执行器控制面读取输出/停止对应命令；poll 自动通过，stop 需审核 |
| request_permissions | 可信控制面；先走同一审批流程，批准后真正创建权限环境，返回 permission_id |
| 本地 stdio MCP | 初始化、工具发现、实际调用全部在独立容器内；安装后动态加载，无需重新构建宿主 |
| 远端 HTTP MCP | 工具实际运行在远端服务器，本地沙盒不能隔离其内部实现；当前版本尚未接入这种传输 |

MCP 是工具服务协议；stdio 指通过标准输入/输出通信。管理端本身需要控制容器，不能放进一个无权管理容器的工作沙盒。插件不会拿到执行器令牌或 Docker 控制接口。没有配置执行器时，兼容模式的本地 MCP 仍是宿主可信代码执行，不能称为沙盒；配置 Docker 后失败不回退。

`internal/tool`仅是共享代码包，放定义/参数校验，不创建进程也不执行文件操作。运行时仍为Agent/Runner进程→HTTP→独立执行器进程→容器worker进程；文件实现位于`internal/sandbox/files.go`。目录划分和进程划分是两件事，详见[代码导航](../internal/README.md)。

## Agent启动时先在哪里发现MCP工具

执行器启动即创建基础容器。统一入口 `harness start` 启动同机执行器子进程，随后在Web开始监听前完成一次工具发现；探测MCP实例随探测结束关闭，避免跨任务共用有状态连接。每个任务再建立自己的MCP实例和连接，动态安装/启用的服务在后续发现时生效。读取注册表/入口配置由可信管理端完成；运行MCP程序在容器内完成。任务内顺序如下：

```text
Runner读取已启用服务配置
  → 连接执行器，在已常驻的基础沙盒上建立任务会话
  → 把每个服务的安装包放入其独立只读挂载
  → docker exec -i 容器 harness sandbox-mcp /plugins/launch.json 进程编号
  → 管理端通过标准输入/输出发送initialize握手和tools/list
  → 取回工具名称、说明、参数格式
  → 与内置工具合并，才请求主模型
```

MCP表示工具服务协议。`initialize`是握手，`tools/list`是列工具。后续工具调用仍沿同一连接发给容器内进程，没有把服务从宿主迁到容器的阶段。内置工具定义直接来自项目代码，所以本来就不需要运行MCP才能得到。

现有限制：如果第三方MCP连握手/列工具都必须先访问额外网络或目录，当前发现会失败，整个Agent尚不能进入请求主模型阶段。本版没有“先启动基础工具→申请权限→再补发现”的启动流程；不会因此临时在宿主执行或自动放宽权限。

## 默认权限

固定当前目录直接挂载到 `/workspace`，可读、写、删除和运行，修改立即体现在原目录。包含隐藏文件、`.git`、`.env`；因此目录内的秘密也可被任务读取。系统工具链只读，默认没有外网，不能读父目录/其他用户目录，不挂宿主设备、SSH 代理或 Docker socket。

Runtime 的安装包、检查点、密钥必须放在工作目录外，客户端会拒绝 `--home` 位于执行器工作目录内的配置。不要把包含控制密钥的开发目录直接当成普通任务目录。目录挂载前拒绝特殊文件、现有 socket 和多硬链接，最多检查 100000 项；符号链接不会额外获得宿主目录权限。宿主其他进程必须可信，不能一边使用同一目录一边恶意替换挂载对象。

普通文件工具和命令跨任务复用一个常驻基础容器及其 `/tmp`，各任务仍有独立审批、输出和调用句柄；任务结束不删除基础容器，执行器正常关闭时删除。额外授权、第三方MCP继续使用独立环境，均挂同一真实工作目录。共享工作区的修改立即对其他任务可见；共享基础容器内的同UID进程不互为安全边界，不能用于不互信客户混跑。

普通命令和文件工具由各自worker管理子进程。Linux subreaper（子进程收养机制）让脱离进程组、双重fork后的后代仍归该worker清理；取消先通过Unix控制通道通知worker，再核对完成标记，不删除公共容器。超时/正常退出也会清理后代，不支持命令返回后留下无限期后台服务。管理标记只在临时目录中短暂保存，清理后回收，不是任务持久化或记账。若worker被同UID恶意程序杀死，或清理超时，则返回停止未确认，不能冒充任务间强隔离。独立 `harness call` 结束仍关闭自己的会话，job_id/permission_id不能跨会话沿用。

## 申请怎样真正生效

模型调用内置工具，例如：

```json
{
  "reason": "测试需要读取相邻仓库的接口定义",
  "filesystem": [{"path": "/projects/shared-proto", "access": "read"}],
  "network": ["registry.npmjs.org:443"],
  "scope": "call",
  "ttl_seconds": 300
}
```

1. Runtime 冻结工具参数，将用户任务、原因、完整路径/读写方式、网络目标、作用域交给独立审批模型。模型可直接允许或彻底拒绝；不确定/审核故障才交人，没人回答不会自动通过。
2. 允许后，工具通过鉴权连接调用执行器。执行器检查真实路径和硬限制，执行 `docker create`、`docker start`，实际准备成功才返回编号、沙盒路径与到期时间。
3. 后续命令/文件工具显式携带 `permission_id`。命令本身依然经过审核，审批上下文带上该编号对应的真实授权范围；模型写 `approved=true` 没有作用。
4. `scope=call` 默认只能消费一次，命令持续到结束才释放；`scope=task` 可在同一会话内复用，到期或任务结束撤销。最长有效期600秒。到期会移除权限环境及仍使用它的执行容器；清理不能确认时报告错误，不声称已撤销。

具体是谁执行：主Agent只提出申请；独立审批模型只返回决定；Runner负责分流和冻结参数；持有Docker控制权的沙盒管理端真正执行容器命令。批准的范围通过鉴权连接传递，容器内的工具拿不到管理令牌，自己不能调用Docker扩权。

例如申请 `/projects/shared-proto` 只读，成功结果包含 `permission_id` 和 `sandbox_path=/extra/0`。随后主Agent可以调用：

```json
{"command":"cat /extra/0/types.proto","permission_id":"上一步返回的编号"}
```

管理端用当前会话加编号查找实际授权，检查是否过期/已消费，再启动具有该挂载的独立命令容器；编号本身不是可跨任务通用的通行证。没有编号仍然使用默认权限。文件本来的用户访问权限仍然有效，挂载不会把宿主文件的所有者或权限位改掉。

真正增加目录权限的命令核心如下（名称/路径由执行器验证后通过参数数组传入，不拼接任意 shell）：

```sh
docker create --name harness-task-随机编号 \
  --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges=true --user 当前UID:当前GID \
  --cpus 2 --memory 4g --memory-swap 4g --pids-limit 256 \
  --tmpfs /tmp:rw,exec,nosuid,nodev,size=536870912,mode=1777 \
  --mount type=bind,src=/projects/current,dst=/workspace,bind-recursive=disabled \
  --mount type=bind,src=/projects/shared-proto,dst=/extra/0,readonly,bind-recursive=disabled \
  已固定摘要的镜像
```

只读由 `readonly` 挂载强制执行，shell 也写不进去；读写授权则省略 `readonly`。**不执行宿主 `chmod`，不把原文件改成全员可写，也不关闭沙盒。** Docker 不能给已有容器任意热加目录，所以创建新的受限环境。执行使用 `docker exec`，撤销/结束使用 `docker rm -f`，出口卷随后 `docker volume rm`。

联网时，任务容器仍为 `--network none`。执行器另起可信出口代理，给当前授权环境挂载专用 Unix socket（本地通信文件）；容器里的回环代理把 HTTP/HTTPS 请求转过去。出口代理按精确 `域名:80/443` 校验，解析后拒绝私网/回环地址并固定本次连接 IP；未批准域名、跳转到未批准目标、绕过代理直连均被阻断。CONNECT 只约束网络连接目标，不检查加密 HTTP 正文，不等于批准该网站的任何业务操作。客户端必须支持 HTTP 代理；原始 TCP、UDP、SSH、任意端口和内网服务目前不支持。依赖下载涉及的新域名需另行申请。

本地 MCP 需要扩权时，加 `"mcp_server":"服务ID"` 并指定 `"scope":"task"`。批准后关闭该服务旧连接，下次使用在新授权环境中启动。外部绝对 `config.root` 若落在已批准目录内，会映射到 `/extra/N`。不会迁移旧进程内存，也不会恢复旧调用。

## 启动

需要 Go 1.25、Docker CLI 与可用的 Linux Docker 引擎。macOS 可使用 Docker Desktop 或 Colima。镜像含 Go、Python 3、Node/npm、Git、rg、curl；没有预装所有办公库或项目依赖。临时目录允许执行编译产物（exec），仍禁止设备和提权；Go缓存默认写/tmp，避免只读系统目录阻断编译。

```sh
cd /Users/rickon/learn/manus/3
sh scripts/build.sh
sh scripts/build-sandbox.sh

# 推荐统一启动：自动生成管理令牌、启动独立执行器和Web。
# 脚本加载统一模型配置；这些密钥不交给执行器子进程。
sh scripts/start.sh --workspace /绝对路径/待开发项目 \
  --home /绝对路径/项目外控制目录 --addr 127.0.0.1:8765 \
  --sandbox-cpus 4 --sandbox-memory 4g

# 以下为可选的两进程手动启动方式：
# 两个终端配置相同令牌；真实部署通过私密环境文件注入，不写进仓库。
export HARNESS_EXECUTOR_TOKEN='替换成至少32字节随机令牌'
export HARNESS_EXECUTOR_ID=coding-local
export HARNESS_EXECUTOR_URL=http://127.0.0.1:8770

# 终端1：TMPDIR必须在任务目录外，供可信插件暂存。
TMPDIR=/tmp ./outputs/harness executor \
  --workspace /绝对路径/待开发项目 --id coding-local --allow-commands

# 终端2：Runtime数据同样置于项目外；加载原有主模型、审核模型配置后启动。
./outputs/harness --home /绝对路径/项目外控制目录 \
  --workspace /绝对路径/待开发项目 serve --addr 127.0.0.1:8765
```

统一入口Mac默认使用 `/tmp` 暂存插件，避免Colima未共享 `/var/folders`；可用 `HARNESS_SANDBOX_TMPDIR` 指定虚拟机可见且在任务目录外的路径。`--sandbox-image`指定统一入口镜像；`start`不接管已有执行器，已配置HARNESS_EXECUTOR_URL时应使用`serve`。

默认后端是 `docker`；只有显式 `--backend trusted-host` 才使用旧宿主执行模式。`--image` 可以由管理员指定镜像，启动时固定为镜像摘要，模型不能选择镜像或特权选项。`GO_BIN`、`DOCKER_BIN` 可用于构建脚本；运行时通过 PATH 查找 Docker，支持标准 DOCKER_HOST/DOCKER_CONTEXT/DOCKER_CONFIG。

本机已安装 Homebrew Docker/Colima，并创建专用 `harness-sandbox` 虚拟机，未切换全局 Docker context。复用本次环境：

```sh
export PATH=/opt/homebrew/bin:$PATH
export DOCKER_HOST=unix:///Users/rickon/.colima/harness-sandbox/docker.sock
export DOCKER_CONFIG="/Users/rickon/Library/Application Support/LocalHarness/manus-3/docker"
# 已构建 localharness-sandbox:dev；镜像变动后重跑构建脚本。
```

本机网络阻断虚拟机 UDP DNS，专用虚拟机使用 `harness-test-dns.service`，通过现有宿主代理转发 HTTPS DNS；Docker 拉取镜像也使用该代理。启动脚本会在 Docker 就绪后自动重启 DNS 服务，冷启动已实测。更换网络或停用宿主代理后需调整此适配；任务不会获得宿主代理地址或凭据，默认断网边界保持。

## 验收与边界

本轮验收事实：Go race/vet、53项Python、前端渲染与CLI/独立执行器回归通过（.work/shared-full.log）；最终镜像5组真实容器集成与1组权限/出口规则测试通过（.work/shared-sandbox.log），含12个逻辑会话共用基础容器、A关闭/B继续、setsid超时与取消、双重fork正常退出清理、权限/网络/MCP原有边界。7项任务同时等待审批且决定/取消互不串任务、同一持久任务重复恢复拒绝、70条已结束命令不会被64条结果上限阻断，均有测试。统一应用真实进程验收通过（.work/shared-app-smoke.log）：Web监听前完成MCP发现、独立执行器、并发人工审批、取消A/完成B、任务后基础容器不变、应用退出无容器残留。真实Chrome多任务切换与审批/取消验收通过（.work/shared-ui.log），无前端异常。未调用付费模型，未做容量/满负载压测。交付二进制和镜像已重建，原8764未切换。

```sh
sh scripts/test.sh          # 全量已有功能回归；不调用模型
sh scripts/test-sandbox.sh  # 必须有真实 Docker 引擎和镜像，绝不以 mock 代替隔离
python3 scripts/shared_smoke.py # 统一入口、独立执行器、启动MCP发现、并发审批/取消及退出清理
# 可选真实Chrome验收，需已安装playwright：
# PLAYWRIGHT_MODULE=/绝对路径/node_modules/playwright node tests/concurrency_ui.test.cjs
```

真实容器测试已通过：Python测试失败→rg定位→审批修改→测试成功，Go编译运行及Node/Git可用；当前目录真实写入及隐藏文件；父目录/凭据环境/Docker接口隔离；拒绝和无人批准零授权；人工兜底后落地；额外目录只读/读写；单次消费、跨会话拒绝和到期；公网获批目标可达、未批准目标/绕代理失败；内核 cgroup 的 CPU/内存/进程上限；取消和超时停止脱离进程组的子进程；动态 MCP 的初始化/发现/调用隔离；MCP 长调用在授权到期时强制终止。最终4组真实容器测试及1组权限/出口规则测试通过（含内核边界/工具链），日志：`.work/sandbox-real.log`。全量Go竞态检查/静态检查、53项Python、前端与CLI回归通过，日志：`.work/sandbox-full.log`。

统一入口默认每容器4核等效CPU/4GiB内存，可用--sandbox-cpus/--sandbox-memory调整；独立executor入口保留2核/4GiB默认，可用--cpus/--memory调整。每容器256进程、512MiB临时目录。基础容器中的所有普通任务合用这份资源上限，不是每任务各得一份。执行器保留最多4条并行命令、64条命令结果、每会话8个独立子环境/8份授权；已移除8会话限制和Web单任务入口限制。Web保留全部活动任务，清理历史时仅淘汰旧的已结束任务；相同持久任务不能重复恢复并行执行。资源满时返回容量错误，未新增排队，交由Runtime决定后续。这些不是跨容器任务总额；总预算由Runtime/部署层控制。当前真实工作目录没有磁盘硬配额；未做内存耗尽或持续满负载压测。挂载目录内的数据删除/泄露仍可能发生，容器隔离不代替审批或备份。

未做裸机 Linux、其他 CPU 架构、Windows 验收；本机真实模型与 8764 部署验收见文首。执行器被强杀后的容器接管/清理由Runtime或部署系统处理，不新增恢复调度。当前 MCP 打包上限256个文件/4MiB，不含自动安装大型 node_modules/虚拟环境。

阅读入口：[目录导航](../internal/README.md)。`internal/sandbox/manager.go` 管环境/挂载/权限，`worker.go` 跑内置工具，`supervisor.go`/`reaper_linux.go` 管共享容器内进程清理，`proxy.go` 管出口，`mcp_http.go` 管本地MCP，`commands.go` 管命令输出/取消；`internal/approval/reviewer.go` 调审核模型，`internal/mcp/client.go` 管协议通信，`internal/tool` 放工具契约、定义和校验，`internal/harness/runner.go` 接编排。协议保持 `/v1/info`、`/v1/call`、`/v1/session`、`/v1/mcp`，均在同一鉴权边界内。
