package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestMySQLSessionCompactsAcrossSeparateTasks(t *testing.T) {
	requireTestMySQL(t)
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := fmt.Sprintf("turns-%d", time.Now().UnixNano())
	cfg := contextmgr.Config{InputBudget: 12000, Trigger: .74, Target: .45, SummaryTokens: 400}
	calls := 0
	summaries := 0
	seen := map[string]bool{}
	client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		if *input.Messages[0].Content == contextmgr.SummaryPrompt {
			summaries++
			reviewFinal(w, fmt.Sprintf("累计历史 #%d", summaries))
			return
		}
		calls++
		last := input.Messages[len(input.Messages)-1]
		if last.Role != "user" || last.Content == nil || *last.Content != fmt.Sprintf("question-%d", calls) {
			t.Fatal("missing current goal", calls)
		}
		if summaries > 0 {
			found := false
			for _, m := range input.Messages {
				if m.Content != nil && strings.Contains(*m.Content, fmt.Sprintf("累计历史 #%d", summaries)) {
					found = true
					break
				}
			}
			if !found {
				t.Fatal("published summary absent from input", calls)
			}
			seen[*last.Content] = true
		}
		reviewFinal(w, fmt.Sprintf("answer-%d ", calls)+strings.Repeat("business data ", 290))
	}))}
	for i := 1; i <= 12; i++ {
		goal := fmt.Sprintf("question-%d", i)
		id := fmt.Sprintf("%s-%d", session, i)
		a := Agent{TaskID: id, SessionID: session, ContextConfig: &cfg, Client: client, Runner: &Runner{Store: store, builtins: map[string]builtinTool{}}}
		if _, err = a.Run(context.Background(), goal); err != nil {
			t.Fatal(i, err)
		}
	}
	if len(seen) < 2 || summaries < 1 {
		t.Fatal("cross-task compaction did not run", summaries, seen)
	}
	var version, covered, committed int
	if err = db.QueryRow("SELECT summary_version,summary_covered_seq,committed_seq FROM sessions WHERE id=?", session).Scan(&version, &covered, &committed); err != nil || version < 1 || covered < 2 || committed != 24 {
		t.Fatal(version, covered, committed, err)
	}
}

// Regression: after a cold takeover with tail loss and synthetic RecoveryNotice
// injected into messages, subsequent session compaction must still compute the
// exact log cut sequence without mismatch.
func TestMySQLCompactionAfterColdTailLossAndRecoveryNotice(t *testing.T) {
	requireTestMySQL(t)
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := fmt.Sprintf("recover-compact-%d", time.Now().UnixNano())
	d, err := openTask(store, id, createTask, id, "continue after node switch")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate state right after RecoverLeased: system + goal (seq 1) + synthetic
	// RecoveryNotice (seq 0), plus committed_seq advanced past a 2-record lost tail.
	sys := "system"
	notice := "运行节点发生切换，最近一段尚未归档的对话原文无法取回。"
	d.State.Status = "running"
	d.State.Messages = []Message{textMessage("system", sys), textMessage("user", d.State.Goal)}
	d.State.MessageSeqs = []int64{0, 0}
	d.State.Context = &taskstate.Context{SessionManaged: true}
	if err := d.Save(); err != nil {
		t.Fatal(err)
	}
	// Inject a synthetic RecoveryNotice (seq 0) and simulate a gap in committed_seq.
	d.State.Messages = append(d.State.Messages, textMessage("user", notice))
	d.State.MessageSeqs = append(d.State.MessageSeqs, 0)
	if err := d.Save(); err != nil {
		t.Fatal(err)
	}
	d.Close()

	cfg := contextmgr.Config{InputBudget: 6000, Trigger: .60, Target: .35, SummaryTokens: 300}
	summaries := 0
	step := 0
	client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		if *input.Messages[0].Content == contextmgr.SummaryPrompt {
			summaries++
			reviewFinal(w, fmt.Sprintf("恢复后摘要 #%d", summaries))
			return
		}
		step++
		if step <= 4 {
			reviewCalls(w, ToolCall{ID: fmt.Sprintf("c%d", step), Type: "function", Function: FunctionCall{Name: "builtin__echo_big", Arguments: "{}"}})
			return
		}
		reviewFinal(w, "all done after compaction")
	}))}
	runner := &Runner{Store: store, builtins: map[string]builtinTool{
		"echo_big": {
			Tool:     Tool{Name: "echo_big", InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`), Effect: EffectRead, ExecutionSemantics: "no_effect"},
			Approval: ApprovalAuto,
			Execute: func(_ context.Context, in Invocation) Response {
				data, _ := json.Marshal(strings.Repeat("payload-segment ", 220))
				return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: data, Source: "builtin"}
			},
		},
	}}
	a := Agent{TaskID: id, SessionID: id, Resume: true, ContextConfig: &cfg, Client: client, Runner: runner}
	out, err := a.Run(context.Background(), "")
	if err != nil || out != "all done after compaction" || summaries < 1 {
		t.Fatalf("compaction after RecoveryNotice failed: out=%q summaries=%d err=%v", out, summaries, err)
	}
}

func TestMySQLSteeringDuringFinalModelResponse(t *testing.T) {
	requireTestMySQL(t)
	store, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := fmt.Sprintf("guide-%d", time.Now().UnixNano())
	requests := 0
	model := &ModelClient{Key: "fixture", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var req struct{ Messages []Message }
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
			t.Fatal(e)
		}
		if requests == 1 {
			for k := 0; k < 2; k++ {
				task, replayed, e := db.SubmitOrSteer(taskdb.DefaultProjectID, id, id+"-unused", id+"-request", "只看华南")
				if e != nil || task != id || replayed != (k == 1) {
					t.Fatal(task, replayed, e)
				}
			}
			reviewFinal(w, "初稿")
			return
		}
		num := 0
		for _, m := range req.Messages {
			if m.Role == "user" && m.Content != nil && *m.Content == "只看华南" {
				num++
			}
		}
		if num != 1 {
			t.Fatal("guidance copies", num)
		}
		reviewFinal(w, "华南报告")
	}))}
	a := Agent{TaskID: id, SessionID: id, Client: model, Runner: &Runner{Store: store, builtins: map[string]builtinTool{}}}
	out, err := a.Run(context.Background(), "出报告")
	if err != nil || out != "华南报告" || requests != 2 {
		t.Fatal(out, requests, err)
	}
}

func TestMySQLSessionFileReferencesAfterTaskSwitch(t *testing.T) {
	requireTestMySQL(t)
	ctx := context.Background()
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := fmt.Sprintf("refs-%d", time.Now().UnixNano())
	first, err := openTask(store, session+"-one", createTask, session, "prepare")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	data := []byte("original synthetic data")
	obj, err := first.writeObject("tool_result", data)
	if err != nil {
		t.Fatal(err)
	}
	first.State.AddObject(obj)
	_, err = first.State.Memory.Register("cos://fixture/sales.csv", "source", "c")
	if err != nil {
		t.Fatal(err)
	}
	first.State.Status = "completed"
	first.State.Messages = []Message{textMessage("system", "rules"), textMessage("user", "prepare"), textMessage("assistant", "done")}
	first.State.CompletedSteps = 1
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	readFrom := func(task, sid string, allowed bool) {
		next, err := openTask(store, task, createTask, sid, "use previous file")
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		page, err := next.DB.SessionRegisteredFiles(ctx, task, first.State.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if allowed && (len(page.Items) != 1 || page.Items[0].Location != "cos://fixture/sales.csv") || !allowed && len(page.Items) != 0 {
			t.Fatal(page)
		}
		file, err := next.DB.SessionArtifact(ctx, task, first.State.ID, obj.ID)
		if !allowed {
			if err == nil {
				t.Fatal("cross-session object was exposed")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := next.fetchRuntimeObject(ctx, file)
		if err != nil || string(got) != string(data) {
			t.Fatal(string(got), err)
		}
	}
	readFrom(session+"-two", session, true)
	readFrom(session+"-other", session+"-outside", false)
}
