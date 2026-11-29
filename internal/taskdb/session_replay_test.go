package taskdb

import (
	"bytes"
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
)

func TestMySQLReplaySessionAcrossArchiveBoundary(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL database")
	}
	db, err := openMySQL(dsn, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	objs := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "unit/replay", Store: objs}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("replay-%d", time.Now().UnixNano())
	if _, _, err = db.Submit(DefaultProjectID, "", id, id, "begin"); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(id)
	if err != nil {
		t.Fatal(err)
	}
	session := task.SessionID
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Submit creates the initial checkpoint; insertEntry is idempotent if it also wrote the first entry.
	question := "begin"
	if err = db.insertEntry(tx, id, 0, 0, taskstate.Message{Role: "user", Content: &question}); err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 35; step++ {
		content := fmt.Sprintf("entry %d", step)
		if err = db.insertEntry(tx, id, step, 0, taskstate.Message{Role: "assistant", Content: &content}); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := db.ArchiveEntries(ctx, session, 0, 12)
	if err != nil || len(page) != 12 {
		t.Fatal(len(page), err)
	}
	obj, err := files.PutSegment(ctx, session, page)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 3, 0, &b); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&b)
	for seq := 3; seq <= 36; seq++ {
		var r sessionarchive.Record
		if err = dec.Decode(&r); err != nil {
			t.Fatal(seq, err)
		}
		if r.Seq != int64(seq) || r.TaskID != id || r.Step != seq-1 || r.Message.Content == nil || *r.Message.Content != fmt.Sprintf("entry %d", seq-1) {
			t.Fatal(seq, r)
		}
	}
	if dec.More() {
		t.Fatal("unexpected trailing record")
	}
	b.Reset()
	if err = db.WriteSessionLog(ctx, "wrong-project", session, 1, 1, &b); !errors.Is(err, sql.ErrNoRows) || b.Len() != 0 {
		t.Fatal(err, b.Len())
	}
	delete(objs, obj.Key)
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 13, 13, &b); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 12, 12, &b); err == nil || b.Len() != 0 {
		t.Fatal("missing cold records must fail", err, b.Len())
	}
}
