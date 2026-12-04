package taskdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	question := "begin"
	recs := []sessionarchive.Record{{Seq: 1, TaskID: id, Step: 0, Position: 0, Message: taskstate.Message{Role: "user", Content: &question}}}
	for step := 1; step <= 35; step++ {
		content := fmt.Sprintf("entry %d", step)
		recs = append(recs, sessionarchive.Record{Seq: int64(step + 1), TaskID: id, Step: step, Position: 0, Message: taskstate.Message{Role: "assistant", Content: &content}})
	}
	if err = files.AppendCommitted(session, 0, recs); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE sessions SET committed_seq=? WHERE id=?", len(recs), session); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE tasks SET first_seq=1,last_seq=? WHERE id=?", len(recs), id); err != nil {
		t.Fatal(err)
	}
	page := recs[:12]
	obj, raw, err := files.PutSegment(ctx, session, page)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal(err)
	}
	if err = files.CommitSealedSegment(session, obj, raw); err != nil {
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
	// Remove COS segment: hot WAL (seq 13) and local sealed cache (seq 12) remain readable offline.
	delete(objs, obj.Key)
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 13, 13, &b); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 12, 12, &b); err != nil {
		t.Fatal("archived records still have valid local sealed cache", err)
	}
	// Remove local sealed cache as well -> missing both local and COS must fail.
	localSeg := filepath.Join(files.Root, "sessions", taskstate.Hash([]byte(session)), "sealed_00000000000000000001_00000000000000000012.jsonl")
	if err := os.Remove(localSeg); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err = db.WriteSessionLog(ctx, DefaultProjectID, session, 12, 12, &b); err == nil || b.Len() != 0 {
		t.Fatal("missing cold records must fail", err, b.Len())
	}
}
