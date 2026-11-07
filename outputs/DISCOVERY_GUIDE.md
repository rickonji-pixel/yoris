# 通用 Harness：本机资料发现

宿主是通用 Agent，不是第三题资料助手。代码和交付在 `3/`；`--workspace` 仅为插件请求的相对路径基准，**不是所有插件的文件访问边界**。文件、网络、计算等插件按各自契约提供能力，宿主不按插件 ID 写死业务。本轮新增真实、独立 `files` 插件，不将文件查找写进 Go 核心。

## 当前设备直接使用

打开 **http://127.0.0.1:8763**。本题新版服务已启动，页面显示“本地 AI 助手”。若服务未运行：

```sh
cd /Users/rickon/learn/manus/3
sh scripts/web.sh
```

用户2026-11-04 16:12已明确授权 files 只读根为 `/Users/rickon/learn/manus`。它可以在这个范围发现目录、查找名称、读取任务所需资料交给OpenRouter分析；不需要用户先知道具体文件路径，也不必每个问题修改配置。网页显示每个插件各自的目录，不再把3显示成全部能力范围。

原 workspace 仍配置 `examples/workspace`，只是特定文档资料连接器；reports仍写 `3/outputs/reports`，经批准新建、不覆盖。没有修改这两个旧配置或用户报告。新增files不替代它们；示例数据不等于产品工作边界。

可直接提问：

> 请找到第二题的任务说明并读取原文，概括核心目标和三条验收要点。我不知道文件在哪里，请自行查找。不要保存或改动文件。

或者换成另一个主题，让模型决定如何查找。模型能够自主选择工具，但不保证每个任意描述都一次成功；没有语义索引或自动纠错保证。每次提问独立，不继承上次对话。

## 发现插件的四个工具

`scope()` 确认真实授权目录和限制；`list(path='.', limit=30)` 浏览一层目录；`find(query, path='.', kind='any', limit=20)` 按文件/目录名称子串或glob查找；`read(path)` 读取找到的普通UTF-8文本。模型从目录/文件名建立线索，再阅读全文分析，不预设“第二题一定在2/TASK_BRIEF.md”。所有业务与路径校验在 `plugins/files/main.py`，清单在 `plugins/files/plugin.json`。

find查名称而不是正文，不能把未命中名称当作正文不存在；结果有截断标记，不能把未返回当不存在。可在页面展开插件的直接工具表单调用，或CLI：

```sh
./outputs/harness call files scope '{}'
./outputs/harness call files list '{"limit":30}'
./outputs/harness call files find '{"query":"*.md","kind":"file","limit":10}'
# 根据返回路径读取，路径可以是授权根内的相对/绝对路径
./outputs/harness call files read '{"path":"question.md"}'
```

## 在其他设备安装，不隐式授权

独立包为 [plugins/files-plugin.zip](plugins/files-plugin.zip)，开发者目录 `plugins/files/`。ZIP自带清单、入口和说明，不依赖宿主业务或 workspace 插件的源码。清单 `default_config={}`；其他用户安装后默认禁用，没有预授整个电脑/本项目目录。

从网页上传→预览→核对来源并信任安装→填写愿意开放的资料目录→启用。或者：

```sh
./outputs/harness install ./plugins/files --trust
./outputs/harness config files root '"/absolute/your/authorized-data"'
./outputs/harness enable files
```

该配置只决定files插件能力，不改变宿主源码目录、报告目录或其他插件。已安装相同ID不允许覆盖。修改读取范围必须由用户显式操作，模型不能自行扩大授权。

## 2分钟验收

先看files的目录为已授权项目根，宿主工作基准仍在3。输入上面没有路径提示的任务，观察模型自主发现和读取，核对最终答复依据的实际来源。再通过直接工具find另一个目录中的Markdown名称，证明目标并非写死为题2；必要时换新任务避免复用上下文。

禁用files，其四个工具从新任务能力列表消失，直接调用也被拒绝；再启用恢复。现有workspace只覆盖样例，不能假装代替files访问整个项目。用 `read /etc/hosts` 或 `.secrets` 路径应拒绝；不要真的读取密钥。安装新插件前后宿主二进制不变的实际证据与真实模型轨迹见 [DISCOVERY_EVIDENCE.md](DISCOVERY_EVIDENCE.md)。

## 安全与实现限制

只读、5000条目/8层/最多50项硬限，读取不超过256KiB；隐藏分量、已知凭据名/后缀、符号链接和特殊文件拒绝。普通文本支持md/txt/go/py/js/ts/tsx/jsx/json/yaml/yml/toml/csv/html/css/sh/sql/log/rst；二进制、非法UTF-8和部分控制字符拒绝。并非全文语义检索，也不是硬盘索引；目录变化/截断时不保证完整快照。

名称过滤不是DLP，不保证识别普通文档中的秘密，不阻止硬链接。可信插件仍不是OS沙箱；恶意本机代码不受这些自愿路径规则隔离。资料会发送到官方OpenRouter指定模型，Key仅加载到宿主，未放入新插件、网页或包。仅macOS/POSIX实测，Windows未支持。

代码入口是 `execute → validate_request/open_root → scope/list/find/read`，使用流式scandir与dir_fd/O_NOFOLLOW，不引入依赖；Python适合沿用已验证路径保护及脚本插件协议，Go宿主保持不变。网页 `withRuntimeContext` 只传相对路径基准，不再假设每个插件都有同样的root规则。当前优化核心的参数精度/错误来源/效果未知保护一并保留。

完整离线回归 `sh scripts/test.sh`，包含原24项Python、新29项发现插件、Go race/vet、真实CLI集成。新增测试为 `tests/test_files.py`。基准 `outputs/mvp-baselines/mvp-baseline-20261104-160223.zip` 保持原SHA不变，后续作品不覆盖基准。
