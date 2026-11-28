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
	var rows, version, covered int
	if err = db.QueryRow("SELECT COUNT(*),MAX(version),MAX(covered_through_seq) FROM context_views WHERE session_id=?", session).Scan(&rows, &version, &covered); err != nil || rows != 1 || version < 1 || covered < 2 {
		t.Fatal(rows, version, covered, err)
	}
	var entries int
	if err = db.QueryRow("SELECT COUNT(*) FROM entries WHERE session_id=?", session).Scan(&entries); err != nil || entries != 24 {
		t.Fatal(entries, err)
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
