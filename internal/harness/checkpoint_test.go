package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"github.com/go-sql-driver/mysql"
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
	_, err := (&Agent{TaskID: os.Getenv("RECOVERY_CRASH_TASK"), Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, mode)}).Run(context.Background(), "write once")
	t.Fatal("did not crash", err)
}
func TestRecoveryAcrossActualProcessExit(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	checkRecoveryAcrossExit(t, false)
}
func TestMySQLRecoveryAcrossActualProcessExit(t *testing.T) {
	isolatedWorkerMySQL(t)
	checkRecoveryAcrossExit(t, true)
}

func isolatedWorkerMySQL(t *testing.T) {
	t.Helper()
	requireTestMySQL(t)
	// ClaimNext sees the whole queue; never compete with cases using the
	// originally configured disposable database.
	cfg, err := mysql.ParseDSN(os.Getenv("HARNESS_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("qa_crash_resolution_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal("this queue scenario requires a sibling disposable database", err)
	}
	t.Cleanup(func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	})
	cfg.DBName = name
	t.Setenv("HARNESS_MYSQL_DSN", cfg.FormatDSN())
}

// Force the intent transaction to finish after its grant has expired.
// Its on-disk status is deliberately conservative, but no tool request may leave.
func TestMySQLLeaseExpiresWhileCommittingIntent(t *testing.T) {
	isolatedWorkerMySQL(t)
	ctx := context.Background()
	store, _ := NewStore(t.TempDir(), t.TempDir())
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const id = "slow-intent"
	if _, _, err = db.SubmitOrSteer(taskdb.DefaultProjectID, "", id, id, "write"); err != nil {
		t.Fatal(err)
	}
	l, err := db.ClaimNext(ctx, "slow", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	d, err := openClaimedTask(store, id, startReservedTask, &l, l.SessionID, "write")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.State.Status = "running"
	d.State.Messages = []Message{textMessage("user", "write"), {Role: "assistant", ToolCalls: []ToolCall{{ID: "call", Type: "function", Function: FunctionCall{Name: "builtin__write_once", Arguments: "{}"}}}}}
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1, Calls: []taskstate.Call{{ID: "call", Tool: "builtin__write_once", Status: "pending", Arguments: json.RawMessage("{}")}}}
	if err = d.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TRIGGER slow_commit BEFORE UPDATE ON task_checkpoints FOR EACH ROW DO SLEEP(0.65)"); err != nil {
		t.Fatal(err)
	}
	if err = db.RenewLease(ctx, l, 450*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	r := crashRunner(store, "")
	r.checkpoint = d
	r.StepID = 1
	res := r.Call(ctx, Binding{PluginID: "builtin", Tool: Tool{Name: "write_once"}}, map[string]any{}, "call")
	if res.OK || res.Error.Code != "PERSISTENCE_ERROR" {
		t.Fatal(res)
	}
	if _, err = os.Stat(filepath.Join(store.Workspace, "marker")); !os.IsNotExist(err) {
		t.Fatalf("stale owner wrote file: %v", err)
	}
	st, err := db.RuntimeCheckpoint(id)
	if err != nil || st.CurrentStep == nil || st.CurrentStep.Calls[0].Status != "inflight" {
		t.Fatalf("intent was not durable %v %v", st.CurrentStep, err)
	}
}

func checkRecoveryAcrossExit(t *testing.T, mysql bool) {
	for _, mode := range []string{"intent", "result"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			id := fmt.Sprintf("crash-%d", time.Now().UnixNano())
			cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryCrashHelper$")
			cmd.Env = append(os.Environ(), "RECOVERY_CRASH_MODE="+mode, "RECOVERY_WORKSPACE="+root, "RECOVERY_CRASH_TASK="+id)
			if err := cmd.Run(); err == nil {
				t.Fatal("child did not exit")
			}
			// A process crash preserves its volume. Losing the volume as well
			// needs COS recovery, tested with real archives in sessionpersist.
			s, _ := NewStore(root, "")
			state, err := LoadTaskState(s, id)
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
			answer, err := (&Agent{TaskID: id, Resume: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, "")}).Run(context.Background(), "")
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
				if e = ResolveTask(s, id, "2:one", Response{OK: true, Result: json.RawMessage(`{}`)}); e == nil {
					t.Fatal("reconciled a call from a different step")
				}
				if e = ResolveTask(s, id, "1:one", Response{OK: true, Result: json.RawMessage(`{"written":true}`)}); e != nil {
					t.Fatal(e)
				}
				resumeAgent := Agent{TaskID: id, Resume: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: crashRunner(s, "")}
				if mysql {
					db, err := taskdb.Open(s.Home)
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					l, err := db.ClaimNext(context.Background(), "resume-after-resolution", time.Minute)
					if err != nil || l.TaskID != id {
						t.Fatal("resolved task not queued", l, err)
					}
					defer db.Release(id, l.Owner)
					resumeAgent.Lease = &l
					resumeAgent.SessionID = l.SessionID
				}
				answer, e = resumeAgent.Run(context.Background(), "")
				if e != nil || answer != "done" || requests != 1 {
					t.Fatal("reconciled task failed", answer, e, requests)
				}
				if e = ResolveTask(s, id, "1:one", Response{OK: true, Result: json.RawMessage(`{}`)}); e == nil {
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
