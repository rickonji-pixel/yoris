package sandbox

import (
	"context"
	"strings"
	"testing"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func TestCompletedCommandsDoNotBlockNewTasks(t *testing.T) {
	e, err := NewServer(Config{Workspace: t.TempDir(), ID: "history-test", Token: strings.Repeat("x", 32), Backend: "trusted-host", AllowCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for i := 0; i < 70; i++ {
		value, err := e.command(context.Background(), toolspec.Invocation{Tool: "exec_command", Arguments: map[string]any{"command": "true", "yield_ms": float64(5000)}})
		if err != nil {
			t.Fatal("completed results blocked new command", i, err)
		}
		if value.(map[string]any)["running"] != false {
			t.Fatal("command not complete", value)
		}
	}
	e.mu.Lock()
	retained := len(e.jobs)
	e.mu.Unlock()
	if retained > 64 {
		t.Fatal("unbounded command results", retained)
	}
}
