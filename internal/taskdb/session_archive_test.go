package taskdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	session := s.SessionID
	q := "user question"
	a := "finished"
	note := "only in intermediate messages"
	s.Messages = []taskstate.Message{{Role: "user", Content: &q}, {Role: "assistant", Content: &note}, {Role: "assistant", Content: &a}}
	s.Status = "completed"
	s.Revision = 1
	s.CompletedSteps = 2
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i, m := range s.Messages {
		if err = db.insertEntry(tx, id, i, 0, m); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := db.encodeCheckpoint(tx, s, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE task_checkpoints SET payload=?, revision=1 WHERE task_id=?", raw, id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE tasks SET status='completed',step=2,reported_revision=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(map[string]any{"model": "test", "messages": s.Messages})
	m, err := db.encodeRequest(tx, session, id, req)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.Exec("INSERT INTO model_attempts(task_id,step_no,purpose,revision,input_refs,created_at) VALUES(?,2,'main',1,?,?)", id, m, now())
	if err != nil {
		t.Fatal(err)
	}
	aid, _ := res.LastInsertId()
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	page, err := db.ArchiveEntries(ctx, session, 0, 32)
	if err != nil || len(page) != 3 {
		t.Fatal(len(page), err)
	}
	bad := append([]sessionarchive.Record(nil), page...)
	bad[1].Message.Content = &a
	badRef, err := files.PutSegment(ctx, session, bad)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, badRef); err == nil {
		t.Fatal("discarded hot data on mismatched archive")
	}
	if h, e := db.ArchiveHead(ctx, session); e != nil || h != 0 {
		t.Fatal(h, e)
	}
	obj, err := files.PutSegment(ctx, session, page)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSegment(ctx, session, obj); err != nil {
		t.Fatal("publication not idempotent", err)
	}
	if err = db.PublishSegment(ctx, session, badRef); !errors.Is(err, ErrConflict) {
		t.Fatal("stale publication", err)
	}
	var size, residual int
	if err = db.QueryRow("SELECT archive_first IS NULL,artifact_id IS NOT NULL FROM entries WHERE task_id=? AND step_no=1", id).Scan(&size, &residual); err != nil || size != 0 || residual != 0 {
		t.Fatal("retained intermediate body", size, residual, err)
	}
	got, err := db.RuntimeCheckpoint(id)
	if err != nil || !reflect.DeepEqual(got.Messages, s.Messages) {
		t.Fatal("cold checkpoint", got.Messages, err)
	}
	answer, err := db.FinalAnswer(id)
	if err != nil || answer != a {
		t.Fatal("final projection", answer, err)
	}
	b, err := db.AttemptBody(aid)
	if err != nil || string(b) != string(req) {
		t.Fatal("exact replay", string(b), err)
	}
	ss, ord, through, err := db.ArchiveView(ctx, session)
	if err != nil || ss.ID != id || through != 3 {
		t.Fatal(ss.ID, through, err)
	}
	snap, err := files.WriteSnapshot(ctx, session, 1, []byte(`{"sample":true}`))
	if err != nil {
		t.Fatal(err)
	}
	ref := SnapshotRef{Object: snap, TaskID: id, TaskSeq: ord, Revision: s.Revision, Through: through}
	if err = db.PublishSnapshot(ctx, session, ref); err != nil {
		t.Fatal(err)
	}
	persisted, err := db.ArchiveSnapshot(ctx, session)
	if err != nil || persisted != ref {
		t.Fatal(persisted, err)
	}
	stale := ref
	stale.Revision = 0
	if err = db.PublishSnapshot(ctx, session, stale); !errors.Is(err, ErrConflict) {
		t.Fatal("stale snapshot", err)
	}
	next := id + "-2"
	if _, _, err = db.Submit(DefaultProjectID, session, next, next, "follow-up"); err != nil {
		t.Fatal(err)
	}
	_, tail, err := db.SessionTail(next)
	if err != nil || len(tail) != 3 || *tail[1].Message.Content != note {
		t.Fatal("session inheritance", tail, err)
	}
	delete(blobs, obj.Key)
	if _, err = db.RuntimeCheckpoint(id); err == nil {
		t.Fatal("accepted missing archive")
	}
	if _, err = db.RuntimeCheckpointWithMessages(id, 1, s.Messages); err != nil {
		t.Fatal("verified snapshot fast path", err)
	}
	corrupted := append([]taskstate.Message(nil), s.Messages...)
	corrupted[1].Content = &a
	if _, err = db.RuntimeCheckpointWithMessages(id, 1, corrupted); err == nil {
		t.Fatal("accepted corrupt snapshot")
	}
}

func TestMySQLRecoverOlderSnapshotAndCommittedTail(t *testing.T) {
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
	store := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/older-snapshot", Store: store}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("older-snap-%d", time.Now().UnixNano())
	goal := "original question"
	if _, _, err = db.Submit(DefaultProjectID, "", id, id, goal); err != nil {
		t.Fatal(err)
	}
	s, err := db.RuntimeCheckpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	write := func() {
		tx, e := db.Begin()
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback()
		if s.Revision == 2 {
			if e = db.insertEntry(tx, s.ID, 1, 0, s.Messages[1]); e != nil {
				t.Fatal(e)
			}
		}
		raw, e := db.encodeCheckpoint(tx, s, false)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("UPDATE task_checkpoints SET payload=?,revision=? WHERE task_id=?", raw, s.Revision, id); e != nil {
			t.Fatal(e)
		}
		if _, e = tx.Exec("UPDATE tasks SET reported_revision=?,status=?,step=1,phase='tools' WHERE id=?", s.Revision, s.Status, id); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	s.Status = "running"
	s.Revision = 1
	s.Messages = []taskstate.Message{{Role: "user", Content: &goal}}
	write()
	previous := append([]taskstate.Message(nil), s.Messages...)
	page, e := db.ArchiveEntries(ctx, s.SessionID, 0, 32)
	if e != nil {
		t.Fatal(e)
	}
	obj, e := files.PutSegment(ctx, s.SessionID, page)
	if e != nil {
		t.Fatal(e)
	}
	if e = db.PublishSegment(ctx, s.SessionID, obj); e != nil {
		t.Fatal(e)
	}
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{{ID: "write", Type: "function", Function: taskstate.FunctionCall{Name: "send", Arguments: `{"text":"hello"}`}}}})
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1, Calls: []taskstate.Call{{ID: "write", Tool: "send", Status: "inflight", Attempts: 1, Arguments: json.RawMessage(`{"text":"hello"}`)}}}
	s.Revision = 2
	s.Status = "paused"
	s.PauseReason = "recovery"
	write()
	delete(store, obj.Key)
	restored, e := db.RuntimeCheckpointFromPreviousMessages(id, 1, previous)
	if e != nil || restored.Revision != 2 || restored.Status != "paused" || !restored.Blocked() || !reflect.DeepEqual(restored.Messages, s.Messages) {
		t.Fatal("older snapshot must not rewind pending side effects", restored.ID, e)
	}
	foreign := "untrusted text"
	previous[0].Content = &foreign
	if _, e = db.RuntimeCheckpointFromPreviousMessages(id, 1, previous); e == nil {
		t.Fatal("accepted foreign message without evidence")
	}
	if _, e = db.RuntimeCheckpointFromPreviousMessages(id, 3, previous); !errors.Is(e, ErrConflict) {
		t.Fatal("accepted future snapshot", e)
	}
}

type countingArchiveReader struct {
	*sessionarchive.Files
	snapshots int
	segments  int
}

func (r *countingArchiveReader) ReadSnapshot(ctx context.Context, session string, o sessionarchive.Object) ([]byte, error) {
	r.snapshots++
	return r.Files.ReadSnapshot(ctx, session, o)
}
func (r *countingArchiveReader) ReadSegment(ctx context.Context, session string, o sessionarchive.Object) ([]sessionarchive.Record, error) {
	r.segments++
	return r.Files.ReadSegment(ctx, session, o)
}

func TestMySQLNewTaskInheritsFromOneVerifiedSnapshot(t *testing.T) {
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
	store := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/prior-task", Store: store}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("inherit-snap-%d", time.Now().UnixNano())
	first := "first task"
	if _, _, err = db.Submit(DefaultProjectID, "", id, id, first); err != nil {
		t.Fatal(err)
	}
	s, err := db.RuntimeCheckpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	session := s.SessionID
	messages := []taskstate.Message{{Role: "user", Content: &first}}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const steps = 12
	for i := 1; i <= steps; i++ {
		body := fmt.Sprintf("output %d", i)
		m := taskstate.Message{Role: "assistant", Content: &body}
		if err = db.insertEntry(tx, id, i, 0, m); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, m)
	}
	if _, err = tx.Exec("UPDATE tasks SET status='completed',step=?,reported_revision=1 WHERE id=?", steps, id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err := db.ArchiveEntries(ctx, session, 0, 100)
	if err != nil || len(page) != len(messages) {
		t.Fatal(len(page), err)
	}
	for _, row := range page {
		ref, e := files.PutSegment(ctx, session, []sessionarchive.Record{row})
		if e != nil {
			t.Fatal(e)
		}
		if e = db.PublishSegment(ctx, session, ref); e != nil {
			t.Fatal(e)
		}
	}
	through := page[len(page)-1].Seq
	// The extra system message must never be inherited. Only the coordinates
	// accepted by SessionTail and their immutable message hashes are reused.
	extra := "from an old prompt"
	view := SnapshotView{Session: session, Task: id, Revision: 1, Through: through, Messages: append([]taskstate.Message{{Role: "system", Content: &extra}}, messages...)}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	o, err := files.WriteSnapshot(ctx, session, 1<<32|1, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.PublishSnapshot(ctx, session, SnapshotRef{TaskID: id, TaskSeq: 1, Revision: 1, Through: through, Object: o}); err != nil {
		t.Fatal(err)
	}
	next := id + "-next"
	if _, _, err = db.Submit(DefaultProjectID, session, next, next, "follow up"); err != nil {
		t.Fatal(err)
	}
	reader := &countingArchiveReader{Files: &sessionarchive.Files{Root: t.TempDir(), Prefix: files.Prefix, Store: store}}
	db.SetArchiveReader(reader)
	_, tail, err := db.SessionTail(next)
	if err != nil || len(tail) != len(messages) || reader.snapshots != 1 || reader.segments != 0 {
		t.Fatalf("inherited %d messages, snapshot reads %d, segment reads %d, err %v", len(tail), reader.snapshots, reader.segments, err)
	}
	for i, r := range tail {
		if r.TaskID != id || r.Seq != page[i].Seq || !reflect.DeepEqual(r.Message, messages[i]) {
			t.Fatalf("invalid inherited entry %d: %+v", i, r)
		}
	}
	// A corrupt/missing snapshot on a cold node must fall back to the originals.
	delete(store, o.Key)
	reader = &countingArchiveReader{Files: &sessionarchive.Files{Root: t.TempDir(), Prefix: files.Prefix, Store: store}}
	db.SetArchiveReader(reader)
	_, tail, err = db.SessionTail(next)
	if err != nil || len(tail) != len(messages) || reader.segments != len(messages) {
		t.Fatal(len(tail), reader.segments, err)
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

// A COS 404 on a confirmed published dependency is a storage error. It must
// never open the branch that replans from an older snapshot.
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
	msg := []byte("confirmed summary")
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
	if _, e = tx.Exec("INSERT INTO context_views(session_id,version,covered_through_seq,summary,memory_view) VALUES(?,1,1,?,'')", state.SessionID, sha); e != nil {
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
	// Destroy only this in-memory test store and read from a distinct empty local disk.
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
	_, _, e = db.SessionTail(id)
	if !errors.Is(e, ErrPublishedContentUnavailable) || errors.Is(e, sessionarchive.ErrContentUnavailable) {
		t.Fatal("summary downgraded", e)
	}
}
