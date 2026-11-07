"""File plugin tests; fixtures stay under .work/discovery/tmp, never user documents."""

import fcntl
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
PROJECT = Path(__file__).absolute().parents[1]
PLUGIN = PROJECT / "plugins" / "files" / "main.py"
TMP_BASE = PROJECT / ".work" / "discovery" / "tmp"
spec = importlib.util.spec_from_file_location("files_plugin", PLUGIN)
files = importlib.util.module_from_spec(spec)
spec.loader.exec_module(files)


class FilesTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        TMP_BASE.mkdir(parents=True, exist_ok=True)

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="files-", dir=TMP_BASE)
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.root = self.base / "资料库"
        self.root.mkdir()

    def request(self, tool, arguments=None, root=None):
        return {"protocol_version": 1, "call_id": "测试-call", "tool": tool,
                "arguments": {} if arguments is None else arguments,
                "config": {"root": str(self.root) if root is None else root},
                "workspace": str(self.base)}

    def call(self, tool, arguments=None, root=None):
        return files.execute(self.request(tool, arguments, root))

    def put(self, path, content="正文\n", root=None):
        destination = (self.root if root is None else root) / path
        destination.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, bytes):
            destination.write_bytes(content)
        else:
            destination.write_text(content, encoding="utf-8")
        return destination

    def denied(self, tool, arguments, code=None, root=None):
        with self.assertRaises(files.PluginError) as caught:
            self.call(tool, arguments, root)
        if code:
            self.assertEqual(caught.exception.code, code)
        self.assertTrue(str(caught.exception))

    def protocol(self, raw):
        process = subprocess.run(
            [sys.executable, str(PLUGIN)], input=raw, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, cwd=self.base, timeout=5,
            env={"PYTHONUTF8": "1", "PYTHONDONTWRITEBYTECODE": "1"},
        )
        self.assertEqual(process.returncode, 0)
        self.assertEqual(process.stderr, b"")
        text = process.stdout.decode("utf-8")
        response, end = json.JSONDecoder().raw_decode(text)
        self.assertEqual(text[end:], "\n")
        self.assertEqual(response["protocol_version"], 1)
        self.assertIs(type(response["ok"]), bool)
        self.assertEqual(set(response), {"protocol_version", "call_id", "ok", "result" if response["ok"] else "error"})
        return response

    def test_manifest_no_default_authorization(self):
        manifest = json.loads((PLUGIN.parent / "plugin.json").read_text(encoding="utf-8"))
        self.assertEqual(manifest["name"], "本机资料发现")
        self.assertEqual(manifest["entry"], ["python3", "main.py"])
        self.assertEqual(manifest["permissions"], ["filesystem:read"])
        self.assertEqual(manifest["default_config"], {})
        self.assertEqual(set(manifest["config_schema"]["properties"]), {"root"})
        self.assertEqual(manifest["config_schema"]["required"], ["root"])
        self.assertEqual({tool["name"] for tool in manifest["tools"]}, {"scope", "list", "find", "read"})
        for tool in manifest["tools"]:
            self.assertFalse(tool["requires_confirmation"])
            self.assertFalse(tool["input_schema"]["additionalProperties"])

    def test_two_unrelated_trees_discover_then_find_then_real_read(self):
        for folder, filename, text in (("山林考察", "记录.MD", "山林温度 18 度\n"),
                                       ("物流分析", "运单.txt", "包裹预计周五到达\n")):
            with self.subTest(folder=folder):
                root = self.base / folder
                root.mkdir()
                self.put("资料/" + filename, text, root=root)
                listed = self.call("list", root=str(root))
                self.assertEqual(listed["entries"], [{"path": "资料", "type": "directory"}])
                self.assertFalse(listed["truncated"])
                found = self.call("find", {"query": filename, "path": listed["entries"][0]["path"], "kind": "file"}, root=str(root))
                self.assertEqual(found["matches"], [{"path": "资料/" + filename, "type": "file"}])
                read = self.call("read", {"path": found["matches"][0]["path"]}, root=str(root))
                self.assertEqual(read["content"], text)
                self.assertEqual(read["bytes"], len(text.encode("utf-8")))

    def test_scope_resolves_relative_root_without_scanning_or_reading(self):
        with mock.patch.object(files.os, "scandir", side_effect=AssertionError("must not enumerate")), \
                mock.patch.object(files, "read_file", side_effect=AssertionError("must not read")):
            result = self.call("scope", root="资料库")
            alias = self.call("scope", root="//" + str(self.root).lstrip("/"))
        self.assertEqual(result["root"], str(self.root))
        self.assertEqual(alias["root"], str(self.root))
        self.assertEqual(result["path_base"], "root")
        self.assertEqual(result["limits"], {"read_bytes": 262144, "visited_entries": 5000, "find_depth": 8, "returned_items": 50})
        self.denied("scope", {"path": "."}, "INVALID_ARGUMENTS")

    def test_scope_validates_missing_or_file_root(self):
        with self.assertRaises(FileNotFoundError):
            self.call("scope", root=str(self.base / "missing"))
        path = self.put("ordinary.txt")
        self.denied("scope", {}, "NOT_DIRECTORY", root=str(path))

    def test_list_only_direct_nonhidden_nonsymlink_regular_entries(self):
        self.put("visible.txt")
        self.put("child/deep.md")
        self.put(".hidden.txt")
        self.put(".hidden-dir/hidden.md")
        (self.root / "link.txt").symlink_to(self.root / "visible.txt")
        (self.root / "link-dir").symlink_to(self.root / "child", target_is_directory=True)
        os.mkfifo(self.root / "fifo.txt")
        result = self.call("list")
        self.assertEqual({(item["path"], item["type"]) for item in result["entries"]},
                         {("visible.txt", "file"), ("child", "directory")})
        self.assertFalse(result["truncated"])
        self.assertEqual(result["visited_entries"], 7)
        self.assertEqual(self.call("list", {"path": "child"})["entries"], [{"path": "child/deep.md", "type": "file"}])

    def test_find_names_casefold_glob_and_types(self):
        self.put("Plan.MD", "does not contain requested file-name\n")
        self.put("plan-cache/other.txt", "Plan.MD is in content, not filename\n")
        self.put("STRASSE.txt")
        result = self.call("find", {"query": "pLaN"})
        self.assertEqual({(item["path"], item["type"]) for item in result["matches"]},
                         {("Plan.MD", "file"), ("plan-cache", "directory")})
        self.assertEqual(self.call("find", {"query": "PLAN", "kind": "directory"})["matches"], [{"path": "plan-cache", "type": "directory"}])
        self.assertEqual(self.call("find", {"query": "*.md", "kind": "file"})["matches"], [{"path": "Plan.MD", "type": "file"}])
        self.assertEqual(self.call("find", {"query": "straße"})["matches"], [{"path": "STRASSE.txt", "type": "file"}])
        self.assertEqual(self.call("find", {"query": "requested"})["matches"], [])

    def test_find_skips_hidden_symlink_and_special_subtrees(self):
        outside = self.base / "unapproved"
        self.put("needle.md", root=outside)
        self.put("visible.md")
        self.put(".hidden/needle.md")
        (self.root / "shortcut").symlink_to(outside, target_is_directory=True)
        (self.root / "needle.md").symlink_to(outside / "needle.md")
        os.mkfifo(self.root / "needle.txt")
        result = self.call("find", {"query": "needle"})
        self.assertEqual(result["matches"], [])
        self.assertFalse(result["truncated"])

    def test_absolute_inside_for_all_path_tools(self):
        path = self.put("notes/hello.md", "真实文本\n")
        self.assertEqual(self.call("read", {"path": str(path)})["path"], "notes/hello.md")
        self.assertEqual(self.call("list", {"path": str(self.root / "notes")})["entries"], [{"path": "notes/hello.md", "type": "file"}])
        self.assertEqual(self.call("find", {"path": str(self.root / "notes"), "query": "hello"})["matches"], [{"path": "notes/hello.md", "type": "file"}])
        self.assertEqual(self.call("list", {"path": str(self.root)})["path"], ".")

    def test_absolute_outside_and_prefix_sibling_are_explicitly_denied(self):
        outside = self.base / "资料库-other"
        path = self.put("x.md", root=outside)
        for tool, arguments in (("read", {"path": str(path)}), ("list", {"path": str(outside)}),
                                ("find", {"path": str(outside), "query": "x"})):
            with self.subTest(tool=tool):
                self.denied(tool, arguments, "OUTSIDE_ROOT")
        self.denied("list", {"path": str(self.base)}, "OUTSIDE_ROOT")

    def test_hidden_traversal_backslash_and_dot_paths(self):
        self.put(".hidden.md")
        self.put("notes/.hidden.md")
        self.put("notes/a.md")
        for path in (".hidden.md", "notes/.hidden.md", str(self.root / "notes/.hidden.md")):
            self.denied("read", {"path": path}, "HIDDEN_PATH")
        for path in ("..", "notes/../notes/a.md", str(self.root / "notes/../notes/a.md"),
                     "notes\\a.md", "notes/./a.md", "notes//a.md", "", "a\x00.md"):
            self.denied("read", {"path": path}, "PATH_NOT_ALLOWED")
        self.denied("list", {"path": ".hidden"}, "HIDDEN_PATH")
        self.denied("read", {"path": "."}, "PATH_NOT_ALLOWED")
        self.assertEqual(self.call("list", {"path": "."})["path"], ".")

    def test_credential_and_unsupported_files_denied(self):
        for name in ("private.pem", "private.KEY", "account.p12", "wallet.pfx", "private.ppk", "credentials.json", "secrets.txt", "id_rsa.txt"):
            self.put(name, "must never return this text")
            self.denied("read", {"path": name}, "CREDENTIAL_FILE")
        self.put(".env", "hidden credential")
        self.denied("read", {"path": ".env"}, "HIDDEN_PATH")
        self.put("photo.png", "looks like text but unsupported")
        self.denied("read", {"path": "photo.png"}, "PATH_NOT_ALLOWED")

    def test_all_supported_extensions_real_utf8(self):
        for extension in files.TEXT_EXTENSIONS:
            with self.subTest(extension=extension):
                path = "sample" + extension
                self.put(path, "中文 café\t值\r\n")
                result = self.call("read", {"path": path})
                self.assertEqual(result["content"], "中文 café\t值\r\n")
                self.assertEqual(result["path"], path)
        self.put("empty.txt", "")
        self.assertEqual(self.call("read", {"path": "empty.txt"})["bytes"], 0)

    def test_invalid_utf8_and_binary_control_bytes_refused(self):
        self.put("bad.md", b"\xff\xfe")
        self.denied("read", {"path": "bad.md"}, "INVALID_UTF8")
        for data in (b"text\x00more", b"text\x01more", b"text\x7fmore"):
            self.put("binary.txt", data)
            self.denied("read", {"path": "binary.txt"}, "BINARY_FILE")

    def test_max_bytes_exact_and_oversized(self):
        self.put("exact.txt", b"a" * files.MAX_BYTES)
        self.assertEqual(self.call("read", {"path": "exact.txt"})["bytes"], files.MAX_BYTES)
        self.put("large.md", b"a" * (files.MAX_BYTES + 1))
        self.denied("read", {"path": "large.md"}, "FILE_TOO_LARGE")

    def test_symlink_root_ancestor_parent_and_file_refused(self):
        self.put("nested/real.md")
        root_link = self.base / "root-link"
        root_link.symlink_to(self.root, target_is_directory=True)
        self.denied("scope", {}, "UNSAFE_PATH", root=str(root_link))
        self.denied("scope", {}, "UNSAFE_PATH", root=str(root_link / "nested"))
        (self.root / "parent-link").symlink_to(self.root / "nested", target_is_directory=True)
        self.denied("read", {"path": "parent-link/real.md"}, "UNSAFE_PATH")
        self.denied("list", {"path": "parent-link"}, "UNSAFE_PATH")
        (self.root / "file-link.md").symlink_to(self.root / "nested/real.md")
        self.denied("read", {"path": "file-link.md"}, "UNSAFE_PATH")

    def test_fifo_directory_are_not_read_and_fifo_does_not_block(self):
        os.mkfifo(self.root / "pipe.txt")
        response = self.protocol(json.dumps(self.request("read", {"path": "pipe.txt"})).encode())
        self.assertFalse(response["ok"])
        self.assertEqual(response["error"]["code"], "PATH_NOT_ALLOWED")
        (self.root / "directory.md").mkdir()
        self.denied("read", {"path": "directory.md"}, "PATH_NOT_ALLOWED")

    def test_file_replacement_symlink_race_is_not_followed(self):
        self.put("safe.md", "old")
        outside = self.put("outside.md", "unapproved", root=self.base)
        real_open = os.open

        def replace_before_open(name, flags, *args, **kwargs):
            if name == "safe.md":
                self.assertTrue(flags & os.O_NOFOLLOW)
                (self.root / "safe.md").unlink()
                (self.root / "safe.md").symlink_to(outside)
            return real_open(name, flags, *args, **kwargs)

        with mock.patch.object(files.os, "open", side_effect=replace_before_open):
            with self.assertRaises(OSError):
                self.call("read", {"path": "safe.md"})

    def test_file_replacement_fifo_race_nonblock_and_recheck(self):
        self.put("safe.txt", "old")
        real_open = os.open

        def replace_before_open(name, flags, *args, **kwargs):
            if name == "safe.txt":
                self.assertTrue(flags & os.O_NONBLOCK)
                self.assertTrue(flags & os.O_NOFOLLOW)
                (self.root / "safe.txt").unlink()
                os.mkfifo(self.root / "safe.txt")
            return real_open(name, flags, *args, **kwargs)

        with mock.patch.object(files.os, "open", side_effect=replace_before_open):
            self.denied("read", {"path": "safe.txt"}, "PATH_NOT_ALLOWED")

    def test_directory_replacement_symlink_race_is_not_followed(self):
        self.put("parent/safe.md")
        outside = self.base / "outside"
        outside.mkdir()
        real_open = os.open

        def replace_before_open(name, flags, *args, **kwargs):
            if name == "parent":
                self.assertTrue(flags & os.O_DIRECTORY)
                self.assertTrue(flags & os.O_NOFOLLOW)
                (self.root / "parent").rename(self.root / "old-parent")
                (self.root / "parent").symlink_to(outside, target_is_directory=True)
            return real_open(name, flags, *args, **kwargs)

        with mock.patch.object(files.os, "open", side_effect=replace_before_open):
            with self.assertRaises(OSError):
                self.call("read", {"path": "parent/safe.md"})

    def test_default_and_max_return_caps_are_explicitly_truncated(self):
        for number in range(65):
            self.put("item-%02d.txt" % number, "")
        self.assertEqual(len(self.call("list")["entries"]), 30)
        self.assertEqual(len(self.call("find", {"query": "item"})["matches"]), 20)
        for tool, arguments, field in (("list", {"limit": 50}, "entries"),
                                       ("find", {"query": "item", "limit": 50}, "matches")):
            result = self.call(tool, arguments)
            self.assertEqual(len(result[field]), 50)
            self.assertTrue(result["truncated"])
            self.assertIn("limit", result["truncation_reasons"])

    def test_actual_5000_entry_hard_cap_counts_even_hidden_entries(self):
        for number in range(files.MAX_ENTRIES + 3):
            self.put(".hidden-%04d" % number, "")
        for tool, arguments, field in (("list", {}, "entries"), ("find", {"query": "missing"}, "matches")):
            with self.subTest(tool=tool):
                result = self.call(tool, arguments)
                self.assertEqual(result[field], [])
                self.assertEqual(result["visited_entries"], 5000)
                self.assertTrue(result["truncated"])
                self.assertIn("entries", result["truncation_reasons"])

    def test_actual_depth_eight_hard_cap_is_not_a_not_found_claim(self):
        path = "/".join("level%d" % number for number in range(1, 11)) + "/needle.md"
        self.put(path)
        result = self.call("find", {"query": "needle"})
        self.assertEqual(result["matches"], [])
        self.assertTrue(result["truncated"])
        self.assertIn("depth", result["truncation_reasons"])
        result = self.call("find", {"query": "*", "kind": "directory", "limit": 50})
        self.assertEqual(len(result["matches"]), 8)
        self.assertEqual(max(len(item["path"].split("/")) for item in result["matches"]), 8)

    def test_inaccessible_or_changed_directory_marks_results_incomplete(self):
        self.put("child/needle.md")
        original = files.open_directory

        def blocked(name, parent_fd):
            if name == "child":
                raise PermissionError("blocked fixture")
            return original(name, parent_fd)

        with mock.patch.object(files, "open_directory", side_effect=blocked):
            result = self.call("find", {"query": "needle"})
        self.assertEqual(result["matches"], [])
        self.assertTrue(result["truncated"])
        self.assertIn("unreadable_or_changed", result["truncation_reasons"])

    def test_descriptors_and_iterators_close_on_early_stop_and_error(self):
        self.put("one/two/needle.md")
        opened = []
        iterators = []
        real_open, real_dup, real_scandir = os.open, os.dup, os.scandir

        def track_open(*args, **kwargs):
            descriptor = real_open(*args, **kwargs)
            opened.append(descriptor)
            return descriptor

        def track_dup(*args, **kwargs):
            descriptor = real_dup(*args, **kwargs)
            opened.append(descriptor)
            return descriptor

        def track_scandir(*args, **kwargs):
            iterator = real_scandir(*args, **kwargs)
            iterators.append(iterator)
            return iterator

        with mock.patch.object(files.os, "open", side_effect=track_open), \
                mock.patch.object(files.os, "dup", side_effect=track_dup), \
                mock.patch.object(files.os, "scandir", side_effect=track_scandir):
            self.call("find", {"query": "needle", "limit": 1})
            self.denied("read", {"path": "one/two"}, "PATH_NOT_ALLOWED")
            self.denied("scope", {"extra": True}, "INVALID_ARGUMENTS")
        for descriptor in opened:
            with self.assertRaises(OSError):
                fcntl.fcntl(descriptor, fcntl.F_GETFD)
        self.assertEqual(len(iterators), 3)
        for iterator in iterators:
            with self.assertRaises(StopIteration):
                next(iterator)

    def test_argument_types_required_unknown_and_limit_validation(self):
        for limit in (True, False, 0, 51, -1, 1.0, "3", None):
            self.denied("list", {"limit": limit}, "INVALID_ARGUMENTS")
            self.denied("find", {"query": "x", "limit": limit}, "INVALID_ARGUMENTS")
        for query in ("", "  ", 123, True, None, "dir/file", "a\\b", "a\x00"):
            self.denied("find", {"query": query}, "INVALID_ARGUMENTS")
        for kind in ("other", 0, True, None, []):
            self.denied("find", {"query": "x", "kind": kind}, "INVALID_ARGUMENTS")
        for path in (True, 0, None, []):
            self.denied("list", {"path": path}, "PATH_NOT_ALLOWED")
            self.denied("read", {"path": path}, "PATH_NOT_ALLOWED")
        for tool, arguments in (("find", {}), ("read", {}), ("read", {"path": "a.md", "extra": 1}),
                                ("list", {"extra": 1}), ("find", {"query": "x", "extra": 1})):
            self.denied(tool, arguments, "INVALID_ARGUMENTS")

    def test_empty_missing_invalid_config_never_defaults_to_workspace(self):
        for config in ({}, {"root": ""}, {"root": "  "}, {"root": None}, {"root": True},
                       {"root": ".."}, {"root": "a\\b"}, {"root": "a\x00"}, {"root": str(self.root), "extra": 1}, []):
            request = self.request("scope")
            request["config"] = config
            with self.assertRaises(files.PluginError) as caught:
                files.execute(request)
            self.assertEqual(caught.exception.code, "INVALID_CONFIG")

    def test_protocol_request_fields_strict_types_and_unknown_tool(self):
        changes = (("protocol_version", True, "UNSUPPORTED_PROTOCOL"),
                   ("protocol_version", 1.0, "UNSUPPORTED_PROTOCOL"),
                   ("call_id", "", "INVALID_REQUEST"), ("call_id", 5, "INVALID_REQUEST"),
                   ("workspace", "relative", "INVALID_REQUEST"), ("workspace", None, "INVALID_REQUEST"),
                   ("workspace", str(self.base / "../x"), "INVALID_REQUEST"),
                   ("tool", 1, "INVALID_REQUEST"), ("tool", "unknown", "UNKNOWN_TOOL"),
                   ("arguments", [], "INVALID_ARGUMENTS"))
        for field, value, code in changes:
            with self.subTest(field=field, value=value):
                request = self.request("scope")
                request[field] = value
                with self.assertRaises(files.PluginError) as caught:
                    files.execute(request)
                self.assertEqual(caught.exception.code, code)
        for request in ([], {}, dict(self.request("scope"), extra=1)):
            with self.assertRaises(files.PluginError):
                files.execute(request)

    def test_protocol_stdout_single_json_success_and_business_failure(self):
        self.put("note.md", "真实正文\n")
        for tool, arguments in (("scope", {}), ("list", {}), ("find", {"query": "note"}), ("read", {"path": "note.md"})):
            result = self.protocol(json.dumps(self.request(tool, arguments), ensure_ascii=False).encode("utf-8"))
            self.assertTrue(result["ok"])
            self.assertEqual(result["call_id"], "测试-call")
        response = self.protocol(json.dumps(self.request("read", {"path": str(self.base / "outside.md")})).encode())
        self.assertFalse(response["ok"])
        self.assertEqual(response["error"]["code"], "OUTSIDE_ROOT")
        self.assertEqual(response["call_id"], "测试-call")

    def test_protocol_rejects_duplicate_keys_nan_infinity_multiple_values_utf8(self):
        raw = json.dumps(self.request("scope"))
        malformed = (
            raw.replace('"protocol_version": 1', '"protocol_version": 1, "protocol_version": 1'),
            raw.replace('"arguments": {}', '"arguments": {"x": 1, "x": 2}'),
            raw.replace('"arguments": {}', '"arguments": {"x": NaN}'),
            raw.replace('"arguments": {}', '"arguments": {"x": Infinity}'),
            raw.replace('"arguments": {}', '"arguments": {"x": -Infinity}'),
            raw.replace('"arguments": {}', '"arguments": {"x": 1e999}'),
            raw + " {}", "[]", "", "{" * 1500,
        )
        for text in malformed:
            with self.subTest(text=text[:70]):
                response = self.protocol(text.encode("utf-8"))
                self.assertFalse(response["ok"])
                self.assertEqual(response["error"]["code"], "INVALID_REQUEST")
        self.assertEqual(self.protocol(b"\xff")["error"]["code"], "INVALID_REQUEST")
        self.assertEqual(self.protocol(b" " * (files.MAX_REQUEST_BYTES + 1))["error"]["code"], "INVALID_REQUEST")


if __name__ == "__main__":
    unittest.main()
