# 本机资料发现

独立只读插件，仅使用 Python 3 标准库；无公共模块、网络或模型调用。清单声明 `filesystem:read`，不代替操作系统沙箱。`default_config={}`，必须由用户明确配置 `root`；相对 root 基于请求 `workspace`，不是安装目录，不会自动授权新用户目录。

## 工具参数

| 工具 | 参数 | 返回 |
| --- | --- | --- |
| `scope` | 无参数，传 `{}` | 已验证存在且无符号链接的绝对 root、路径约定与限制 |
| `list` | `path='.'`，`limit=30`（整数 1–50） | 直属 `entries`：相对 `path`、`type=file/directory` |
| `find` | 必填 `query`；`path='.'`，`kind=any/file/directory`，`limit=20`（整数 1–50） | 子树名称 `matches`：相对 `path`、`type` |
| `read` | 必填 `path` | 普通 UTF-8 文本 `content`、相对 `path`、`bytes` |

所有工具拒绝未知参数。find 不搜索正文，名称大小写不敏感；含 `*`、`?`、`[` 的 query 按名称 glob 匹配（例如 `*.md`），否则按名称子串匹配。

`path` 基于配置 root；绝对路径必须在 root 内，`.` 只表示 root，不放开父目录。禁止 `..`、反斜杠、空字节和 root 内任意隐藏分量。root 及其全部祖先、操作路径父目录和最终文件均拒绝符号链接，使用逐级 `dir_fd` + `O_NOFOLLOW` 打开；读取打开后重新检查普通文件类型，`O_NONBLOCK` 防止文件被换成 FIFO 时阻塞。

list/find 使用流式 `scandir`，非隐藏、非符号链接普通文件和目录才可返回；每次最多访问 **5000 条目**（隐藏和特殊条目也计数）、返回 **50 项**。find 最大深度 **8**，从本次起点目录的子项算第 1 层。按文件系统顺序、深度优先，不保证排序。`truncated` 与 `truncation_reasons` 明确表示返回量/访问量/深度上限或不可访问、变化目录造成的不完整；到达上限即保守标记截断，即使恰好没有更多内容，也不能据此推断未返回资料不存在。

read 支持 `.md/.txt/.go/.py/.js/.ts/.tsx/.jsx/.json/.yaml/.yml/.toml/.csv/.html/.css/.sh/.sql/.log/.rst`，大小不超过 **256 KiB**，超限拒绝而非返回部分正文。拒绝 `.env/.pem/.key/.p12/.pfx` 等凭据后缀和 `credentials.*`、`secrets.*` 等已知凭据文件名；拒绝特殊文件、非法 UTF-8 和含 NUL/C0 控制字节（除制表、回车、换行）或 DEL 的二进制内容。此名称规则不保证识别普通文档中藏有的秘密，也不阻止硬链接；目录变化不是一致性快照。仅授权可读、可交给宿主分析的资料；插件自身不上传，宿主是否发送模型以用户授权为准。

## 开发与运行

阅读入口是 `main.py` 的 `execute`：校验请求 → `open_root` → 工具函数 → 单个 v1 JSON 返回。一次调用读取 stdin 到 EOF；stdout 仅一个 JSON 对象，业务错误同样退出 0。拒绝各层重复 JSON 键、NaN/Infinity、未知请求字段和布尔型整数。

独立调用示例（将占位目录替换为明确授权、存在且无符号链接的目录；示例不表示已安装或配置）：

```sh
printf '%s\n' '{"protocol_version":1,"call_id":"demo","tool":"scope","arguments":{},"config":{"root":"/absolute/authorized/data"},"workspace":"/absolute/workspace"}' | python3 main.py
```

项目内测试：

```sh
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s tests -p test_files.py
```

测试仅创建 `.work/discovery/tmp` 下的临时资料树，并自动清理自己的树；覆盖实际发现与 UTF-8 读取、路径隔离、符号链接及替换竞态、特殊文件与大小限制、有界扫描和进程 stdout 协议。测试结果见项目 `.work/discovery/plugin-test.log`。本插件未在此开发子任务安装、配置注册表或进行真实模型验收；这些由父任务另行验证。适用于支持 `dir_fd`、`O_DIRECTORY`、`O_NOFOLLOW` 和 fd `scandir` 的 POSIX Python，未承诺 Windows。
