package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func fixture(t *testing.T, script string, confirm bool) (*Store, Binding) {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	no := false
	schema := Schema{Type: "object", Properties: map[string]Property{"text": {Type: "string"}}, Required: []string{"text"}, AdditionalProperties: &no}
	m := Manifest{ProtocolVersion: 1, Transport: "stdio", ID: "fixture", Name: "Test plugin", Version: "1", Description: "Independent test process", Entry: []string{"python3", "main.py"}, Permissions: []string{}, ConfigSchema: Schema{Type: "object", Properties: map[string]Property{"root": {Type: "string"}}, Required: []string{"root"}, AdditionalProperties: &no}, DefaultConfig: map[string]any{"root": "."}, Tools: []Tool{{Name: "run", Description: "Run test tool", InputSchema: toolspec.SchemaOf(schema), Effect: map[bool]Effect{false: EffectRead, true: EffectDestructive}[confirm]}}}
	data, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(source, "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	prefix := fixtureServerPrefix(script)
	if err := os.WriteFile(filepath.Join(source, "main.py"), []byte(prefix), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(root, filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Install(source); err != nil {
		t.Fatal(err)
	}
	if err = s.Enable("fixture", true); err != nil {
		t.Fatal(err)
	}
	tools, err := s.Tools()
	if err != nil {
		t.Fatal(err)
	}
	return s, tools["fixture__run"]
}

const successfulScript = `print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':True,'result':{'text':r['arguments']['text'],'has_key':'OPENROUTER_API_KEY' in os.environ}}))`

func requireCode(t *testing.T, r Response, code string) {
	t.Helper()
	if r.OK || r.Error == nil || r.Error.Code != code {
		t.Fatalf("expected %s, got %+v", code, r)
	}
}

func TestRegistryAndConfiguration(t *testing.T) {
	s, b := fixture(t, successfulScript, false)
	if err := s.Configure("fixture", "root", true); err == nil {
		t.Fatal("accepted wrong config type")
	}
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	if p.Config["root"] != "." {
		t.Fatal("bad config was persisted")
	}
	if err = s.Configure("fixture", "root", "new-root"); err != nil {
		t.Fatal(err)
	}
	s2, _ := NewStore(s.Workspace, s.Home)
	p, err = s2.Get("fixture")
	if err != nil || p.Config["root"] != "new-root" {
		t.Fatal("config did not survive reopen")
	}
	if _, err = s.Install(filepath.Join(s.Workspace, "source")); err == nil {
		t.Fatal("duplicate install accepted")
	}
	if err = s.Enable("fixture", false); err != nil {
		t.Fatal(err)
	}
	tools, _ := s.Tools()
	if _, exposed := tools["fixture__run"]; exposed {
		t.Fatal("disabled tools exposed")
	}
	r := (&Runner{Reviewer: fixtureReview, Store: s}).Call(context.Background(), b, map[string]any{"text": "hi"}, "x")
	requireCode(t, r, "PLUGIN_DISABLED")
	if err = s.Enable("fixture", true); err != nil {
		t.Fatal(err)
	}
	tools, _ = s.Tools()
	if _, restored := tools["fixture__run"]; !restored {
		t.Fatal("enable did not restore")
	}
}
func TestSchemaRejectsUnsupportedAndInvalidInput(t *testing.T) {
	no := false
	s := Schema{Type: "object", Properties: map[string]Property{"n": {Type: "integer", Enum: []any{float64(1), float64(2)}}}, Required: []string{"n"}, AdditionalProperties: &no}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	for _, v := range []map[string]any{nil, {}, {"n": 1.5}, {"n": float64(3)}, {"n": float64(1), "extra": "x"}} {
		if err := s.Validate(v, true); err == nil {
			t.Fatalf("accepted %#v", v)
		}
	}
	if err := s.Validate(map[string]any{"n": float64(2)}, true); err != nil {
		t.Fatal(err)
	}
	var schema Schema
	bad := `{"type":"object","properties":{"x":{"type":"string","maxLength":3}},"additionalProperties":false}`
	if DecodeStrict([]byte(bad), &schema) == nil {
		t.Fatal("unsupported keyword accepted")
	}
}
func TestInstallRejectsSymlinksAndUnknownProtocol(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	source := filepath.Join(s.Workspace, "source")
	if err := os.Symlink("main.py", filepath.Join(source, "linked.py")); err != nil {
		t.Fatal(err)
	}
	s2, _ := NewStore(s.Workspace, filepath.Join(s.Workspace, "other-state"))
	if _, err := s2.Install(source); err == nil {
		t.Fatal("symlink install accepted")
	}
	if ps, _ := s2.List(); len(ps) != 0 {
		t.Fatal("failed install registered")
	}
	os.Remove(filepath.Join(source, "linked.py"))
	path := filepath.Join(source, "plugin.json")
	data, _ := os.ReadFile(path)
	data = []byte(strings.Replace(string(data), `"protocol_version":1`, `"protocol_version":9`, 1))
	os.WriteFile(path, data, 0600)
	if _, err := s2.Install(source); err == nil {
		t.Fatal("unknown protocol accepted")
	}
}
func TestRunnerSuccessNoCredentialAndApproval(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-secret-never-forward")
	s, b := fixture(t, successfulScript, false)
	r := (&Runner{Reviewer: fixtureReview, Store: s}).Call(context.Background(), b, map[string]any{"text": "hello"}, "c1")
	if !r.OK || !strings.Contains(string(r.Result), `"has_key":false`) {
		t.Fatalf("unexpected success: %+v", r)
	}
	s, b = fixture(t, successfulScript, true)
	runner := &Runner{Reviewer: fixtureReview, Store: s}
	r = runner.Call(context.Background(), b, map[string]any{"text": "x"}, "c2")
	requireCode(t, r, "APPROVAL_REQUIRED")
	runner.Approve = func(context.Context, ApprovalRequest) bool { return true }
	if r = runner.Call(context.Background(), b, map[string]any{"text": "x"}, "c3"); !r.OK {
		t.Fatal(r.Error)
	}
	r = runner.Call(context.Background(), b, map[string]any{"text": true}, "c4")
	requireCode(t, r, "INVALID_ARGUMENTS")
}
func TestRunnerFailurePaths(t *testing.T) {
	cases := []struct{ name, script, code string }{
		{"bad stdout", "print('not-json')", "PROTOCOL_ERROR"},
		{"multiple responses", successfulScript + "\n" + successfulScript, "PROTOCOL_ERROR"},
		{"wrong call id", "print(json.dumps({'protocol_version':1,'call_id':'wrong','ok':True,'result':{}}))", "PROTOCOL_ERROR"},
		{"missing ok", "print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'result':{}}))", "PROTOCOL_ERROR"},
		{"nonzero exit", "sys.stderr.write('plugin failed');sys.exit(3)", "PROCESS_EXIT"},
		{"large stdout", "sys.stdout.write('x'*(1024*1024+1));sys.stdout.flush();time.sleep(5)", "OUTPUT_LIMIT"},
		{"large stderr", "sys.stderr.write('x'*(16*1024+1));sys.stderr.flush();time.sleep(5)", "OUTPUT_LIMIT"},
		{"business error", "print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':False,'error':{'code':'BUSINESS_ERROR','message':'expected failure'}}))", "BUSINESS_ERROR"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, b := fixture(t, c.script, false)
			r := (&Runner{Reviewer: fixtureReview, Store: s, Timeout: 2 * time.Second}).Call(context.Background(), b, map[string]any{"text": "x"}, "x")
			requireCode(t, r, c.code)
		})
	}
}
func TestRunnerTimeoutKillsDescendant(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "child.pid")
	script := fmt.Sprintf("child=subprocess.Popen(['python3','-c','import time;time.sleep(60)'])\nopen(%q,'w').write(str(child.pid))\ntime.sleep(60)\n", pidfile)
	s, b := fixture(t, script, false)
	start := time.Now()
	r := (&Runner{Reviewer: fixtureReview, Store: s, Timeout: 500 * time.Millisecond}).Call(context.Background(), b, map[string]any{"text": "x"}, "x")
	requireCode(t, r, "TOOL_TIMEOUT")
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout cleanup too slow")
	}
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal("child not started", err)
	}
	pid, _ := strconv.Atoi(string(data))
	deadline := time.Now().Add(time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("child process survived timeout")
	}
}
