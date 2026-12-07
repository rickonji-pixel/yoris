package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func TestReadFilePaginationAndByteCap(t *testing.T) {
	dir := t.TempDir()
	// 400 lines -> default max_lines=250 must paginate and return next_start_line=251.
	var lines []string
	for i := 1; i <= 400; i++ {
		lines = append(lines, "line content number")
	}
	if err := os.WriteFile(filepath.Join(dir, "long.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Huge 30KB content in 30 lines -> 16KiB byte cap must bound a single read.
	var bigLines []string
	for i := 1; i <= 30; i++ {
		bigLines = append(bigLines, strings.Repeat("x", 1024))
	}
	if err := os.WriteFile(filepath.Join(dir, "wide.txt"), []byte(strings.Join(bigLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	res, err := runFile(context.Background(), toolspec.Invocation{Tool: "read_file", Arguments: map[string]any{"path": "long.txt"}}, root, dir, "rg")
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["start_line"] != 1 || m["end_line"] != 250 || m["total_lines"] != 400 || m["limited"] != true || m["next_start_line"] != 251 {
		t.Fatalf("unexpected default pagination: %+v", m)
	}

	res2, err := runFile(context.Background(), toolspec.Invocation{Tool: "read_file", Arguments: map[string]any{"path": "wide.txt"}}, root, dir, "rg")
	if err != nil {
		t.Fatal(err)
	}
	m2 := res2.(map[string]any)
	if len(m2["content"].(string)) > readFileMaxBytes || m2["limited"] != true {
		t.Fatalf("read_file exceeded 16KiB byte cap: bytes=%d limited=%v", len(m2["content"].(string)), m2["limited"])
	}
}

func TestNativeGrepCapabilitiesAndSafety(t *testing.T) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("rg not installed")
	}
	dir := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("pkg/a.go", "package pkg\nfunc Alpha() {}\n// NeedleToken here\nfunc Beta() {}\n")
	mustWrite("pkg/a_test.go", "package pkg\n// needletoken in test\n")
	mustWrite("secret.pem", "NeedleToken in pem\n")
	mustWrite(".hidden/secret.txt", "NeedleToken in hidden\n")
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "leak.go"), []byte("NeedleToken outside\n"), 0600)
	_ = os.Symlink(outside, filepath.Join(dir, "linked"))

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. ignore_case + files_with_matches + security exclusions (no .pem, no .hidden, no symlink).
	res, err := runFile(context.Background(), toolspec.Invocation{
		Tool: "grep",
		Arguments: map[string]any{
			"query":       "needletoken",
			"ignore_case": true,
			"output_mode": "files_with_matches",
		},
	}, root, dir, rg)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	gotFiles := m["results"].([]any)
	if len(gotFiles) != 2 {
		t.Fatalf("expected exactly 2 safe matches (a.go + a_test.go), got: %+v", gotFiles)
	}

	// 2. glob filtering + context_lines.
	res2, err := runFile(context.Background(), toolspec.Invocation{
		Tool: "grep",
		Arguments: map[string]any{
			"path":          ".",
			"query":         "NeedleToken",
			"glob":          "!*_test.go",
			"context_lines": 1,
		},
	}, root, dir, rg)
	if err != nil {
		t.Fatal(err)
	}
	m2 := res2.(map[string]any)
	items := m2["results"].([]any)
	hasContext := false
	for _, raw := range items {
		it := raw.(map[string]any)
		if strings.HasSuffix(it["path"].(string), "_test.go") {
			t.Fatalf("glob exclusion failed: %+v", it)
		}
		if it["context"] == true {
			hasContext = true
		}
	}
	if !hasContext || len(items) < 3 {
		t.Fatalf("expected match + surrounding context lines, got: %+v", items)
	}

	// 3. count mode.
	res3, err := runFile(context.Background(), toolspec.Invocation{
		Tool: "grep",
		Arguments: map[string]any{
			"path":        "pkg/a.go",
			"query":       "func",
			"output_mode": "count",
		},
	}, root, dir, rg)
	if err != nil {
		t.Fatal(err)
	}
	m3 := res3.(map[string]any)
	cntItems := m3["results"].([]any)
	if len(cntItems) != 1 || cntItems[0].(map[string]any)["count"] != 2 {
		t.Fatalf("unexpected count mode result: %+v", m3)
	}
}
