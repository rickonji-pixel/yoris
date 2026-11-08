package harness

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeFilesBoundaries(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	testExecutor(t, s.Workspace, false)
	r := &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision {
		t.Fatal("native files unexpectedly reviewed")
		return Decision{}
	}}
	call := func(tool string, args map[string]any) Response {
		return r.Call(context.Background(), Binding{PluginID: "builtin", Tool: Tool{Name: tool}}, args, tool)
	}
	if v := call("write_file", map[string]any{"path": "hello.go", "content": "package hello"}); !v.OK {
		t.Fatal(v.Error)
	}
	if v := call("write_file", map[string]any{"path": "hello.go", "content": "destroy"}); v.OK {
		t.Fatal("overwritten")
	}
	for _, tool := range []string{"list", "find", "grep", "read_file"} {
		args := map[string]any{"path": ".", "query": "hello"}
		if tool == "list" {
			delete(args, "query")
		}
		if tool == "read_file" {
			args = map[string]any{"path": "hello.go"}
		}
		if v := call(tool, args); !v.OK {
			t.Fatal(tool, v.Error)
		}
	}
	os.Symlink(t.TempDir(), filepath.Join(s.Workspace, "escape"))
	for _, p := range []string{"../outside", ".secrets/key", "escape/x"} {
		if v := call("write_file", map[string]any{"path": p, "content": "no"}); v.OK {
			t.Fatal(p)
		}
	}
}
