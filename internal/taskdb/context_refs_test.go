package taskdb

import (
	"fmt"
	"os"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestMySQLInheritClosedPartOfInterruptedTask(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires isolated MySQL")
	}
	db, err := openMySQL(dsn, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, status := range []string{"failed", "cancelled"} {
		id := fmt.Sprintf("history-cut-%d", time.Now().UnixNano())
		next := id + "-next"
		if _, _, err = db.Submit(DefaultProjectID, "", id, id, "first"); err != nil {
			t.Fatal(err)
		}
		first, err := db.Task(id)
		if err != nil {
			t.Fatal(err)
		}
		msgs := []struct {
			step, pos  int
			role, text string
		}{
			{0, 0, "user", "first"},
			{1, 0, "assistant", "closed"},
			{1, -1, "user", "never-answered"},
			{2, 0, "assistant", "unclosed tool"},
		}
		var recs []sessionarchive.Record
		for i, m := range msgs {
			text := m.text
			recs = append(recs, sessionarchive.Record{
				Seq:      int64(i + 1),
				TaskID:   id,
				Step:     m.step,
				Position: m.pos,
				Message:  taskstate.Message{Role: m.role, Content: &text},
			})
		}
		if err = db.logs.AppendCommitted(first.SessionID, 0, recs); err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec("UPDATE sessions SET committed_seq=? WHERE id=?", len(recs), first.SessionID); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err = tx.Exec("UPDATE tasks SET phase='tools',step=2,closed_step=1,first_seq=1,last_seq=?,status=? WHERE id=?", len(recs), status, id); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if _, _, err = db.Submit(DefaultProjectID, first.SessionID, next, next, "second"); err != nil {
			t.Fatal(err)
		}
		_, tail, err := db.SessionTail(next)
		if err != nil || len(tail) != 2 || *tail[0].Message.Content != "first" || *tail[1].Message.Content != "closed" {
			t.Fatalf("bad terminal prefix: %v %v", tail, err)
		}
		if _, truncated, e := db.sessionTail(next, 10000, 1); e == nil || len(truncated) != 0 {
			t.Fatal("oversize history silently truncated", truncated, e)
		}
	}
}
