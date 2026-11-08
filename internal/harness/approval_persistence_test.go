package harness

import (
	"context"
	"encoding/json"
	"localharness/internal/taskdb"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestApprovalCrashHelper(t *testing.T) {
	decision := os.Getenv("SAVED_APPROVAL")
	if decision == "" {
		return
	}
	s, _ := NewStore(os.Getenv("APPROVAL_TEST_WORKSPACE"), "")
	r := crashRunner(s, "")
	b := r.builtins["write_once"]
	b.Approval = ApprovalReview
	r.builtins["write_once"] = b
	r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Ask} }
	r.Approve = func(_ context.Context, q ApprovalRequest) bool {
		if q.RequestID == "" || q.Step != 1 {
			os.Exit(40)
		}
		if e := r.checkpoint.DB.Decide(q.RequestID, "approval", decision); e != nil {
			os.Exit(41)
		}
		os.Exit(42)
		return false
	}
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		reviewCalls(w, ToolCall{ID: "one", Type: "function", Function: FunctionCall{Name: "builtin__write_once", Arguments: "{}"}})
	}))
	_, e := (&Agent{TaskID: "approval", Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}).Run(context.Background(), "write once")
	t.Fatal(e)
}
func TestHumanApprovalSurvivesProcessExit(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			root := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestApprovalCrashHelper$")
			cmd.Env = append(os.Environ(), "SAVED_APPROVAL="+decision, "APPROVAL_TEST_WORKSPACE="+root)
			e := cmd.Run()
			exit, ok := e.(*exec.ExitError)
			if !ok || exit.ExitCode() != 42 {
				t.Fatal("helper did not save decision", e)
			}
			s, _ := NewStore(root, "")
			r := crashRunner(s, "")
			b := r.builtins["write_once"]
			b.Approval = ApprovalReview
			r.builtins["write_once"] = b
			r.Reviewer = func(context.Context, ReviewInput) Decision {
				t.Error("repeated model review for saved approval")
				return Decision{Action: Allow}
			}
			r.Approve = func(context.Context, ApprovalRequest) bool { t.Error("asked user twice"); return true }
			client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				var input struct{ Messages []Message }
				json.NewDecoder(q.Body).Decode(&input)
				var result Response
				json.Unmarshal([]byte(*input.Messages[len(input.Messages)-1].Content), &result)
				if result.OK != (decision == "approve") {
					t.Error(result)
				}
				reviewFinal(w, "done")
			}))
			answer, e := (&Agent{TaskID: "approval", Resume: true, Recover: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}).Run(context.Background(), "")
			if e != nil || answer != "done" {
				t.Fatal(answer, e)
			}
			marker, e := os.ReadFile(filepath.Join(root, "marker"))
			if decision == "approve" && string(marker) != "x" {
				t.Fatal("approved operation missing", e)
			}
			if decision == "reject" && !os.IsNotExist(e) {
				t.Fatal("rejected operation executed")
			}
			db, _ := taskdb.Open(s.Home)
			defer db.Close()
			controls, e := db.Controls("approval")
			if e != nil || len(controls) != 0 {
				t.Fatal("consumed approval still pending", controls, e)
			}
		})
	}
}

func TestShutdownKeepsPendingApproval(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	r := crashRunner(s, "")
	b := r.builtins["write_once"]
	b.Approval = ApprovalReview
	r.builtins["write_once"] = b
	r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Ask} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Approve = func(context.Context, ApprovalRequest) bool { cancel(); return false }
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		reviewCalls(w, ToolCall{ID: "wait", Type: "function", Function: FunctionCall{Name: "builtin__write_once", Arguments: "{}"}})
	}))
	_, e := (&Agent{TaskID: "shutdown", Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}).Run(ctx, "write once")
	if e == nil {
		t.Fatal("expected interruption")
	}
	state, e := LoadTaskState(s, "shutdown")
	if e != nil || state.Status != "paused" || state.Call("wait").Status != "pending" {
		t.Fatal(state, e)
	}
	db, _ := taskdb.Open(s.Home)
	defer db.Close()
	rows, e := db.Controls("shutdown")
	if e != nil || len(rows) != 1 || rows[0].Decision != "" || rows[0].Applied {
		t.Fatal(rows, e)
	}
}
