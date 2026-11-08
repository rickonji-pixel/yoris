package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAutomaticWriteCLIAndRemovedFlags(t *testing.T) {
	for _, key := range []string{"HARNESS_MODEL_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(key, "")
	}
	for _, flag := range []string{"--approve-writes", "--policy"} {
		if _, _, err := parseOptions([]string{"run", "goal", flag}); err == nil {
			t.Fatal("removed option accepted", flag)
		}
	}
	reviewer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"action\":\"allow\",\"reason\":\"fixture\"}"}}]}`)
	}))
	defer reviewer.Close()
	t.Setenv("REVIEWER_API_KEY", "test")
	t.Setenv("REVIEWER_BASE_URL", reviewer.URL)
	workspace := t.TempDir()
	home := filepath.Join(workspace, "state")
	plugin, err := filepath.Abs("../../plugins/reports")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--workspace", workspace, "--home", home}
	run := func(command ...string) error {
		return execute(context.Background(), append(append([]string{}, args...), command...))
	}
	if err := run("install", plugin, "--trust"); err != nil {
		t.Fatal(err)
	}
	if err := run("enable", "reports"); err != nil {
		t.Fatal(err)
	}
	if err := run("call", "reports", "save", `{"filename":"auto.md","content":"ordinary write"}`); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workspace, "outputs/reports/auto.md"))
	if err != nil || string(data) != "ordinary write" {
		t.Fatal(string(data), err)
	}
	// 自动放行不会绕过工具自身的禁止覆盖检查。
	if err := run("call", "reports", "save", `{"filename":"auto.md","content":"replace"}`); err == nil {
		t.Fatal("existing report overwritten")
	}
	data, _ = os.ReadFile(filepath.Join(workspace, "outputs/reports/auto.md"))
	if string(data) != "ordinary write" {
		t.Fatal("original report changed")
	}
}
