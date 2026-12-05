package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
	"github.com/go-sql-driver/mysql"
)

// A global queue must be tested against its own database, so another test's
// pending tasks cannot be claimed. The DSN opts in to creating a sibling DB.
func isolatedQueueDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TASKDB_MIGRATION_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set TASKDB_MIGRATION_TEST_MYSQL_DSN for isolated queue tests")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("qa_taskqueue_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	return cfg.FormatDSN()
}

func TestMySQLQueueLeaseAndGuidance(t *testing.T) {
	dsn := isolatedQueueDSN(t)
	home := t.TempDir()
	a, err := openMySQL(dsn, home)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := openMySQL(dsn, home)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const id = "task-one"
	if _, _, err = a.SubmitOrSteer(DefaultProjectID, "", id, "req-1", "goal"); err != nil {
		t.Fatal(err)
	}
	row, err := b.Task(id)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	type outcome struct {
		l   Lease
		err error
	}
	start := make(chan struct{})
	result := make(chan outcome, 2)
	for i, db := range []*DB{a, b} {
		go func() {
			<-start
			l, e := db.ClaimNext(ctx, fmt.Sprint("worker", i), time.Minute)
			result <- outcome{l, e}
		}()
	}
	close(start)
	won, lost := <-result, <-result
	if won.err != nil {
		won, lost = lost, won
	}
	if won.err != nil || won.l.TaskID != id || !errors.Is(lost.err, sql.ErrNoRows) {
		t.Fatalf("competing workers: %+v / %+v", won, lost)
	}
	first := won.l
	if err = a.RenewLease(ctx, first, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Move only the database deadline to simulate a lost worker deterministically.
	if _, err = a.Exec("UPDATE tasks SET lease_until=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if err = a.RenewLease(ctx, first, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired renewal: %v", err)
	}
	next, err := b.ClaimNext(ctx, "new-owner", time.Minute)
	if err != nil || next.Epoch != first.Epoch+1 || next.Owner == first.Owner || next.TaskID != id {
		t.Fatal(next, err)
	}
	if err = a.Release(id, first.Owner); err != nil {
		t.Fatal(err)
	}
	if err = b.CheckLease(ctx, next); err != nil {
		t.Fatalf("old worker revoked new grant: %v", err)
	}
	if err = a.FailLease(ctx, first, "old error"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale failure: %v", err)
	}

	for i := range 2 {
		got, replay, e := b.SubmitOrSteer(DefaultProjectID, row.SessionID, "new-task-id", "req-2", "limit report to south")
		if e != nil || got != id || replay != (i == 1) {
			t.Fatal(got, replay, e)
		}
	}
	if _, _, e := a.SubmitOrSteer(DefaultProjectID, row.SessionID, "another", "req-2", "changed"); !errors.Is(e, ErrConflict) {
		t.Fatal("mismatched replay", e)
	}
	pending, err := a.PendingSteering(id)
	if err != nil || len(pending) != 1 || pending[0].Text != "limit report to south" {
		t.Fatal(pending, err)
	}
	s, err := b.RuntimeCheckpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	s.Revision++
	s.Status = "completed"
	if err = b.SaveRuntime(&s, next.Owner, nil, false); !errors.Is(err, ErrPendingSteering) {
		t.Fatalf("unread guidance was lost: %v", err)
	}
	control := Control{ID: "decision-after-cancel", TaskID: id, Kind: "approval", Payload: []byte("{}")}
	if err = b.RequestOwned(next.Owner, control); err != nil {
		t.Fatal(err)
	}
	if err = a.RequestOwned(first.Owner, control); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale control write %v", err)
	}
	if err = a.Claim(s, "direct"); err == nil {
		t.Fatal("named-lock owner took a lease")
	}
	if err = a.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if err = a.Decide(control.ID, id, "approve"); !errors.Is(err, ErrDispatchCancelled) {
		t.Fatalf("approval after cancel: %v", err)
	}
	if err = b.FailLease(ctx, next, "preflight stopped"); err != nil {
		t.Fatal(err)
	}
	final, err := b.RuntimeCheckpoint(id)
	if err != nil || final.Status != "cancelled" {
		t.Fatal(final.Status, err)
	}

	for _, decideFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("decide-first-%v", decideFirst), func(t *testing.T) {
			id := fmt.Sprintf("approval-wake-%v", decideFirst)
			if _, _, err := a.SubmitOrSteer(DefaultProjectID, "", id, id, "approval wake"); err != nil {
				t.Fatal(err)
			}
			l, err := b.ClaimNext(ctx, "worker", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			s, err := a.RuntimeCheckpoint(id)
			if err != nil {
				t.Fatal(err)
			}
			s.Revision++
			s.Status = "paused"
			s.PauseReason = "approval"
			s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "c1", Tool: "write_file", Arguments: json.RawMessage(`{}`), Status: "pending"}}}
			if err = b.SaveRuntime(&s, l.Owner, nil, false); err != nil {
				t.Fatal(err)
			}
			control := Control{ID: id + "-approve", TaskID: id, Step: 1, Kind: "approval", Payload: []byte(`{"call_id":"c1"}`)}
			if err = b.RequestOwned(l.Owner, control); err != nil {
				t.Fatal(err)
			}
			if _, err = a.ClaimResolution(ctx, id); !errors.Is(err, ErrSessionBusy) {
				t.Fatal("resolve must not preempt a live worker", err)
			}
			if err = a.EnqueueResume(id); !errors.Is(err, ErrSessionBusy) {
				t.Fatal("resume must not revoke a live worker", err)
			}
			if decideFirst {
				if err = a.Decide(control.ID, id, "approve"); err != nil {
					t.Fatal(err)
				}
				if err = b.Release(id, l.Owner); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = b.Release(id, l.Owner); err != nil {
					t.Fatal(err)
				}
				if _, err = a.ClaimNext(ctx, "should-stay-asleep", time.Minute); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("unanswered pause became runnable: %v", err)
				}
				if err = a.Decide(control.ID, id, "approve"); err != nil {
					t.Fatal(err)
				}
			}
			next, err := b.ClaimNext(ctx, "next", time.Minute)
			if err != nil || next.TaskID != id {
				t.Fatal(next, err)
			}
			s.Revision++
			s.Status = "running"
			s.CurrentStep.Calls[0].Status = "done"
			s.CurrentStep.Calls[0].Result = &tool.Response{ProtocolVersion: 1, CallID: "c1", OK: true, Result: json.RawMessage(`{"ok":true}`)}
			if err = a.SaveRuntime(&s, l.Owner, nil, false); err == nil {
				t.Fatal("stale owner committed")
			}
			if err = b.SaveRuntime(&s, next.Owner, nil, false); err != nil {
				t.Fatal(err)
			}
			applied, err := a.Control(control.ID)
			if err != nil || !applied.Applied {
				t.Fatal(applied, err)
			}
			if err = b.FailLease(ctx, next, "end test"); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("killed-after-pause-before-control", func(t *testing.T) {
		id := "paused-no-control"
		if _, _, err := a.SubmitOrSteer(DefaultProjectID, "", id, id, "approve tool"); err != nil {
			t.Fatal(err)
		}
		l, err := a.ClaimNext(ctx, "first", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		s, err := b.RuntimeCheckpoint(id)
		if err != nil {
			t.Fatal(err)
		}
		s.Status = "paused"
		s.PauseReason = "approval"
		s.Revision++
		if err = a.SaveRuntime(&s, l.Owner, nil, false); err != nil {
			t.Fatal(err)
		}
		if _, err = a.Exec("UPDATE tasks SET lease_until=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		next, err := b.ClaimNext(ctx, "second", time.Minute)
		if err != nil || next.TaskID != id || next.Epoch != 2 {
			t.Fatal(next, err)
		}
		check, err := a.RuntimeCheckpoint(id)
		if err != nil || check.PauseReason != "approval" {
			t.Fatal(check, err)
		}
	})

	t.Run("queue-skips-active-direct-claim", func(t *testing.T) {
		const id = "legacy-direct"
		if _, _, err := a.Submit(DefaultProjectID, "", id, id, "direct"); err != nil {
			t.Fatal(err)
		}
		s, err := a.RuntimeCheckpoint(id)
		if err != nil {
			t.Fatal(err)
		}
		if err = a.Claim(s, "legacy"); err != nil {
			t.Fatal(err)
		}
		if _, err = b.ClaimNext(ctx, "queue", time.Minute); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("queued row already has a direct owner", err)
		}
		s.Status = "running"
		s.Revision++
		if err = a.SaveRuntime(&s, "legacy", nil, false); err != nil {
			t.Fatal(err)
		}
		if _, err = b.ClaimNext(ctx, "queue", time.Minute); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("running direct job reclaimed", err)
		}
	})
}

func TestMySQLQueuedFollowupWaitsForDurablePredecessor(t *testing.T) {
	dsn := isolatedQueueDSN(t)
	ctx := context.Background()
	store := archiveTestObjects{}
	open := func() (*DB, *sessionarchive.Files) {
		home := t.TempDir()
		db, err := openMySQL(dsn, home)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		f := &sessionarchive.Files{Root: home, Store: store, Prefix: "qa/queue-gate"}
		db.SetArchiveReader(f)
		return db, f
	}
	src, files := open()
	cold, _ := open()
	const id = "predecessor"
	const followup = "followup"
	const question = "first question"
	const next = "follow-up question"
	const answer = "first answer"
	if _, _, err := src.Submit(DefaultProjectID, "", id, id, question); err != nil {
		t.Fatal(err)
	}
	l, err := src.ClaimNext(ctx, "prior-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s, err := src.RuntimeCheckpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	q, a := question, answer
	s.Messages = []taskstate.Message{{Role: "user", Content: &q}, {Role: "assistant", Content: &a}}
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1}
	s.Revision++
	s.Status = "running"
	s.Memory.Notes = "auxiliary state to upload"
	// Large tool output is stored locally first (archived=0) and uploaded via background archiver.
	bulk := []byte("bulk")
	ref := taskstate.Object{ID: taskstate.Hash(bulk), Kind: "tool_result", Size: len(bulk)}
	s.Objects = []taskstate.Object{ref}
	if err = src.SaveRuntime(&s, l.Owner, map[string]RuntimeObject{ref.ID: {Object: ref, Step: 1, Data: bulk}}, false); err != nil {
		t.Fatal(err)
	}
	s.CurrentStep = nil
	s.CompletedSteps = 1
	s.Status = "completed"
	s.Revision++
	if err = src.SaveRuntime(&s, l.Owner, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err = src.Submit(DefaultProjectID, l.SessionID, followup, followup, next); err != nil {
		t.Fatal(err)
	}
	blocked := func() {
		t.Helper()
		if x, e := cold.ClaimNext(ctx, "cold", time.Minute); !errors.Is(e, sql.ErrNoRows) {
			t.Fatalf("claimed before predecessor was durable: %+v %v", x, e)
		}
	}
	blocked()
	waiting, err := cold.Task(followup)
	if err != nil || waiting.Error == "" || waiting.Status != "queued" {
		t.Fatalf("archive wait was not visible: %+v %v", waiting, err)
	}
	page, err := files.ReadActive(l.SessionID, 2)
	if err != nil || len(page) != 2 {
		t.Fatal(len(page), err)
	}
	part, raw, err := files.PutSegment(ctx, l.SessionID, page)
	if err != nil {
		t.Fatal(err)
	}
	if err = src.PublishSegment(ctx, l.SessionID, part); err != nil {
		t.Fatal(err)
	}
	if err = files.CommitSealedSegment(l.SessionID, part, raw); err != nil {
		t.Fatal(err)
	}
	blocked()
	deps, err := src.PendingContent(ctx, l.SessionID, 32)
	if err != nil || len(deps) == 0 {
		t.Fatal(deps, err)
	}
	if err = files.ArchiveContents(ctx, deps); err != nil {
		t.Fatal(err)
	}
	if err = src.MarkContentArchived(ctx, l.SessionID, deps); err != nil {
		t.Fatal(err)
	}
	claim, err := cold.ClaimNext(ctx, "cold", time.Minute)
	if err != nil || claim.TaskID != followup || claim.Goal != next {
		t.Fatal(claim, err)
	}

	running, err := cold.Task(followup)
	if err != nil || running.Error != "" || running.Status != "running" {
		t.Fatalf("stale archive wait after claim: %+v %v", running, err)
	}
	_, prior, err := cold.SessionTail(followup)
	if err != nil || len(prior) != 2 || *prior[0].Message.Content != question || *prior[1].Message.Content != answer {
		t.Fatal(prior, err)
	}
}
