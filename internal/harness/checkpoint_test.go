package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func crashRunner(s *Store, mode string) *Runner {
	r := &Runner{Store: s, builtins: map[string]builtinTool{}}
	r.builtins["write_once"] = builtinTool{Tool: Tool{Name: "write_once", Description: "synthetic append", Effect: EffectWrite, InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`)}, Approval: ApprovalAuto, Execute: func(_ context.Context, in Invocation) Response {
		f, e := os.OpenFile(filepath.Join(s.Workspace, "marker"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if e != nil {
			panic(e)
		}
		f.WriteString("x")
		f.Sync()
		f.Close()
		if mode == "intent" {
			os.Exit(21)
		}
		return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Source: "builtin", Result: json.RawMessage(`{"written":true}`)}
	}}
	if mode == "result" {
		r.Emit = func(e Event) {
			if e.Type == "tool_result" {
				os.Exit(22)
			}
		}
	}
	return r
}
func TestRecoveryCrashHelper(t *testing.T) {
	mode := os.Getenv("RECOVERY_CRASH_MODE")
	if mode == "" {
		return
	}
	s, _ := NewStore(os.Getenv("RECOVERY_WORKSPACE"), "")
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reviewCalls(w, ToolCall{ID: "one", Type: "function", Function: FunctionCall{Name: "builtin__write_once", Arguments: "{}"}})
	}))
	_, err := (&Agent{TaskID: "crash", Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, mode)}).Run(context.Background(), "write once")
	t.Fatal("did not crash", err)
}
func TestRecoveryAcrossActualProcessExit(t *testing.T) {
	for _, mode := range []string{"intent", "result"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryCrashHelper$")
			cmd.Env = append(os.Environ(), "RECOVERY_CRASH_MODE="+mode, "RECOVERY_WORKSPACE="+root)
			if err := cmd.Run(); err == nil {
				t.Fatal("child did not exit")
			}
			s, _ := NewStore(root, "")
			state, err := LoadTaskState(s, "crash")
			if err != nil || state.CurrentStep == nil {
				t.Fatal(state, err)
			}
			requests := 0
			client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				var input struct{ Messages []Message }
				json.NewDecoder(r.Body).Decode(&input)
				if input.Messages[len(input.Messages)-1].Role != "tool" {
					t.Error("missing recovered tool result")
				}
				reviewFinal(w, "done")
			}))
			answer, err := (&Agent{TaskID: "crash", Resume: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, "")}).Run(context.Background(), "")
			if mode == "intent" {
				if err == nil || !strings.Contains(err.Error(), "RECOVERY_REQUIRED") || requests != 0 {
					t.Fatal(answer, err, requests)
				}
			} else if err != nil || answer != "done" || requests != 1 {
				t.Fatal(answer, err, requests)
			}
			if mode == "intent" {
				// The test acts as the operator: verify the file before registering success.
				marker, e := os.ReadFile(filepath.Join(root, "marker"))
				if e != nil || string(marker) != "x" {
					t.Fatal("cannot verify effect", e)
				}
				if e = ResolveTask(s, "crash", "1:one", Response{OK: true, Result: json.RawMessage(`{"written":true}`)}); e != nil {
					t.Fatal(e)
				}
				answer, e = (&Agent{TaskID: "crash", Resume: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, "")}).Run(context.Background(), "")
				if e != nil || answer != "done" || requests != 1 {
					t.Fatal("reconciled task failed", answer, e, requests)
				}
				if e = ResolveTask(s, "crash", "1:one", Response{OK: true, Result: json.RawMessage(`{}`)}); e == nil {
					t.Fatal("overwrote durable result")
				}
			}
			b, _ := os.ReadFile(filepath.Join(root, "marker"))
			if string(b) != "x" {
				t.Fatal("operation replayed", string(b))
			}
		})
	}
}
func TestCheckpointLockCorruptionAndFailBeforeExecution(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "lock", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	if _, e = OpenTask(s, "lock", false); e == nil {
		t.Fatal("duplicate owner")
	}
	r := crashRunner(s, "")
	r.checkpoint = d
	d.dir = filepath.Join(s.Workspace, "marker-file", "nope")
	os.WriteFile(filepath.Join(s.Workspace, "marker-file"), []byte("not a directory"), 0600)
	v := r.Call(context.Background(), Binding{PluginID: "builtin", Tool: Tool{Name: "write_once"}}, map[string]any{}, "no-write")
	requireCode(t, v, "PERSISTENCE_ERROR")
	if _, e = os.Stat(filepath.Join(s.Workspace, "marker")); !os.IsNotExist(e) {
		t.Fatal("ran before durable intent")
	}
	if _, e = OpenTask(s, "../escape", false); e == nil {
		t.Fatal("invalid id")
	}
}
