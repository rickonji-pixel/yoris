# 第三题网页增量：实际证据

记录时间：2026-11-04 15:55。所有产品源码、运行状态与证据位于第三题。以下浏览器动作由 Agent 在本题 localhost 页面实际执行，不等于用户最终人工验收；没有录屏或争用其他题页面。

当前通用发现与优化核心集成版见 [DISCOVERY_EVIDENCE.md](DISCOVERY_EVIDENCE.md)。下文是15:55历史交互证据，cd9a…不是当前发布哈希；默认新增files已按16:12用户授权启用，旧workspace/reports不改。

## 15:55历史交付与运行状态

当时 `outputs/harness` SHA-256：

```text
cd9a47e03adacb4b1d532dea68ac14a6affdf9e7a751e91b5f8846a1aa7ceada
```

最终 `sh scripts/test.sh` 完整通过：Go race 测试（CLI / harness / webapp）、vet、24 项 Python 测试、真实 CLI 安装/配置/启停/读写/第三方扩展及 SIGINT 父子进程回收。JavaScript `node --check` 和 `sh -n scripts/web.sh` 通过。完整日志 `.work/web/final-verification.log`；网页新增回归包括审批状态、同源防护、ZIP 路径/符号链接/重复/解压上限、执行位保留及事件历史上限。

最终启动 `sh scripts/web.sh --addr 127.0.0.1:8763`，http://127.0.0.1:8763 真实就绪。该脚本自动安全加载本机已授权配置，页面模型 ready=true、模型ID正确。首页、JS、CSS、SVG、可下载插件ZIP与 `/manus-routes.json` 均200。默认注册表未修改：workspace/root=examples/workspace、reports/root=outputs/reports，均启用，echo尚未安装；导入测试使用独立 `.work/web/demo-state`，不是偷偷向用户默认状态安装。证据 `.work/web/final-health.json`。

## 真实网页 Agent 主线

先构建网页验收版本，启动独立注册表；reports.root 为 `.work/web/reports`，workspace仍为无敏感样例目录。通过页面输入自然语言要求查找第三题、阅读原文、整理待办并保存新 Markdown。由指定真实模型自主选择工具，不用固定业务脚本。

任务ID `d83b396c26e97a8bf5bcd259584cd60b`，实际 4 次模型请求、5 次成功工具调用：两次 search（第三题 / 第3题）、读取 project-plan.md 和 todo.txt、reports.save。第三轮请求保存；批准前保存文件不存在，页面显示完整正文与脱敏配置；在页面点击批准后真实生成2673字节报告，第四次模型请求基于成功工具结果收尾。最终答复明确结论仅限配置样例目录，没有把它当成整个项目。

原始 `.work/web/browser-mainline-before.json` 与 `browser-mainline.json`、统计 `browser-mainline-summary.json`。真实产物原路径 `.work/web/reports/web-e2e-20261104-1527.md`；相同字节的交付副本为 [reports/web-e2e-20261104-1527.md](reports/web-e2e-20261104-1527.md)，复制后核验 SHA-256 相同。工具耗时包含审批等待，不等于插件进程执行超过10秒。

## 真正通过网页扩展宿主

使用浏览器专用原生文件上传接口选择本题 [plugins/echo-plugin.zip](plugins/echo-plugin.zip)，页面“上传并预览”提交真实 FormData；校验后的清单/权限实际展示。预览时注册表仍无echo。勾选对本题示例代码的信任，再从页面安装，默认禁用；点击启用，prefix字段从新清单自动生成，改为 `[网页扩展]` 并保存。重新展开确认配置真实持久化，然后从动态表单直接调用新工具，返回：

```json
{"text":"[网页扩展]无需重编译的新插件"}
```

任务ID `b98b145e3ee7de29e53a7bf1c5ead23b`，一条真实成功工具响应，零模型请求。导入前后运行的宿主和当时发布二进制 SHA-256 完全相同：

```text
157ff05ac6f93c489293bbb15da327b388d126e3ce37f46cb0d76b87af6cbd68
```

导入过程中未修改宿主源码、重编译或重启服务。证据 `.work/web/extension-before.json`、`browser-extension.json`、`browser-extension-summary.json`。这个哈希是导入验收版本，不是后续最终版本哈希。

## 页面拒绝、重载与取消

**重载后拒绝**：从 reports 直接表单发起新文件保存，待批准时重载网页；任务ID `61cf06c95557388732f4d2500e3d75a7` 和审批ID `dbf7a203ed20b9f776d890538bcd51b4` 均保持，参数和root恢复。点击“拒绝执行”，终止为 USER_DENIED；事件中该拒绝只出现一条工具终态，目标 `web-denied-20261104-1540.md` 未创建。原始 `.work/web/browser-denied.json` 与统计。没有将API测试批准当作用户本人批准。

**页面取消**：新任务 `d3afff671e5bf5675dec6e96b8af5eed` 待审批时点击“取消任务”，最终status=cancelled、结构化错误CANCELLED，目标 `web-cancelled-20261104-1542.md` 未创建。证据 `.work/web/browser-cancelled.json`。服务重启后旧任务404，页面明确“记录不可用/无法恢复”，没有根据旧状态宣称完成；“新任务”可清空本页记录。

## 最终版本的额外修订及复核

上述主线/导入/拒绝/取消在157ff...网页版本实测。之后仅追加/修复：直接工具正常结束不应误写成“服务端未提供最终答复”；ZIP普通文件保留所有者执行位；新增限额回归。没有改Agent或业务插件核心。最终cd9a...版本经过完整离线回归和浏览器只读工具实测。

最终页面任务 `4e0a350a8ecb62d2dd7cad9c5383cd4b`：通过动态表单调用workspace.search第三题，真实返回5个匹配、scanned_files=2、truncated=true，零模型请求。页面明确“这是直接工具任务，未调用模型；实际执行结果见上方完整工具响应”，不再误报缺少答复。证据 `.work/web/browser-final-smoke.json` / `browser-final-smoke-summary.json`；服务可继续供用户试用。

可执行位回归先尝试单项entry并被核心真实拒绝，随后按现有双项 `[解释器名,相对脚本]` 合同测试：ZIP执行位保留为0700、真实安装启用后解释器脚本调用成功。没有宣称支持单个原生二进制入口。额外事件上限测试：第1001条触发取消、不无限append；超8MiB单事件拒绝。

## 安全测试边界与未验证项

实际Go测试验证：错误Host/跨站Origin/缺令牌拒绝，GET不能改状态，非JSON修改请求拒绝，bootstrap/插件/页面不泄露测试用Key；审批错误ID/重复ID拒绝、并行网页任务拒绝、等待中改配置返回PLUGIN_CHANGED且不写；ZIP校验不运行预览、不自动启用、不覆盖同ID，并拒绝越界/符号链接/重复路径/膨胀超限。模型循环单测用内存HTTP响应；真实OpenRouter主线单独如上，不混淆。

只验证macOS arm64与本机浏览器；不宣称已验证公网、多用户、其他浏览器、Linux/Windows或长期无人值守。无OS沙箱、跨任务聊天/持久历史、语义检索、插件商店/升级卸载；当前entry仍是解释器脚本。没有对同UID恶意进程或极短审批后竞态提供绝对保证。runtime优化分析来自另一上下文，建议不等于本轮已经实现。用户网页最终人工验收仍待进行。
