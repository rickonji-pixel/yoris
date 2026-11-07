# 通用本机发现：实际证据

2026-11-04 16:12用户选择本机资料发现，授权根 `/Users/rickon/learn/manus`，允许读取任务所需资料交给指定OpenRouter模型。实现与写入始终在3，不修改其他题；发现/读取访问范围与源码位置分离。

## 真实模型网页主线

16:24在 http://127.0.0.1:8763 的真实页面输入：

> 请找到第二题的任务说明并读取原文，概括它的核心目标和三条验收要点。我不知道文件在哪里，请你自行查找。不要保存或改动任何文件。

没有给文件名/路径，没有脚本预设工具调用。官方 `deepseek/deepseek-v4.1-flash-1017` 开启reasoning，实际自主执行：

1. files.scope确认实际授权根。
2. files.list('.')发现根下目录与文件，17个访问条目、未截断。
3. files.list('2')发现第二题目录的资料，22个访问条目、未截断。
4. files.read('2/TASK_BRIEF.md')实际读取2207字节UTF-8原文。
5. files.read('EXAM_PLAN.md')核对题号对应与原文上下文。
6. 最终中文答复，明确来源 `/Users/rickon/learn/manus/2/TASK_BRIEF.md`，准确说明实时浏览器联机、共享同一局状态、加入→开始→游玩→结束/再来一局；三条验收是双端一致、完整一局再开一局、房间/断线错误反馈。

总计 **6次模型请求、5次成功工具结果**，页面状态“已结束”。没有reports.save调用，不新建报告或修改其他题文件。模型没有被要求调用find，而是在list已找到文件后直接读取，这是自主选择而非固定链路。另以真实CLI files.find('*.md', path='1', limit=5)验证非2目录名称查找，返回五个真实Markdown路径且truncated/limit明确，未读取第一题正文、未调用模型。

原始浏览器可访问树和最终答复保存在 `.work/discovery/browser-snapshot.txt` / `browser-answer.txt`，统计 `live-summary.json`。这些是浏览器真实交互证据，不是原始OpenRouter请求录包或API事件JSON：浏览器只读存储辅助读取失败后没有绕行或重放；证据采集首次把MCP渲染文本误当JSON失败，修正文本收集后统计通过。任务本身正常完成，这两个收集器问题不冒充产品失败或新增测试成功。内部reasoning未记录。

## 宿主不变时的新插件扩展

plugins/files为独立清单、入口与说明；无宿主公共模块或外部依赖。用实际宿主安装目录，先验证默认禁用/config={}，再按明确授权设置绝对项目root并启用。workspace/reports完整show结果与安装前相同，用户报告不改。

安装/配置/启用前后，运行候选宿主SHA均为 `3a0fc3a5859869297d73c5ad5a80ad48200ddb5363507f7c7f2823d44a86b003`；原发布宿主ad6a2395…也在安装期间保持不变。不是重编译后才能识别files。候选已经含普通网页及通用上下文调整，files通过现有Store/Runner/Agent协议增加四个工具，未修改harness核心代码。证据 `install-evidence.json`。

真实禁用files后，harness tools不含files__、直接scope非零拒绝；重新启用恢复同一授权。授权外 `/etc/hosts` 和隐藏 `.secrets` 路径实际拒绝，没有读取这些内容。独立可导入ZIP在 `outputs/plugins/files-plugin.zip`，CRC和空default_config核对通过，其他设备不会自动获项目根授权。

## 必要回归与版本

`sh scripts/test.sh`最终完整通过：Go全包race、vet；原Python24项；新files29项（最终1.427s）；真实CLI安装/配置/失败保留/读取/写入批准拒绝/不覆盖/动态扩展/SIGINT父子进程回收；node --check通过。日志 `.work/discovery/final-verification.log`，包含优化上下文新增参数精度/重复键/错误来源/效果未知保护等全部回归。

新files测试用两棵不相关的临时树，实际list→find→read，不依赖题号或项目目录。涵盖根/祖先/父/最终文件符号链接、替换竞态、FIFO/目录、256KiB、UTF-8/二进制、隐藏/凭据、5000条目/8深度截断、资源关闭、参数与stdout协议。Unix socket实例因本机network-bind策略未验，FIFO与目录已验；未扩大权限。

真实模型主线版本3a0fc3…；随后仅移除页面model_request中的轮次/模型ID调试消息，最终发布SHA-256为 `e848847e5cd792850e344cef12d002b9aabcc5d9e07d3d92b5959971e992ae95`，完整回归重跑通过。未伪称最终纯展示版另做一遍付费模型请求。最终网页健康/浏览器就绪另行核查。原MVP基准SHA `e82d1083a2ee0c1bf066cb3ac3eef36acd3c422c6b0c44f8aa038e27c0cc9ca7`不变。

## 明确限制

这是一次真实模型成功，不保证每种表达都一次找到资料。find查名称，list/read提供上下文，不是全文语义搜索或硬盘索引；截断不能解释成不存在。只读规则不是OS沙箱，名称过滤不等于内容DLP、不防硬链接；目录变化不保证快照一致性。macOS/POSIX实测，Windows未支持。用户最终网页人工复试和演示录屏仍未完成；其他旧Web审批/原生ZIP上传交互证据见WEB_EVIDENCE.md，当前原协议交互回归通过。
