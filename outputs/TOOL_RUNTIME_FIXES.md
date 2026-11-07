# 工具/runtime 优化交付 — 2026-11-04

本轮已修参数精度和重复JSON成员，区分宿主/插件错误来源，拦截效果未知的确认类工具重放，隔离禁用坏插件对工具发现的影响，并收紧安装复制一致性。保留Go标准库、既有公开方法、插件v1输入输出、CLI/Web入口和12/24/5m预算。没有加入上下文压缩、多Agent、插件商店或持久状态。

最终outputs/harness SHA-256：ad6a2395be71f0f9db30c272d00138a023799c9593efd82c0be885154dc18d9a。16:12核心提示最小改为遵循每个工具自身路径/权限契约，随后Go race/vet和真实模型错误恢复再次通过。另一上下文16:16开始改网页/新增files插件，尚未纳入本轮测试；因此单独交付outputs/harness-tool-runtime-source.zip，使用完成基准的已验证网页/插件代码加本轮核心修复，逐项对照本轮最终源码哈希，不混入并行新能力。不覆盖其待更新的标准harness-source.zip。

## 改动前基准

用户16:01确认第三题完成。改动前保存独立内容快照：`outputs/mvp-baselines/mvp-baseline-20261104-160223.zip`，56项，内附MVP_BASELINE.md和逐文件哈希，CRC与内容核验通过。SHA-256：`e82d1083a2ee0c1bf066cb3ac3eef36acd3c422c6b0c44f8aa038e27c0cc9ca7`。排除密钥、运行状态、缓存与旧归档；包只读且后续不修改。不是活动源码链接或旧Git导出。

## 实现与阅读入口

`internal/harness/json.go` 先用token检查每层重复成员，再UseNumber严格解码，拒绝无效UTF-8和超128层嵌套。精确数值通过有界math/big.Rat判断，避免验证前舍入。`manifest.go` 的Schema.Validate检查全部字段之后，才把通过的安全整数规范化；5.0/5e0进入Python时为5，不接受5.0000000000000001。整数枚举按数值相等匹配，空enum拒绝。数字表示最多128字符、指数限-308～308，避免巨大指数导致分配；不是任意精度数字产品。

`runner.go` 为宿主生成的反馈附source与effects_unknown，插件仍按原v1响应，不能自带宿主元数据。进程启动后发生宿主错误，明确可能已有副作用，保留原错误码。`agent.go` 只依据source=host的USER_DENIED建立拒绝状态；确认类工具效果未知后，同一Run内该工具含改参数调用均被RETRY_UNSAFE拒绝。仍为每个call_id反馈一次，允许模型只读核查。不是自动重试或回滚，不能跨工具识别相同业务意图。

`registry.go` 发现工具时先跳过禁用注册项，不被损坏的禁用清单阻断。启用坏插件仍明确报ID和disable建议，管理List仍校验全部条目并报错；没有把坏插件渲染成假健康卡片。Get读取配置统一规范整数，避免审批前后因为json.Number/float64不同而误报PLUGIN_CHANGED。安装比较复制前后合法清单，变化拒绝，按实际字节执行4MiB总限并及时关闭源文件。源代码在信任后被恶意同用户修改仍不是本协议能完全防护的范围。

业务路径、文件名和UTF-8字节数由插件继续验证。未扩展完整JSON Schema，也没有修改用户默认配置或安装副本。

## 实际测试

证据目录：`.work/optimization/tool-fix-20261104-1602/`。本轮必要回归：

- 完成基准的独立源码副本运行新测试，实际复现数字舍入、重复JSON成员、禁用坏插件阻断工具发现；三个旧测试组失败。原基准不变。日志before-fix-tests.log。
- 新源码Go `go test -race -count=1 -v ./...`全部通过，覆盖原CLI/Web/生命周期及新增9个核心边界测试、1个HTTP边界测试。日志all-go-tests.log；go vet通过。
- Python24项通过，4.350秒，保留路径/覆盖/失败清理/并发写入等既有回归。日志python-tests.log。
- 实际CLI重新验证安装默认禁用、配置失败保留、真实搜索读取、审批等待/拒绝不写/批准写、禁用恢复、第三方扩展和SIGINT父子进程回收。候选二进制哈希前后一致。cli-smoke.log与smoke-results.json。
- 原始CLI和HTTP分别验证舍入小数/重复成员拒绝，5.0/5e0规范后真实插件成功；数字配置经审批重查不误报变化，失败更新保留旧值。cli-boundary-results.json与Go回归。
- 脚本模型+真实独立夹具验证：六次错误参数均不执行，第七次修正执行；插件USER_DENIED不伪造审批；确认工具先真实留下标记再坏stdout，第二次改参数被阻止，只有一次审批和一次副作用；新Run状态不串用。只读工具错误仍允许调整。这些是控制流证据，不冒充真实模型能力证明。
- 官方指定DeepSeek开启reasoning的真实验收：3次模型请求、2次真实搜索。首调用limit=21返回source=plugin/INVALID_ARGUMENTS；下一轮改limit=2成功；最终准确说明错误和修正，未保存文件、未扩目录。live-errors.{jsonl,log}与live-summary.json。未记录内部reasoning。
- 最终ad6a版本再次完整Go race/vet通过（final-go-tests.log/final-vet.log）；真实模型同样3次请求、2次搜索，错误→修正成功、最终答复存在，final-live-errors.{jsonl,log}及final-live-summary.json记录确切最终哈希。

安装源在复制期间变化的拒绝和实际字节计数为代码修复；本轮没有做非确定性的并发源修改复现或OS级攻击验证。没有新增浏览器人工点击/截图证据；HTTP审批、ZIP、取消、配置与动态执行回归通过，原网页实机证据仍是WEB_EVIDENCE.md中历史版本。

## 运行与2分钟验收

本轮另保存独立二进制`./outputs/harness-tool-runtime`（同一ad6a版本），不受另一上下文随后重建标准outputs/harness影响。当前工作目录可优先用这个稳定入口；独立源码包解包后用包内`./outputs/harness`。已有默认插件不必setup。

```sh
cd /Users/rickon/learn/manus/3
./outputs/harness call workspace search '{"query":"第三题","limit":5e0}'
./outputs/harness call workspace search '{"query":"第三题","limit":5.0000000000000001}'
./outputs/harness call workspace search '{"query":"x","query":"第三题"}'
```

第一条应成功；后两条应非零拒绝，且不启动插件。要核验高风险夹具：`go test ./internal/harness -run 'TestUnknownEffects|TestPluginErrorCode|TestDisabledBroken|TestNumericConfiguration' -v`。完整必要回归仍可用 `sh scripts/test.sh`；它会重建交付二进制，不能改独立MVP基准。

现有8763服务未停止或重启，继续运行原网页二进制。新核心在重新启动网页进程后生效；也可保留8763，加载私密环境后启动 `./outputs/harness serve --addr 127.0.0.1:8764`，使用独立端口验证新版本。不要不看状态就重复启动占用同端口。未启动新的常驻服务。

## 限制

效果未知保护只针对诚实标记requires_confirmation的工具，同名Run内阻止，不能识别不同工具的同意图绕过；直接call和新Run由用户控制。明确业务错误并不代表任意第三方插件保证事务回滚；可信插件仍非OS沙箱。管理列表损坏诊断仍可能整体报错，CLI disable后健康工具恢复；没有本轮UI重设计。当前仍单任务完整历史，无上下文压缩和费用预算器。所有旧基准保持不变。
