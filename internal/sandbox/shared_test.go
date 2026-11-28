package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func TestSandboxActualSharedLifetimeAndProcessCleanup(t *testing.T) {
	if os.Getenv("HARNESS_SANDBOX_TEST") != "1" {
		t.Skip("requires real Docker image")
	}
	workspace := t.TempDir()
	e, err := NewServer(Config{Workspace: workspace, ID: "shared-test", Token: strings.Repeat("s", 32), AllowCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	d := e.sandbox
	ctx := context.Background()
	base := d.base.id
	if out, err := d.run(ctx, "inspect", "--format", "{{.State.Running}}", base); err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Fatal("base not started with executor", string(out), err)
	}
	ids := []string{}
	for i := 0; i < 12; i++ {
		id, err := d.open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		s, _ := d.session(id)
		if s.base.id != base {
			t.Fatal("task created its own base")
		}
	}
	call := func(session, tool string, args map[string]any) map[string]any {
		t.Helper()
		env, err := d.environment(session, "", false)
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.command(ctx, toolspec.Invocation{Tool: tool, Arguments: args, Config: map[string]any{"sandbox_session": session, "sandbox_env": env}})
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	a := call(ids[0], "exec_command", map[string]any{"command": "setsid sh -c 'sleep 2; echo leaked > leaked' </dev/null >/dev/null 2>&1 & echo ready > a-ready; sleep 20", "yield_ms": float64(100)})
	b := call(ids[1], "exec_command", map[string]any{"command": "echo alive; sleep 3; echo survivor > survived", "yield_ms": float64(100)})
	if a["running"] != true || b["running"] != true {
		t.Fatal(a, b)
	}
	for _, session := range ids[:2] {
		s, _ := d.session(session)
		s.mu.Lock()
		for _, env := range s.executions {
			if !env.shared || env.id != base {
				t.Error("ordinary command created a separate container", env.id)
			}
		}
		s.mu.Unlock()
	}
	if err := d.closeSession(ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.run(ctx, "inspect", base); err != nil {
		t.Fatal("closing A deleted shared base", err)
	}
	// The survivor must complete normally, with its own output and files.
	for b["running"] == true {
		b = call(ids[1], "poll_command", map[string]any{"job_id": b["job_id"], "wait_ms": float64(1000)})
	}
	if b["exit_code"] != 0 || !strings.Contains(b["output"].(string), "alive") {
		t.Fatal(b)
	}
	if _, err := os.Stat(filepath.Join(workspace, "leaked")); !os.IsNotExist(err) {
		t.Fatal("detached child survived", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "survived")); err != nil {
		t.Fatal(err)
	}
	// A shell exiting normally must not leave an orphan in the shared environment.
	normal := call(ids[1], "exec_command", map[string]any{"command": "python3 -c 'import os,time; p=os.fork(); p and os._exit(0); os.setsid(); p=os.fork(); p and os._exit(0); time.sleep(1); open(\"orphan\",\"w\").write(\"leaked\")'", "yield_ms": float64(5000)})
	if normal["running"] != false || normal["exit_code"] != 0 {
		t.Fatal(normal)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(workspace, "orphan")); !os.IsNotExist(err) {
		t.Fatal("double-fork child survived normal completion", err)
	}
	for _, id := range ids[1:] {
		if err := d.closeSession(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.run(ctx, "inspect", base); err != nil {
		t.Fatal("last task destroyed base", err)
	}
	e.Close()
	if _, err := d.run(ctx, "inspect", base); err == nil {
		t.Fatal("executor shutdown leaked base")
	}
}
