package taskdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type archiveTestObjects map[string][]byte

func (a archiveTestObjects) Put(_ context.Context, k string, b []byte) error {
	a[k] = append([]byte(nil), b...)
	return nil
}
func (a archiveTestObjects) Get(_ context.Context, k string) ([]byte, error) {
	b, ok := a[k]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func TestMySQLArchivePublicationAndFrozenInputs(t *testing.T) {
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
	blobs := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/archive", Store: blobs}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("archive-%d", time.Now().UnixNano())
	if _, _, err = db.Submit(DefaultProjectID, "", id, id, "user question"); err != nil {
		t.Fatal(err)
	}
	s, err := db.RuntimeCheckpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Claim(s, "owner"); err != nil {
		t.Fatal(err)
	}
	session := s.SessionID
	q := "user question"
	note := "only in intermediate messages"
	a := "finished"
	// Step 1: assistant intermediate message
	s.Messages = []taskstate.Message{{Role: "user", Content: &q}, {Role: "assistant", Content: &note}}
	s.Status = "running"
	s.Revision = 1
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1}
	if err = db.SaveRuntime(&s, "owner", nil, false); err != nil {
		t.Fatal(err)
	}
	// Step 2: final completed answer
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", Content: &a})
	s.MessageSeqs = append(s.MessageSeqs, 0)
	s.CurrentStep = nil
	s.CompletedSteps = 2
	s.Status = "completed"
	s.Revision = 2
	if err = db.SaveRuntime(&s, "owner", nil, false); err != nil {
		t.Fatal(err)
	}

	page, err := files.ReadActive(session, 3)
	if err != nil || len(page) != 3 {
		t.Fatal(len(page), err)
	}
	// Reject segment extending past committed_seq.
	bad := append([]sessionarchive.Record(nil), page...)
	bad = append(bad, sessionarchive.Record{Seq: 4, TaskID: id, Step: 3, Message: taskstate.Message{Role: "assistant", Content: &a}})
	badRef, _, err := files.PutSegment(ctx, session, bad)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, badRef); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted segment beyond committed_seq", err)
	}
	if h, e := db.ArchiveHead(ctx, session); e != nil || h != 0 {
		t.Fatal(h, e)
	}
	obj, raw, err := files.PutSegment(ctx, session, page)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal("publication not idempotent", err)
	}
	if err = files.CommitSealedSegment(session, obj, raw); err != nil {
		t.Fatal(err)
	}
	got, err := db.RuntimeCheckpoint(id)
	if err != nil || !reflect.DeepEqual(got.Messages, s.Messages) {
		t.Fatal("cold checkpoint", got.Messages, err)
	}
	answer, err := db.FinalAnswer(id)
	if err != nil || answer != a {
		t.Fatal("final projection", answer, err)
	}
	next := id + "-2"
	if _, _, err = db.Submit(DefaultProjectID, session, next, next, "follow-up"); err != nil {
		t.Fatal(err)
	}
	_, tail, err := db.SessionTail(next)
	if err != nil || len(tail) != 3 || *tail[1].Message.Content != note {
		t.Fatal("session inheritance", tail, err)
	}
	// Remove COS segment -> local sealed cache still serves RuntimeCheckpoint offline.
	delete(blobs, obj.Key)
	if _, err = db.RuntimeCheckpoint(id); err != nil {
		t.Fatal("local sealed cache must remain usable when COS is unavailable", err)
	}
	// Remove local sealed cache as well -> missing both local and COS must fail.
	localSeg := filepath.Join(files.Root, "sessions", taskstate.Hash([]byte(session)), "sealed_00000000000000000001_00000000000000000003.jsonl")
	if err := os.Remove(localSeg); err != nil {
		t.Fatal(err)
	}
	if _, err = db.RuntimeCheckpoint(id); err == nil {
		t.Fatal("accepted missing local sealed cache and COS segment")
	}
}

func TestMySQLArchiveScanLock(t *testing.T) {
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
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	ok, err := db.WithArchiveScanLock(run, func(context.Context) error {
		second, e := db.WithArchiveScanLock(ctx, func(context.Context) error { t.Fatal("concurrent scanner entered"); return nil })
		if e != nil || second {
			t.Fatal(second, e)
		}
		cancel()
		return run.Err()
	})
	if !ok || !errors.Is(err, context.Canceled) {
		t.Fatal(ok, err)
	}
	ok, err = db.WithArchiveScanLock(ctx, func(context.Context) error { return nil })
	if !ok || err != nil {
		t.Fatal("lock leaked after cancellation", ok, err)
	}
}

// A COS 404 on a confirmed published spilled object is a storage error, never
// an ordinary lost tail.
func TestMySQLPublishedContentCannotBeTreatedAsLostTail(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires disposable MySQL")
	}
	db, e := openMySQL(dsn, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx := context.Background()
	store := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/missing-dependency", Store: store}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("published-loss-%d", time.Now().UnixNano())
	if _, _, e = db.Submit(DefaultProjectID, "", id, "", "question"); e != nil {
		t.Fatal(e)
	}
	state, e := db.RuntimeCheckpoint(id)
	if e != nil {
		t.Fatal(e)
	}
	msg := []byte("confirmed large payload")
	sha := taskstate.Hash(msg)
	tx, e := db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	private, e := db.objectBytes(tx, id, msg)
	if e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if e = files.ArchiveContents(ctx, []string{sha}); e != nil {
		t.Fatal(e)
	}
	if e = db.MarkContentArchived(ctx, state.SessionID, []string{sha}); e != nil {
		t.Fatal(e)
	}
	clear(store)
	db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: files.Prefix, Store: store})
	tx, e = db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	_, e = refBytes(db.content, tx, id, private)
	if !errors.Is(e, ErrPublishedContentUnavailable) || errors.Is(e, sessionarchive.ErrContentUnavailable) {
		t.Fatal("frozen object downgraded", e)
	}
	tx.Rollback()
}
