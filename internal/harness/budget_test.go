package harness

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultBudgetAllowsFinalAnswerAfterSixToolTurns(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests <= 6 {
			reviewCalls(w, reviewCall(fmt.Sprintf("turn-%d", requests), `{"text":"step"}`))
			return
		}
		reviewFinal(w, "done after six tool rounds")
	}))
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s}}).Run(context.Background(), "multi-step task")
	if err != nil || answer != "done after six tool rounds" || requests != 7 {
		t.Fatalf("answer=%q err=%v requests=%d", answer, err, requests)
	}
}
func TestExplicitTurnBudgetStopsAndKeepsCompletedFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "created.txt")
	script := fmt.Sprintf("open(%q,'w').write('created')\n", file) + successfulScript
	s, _ := fixture(t, script, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		reviewCalls(w, reviewCall("save", `{"text":"created"}`))
	}))
	var events []Event
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}, MaxTurns: 1}).Run(context.Background(), "write then finish")
	if answer != "" || requests != 1 || err == nil || !strings.Contains(err.Error(), "TURN_BUDGET") || !strings.Contains(err.Error(), "1 successful") || !strings.Contains(err.Error(), "retained") {
		t.Fatalf("answer=%q err=%v requests=%d", answer, err, requests)
	}
	content, readErr := os.ReadFile(file)
	if readErr != nil || string(content) != "created" {
		t.Fatal("completed operation was lost", readErr)
	}
	aborted := 0
	for _, e := range events {
		if e.Type == "aborted" {
			aborted++
		}
		if e.Type == "final" {
			t.Fatal("claimed final completion after budget exhaustion")
		}
	}
	if aborted != 1 {
		t.Fatalf("aborted events=%d", aborted)
	}
}

func TestProviderBudgetErrorCanResume(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	store, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "PROVIDER_BUDGET_TEMPORARILY_LIMITED", 429)
			return
		}
		reviewFinal(w, "ok")
	}))
	a := Agent{TaskID: "provider-budget", Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Store: store}}
	if _, err := a.Run(context.Background(), "test"); err == nil {
		t.Fatal("accepted rate limit")
	}
	state, err := LoadTaskState(store, a.TaskID)
	if err != nil || state.Status != "paused" || state.PauseReason != "interrupted" {
		t.Fatal(state.Status, state.PauseReason, err)
	}
	a.Resume = true
	if answer, err := a.Run(context.Background(), ""); err != nil || answer != "ok" {
		t.Fatal(answer, err)
	}
}
