"""Small standard MCP stdio server for the bundled Python business tools.
No model, credential, or host import is required. stdout is JSON-RPC only.
"""
import json
import math
import os
import sys
from pathlib import Path

VERSION = "2025-06-18"

def strict_loads(value):
    def pairs(items):
        result = {}
        for k, v in items:
            if k in result:
                raise ValueError("duplicate JSON field")
            result[k] = v
        return result
    def finite_float(s):
        v=float(s)
        if not math.isfinite(v): raise ValueError("invalid number")
        return v
    return json.loads(value, parse_float=finite_float, object_pairs_hook=pairs,
                      parse_constant=lambda value: (_ for _ in ()).throw(ValueError("invalid number")))

def annotations(effect):
    if effect == "read":
        return {"readOnlyHint": True}
    if effect in ("write", "destructive"):
        return {"readOnlyHint": False, "destructiveHint": effect == "destructive"}
    return {}

def serve(execute, error_type, directory):
    manifest = strict_loads((Path(directory) / "plugin.json").read_text())
    config = strict_loads(os.environ.get("HARNESS_PLUGIN_CONFIG", json.dumps(manifest.get("default_config", {}))))
    workspace = os.environ.get("HARNESS_WORKSPACE", os.getcwd())
    tools = {t["name"]: t for t in manifest.get("tools", [])}
    initialized = False
    negotiated = False
    def send(identifier, result=None, error=None):
        response = {"jsonrpc": "2.0", "id": identifier}
        response["error" if error is not None else "result"] = error if error is not None else result
        sys.stdout.write(json.dumps(response, ensure_ascii=False, allow_nan=False, separators=(",", ":")) + "\n")
        sys.stdout.flush()
    while True:
        raw = sys.stdin.buffer.readline(1024 * 1024 + 1)
        if not raw:
            return
        if len(raw) > 1024 * 1024:
            return
        try:
            request = strict_loads(raw.decode("utf-8"))
        except (ValueError, UnicodeError, RecursionError):
            send(None, error={"code": -32700, "message": "Parse error"})
            continue
        if not isinstance(request, dict) or request.get("jsonrpc") != "2.0" or not isinstance(request.get("method"), str):
            send(request.get("id") if isinstance(request, dict) else None, error={"code": -32600, "message": "Invalid Request"})
            continue
        identifier, method = request.get("id"), request["method"]
        params = request.get("params", {})
        if "id" not in request:
            if method == "notifications/initialized" and negotiated:
                initialized = True
            # Cancellation is best effort; host also terminates its owned process group.
            continue
        if type(identifier) not in (str, int) or not isinstance(params, dict):
            send(identifier, error={"code": -32600, "message": "Invalid Request"})
            continue
        if method == "initialize":
            if negotiated or not isinstance(params.get("protocolVersion"), str) or not isinstance(params.get("capabilities"), dict) or not isinstance(params.get("clientInfo"), dict):
                send(identifier, error={"code": -32602, "message": "Invalid initialize parameters"})
                continue
            negotiated = True
            send(identifier, {"protocolVersion": VERSION, "capabilities": {"tools": {}},
                              "serverInfo": {"name": manifest["id"], "version": manifest["version"]}})
        elif method == "ping":
            send(identifier, {})
        elif not initialized:
            send(identifier, error={"code": -32002, "message": "Not initialized"})
        elif method == "tools/list":
            if params.get("cursor"):
                send(identifier, error={"code": -32602, "message": "Unknown cursor"})
                continue
            send(identifier, {"tools": [{"name": t["name"], "description": t["description"],
                  "inputSchema": t["input_schema"], "annotations": annotations(t.get("effect", "unknown"))} for t in tools.values()]})
        elif method == "tools/call":
            name, args = params.get("name"), params.get("arguments", {})
            if not isinstance(name, str) or name not in tools or not isinstance(args, dict):
                send(identifier, error={"code": -32602, "message": "Invalid tool or arguments"})
                continue
            try:
                # Internal business adapter only: this object is never sent on the MCP wire.
                value = execute({"protocol_version": 1, "call_id": str(identifier), "tool": name,
                                 "arguments": args, "config": config, "workspace": workspace})
                send(identifier, {"content": [{"type": "text", "text": json.dumps(value, ensure_ascii=False)}],
                                  "structuredContent": value, "isError": False})
            except Exception as error:
                if isinstance(error, error_type):
                    code, message = error.code, str(error)
                elif isinstance(error, OSError):
                    code, message = "IO_ERROR", str(error)
                elif isinstance(error, (ValueError, UnicodeError)):
                    code, message = "INVALID_REQUEST", str(error)
                else:
                    code, message = "INTERNAL_ERROR", "Unexpected tool failure"
                value = {"error": {"code": code, "message": message}}
                send(identifier, {"content": [{"type": "text", "text": message}], "structuredContent": value, "isError": True})
        else:
            send(identifier, error={"code": -32601, "message": "Method not found"})
