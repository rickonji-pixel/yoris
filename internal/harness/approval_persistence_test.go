package harness

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	t.Setenv("HARNESS_MYSQL_DSN", "")
	s, _ := NewStore(t.TempDir(), "")
	db, err := taskdb.Open(s.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A paused task must always expose a durable question to the next process.
	_, err = db.Exec(`CREATE TRIGGER require_approval_before_pause BEFORE UPDATE OF status ON tasks
		WHEN NEW.status='paused' AND NEW.pause_reason='approval' AND NOT EXISTS
		(SELECT 1 FROM control_requests WHERE task_id=NEW.id AND kind='approval' AND applied=0)
		BEGIN SELECT RAISE(ABORT,'pause without approval'); END`)
	if err != nil {
		t.Fatal(err)
	}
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
	if e != nil || state.Status != "paused" || state.PauseReason != "approval" || state.Call("wait").Status != "pending" {
		t.Fatal(state, e)
	}
	rows, e := db.Controls("shutdown")
	if e != nil || len(rows) != 1 || rows[0].Decision != "" || rows[0].Applied {
		t.Fatal(rows, e)
	}
}

func TestDecisionWriteFailureKeepsApprovalPending(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	store, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	r := crashRunner(store, "")
	b := r.builtins["write_once"]
	b.Approval = ApprovalReview
	r.builtins["write_once"] = b
	r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Ask} }
	r.Approve = func(_ context.Context, request ApprovalRequest) bool {
		_, err := r.checkpoint.DB.Exec(`CREATE TRIGGER fail_decision BEFORE UPDATE OF decision ON control_requests BEGIN SELECT RAISE(ABORT,'test approval write failed'); END`)
		if err != nil {
			t.Fatal(err)
		}
		return true
	}
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reviewCalls(w, ToolCall{ID: "one", Type: "function", Function: FunctionCall{Name: "builtin__write_once", Arguments: "{}"}})
	}))
	_, err = (&Agent{TaskID: "approval-error", Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}).Run(context.Background(), "write once")
	if err == nil || !strings.Contains(err.Error(), "PERSISTENCE_ERROR") {
		t.Fatal(err)
	}
	state, err := LoadTaskState(store, "approval-error")
	if err != nil || len(state.Denied) != 0 || state.Call("one") == nil || state.Call("one").Status != "pending" {
		t.Fatal(state, err)
	}
	if _, err = os.Stat(filepath.Join(store.Workspace, "marker")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	db, err := taskdb.Open(store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pending, err := db.Controls("approval-error")
	if err != nil || len(pending) != 1 || pending[0].Decision != "" {
		t.Fatal(pending, err)
	}
	if _, err = db.Exec("DROP TRIGGER fail_decision"); err != nil {
		t.Fatal(err)
	}
	if err = db.Decide(pending[0].ID, state.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	r.Approve = func(context.Context, ApprovalRequest) bool { t.Error("asked twice"); return false }
	client = testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { reviewFinal(w, "done") }))
	_, err = (&Agent{TaskID: state.ID, Resume: true, Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}).Run(context.Background(), "")
	marker, readErr := os.ReadFile(filepath.Join(store.Workspace, "marker"))
	if err != nil || readErr != nil || string(marker) != "x" {
		t.Fatal(string(marker), readErr, err)
	}
}
