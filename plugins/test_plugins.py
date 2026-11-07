"""Run: PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s plugins -p 'test_plugins.py' -v

These tests exercise the Python plugins, not the Go host or a real LLM Agent.
All temporary writes stay under question 3/.work and are removed after each test.
"""

from concurrent.futures import ThreadPoolExecutor
import importlib.util
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import unittest
from unittest import mock

BASE = Path(__file__).resolve().parents[1]
PLUGIN_DIRS = {
    "workspace": BASE / "plugins/workspace",
    "reports": BASE / "plugins/reports",
    "echo": BASE / "examples/echo-plugin",
}
# This is a test-runner whitelist, not evidence of the host's environment policy.
CHILD_ENV = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"),
             "LANG": "C.UTF-8", "PYTHONDONTWRITEBYTECODE": "1"}


class PluginTests(unittest.TestCase):
    def setUp(self):
        work = BASE / ".work"
        work.mkdir(exist_ok=True)
        self.temporary = tempfile.TemporaryDirectory(prefix="plugin-tests-", dir=work)
        self.addCleanup(self.temporary.cleanup)
        self.workspace = Path(self.temporary.name)
        self.documents = self.workspace / "examples/workspace"
        self.documents.mkdir(parents=True)
        self.reports = self.workspace / "outputs/reports"

    def request(self, tool, arguments, config=None, **overrides):
        request = {"protocol_version": 1, "call_id": "test-call-中文", "tool": tool,
                   "arguments": arguments, "config": {} if config is None else config,
                   "workspace": str(self.workspace)}
        request.update(overrides)
        return request

    def invoke(self, plugin, request, directory=None):
        directory = directory or PLUGIN_DIRS[plugin]
        manifest = json.loads((directory / "plugin.json").read_text(encoding="utf-8"))
        raw = request if isinstance(request, str) else json.dumps(request, ensure_ascii=True, indent=2)
        process = subprocess.run(manifest["entry"], cwd=directory, env=CHILD_ENV,
                                 input=raw, text=True, encoding="utf-8", capture_output=True, timeout=10)
        self.assertEqual(process.returncode, 0, process.stderr)
        # raw_decode plus suffix check verifies exactly one object, not mixed logs.
        response, end = json.JSONDecoder().raw_decode(process.stdout)
        self.assertEqual(process.stdout[end:].strip(), "")
        self.assertIsInstance(response, dict)
        self.assertEqual(response["protocol_version"], 1)
        if isinstance(request, dict):
            self.assertEqual(response["call_id"], request.get("call_id", ""))
        self.assertIs(type(response["ok"]), bool)
        self.assertEqual(set(response), {"protocol_version", "call_id", "ok",
                                         "result" if response["ok"] else "error"})
        if not response["ok"]:
            self.assertEqual(set(response["error"]), {"code", "message"})
            self.assertIsInstance(response["error"]["code"], str)
            self.assertIsInstance(response["error"]["message"], str)
        self.assertEqual(process.stderr, "")
        return response

    def ok(self, plugin, request, directory=None):
        response = self.invoke(plugin, request, directory)
        self.assertTrue(response["ok"], response)
        return response["result"]

    def error(self, plugin, request, code):
        response = self.invoke(plugin, request)
        self.assertFalse(response["ok"], response)
        self.assertEqual(response["error"]["code"], code, response)
        return response

    def load_reports(self):
        spec = importlib.util.spec_from_file_location("reports_plugin_for_test",
                                                     PLUGIN_DIRS["reports"] / "main.py")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def test_manifests_only_supported_flat_schema(self):
        def check_schema(schema, defaults=None):
            self.assertEqual(set(schema), {"type", "properties", "required", "additionalProperties"})
            self.assertEqual(schema["type"], "object")
            self.assertIs(schema["additionalProperties"], False)
            self.assertTrue(set(schema["required"]) <= set(schema["properties"]))
            for name, definition in schema["properties"].items():
                self.assertTrue(set(definition) <= {"type", "description", "enum"})
                self.assertIn(definition["type"], ("string", "integer", "number", "boolean"))
                if defaults is not None:
                    self.assertIn(name, defaults)
                    self.assertIsInstance(defaults[name], str)
        for plugin, directory in PLUGIN_DIRS.items():
            with self.subTest(plugin=plugin):
                manifest = json.loads((directory / "plugin.json").read_text(encoding="utf-8"))
                self.assertEqual(set(manifest), {"protocol_version", "id", "name", "version",
                                                "description", "entry", "permissions", "config_schema",
                                                "default_config", "tools"})
                self.assertEqual(manifest["protocol_version"], 1)
                self.assertEqual(manifest["id"], plugin)
                self.assertEqual(manifest["entry"], ["python3", "main.py"])
                check_schema(manifest["config_schema"], manifest["default_config"])
                for tool in manifest["tools"]:
                    check_schema(tool["input_schema"])
                    self.assertEqual(tool["requires_confirmation"], plugin == "reports")

    def test_actual_chinese_demo_search_then_read(self):
        result = self.ok("workspace", self.request("search", {"query": "第三题"}, workspace=str(BASE)))
        self.assertTrue(result["matches"])
        result = self.ok("workspace", self.request("read", {"path": result["matches"][0]["path"]},
                                                    workspace=str(BASE)))
        self.assertIn("第三题", result["content"])
        self.assertIn("演示", result["content"])
        self.assertEqual(result["bytes"], len(result["content"].encode("utf-8")))

    def test_search_real_casefold_lines_and_snippet(self):
        content = "第一行\nAgent Harness 实际文本\n" + "x" * 300 + "Harness" + "y" * 300
        (self.documents / "notes.md").write_text(content, encoding="utf-8")
        result = self.ok("workspace", self.request("search", {"query": "harness", "limit": 20}))
        self.assertEqual([match["line"] for match in result["matches"]], [2, 3])
        self.assertEqual(result["matches"][0]["path"], "notes.md")
        self.assertLessEqual(len(result["matches"][1]["text"]), 240)
        self.assertIn("Harness", result["matches"][1]["text"])
        self.assertFalse(result["truncated"])

    def test_search_default_limit_and_maximum(self):
        (self.documents / "many.txt").write_text("匹配\n" * 30, encoding="utf-8")
        self.assertEqual(len(self.ok("workspace", self.request("search", {"query": "匹配"}))["matches"]), 5)
        result = self.ok("workspace", self.request("search", {"query": "匹配", "limit": 20}))
        self.assertEqual(len(result["matches"]), 20)
        self.assertTrue(result["truncated"])
        for limit in (0, 21, -1, True, 1.0, "5", None):
            with self.subTest(limit=limit):
                self.error("workspace", self.request("search", {"query": "匹配", "limit": limit}),
                           "INVALID_ARGUMENTS")

    def test_search_scans_at_most_200_files(self):
        for index in range(205):
            (self.documents / f"{index:03}.txt").write_text("普通文本", encoding="utf-8")
        (self.documents / "204.txt").write_text("最后关键词", encoding="utf-8")
        result = self.ok("workspace", self.request("search", {"query": "最后关键词"}))
        self.assertEqual(result["matches"], [])
        self.assertEqual(result["scanned_files"], 200)
        self.assertTrue(result["truncated"])

    def test_search_ignores_hidden_symlinks_and_other_extensions(self):
        (self.documents / "visible.txt").write_text("关键词", encoding="utf-8")
        hidden = self.documents / ".private"
        hidden.mkdir()
        (hidden / "inside.txt").write_text("关键词", encoding="utf-8")
        (self.documents / ".hidden.txt").write_text("关键词", encoding="utf-8")
        (self.documents / "other.json").write_text("关键词", encoding="utf-8")
        outside = self.workspace / "outside"
        outside.mkdir()
        (outside / "outside.txt").write_text("关键词", encoding="utf-8")
        (self.documents / "linked-dir").symlink_to(outside, target_is_directory=True)
        (self.documents / "linked.txt").symlink_to(outside / "outside.txt")
        result = self.ok("workspace", self.request("search", {"query": "关键词", "limit": 20}))
        self.assertEqual([match["path"] for match in result["matches"]], ["visible.txt"])
        self.assertEqual(result["scanned_files"], 1)

    def test_read_nested_real_utf8(self):
        sub = self.documents / "sub"
        sub.mkdir()
        content = "# 中文\n这是实际文件。\n"
        (sub / "说明.MD").write_text(content, encoding="utf-8")
        result = self.ok("workspace", self.request("read", {"path": "sub/说明.MD"}))
        self.assertEqual(result, {"path": "sub/说明.MD", "content": content,
                                  "bytes": len(content.encode("utf-8"))})

    def test_read_rejects_traversal_hidden_and_nontext_paths(self):
        paths = ("../outside.txt", "/etc/passwd", "sub/../../outside.txt", "sub//x.md",
                 "./x.md", ".hidden/x.md", "sub/../x.md", "x.json", "sub\\x.md", "x\x00.md", "")
        for path in paths:
            with self.subTest(path=path):
                self.error("workspace", self.request("read", {"path": path}), "PATH_NOT_ALLOWED")
        self.error("workspace", self.request("read", {"path": "missing.txt"}), "NOT_FOUND")

    def test_read_rejects_symlink_file_directory_and_root(self):
        outside = self.workspace / "outside"
        outside.mkdir()
        (outside / "secret.txt").write_text("测试专用，非真实敏感资料", encoding="utf-8")
        (self.documents / "linked.txt").symlink_to(outside / "secret.txt")
        (self.documents / "linked-dir").symlink_to(outside, target_is_directory=True)
        (self.workspace / "linked-root").symlink_to(self.documents, target_is_directory=True)
        for path in ("linked.txt", "linked-dir/secret.txt"):
            with self.subTest(path=path):
                self.error("workspace", self.request("read", {"path": path}), "UNSAFE_PATH")
        self.error("workspace", self.request("search", {"query": "测试"}, {"root": "linked-root"}),
                   "UNSAFE_PATH")
        self.error("workspace", self.request("search", {"query": "测试"}, {"root": "linked-root/sub"}),
                   "UNSAFE_PATH")

    def test_read_byte_boundary_invalid_utf8_and_search_skip(self):
        maximum = 256 * 1024
        (self.documents / "exact.txt").write_bytes(b"a" * maximum)
        (self.documents / "large.txt").write_bytes(b"needle" + b"a" * maximum)
        (self.documents / "invalid.txt").write_bytes(b"needle\xff")
        self.assertEqual(self.ok("workspace", self.request("read", {"path": "exact.txt"}))["bytes"], maximum)
        self.error("workspace", self.request("read", {"path": "large.txt"}), "FILE_TOO_LARGE")
        self.error("workspace", self.request("read", {"path": "invalid.txt"}), "INVALID_UTF8")
        self.assertEqual(self.ok("workspace", self.request("search", {"query": "needle"}))["matches"], [])

    def test_read_rejects_nonregular_file_without_blocking(self):
        os.mkfifo(self.documents / "pipe.txt")
        self.error("workspace", self.request("read", {"path": "pipe.txt"}), "PATH_NOT_ALLOWED")

    def test_absolute_config_roots(self):
        (self.documents / "actual.txt").write_text("实际", encoding="utf-8")
        result = self.ok("workspace", self.request("read", {"path": "actual.txt"}, {"root": str(self.documents)}))
        self.assertEqual(result["content"], "实际")
        root = self.workspace / "custom/reports"
        result = self.ok("reports", self.request("save", {"filename": "new.md", "content": "实际"},
                                                  {"root": str(root)}))
        self.assertEqual(result["path"], str(root / "new.md"))
        self.assertEqual((root / "new.md").read_text(encoding="utf-8"), "实际")

    def test_report_actual_create_default_root_and_bytes(self):
        content = "# 第三题待办\n\n- 真实插件读写\n"
        result = self.ok("reports", self.request("save", {"filename": "待办.md", "content": content}))
        target = self.reports / "待办.md"
        self.assertEqual(result, {"path": str(target), "bytes": len(content.encode("utf-8"))})
        self.assertEqual(target.read_text(encoding="utf-8"), content)
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o600)

    def test_report_rejects_unsafe_filenames_without_creating_root(self):
        names = ("../escape.md", "/tmp/escape.md", "sub/name.md", "sub\\name.md", "a..b.md",
                 ".hidden.md", ".md", "", "plain.txt", "a\x00.md", "a\n.md")
        for name in names:
            with self.subTest(filename=name):
                self.error("reports", self.request("save", {"filename": name, "content": "x"}),
                           "PATH_NOT_ALLOWED")
        self.assertFalse(self.reports.exists())

    def test_report_never_overwrites(self):
        self.reports.mkdir(parents=True)
        target = self.reports / "existing.md"
        target.write_text("原有内容", encoding="utf-8")
        self.error("reports", self.request("save", {"filename": "existing.md", "content": "新内容"}),
                   "FILE_EXISTS")
        self.assertEqual(target.read_text(encoding="utf-8"), "原有内容")
        (self.reports / "directory.md").mkdir()
        self.error("reports", self.request("save", {"filename": "directory.md", "content": "x"}), "FILE_EXISTS")

    def test_report_rejects_symlink_targets_and_ancestors(self):
        self.reports.mkdir(parents=True)
        outside = self.workspace / "outside.md"
        outside.write_text("原始", encoding="utf-8")
        (self.reports / "linked.md").symlink_to(outside)
        (self.reports / "dangling.md").symlink_to(self.workspace / "nonexistent.md")
        for name in ("linked.md", "dangling.md"):
            self.error("reports", self.request("save", {"filename": name, "content": "新"}), "UNSAFE_PATH")
        linked_root = self.workspace / "linked-root"
        linked_root.symlink_to(self.reports, target_is_directory=True)
        for root in ("linked-root", "linked-root/nested"):
            self.error("reports", self.request("save", {"filename": "new.md", "content": "新"}, {"root": root}),
                       "UNSAFE_PATH")
        self.assertEqual(outside.read_text(encoding="utf-8"), "原始")
        self.assertFalse((self.reports / "new.md").exists())
        self.assertFalse((self.reports / "nested").exists())

    def test_report_utf8_byte_limit_and_empty_content(self):
        maximum = 128 * 1024
        self.ok("reports", self.request("save", {"filename": "exact.md", "content": "a" * maximum}))
        self.assertEqual((self.reports / "exact.md").stat().st_size, maximum)
        for content in ("a" * (maximum + 1), "汉" * (maximum // 3 + 1)):
            self.error("reports", self.request("save", {"filename": "large.md", "content": content}),
                       "CONTENT_TOO_LARGE")
        self.assertFalse((self.reports / "large.md").exists())
        result = self.ok("reports", self.request("save", {"filename": "empty.md", "content": ""}))
        self.assertEqual(result["bytes"], 0)
        self.error("reports", self.request("save", {"filename": "bad.md", "content": "\ud800"}),
                   "INVALID_ARGUMENTS")

    def test_report_partial_write_failure_cleans_own_file(self):
        module = self.load_reports()
        original_write = os.write
        count = 0

        def broken_write(descriptor, data):
            nonlocal count
            count += 1
            if count == 1:
                return original_write(descriptor, data[:3])
            raise OSError("Injected disk failure after partial write")

        with mock.patch.object(module.os, "write", side_effect=broken_write):
            with self.assertRaises(OSError):
                module.execute(self.request("save", {"filename": "partial.md", "content": "正文待写入"}))
        self.assertEqual(count, 2)
        self.assertFalse((self.reports / "partial.md").exists())
        # Retrying the same name succeeds because failed output was removed.
        self.ok("reports", self.request("save", {"filename": "partial.md", "content": "重试成功"}))

    def test_report_fsync_failure_cleans_own_file(self):
        module = self.load_reports()
        with mock.patch.object(module.os, "fsync", side_effect=OSError("Injected fsync failure")):
            with self.assertRaises(OSError):
                module.execute(self.request("save", {"filename": "sync.md", "content": "正文"}))
        self.assertFalse((self.reports / "sync.md").exists())

    def test_report_concurrent_create_has_one_winner(self):
        request = self.request("save", {"filename": "concurrent.md", "content": "独占创建"})
        with ThreadPoolExecutor(max_workers=6) as pool:
            responses = list(pool.map(lambda _: self.invoke("reports", request), range(6)))
        self.assertEqual(sum(response["ok"] for response in responses), 1)
        for response in responses:
            if not response["ok"]:
                self.assertEqual(response["error"]["code"], "FILE_EXISTS")
        self.assertEqual((self.reports / "concurrent.md").read_text(encoding="utf-8"), "独占创建")

    def test_echo_default_and_new_config_each_process(self):
        self.assertEqual(self.ok("echo", self.request("echo", {"text": "第三方"})), {"text": "[echo]第三方"})
        self.assertEqual(self.ok("echo", self.request("echo", {"text": "第三方"}, {"prefix": "自定义："})),
                         {"text": "自定义：第三方"})
        self.assertEqual(self.ok("echo", self.request("echo", {"text": ""}, {"prefix": ""})), {"text": ""})

    def test_each_plugin_directory_works_after_independent_copy(self):
        (self.documents / "data.md").write_text("独立安装资料", encoding="utf-8")
        cases = {"workspace": ("read", {"path": "data.md"}),
                 "reports": ("save", {"filename": "copied.md", "content": "独立复制"}),
                 "echo": ("echo", {"text": "新能力"})}
        for plugin, (tool, arguments) in cases.items():
            with self.subTest(plugin=plugin):
                destination = self.workspace / "installed" / plugin
                shutil.copytree(PLUGIN_DIRS[plugin], destination)
                self.assertEqual({path.name for path in destination.iterdir()}, {"main.py", "plugin.json"})
                result = self.ok(plugin, self.request(tool, arguments), directory=destination)
                self.assertIsInstance(result, dict)
        self.assertEqual((self.reports / "copied.md").read_text(encoding="utf-8"), "独立复制")

    def test_protocol_invalid_json_and_versions_are_zero_exit_errors(self):
        for plugin in PLUGIN_DIRS:
            tool, arguments = {"workspace": ("search", {"query": "资料"}),
                               "reports": ("save", {"filename": "a.md", "content": "x"}),
                               "echo": ("echo", {"text": "x"})}[plugin]
            for raw in ("", "{broken", "{} {}", "[]", "NaN"):
                with self.subTest(plugin=plugin, raw=raw):
                    response = self.invoke(plugin, raw)
                    self.assertFalse(response["ok"])
                    self.assertEqual(response["error"]["code"], "INVALID_REQUEST")
            for version in (2, True, "1"):
                with self.subTest(plugin=plugin, version=version):
                    self.error(plugin, self.request(tool, arguments, protocol_version=version), "UNSUPPORTED_PROTOCOL")
            self.error(plugin, self.request(tool, arguments, workspace="relative"), "INVALID_REQUEST")
            self.error(plugin, self.request("unknown", arguments), "UNKNOWN_TOOL")

    def test_arguments_and_config_validation(self):
        for arguments in ({}, {"query": ""}, {"query": "  "}, {"query": 1}, {"query": "x", "unknown": 1}):
            self.error("workspace", self.request("search", arguments), "INVALID_ARGUMENTS")
        for arguments in ({}, {"path": "x.txt", "unknown": True}):
            self.error("workspace", self.request("read", arguments), "INVALID_ARGUMENTS")
        for arguments in ({}, {"filename": "a.md", "content": 1},
                          {"filename": "a.md", "content": "x", "approved": True}):
            self.error("reports", self.request("save", arguments), "INVALID_ARGUMENTS")
        for arguments in ({}, {"text": 1}, {"text": "x", "unknown": True}):
            self.error("echo", self.request("echo", arguments), "INVALID_ARGUMENTS")
        for plugin in ("workspace", "reports"):
            tool, arguments = (("search", {"query": "x"}) if plugin == "workspace"
                               else ("save", {"filename": "a.md", "content": "x"}))
            for config in ({"root": ""}, {"root": 1}, {"root": "x\x00"}, {"unknown": "x"}):
                self.error(plugin, self.request(tool, arguments, config), "INVALID_CONFIG")
        self.error("echo", self.request("echo", {"text": "x"}, {"prefix": 1}), "INVALID_CONFIG")
        self.error("echo", self.request("echo", {"text": "x"}, {"unknown": 1}), "INVALID_CONFIG")


if __name__ == "__main__":
    unittest.main()
