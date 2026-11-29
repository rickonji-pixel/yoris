package taskdb

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"fmt"
	"os"
	"testing"
	"time"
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
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		msgs := []struct {
			step, pos  int
			role, text string
		}{{1, 0, "assistant", "closed"}, {1, -1, "user", "never-answered"}, {2, 0, "assistant", "unclosed tool"}}
		for _, m := range msgs {
			if err = db.insertEntry(tx, id, m.step, m.pos, taskstate.Message{Role: m.role, Content: &m.text}); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec("UPDATE tasks SET phase='tools',step=2,status=? WHERE id=?", status, id); err != nil {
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
		cut, pinned, err := db.SessionCut(context.Background(), next, 0, len(tail), tail[1].Message)
		if err != nil || pinned || cut != tail[1].Seq {
			t.Fatalf("bad cut: %v %v %v", cut, pinned, err)
		}
	}
}
