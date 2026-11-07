#!/usr/bin/env python3
"""Copy this directory alone to install a new tool. No host imports or API keys."""

import json
import os
import sys


class PluginError(Exception):
    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def fail(code, message):
    raise PluginError(code, message)


def execute(request):
    if not isinstance(request, dict):
        fail("INVALID_REQUEST", "Request must be a JSON object")
    if type(request.get("protocol_version")) is not int or request["protocol_version"] != 1:
        fail("UNSUPPORTED_PROTOCOL", "Only protocol_version 1 is supported")
    if not isinstance(request.get("call_id"), str) or not request["call_id"]:
        fail("INVALID_REQUEST", "call_id must be a nonempty string")
    if not isinstance(request.get("workspace"), str) or not os.path.isabs(request["workspace"]):
        fail("INVALID_REQUEST", "workspace must be an absolute directory path")
    if request.get("tool") != "echo":
        fail("UNKNOWN_TOOL", "Unknown echo tool")
    config = request.get("config")
    if not isinstance(config, dict) or set(config) - {"prefix"}:
        fail("INVALID_CONFIG", "config must be an object containing only prefix")
    prefix = config.get("prefix", "[echo]")
    if not isinstance(prefix, str):
        fail("INVALID_CONFIG", "prefix must be a string")
    arguments = request.get("arguments")
    if (not isinstance(arguments, dict) or set(arguments) != {"text"}
            or not isinstance(arguments["text"], str)):
        fail("INVALID_ARGUMENTS", "echo requires only text, a string")
    return {"text": prefix + arguments["text"]}


def reject_constant(value):
    raise ValueError("Non-finite JSON numbers are not supported")


def main():
    response = {"protocol_version": 1, "call_id": ""}
    try:
        # Read to EOF: the request may contain whitespace, newlines and long text.
        request = json.loads(sys.stdin.buffer.read().decode("utf-8"), parse_constant=reject_constant)
        if isinstance(request, dict) and isinstance(request.get("call_id"), str):
            response["call_id"] = request["call_id"]
        response.update(ok=True, result=execute(request))
    except PluginError as error:
        response.update(ok=False, error={"code": error.code, "message": str(error)})
    except (ValueError, UnicodeError) as error:
        response.update(ok=False, error={"code": "INVALID_REQUEST", "message": str(error)})
    except Exception as error:
        print("echo: " + type(error).__name__, file=sys.stderr)
        response.update(ok=False, error={"code": "INTERNAL_ERROR", "message": "Unexpected plugin failure"})
    # stdout is protocol-only, and business errors still exit zero.
    sys.stdout.write(json.dumps(response, ensure_ascii=False, allow_nan=False) + "\n")


if __name__ == "__main__":
    main()
