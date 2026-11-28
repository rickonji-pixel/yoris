package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// Exercise COS via its real archive interface and SQL via a disposable MySQL server.
func TestMySQLImmutableObjectPublicationAndFencing(t *testing.T) {
	requireTestMySQL(t)
	id := fmt.Sprintf("object-%d", time.Now().UnixNano())
	store, _ := NewStore(t.TempDir(), t.TempDir())
	d, err := OpenTask(store, id, false, id, "test object")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fresh, _ := NewStore(store.Workspace, t.TempDir())
	contender, err := OpenTask(fresh, id, true)
	if !errors.Is(err, taskdb.ErrSessionBusy) {
		if contender != nil {
			contender.Close()
		}
		t.Fatal("second home stole live task", err)
	}
	cloud := &memoryArchive{fail: true}
	d.Archive, d.prefix = cloud, "test-scope"
	c := taskstate.Call{ID: "call", Tool: "fixture", Arguments: json.RawMessage(`{"n":1}`), Status: "inflight"}
	d.State.Messages = []Message{textMessage("system", "host"), textMessage("user", "test object"), {Role: "assistant", ToolCalls: []ToolCall{{ID: "call", Type: "function", Function: FunctionCall{Name: "fixture", Arguments: `{"n":1}`}}}}}
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{c}}
	if err = d.Save(); err != nil {
		t.Fatal(err)
	}
	before := d.State.Revision
	large := "complete-canonical-body-" + strings.Repeat("x", 4000) + "-unique-end"
	raw, _ := json.Marshal(large)
	result := Response{CallID: "call", OK: true, Result: raw, Source: "fixture"}
	d.contextConfig.ToolResultBytes = 1024
	if err = d.CompleteCall("call", result); err == nil {
		t.Fatal("published after failed COS upload")
	}
	persisted, err := d.DB.RuntimeCheckpoint(id)
	if err != nil || persisted.Revision != before || !persisted.Blocked() || len(persisted.Objects) != 0 {
		t.Fatal(persisted.Revision, err)
	}
	cloud.fail = false
	if err = d.CompleteCall("call", result); err != nil {
		t.Fatal(err)
	}
	if err = d.Save(); err != nil {
		t.Fatal(err)
	}
	var key string
	var size int
	if err = d.DB.QueryRow("SELECT storage_key,COALESCE(OCTET_LENGTH(body),0) FROM objects WHERE task_id=? AND kind='tool_result'", id).Scan(&key, &size); err != nil || size != 0 || !strings.Contains(key, "/projects/default/sessions/"+id+"/tasks/"+id+"/objects/") {
		t.Fatal(key, size, err)
	}
	persisted, err = LoadTaskState(fresh, id)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(persisted)
	if bytes.Contains(payload, []byte("-unique-end")) || len(persisted.Objects) != 1 {
		t.Fatal("checkpoint duplicated large body")
	}
	loaded := &TaskStore{State: persisted, DB: d.DB, Archive: cloud}
	b, err := loaded.readObject(context.Background(), persisted.Objects[0].ID)
	if err != nil || !bytes.Contains(b, []byte(large)) {
		t.Fatal("canonical result unavailable", err)
	}
	stale := persisted
	stale.Status = "failed"
	// SaveRuntime expects the candidate revision, one greater than durable.
	if err = d.DB.SaveRuntime(stale, d.owner, nil, false); err == nil {
		t.Fatal("stale writer committed")
	}
	stale.Revision++
	if err = d.DB.SaveRuntime(stale, "another-owner", nil, false); err == nil {
		t.Fatal("wrong owner committed")
	}
	cloud.data[key] = []byte("corrupt")
	if _, err = loaded.readObject(context.Background(), persisted.Objects[0].ID); err == nil {
		t.Fatal("corrupt canonical bytes accepted")
	}
}

func TestMySQLReviewAndRecoveryInputsPrecedeDispatch(t *testing.T) {
	requireTestMySQL(t)
	id := fmt.Sprintf("attempt-%d", time.Now().UnixNano())
	store, _ := NewStore(t.TempDir(), t.TempDir())
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	calls := []string{}
	transport := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Fatal(e)
		}
		var purpose string
		var attempt int64
		if e = db.QueryRow("SELECT id,purpose FROM model_attempts WHERE task_id=? ORDER BY id DESC LIMIT 1", id).Scan(&attempt, &purpose); e != nil {
			t.Fatal(e)
		}
		saved, e := db.AttemptBody(attempt)
		if e != nil || !bytes.Equal(saved, body) {
			t.Fatal("dispatched before exact input commit", e)
		}
		calls = append(calls, purpose)
		switch purpose {
		case "main":
			reviewCalls(w, ToolCall{ID: "c", Type: "function", Function: FunctionCall{Name: "builtin__ambiguous", Arguments: "{}"}})
		case "approval":
			reviewFinal(w, `{"action":"allow","reason":"approved original action"}`)
		case "recovery":
			reviewFinal(w, `{"action":"ask","reason":"outcome uncertain"}`)
		default:
			t.Fatal(purpose)
		}
	}))
	createRunner := func() *Runner {
		return &Runner{Store: store, Reviewer: approval.NewReviewer("test", "http://fixture.invalid", "model", transport), builtins: map[string]builtinTool{
			"ambiguous": {Tool: Tool{Name: "ambiguous", InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`), Effect: EffectWrite}, Approval: ApprovalReview, Execute: func(_ context.Context, in Invocation) Response {
				return Failure(in.CallID, "OFFLINE", "effect uncertain")
			}},
		}}
	}
	model := &ModelClient{Key: "test", HTTP: transport}
	for _, resume := range []bool{false, true} {
		agent := Agent{TaskID: id, Resume: resume, Recover: resume, Runner: createRunner(), Client: model}
		if _, err = agent.Run(context.Background(), "perform one action"); err == nil || !strings.Contains(err.Error(), "RECOVERY_REQUIRED") {
			t.Fatal(resume, err)
		}
	}
	if strings.Join(calls, ",") != "main,approval,recovery" {
		t.Fatal(calls)
	}
}

// The worker already performed its advisory CheckControl. Cancel wins the DB
// race before the dispatch commit, so the durable intent must remain pending.
func TestCancelBetweenControlCheckAndIntent(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(fmt.Sprintf("mysql=%t", mysql), func(t *testing.T) {
			if mysql {
				requireTestMySQL(t)
			} else {
				t.Setenv("HARNESS_MYSQL_DSN", "")
			}
			id := fmt.Sprintf("dispatch-%d", time.Now().UnixNano())
			store, _ := NewStore(t.TempDir(), "")
			d, err := OpenTask(store, id, false, id, "check cancellation")
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			d.State.Status = "running"
			d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 0, Calls: []taskstate.Call{{ID: "op", Tool: "write", Status: "pending", Arguments: json.RawMessage("{}")}}}
			d.State.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "op", Type: "function", Function: FunctionCall{Name: "write", Arguments: "{}"}}}}}
			if err = d.Save(); err != nil {
				t.Fatal(err)
			}
			if err = d.CheckControl(); err != nil {
				t.Fatal(err)
			}
			if err = d.DB.Cancel(id); err != nil {
				t.Fatal(err)
			}
			revision := d.State.Revision
			d.State.CurrentStep.Calls[0].Status = "inflight"
			if err = d.save(true); !errors.Is(err, taskdb.ErrDispatchCancelled) {
				t.Fatal("committed cancelled dispatch", err)
			}
			committed, err := LoadTaskState(store, id)
			if err != nil || committed.Revision != revision || committed.CurrentStep.Calls[0].Status != "pending" {
				t.Fatal(committed, err)
			}
		})
	}
}

func TestCancellationCommittedBeforeFinalResponse(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(fmt.Sprintf("mysql=%t", mysql), func(t *testing.T) {
			if mysql {
				requireTestMySQL(t)
			} else {
				t.Setenv("HARNESS_MYSQL_DSN", "")
			}
			id := fmt.Sprintf("cancel-final-%d", time.Now().UnixNano())
			store, err := NewStore(t.TempDir(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			db, err := taskdb.Open(store.Home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := db.Cancel(id); err != nil {
					t.Fatal(err)
				}
				reviewFinal(w, "answer after cancellation")
			}))
			final := false
			a := Agent{TaskID: id, Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Store: store, Emit: func(e Event) {
				if e.Type == "final" {
					final = true
				}
			}}}
			answer, runErr := a.Run(context.Background(), "finish or cancel")
			st, err := LoadTaskState(store, id)
			if runErr == nil || answer != "" || final || err != nil || st.Status != "cancelled" {
				t.Fatalf("answer=%q final=%t status=%s run=%v load=%v", answer, final, st.Status, runErr, err)
			}
		})
	}
}
