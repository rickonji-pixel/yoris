#!/usr/bin/env python3
"""Standalone protocol-v1 writer. Confirmation is the host's responsibility."""

import json
import os
import stat
import sys

MAX_BYTES = 128 * 1024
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
    root = config.get("root", "outputs/reports")
    if not isinstance(root, str) or not root.strip() or "\x00" in root:
        fail("INVALID_CONFIG", "root must be a nonempty directory path")
    return os.path.abspath(os.path.join(request["workspace"], root))


def open_root(path):
    # Create missing directories, but never traverse a symlink, even an ancestor.
    descriptor = os.open(os.path.sep, DIRECTORY_FLAGS)
    try:
        for part in path.split(os.path.sep):
            if not part:
                continue
            try:
                info = os.stat(part, dir_fd=descriptor, follow_symlinks=False)
            except FileNotFoundError:
                try:
                    os.mkdir(part, mode=0o700, dir_fd=descriptor)
                except FileExistsError:
                    pass  # Another caller may have created it; inspect again.
                info = os.stat(part, dir_fd=descriptor, follow_symlinks=False)
            if stat.S_ISLNK(info.st_mode):
                fail("UNSAFE_PATH", "Symbolic links in the report directory are not allowed")
            child = os.open(part, DIRECTORY_FLAGS, dir_fd=descriptor)
            os.close(descriptor)
            descriptor = child
        return descriptor
    except Exception:
        os.close(descriptor)
        raise


def validate_arguments(arguments):
    if set(arguments) != {"filename", "content"}:
        fail("INVALID_ARGUMENTS", "save requires only filename and content")
    filename = arguments["filename"]
    content = arguments["content"]
    if (not isinstance(filename, str) or not filename or filename.startswith(".")
            or not filename.endswith(".md") or filename == ".md"
            or any(value in filename for value in ("/", "\\", "..", "\x00"))
            or any(ord(character) < 32 or ord(character) == 127 for character in filename)):
        fail("PATH_NOT_ALLOWED", "filename must be a simple nonhidden .md name without .. or separators")
    if not isinstance(content, str):
        fail("INVALID_ARGUMENTS", "content must be a string")
    try:
        data = content.encode("utf-8")
    except UnicodeEncodeError:
        fail("INVALID_ARGUMENTS", "content must be valid UTF-8 text")
    if len(data) > MAX_BYTES:
        fail("CONTENT_TOO_LARGE", "Report content exceeds 128 KiB")
    return filename, data


def save(root, root_fd, filename, data):
    try:
        existing = os.stat(filename, dir_fd=root_fd, follow_symlinks=False)
    except FileNotFoundError:
        existing = None
    if existing is not None:
        if stat.S_ISLNK(existing.st_mode):
            fail("UNSAFE_PATH", "Symbolic link targets are not allowed")
        fail("FILE_EXISTS", "Target already exists; reports never overwrite files")
    try:
        descriptor = os.open(filename, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                             0o600, dir_fd=root_fd)
    except FileExistsError:
        fail("FILE_EXISTS", "Target already exists; reports never overwrite files")
    identity = os.fstat(descriptor)
    try:
        remaining = memoryview(data)
        while remaining:
            written = os.write(descriptor, remaining)
            if written <= 0:
                raise OSError("Report write made no progress")
            remaining = remaining[written:]
        os.fsync(descriptor)
    except Exception:
        # Remove only the file created by this call, not a concurrent replacement.
        try:
            current = os.stat(filename, dir_fd=root_fd, follow_symlinks=False)
            if (current.st_dev, current.st_ino) == (identity.st_dev, identity.st_ino):
                os.unlink(filename, dir_fd=root_fd)
        except FileNotFoundError:
            pass
        raise
    finally:
        os.close(descriptor)
    return {"path": os.path.join(root, filename), "bytes": len(data)}


def execute(request):
    root = validate_request(request)
    if request["tool"] != "save":
        fail("UNKNOWN_TOOL", "Unknown reports tool")
    filename, data = validate_arguments(request["arguments"])
    root_fd = open_root(root)
    try:
        return save(root, root_fd, filename, data)
    finally:
        os.close(root_fd)


def reject_constant(value):
    raise ValueError("Non-finite JSON numbers are not supported")


def main():
    response = {"protocol_version": 1, "call_id": ""}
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
    except OSError as error:
        response.update(ok=False, error={"code": "IO_ERROR", "message": str(error)})
    except Exception as error:
        print("reports: " + type(error).__name__, file=sys.stderr)
        response.update(ok=False, error={"code": "INTERNAL_ERROR", "message": "Unexpected plugin failure"})
    sys.stdout.write(json.dumps(response, ensure_ascii=False, allow_nan=False) + "\n")


if __name__ == "__main__":
    main()
