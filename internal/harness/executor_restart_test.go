package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

func TestExecutorRestartResumesSavedResult(t *testing.T) {
	target := t.TempDir()
	old, oldServer := testExecutor(t, target, false)
	s, _ := NewStore(t.TempDir(), "")
	requests := 0
	model := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			reviewCalls(w, ToolCall{ID: "write", Type: "function", Function: FunctionCall{Name: "builtin__write_file", Arguments: `{"path":"result.txt","content":"saved"}`}})
			return
		}
		http.Error(w, "interrupted", http.StatusServiceUnavailable)
	}))}
	if _, err := (&Agent{TaskID: "restart", Client: model, Runner: &Runner{Store: s}}).Run(context.Background(), "write a file"); err == nil {
		t.Fatal("expected interrupted model request")
	}
	fresh, newServer := testExecutor(t, target, false)
	if oldServer.URL == newServer.URL || old.Info().Instance == fresh.Info().Instance || old.Info().Identity != fresh.Info().Identity {
		t.Fatal("fixture must change endpoint and process instance, keeping the workspace identity")
	}
	oldServer.Close()
	old.Close()
	model.HTTP = testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		last := input.Messages[len(input.Messages)-1]
		var result Response
		if last.Role != "tool" || last.Content == nil || json.Unmarshal([]byte(*last.Content), &result) != nil || !result.OK {
			t.Fatalf("missing saved tool result: %+v", last)
		}
		reviewFinal(w, "done")
	}))
	runner := &Runner{Store: s, Emit: func(e Event) {
		if e.Type == "tool_start" {
			t.Error("completed tool was dispatched again")
		}
	}}
	answer, err := (&Agent{TaskID: "restart", Resume: true, Client: model, Runner: runner}).Run(context.Background(), "")
	if err != nil || answer != "done" {
		t.Fatal(answer, err)
	}
}

func TestExecutorRestartPreservesHumanApproval(t *testing.T) {
	for _, decision := range []string{"approve", "reject", ""} {
		t.Run("decision="+decision, func(t *testing.T) {
			target := t.TempDir()
			old, oldServer := testExecutor(t, target, true)
			s, _ := NewStore(t.TempDir(), "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Ask} }}
			r.Approve = func(context.Context, ApprovalRequest) bool { cancel(); return false }
			model := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				reviewCalls(w, ToolCall{ID: "command", Type: "function", Function: FunctionCall{Name: "builtin__exec_command", Arguments: `{"command":"printf x >> marker","yield_ms":5000}`}})
			}))}
			if _, err := (&Agent{TaskID: "approval-restart", Client: model, Runner: r}).Run(ctx, "append x to marker"); err == nil {
				t.Fatal("expected interruption while awaiting approval")
			}
			db, err := taskdb.Open(s.Home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			controls, err := db.Controls("approval-restart")
			if err != nil || len(controls) != 1 || controls[0].Decision != "" {
				t.Fatal(controls, err)
			}
			originalID := controls[0].ID
			if decision != "" {
				if err = db.Decide(originalID, "approval-restart", decision); err != nil {
					t.Fatal(err)
				}
			}
			testExecutor(t, target, true)
			oldServer.Close()
			old.Close()
			r = &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision {
				t.Error("saved approval was replaced by model review")
				return Decision{Action: Allow}
			}}
			asks := 0
			r.Approve = func(_ context.Context, q ApprovalRequest) bool {
				asks++
				if decision != "" || q.RequestID != originalID {
					t.Error("did not reuse the pending human request", q.RequestID)
				}
				return true
			}
			model.HTTP = testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { reviewFinal(w, "done") }))
			answer, err := (&Agent{TaskID: "approval-restart", Resume: true, Client: model, Runner: r}).Run(context.Background(), "")
			if err != nil || answer != "done" {
				t.Fatal(answer, err)
			}
			if decision == "" && asks != 1 || decision != "" && asks != 0 {
				t.Fatal("unexpected human questions", asks)
			}
			marker, err := os.ReadFile(filepath.Join(target, "marker"))
			if decision == "reject" {
				if !os.IsNotExist(err) {
					t.Fatal("rejected call executed", err)
				}
			} else if err != nil || string(marker) != "x" {
				t.Fatal("approved call did not run exactly once", string(marker), err)
			}
			controls, err = db.Controls("approval-restart")
			if err != nil || len(controls) != 0 {
				t.Fatal("stale pending control", controls, err)
			}
		})
	}
}
