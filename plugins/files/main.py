#!/usr/bin/env python3
"""Standalone protocol-v1, read-only file discovery; Python standard library only."""

import fnmatch
import json
import math
import os
import stat
import sys

MAX_BYTES = 256 * 1024
MAX_ENTRIES = 5000
MAX_DEPTH = 8
MAX_RESULTS = 50
MAX_REQUEST_BYTES = 512 * 1024
DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
TEXT_EXTENSIONS = frozenset((
    ".md", ".txt", ".go", ".py", ".js", ".ts", ".tsx", ".jsx", ".json",
    ".yaml", ".yml", ".toml", ".csv", ".html", ".css", ".sh", ".sql", ".log", ".rst",
))
CREDENTIAL_EXTENSIONS = frozenset((
    ".env", ".pem", ".key", ".p12", ".pfx", ".p8", ".ppk", ".jks", ".keystore",
))
CREDENTIAL_NAMES = frozenset(("credentials", "credential", "secrets", "secret", "id_rsa", "id_ed25519"))


class PluginError(Exception):
    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def fail(code, message):
    raise PluginError(code, message)


def validate_request(request):
    fields = {"protocol_version", "call_id", "workspace", "tool", "arguments", "config"}
    if not isinstance(request, dict) or set(request) != fields:
        fail("INVALID_REQUEST", "请求必须为包含 v1 全部字段且无额外字段的 JSON 对象")
    if type(request["protocol_version"]) is not int or request["protocol_version"] != 1:
        fail("UNSUPPORTED_PROTOCOL", "仅支持整数 protocol_version 1")
    if not isinstance(request["call_id"], str) or not request["call_id"]:
        fail("INVALID_REQUEST", "call_id 必须为非空字符串")
    if not isinstance(request["tool"], str) or not request["tool"]:
        fail("INVALID_REQUEST", "tool 必须为非空字符串")
    if not isinstance(request["arguments"], dict):
        fail("INVALID_ARGUMENTS", "arguments 必须为对象")
    workspace = request["workspace"]
    if (not isinstance(workspace, str) or not os.path.isabs(workspace)
            or "\x00" in workspace or "\\" in workspace or ".." in workspace.split("/")):
        fail("INVALID_REQUEST", "workspace 必须为不含 ..、反斜杠或空字节的绝对路径")
    config = request["config"]
    if not isinstance(config, dict) or set(config) != {"root"}:
        fail("INVALID_CONFIG", "必须明确配置 root；config 只允许 root，不自动授权目录")
    root = config["root"]
    if (not isinstance(root, str) or not root.strip() or "\x00" in root
            or "\\" in root or ".." in root.split("/")):
        fail("INVALID_CONFIG", "root 必须为明确的非空目录路径，不得含 ..、反斜杠或空字节")
    # Lexical resolution only: realpath would silently follow root/ancestor symlinks.
    resolved = os.path.abspath(os.path.join(workspace, root))
    return os.path.sep + resolved.lstrip(os.path.sep)


def open_directory(name, parent_fd):
    info = os.stat(name, dir_fd=parent_fd, follow_symlinks=False)
    if stat.S_ISLNK(info.st_mode):
        fail("UNSAFE_PATH", "拒绝符号链接目录或其祖先")
    if not stat.S_ISDIR(info.st_mode):
        fail("NOT_DIRECTORY", "指定路径不是目录")
    # A replacement between stat and open cannot make us follow a symlink.
    return os.open(name, DIRECTORY_FLAGS, dir_fd=parent_fd)


def open_root(path):
    descriptor = os.open(os.path.sep, DIRECTORY_FLAGS)
    try:
        for part in path.split(os.path.sep):
            if not part:
                continue
            child = open_directory(part, descriptor)
            os.close(descriptor)
            descriptor = child
        return descriptor
    except Exception:
        os.close(descriptor)
        raise


def path_parts(path, root):
    if not isinstance(path, str) or not path or "\x00" in path or "\\" in path:
        fail("PATH_NOT_ALLOWED", "path 必须为非空路径，不能含反斜杠或空字节")
    if path == ".":
        return []
    if ".." in path.split("/"):
        fail("PATH_NOT_ALLOWED", "路径不得包含 ..，不能访问授权 root 的父目录")
    if "." in path.split("/"):
        fail("PATH_NOT_ALLOWED", "'.' 仅可单独表示授权 root")
    if os.path.isabs(path):
        if os.path.commonpath((root, path)) != root:
            fail("OUTSIDE_ROOT", "未授权范围：绝对路径不在配置 root 内")
        relative = os.path.relpath(path, root)
        if relative == ".":
            return []
    else:
        relative = path
    parts = relative.split("/")
    if any(part.startswith(".") for part in parts):
        fail("HIDDEN_PATH", "拒绝授权 root 内任意隐藏路径分量")
    if any(not part for part in parts):
        fail("PATH_NOT_ALLOWED", "路径不能包含空分量")
    return parts


def open_subdirectory(root_fd, parts):
    descriptor = os.dup(root_fd)
    try:
        for part in parts:
            child = open_directory(part, descriptor)
            os.close(descriptor)
            descriptor = child
        return descriptor
    except Exception:
        os.close(descriptor)
        raise


def validate_arguments(arguments, allowed, required=()):
    if set(arguments) - set(allowed) or set(required) - set(arguments):
        fail("INVALID_ARGUMENTS", "工具参数缺少必填项或含未知项")


def validate_limit(arguments, default):
    limit = arguments.get("limit", default)
    if type(limit) is not int or not 1 <= limit <= MAX_RESULTS:
        fail("INVALID_ARGUMENTS", "limit 必须为 1–50 的整数，不能为布尔值")
    return limit


def scope(root, arguments):
    validate_arguments(arguments, ())
    return {
        "root": root,
        "path_base": "root",
        "path_convention": "'.' 仅表示授权 root；相对路径基于 root，绝对路径必须在 root 内",
        "restrictions": [
            "root 必须明确配置；不自动扩大授权范围",
            "拒绝 ..、反斜杠、root 内隐藏路径、根及祖先/父目录/文件符号链接",
            "只列普通文件和目录；读取只允许非凭据普通 UTF-8 文本，拒绝二进制和特殊文件",
            "截断或目录不可访问时结果不完整，不能据此断言资料不存在",
        ],
        "limits": {"read_bytes": MAX_BYTES, "visited_entries": MAX_ENTRIES,
                   "find_depth": MAX_DEPTH, "returned_items": MAX_RESULTS},
        "text_extensions": sorted(TEXT_EXTENSIONS),
        "order": "文件系统枚举顺序，不保证排序；find 深度优先且不后台扫描",
    }


def scan(directory_fd, prefix, limit, recursive=False, query="", kind="any"):
    """Stream scandir: no fwalk/listdir pre-materialization, at most depth+1 open dirs."""
    items = []
    visited = 0
    reasons = set()
    needle = query.casefold()
    glob = any(character in query for character in "*?[")

    def walk(parent_fd, relative, depth):
        nonlocal visited
        with os.scandir(parent_fd) as entries:
            while True:
                # Stop before fetching another entry, even hidden/special entries count.
                if visited >= MAX_ENTRIES:
                    reasons.add("entries")
                    return True
                try:
                    entry = next(entries)
                except StopIteration:
                    return False
                visited += 1
                name = entry.name
                if name.startswith("."):
                    continue
                try:
                    info = os.stat(name, dir_fd=parent_fd, follow_symlinks=False)
                except OSError:
                    reasons.add("unreadable_or_changed")
                    continue
                if stat.S_ISDIR(info.st_mode):
                    item_kind = "directory"
                elif stat.S_ISREG(info.st_mode):
                    item_kind = "file"
                else:
                    continue
                item_path = "/".join(relative + [name])
                matched = not recursive or (
                    (kind == "any" or kind == item_kind)
                    and (fnmatch.fnmatchcase(name.casefold(), needle) if glob else needle in name.casefold())
                )
                if matched:
                    items.append({"path": item_path, "type": item_kind})
                    if len(items) >= limit:
                        # Conservative: reaching a cap is incomplete, even if this was last.
                        reasons.add("limit")
                        return True
                if recursive and item_kind == "directory":
                    if depth + 1 >= MAX_DEPTH:
                        reasons.add("depth")
                        continue
                    try:
                        child = open_directory(name, parent_fd)
                    except (PluginError, OSError):
                        reasons.add("unreadable_or_changed")
                        continue
                    try:
                        if walk(child, relative + [name], depth + 1):
                            return True
                    except OSError:
                        reasons.add("unreadable_or_changed")
                    finally:
                        os.close(child)

    walk(directory_fd, prefix, 0)
    return {"path": "/".join(prefix) or ".", "matches" if recursive else "entries": items,
            "visited_entries": visited, "truncated": bool(reasons),
            "truncation_reasons": sorted(reasons)}


def list_directory(root_fd, root, arguments):
    validate_arguments(arguments, ("path", "limit"))
    parts = path_parts(arguments.get("path", "."), root)
    limit = validate_limit(arguments, 30)
    descriptor = open_subdirectory(root_fd, parts)
    try:
        return scan(descriptor, parts, limit)
    finally:
        os.close(descriptor)


def find(root_fd, root, arguments):
    validate_arguments(arguments, ("query", "path", "kind", "limit"), ("query",))
    query = arguments["query"]
    if (not isinstance(query, str) or not query.strip() or "\x00" in query
            or "/" in query or "\\" in query):
        fail("INVALID_ARGUMENTS", "query 必须为非空名称子串或 glob，不能为路径")
    kind = arguments.get("kind", "any")
    if not isinstance(kind, str) or kind not in ("any", "file", "directory"):
        fail("INVALID_ARGUMENTS", "kind 必须为 any、file 或 directory")
    parts = path_parts(arguments.get("path", "."), root)
    limit = validate_limit(arguments, 20)
    descriptor = open_subdirectory(root_fd, parts)
    try:
        return scan(descriptor, parts, limit, recursive=True, query=query, kind=kind)
    finally:
        os.close(descriptor)


def read_file(parent_fd, name):
    info = os.stat(name, dir_fd=parent_fd, follow_symlinks=False)
    if stat.S_ISLNK(info.st_mode):
        fail("UNSAFE_PATH", "拒绝读取符号链接文件")
    if not stat.S_ISREG(info.st_mode):
        fail("PATH_NOT_ALLOWED", "只能读取普通文件；拒绝 FIFO、设备及其他特殊文件")
    descriptor = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent_fd)
    with os.fdopen(descriptor, "rb") as source:
        # Recheck the opened inode; NONBLOCK also prevents a raced FIFO from blocking.
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode):
            fail("PATH_NOT_ALLOWED", "只能读取普通文件")
        if info.st_size > MAX_BYTES:
            fail("FILE_TOO_LARGE", "文件超过 256 KiB，未返回部分正文")
        data = source.read(MAX_BYTES + 1)
    if len(data) > MAX_BYTES:
        fail("FILE_TOO_LARGE", "文件超过 256 KiB，未返回部分正文")
    try:
        content = data.decode("utf-8")
    except UnicodeDecodeError:
        fail("INVALID_UTF8", "文件不是有效 UTF-8 文本")
    if any(byte < 32 and byte not in (9, 10, 13) or byte == 127 for byte in data):
        fail("BINARY_FILE", "文件含二进制控制字节，拒绝读取")
    return content, len(data)


def read(root_fd, root, arguments):
    validate_arguments(arguments, ("path",), ("path",))
    parts = path_parts(arguments["path"], root)
    if not parts:
        fail("PATH_NOT_ALLOWED", "read 需要普通文本文件，'.' 仅表示目录")
    name = parts[-1].casefold()
    extension = os.path.splitext(name)[1]
    stem = name.split(".", 1)[0]
    if extension in CREDENTIAL_EXTENSIONS or stem in CREDENTIAL_NAMES:
        fail("CREDENTIAL_FILE", "拒绝读取凭据、密钥或秘密配置文件")
    if extension not in TEXT_EXTENSIONS:
        fail("PATH_NOT_ALLOWED", "文件扩展名不在允许的文本类型中")
    descriptor = open_subdirectory(root_fd, parts[:-1])
    try:
        content, size = read_file(descriptor, parts[-1])
        return {"path": "/".join(parts), "content": content, "bytes": size}
    finally:
        os.close(descriptor)


def execute(request):
    root = validate_request(request)
    tool = request["tool"]
    if tool not in ("scope", "list", "find", "read"):
        fail("UNKNOWN_TOOL", "未知的本机资料发现工具")
    root_fd = open_root(root)  # scope also validates an existing, nonsymlink directory.
    try:
        arguments = request["arguments"]
        if tool == "scope":
            return scope(root, arguments)
        if tool == "list":
            return list_directory(root_fd, root, arguments)
        if tool == "find":
            return find(root_fd, root, arguments)
        return read(root_fd, root, arguments)
    finally:
        os.close(root_fd)


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("JSON 不允许重复键：" + key)
        result[key] = value
    return result


def reject_constant(value):
    raise ValueError("JSON 不允许 NaN 或 Infinity")


def finite_float(value):
    number = float(value)
    if not math.isfinite(number):
        raise ValueError("JSON 数字必须有限")
    return number


def main():
    response = {"protocol_version": 1, "call_id": ""}
    try:
        data = sys.stdin.buffer.read(MAX_REQUEST_BYTES + 1)
        if len(data) > MAX_REQUEST_BYTES:
            fail("INVALID_REQUEST", "请求超过 512 KiB")
        request = json.loads(data.decode("utf-8"), object_pairs_hook=unique_object,
                             parse_constant=reject_constant, parse_float=finite_float)
        if isinstance(request, dict) and isinstance(request.get("call_id"), str):
            response["call_id"] = request["call_id"]
        response.update(ok=True, result=execute(request))
    except PluginError as error:
        response.update(ok=False, error={"code": error.code, "message": str(error)})
    except (ValueError, UnicodeError, RecursionError):
        response.update(ok=False, error={"code": "INVALID_REQUEST", "message": "请求必须为严格的单个 UTF-8 JSON，不允许重复键或非有限数字"})
    except FileNotFoundError:
        response.update(ok=False, error={"code": "NOT_FOUND", "message": "授权目录或指定路径不存在"})
    except NotADirectoryError:
        response.update(ok=False, error={"code": "NOT_DIRECTORY", "message": "指定路径不是目录"})
    except OSError as error:
        response.update(ok=False, error={"code": "IO_ERROR", "message": "文件操作失败：" + str(error)})
    except Exception:
        response.update(ok=False, error={"code": "INTERNAL_ERROR", "message": "插件发生未预期错误"})
    sys.stdout.write(json.dumps(response, ensure_ascii=False, allow_nan=False) + "\n")


if __name__ == "__main__":
    main()
