#!/usr/bin/env python3
"""Standalone protocol-v1 plugin. Only Python's standard library is required."""

import json
import os
import stat
import sys

MAX_BYTES = 256 * 1024
MAX_FILES = 200
DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


class PluginError(Exception):
    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def fail(code, message):
    raise PluginError(code, message)


def validate_request(request):
    if not isinstance(request, dict):
        fail("INVALID_REQUEST", "Request must be a JSON object")
    if type(request.get("protocol_version")) is not int or request["protocol_version"] != 1:
        fail("UNSUPPORTED_PROTOCOL", "Only protocol_version 1 is supported")
    if not isinstance(request.get("call_id"), str) or not request["call_id"]:
        fail("INVALID_REQUEST", "call_id must be a nonempty string")
    if not isinstance(request.get("workspace"), str) or not os.path.isabs(request["workspace"]):
        fail("INVALID_REQUEST", "workspace must be an absolute directory path")
    if not isinstance(request.get("tool"), str):
        fail("INVALID_REQUEST", "tool must be a string")
    if not isinstance(request.get("arguments"), dict):
        fail("INVALID_ARGUMENTS", "arguments must be an object")
    config = request.get("config")
    if not isinstance(config, dict) or set(config) - {"root"}:
        fail("INVALID_CONFIG", "config must be an object containing only root")
    root = config.get("root", "examples/workspace")
    if not isinstance(root, str) or not root.strip() or "\x00" in root:
        fail("INVALID_CONFIG", "root must be a nonempty directory path")
    return os.path.abspath(os.path.join(request["workspace"], root))


def open_directory(name, parent_fd):
    # Inspect before open for a readable error; O_NOFOLLOW also closes the race.
    info = os.stat(name, dir_fd=parent_fd, follow_symlinks=False)
    if stat.S_ISLNK(info.st_mode):
        fail("UNSAFE_PATH", "Symbolic links are not allowed")
    return os.open(name, DIRECTORY_FLAGS, dir_fd=parent_fd)


def open_root(path):
    # Walk every component with directory descriptors, including root ancestors.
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


def path_parts(path):
    if not isinstance(path, str) or not path or "\x00" in path or "\\" in path:
        fail("PATH_NOT_ALLOWED", "path must be a relative .md or .txt file")
    parts = path.split("/")
    if any(not part or part.startswith(".") for part in parts):
        fail("PATH_NOT_ALLOWED", "Absolute, hidden and traversal paths are not allowed")
    if os.path.splitext(parts[-1])[1].lower() not in (".md", ".txt"):
        fail("PATH_NOT_ALLOWED", "Only .md and .txt files are supported")
    return parts


def read_file(parent_fd, name):
    info = os.stat(name, dir_fd=parent_fd, follow_symlinks=False)
    if stat.S_ISLNK(info.st_mode):
        fail("UNSAFE_PATH", "Symbolic links are not allowed")
    descriptor = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent_fd)
    with os.fdopen(descriptor, "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode):
            fail("PATH_NOT_ALLOWED", "Only regular files can be read")
        if info.st_size > MAX_BYTES:
            fail("FILE_TOO_LARGE", "File exceeds 256 KiB")
        data = source.read(MAX_BYTES + 1)
    if len(data) > MAX_BYTES:
        fail("FILE_TOO_LARGE", "File exceeds 256 KiB")
    try:
        return data.decode("utf-8"), len(data)
    except UnicodeDecodeError:
        fail("INVALID_UTF8", "File is not valid UTF-8")


def read(root_fd, arguments):
    if set(arguments) != {"path"}:
        fail("INVALID_ARGUMENTS", "read requires only path")
    parts = path_parts(arguments["path"])
    parent = os.dup(root_fd)
    try:
        for part in parts[:-1]:
            child = open_directory(part, parent)
            os.close(parent)
            parent = child
        content, size = read_file(parent, parts[-1])
        return {"path": "/".join(parts), "content": content, "bytes": size}
    finally:
        os.close(parent)


def search(root_fd, arguments):
    if "query" not in arguments or set(arguments) - {"query", "limit"}:
        fail("INVALID_ARGUMENTS", "search requires query and optional limit")
    query = arguments["query"]
    limit = arguments.get("limit", 5)
    if not isinstance(query, str) or not query.strip():
        fail("INVALID_ARGUMENTS", "query must be a nonempty string")
    if type(limit) is not int or not 1 <= limit <= 20:
        fail("INVALID_ARGUMENTS", "limit must be an integer between 1 and 20")
    needle = query.casefold()
    matches = []
    scanned = 0
    # fwalk's descriptors keep reads relative to the opened, non-symlink root.
    walker = os.fwalk(".", topdown=True, follow_symlinks=False, dir_fd=root_fd)
    try:
        for directory, dirs, files, directory_fd in walker:
            dirs[:] = sorted(name for name in dirs if not name.startswith(".")
                             and not stat.S_ISLNK(os.stat(name, dir_fd=directory_fd,
                                                         follow_symlinks=False).st_mode))
            for name in sorted(files):
                if name.startswith(".") or os.path.splitext(name)[1].lower() not in (".md", ".txt"):
                    continue
                info = os.stat(name, dir_fd=directory_fd, follow_symlinks=False)
                if not stat.S_ISREG(info.st_mode):
                    continue
                if scanned >= MAX_FILES:
                    return {"matches": matches, "scanned_files": scanned, "truncated": True}
                scanned += 1
                try:
                    content, _ = read_file(directory_fd, name)
                except (PluginError, OSError):
                    # Unreadable, oversized, non-UTF-8 and raced files are skipped.
                    continue
                relative = os.path.normpath(os.path.join(directory, name))
                for number, line in enumerate(content.splitlines(), 1):
                    position = line.casefold().find(needle)
                    if position < 0:
                        continue
                    start = max(0, position - 40)
                    matches.append({"path": relative, "line": number,
                                    "text": line[start:start + 240]})
                    if len(matches) >= limit:
                        return {"matches": matches, "scanned_files": scanned, "truncated": True}
        return {"matches": matches, "scanned_files": scanned, "truncated": False}
    finally:
        walker.close()


def execute(request):
    root = validate_request(request)
    tool = request["tool"]
    if tool not in ("search", "read"):
        fail("UNKNOWN_TOOL", "Unknown workspace tool")
    root_fd = open_root(root)
    try:
        return (search if tool == "search" else read)(root_fd, request["arguments"])
    finally:
        os.close(root_fd)


def reject_constant(value):
    raise ValueError("Non-finite JSON numbers are not supported")


def main():
    call_id = ""
    response = {"protocol_version": 1, "call_id": call_id}
    try:
        request = json.loads(sys.stdin.buffer.read().decode("utf-8"), parse_constant=reject_constant)
        if isinstance(request, dict) and isinstance(request.get("call_id"), str):
            response["call_id"] = request["call_id"]
        result = execute(request)
        response.update(ok=True, result=result)
    except PluginError as error:
        response.update(ok=False, error={"code": error.code, "message": str(error)})
    except (ValueError, UnicodeError) as error:
        response.update(ok=False, error={"code": "INVALID_REQUEST", "message": str(error)})
    except FileNotFoundError:
        response.update(ok=False, error={"code": "NOT_FOUND", "message": "Directory or file does not exist"})
    except OSError as error:
        response.update(ok=False, error={"code": "IO_ERROR", "message": str(error)})
    except Exception as error:
        print("workspace: " + type(error).__name__, file=sys.stderr)
        response.update(ok=False, error={"code": "INTERNAL_ERROR", "message": "Unexpected plugin failure"})
    sys.stdout.write(json.dumps(response, ensure_ascii=False, allow_nan=False) + "\n")


if __name__ == "__main__":
    main()
