package taskdb

import (
	"context"
	"encoding/json"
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
	ss, ord, through, err := db.ArchiveView(ctx, session)
	if err != nil || ss.ID != id || through != 3 {
		t.Fatal(ss.ID, through, err)
	}
	snap, err := files.WriteSnapshot(ctx, session, 2, []byte(`{"sample":true}`))
	if err != nil {
		t.Fatal(err)
	}
	ref := SnapshotRef{Object: snap, TaskID: id, TaskSeq: ord, Revision: s.Revision, Through: through}
	oldSnap, err := db.PublishSnapshot(ctx, session, ref)
	if err != nil || oldSnap != (SnapshotRef{}) {
		t.Fatal(oldSnap, err)
	}
	persisted, err := db.ArchiveSnapshot(ctx, session)
	if err != nil || persisted != ref {
		t.Fatal(persisted, err)
	}
	// Reject revision=0 snapshot publication.
	stale := ref
	stale.Revision = 0
	if _, err = db.PublishSnapshot(ctx, session, stale); err == nil {
		t.Fatal("accepted revision=0 snapshot")
	}
	// Queued follow-up task at revision=0 must NOT replace ArchiveView or snapshot.
	next := id + "-2"
	if _, _, err = db.Submit(DefaultProjectID, session, next, next, "follow-up"); err != nil {
		t.Fatal(err)
	}
	viewAfterQueue, _, _, err := db.ArchiveView(ctx, session)
	if err != nil || viewAfterQueue.ID != id {
		t.Fatalf("queued revision-0 task hijacked ArchiveView: %s, err=%v", viewAfterQueue.ID, err)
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
	if _, err = db.RuntimeCheckpointWithMessages(id, 2, s.Messages, s.MessageSeqs); err != nil {
		t.Fatal("verified snapshot fast path", err)
	}
	if _, err = db.RuntimeCheckpointWithMessages(id, 2, s.Messages, []int64{99, 2, 3}); err == nil {
		t.Fatal("accepted mismatched snapshot sequences")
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
	if err = db.Claim(s, "owner"); err != nil {
		t.Fatal(err)
	}
	s.Status = "running"
	s.Revision = 1
	s.Messages = []taskstate.Message{{Role: "user", Content: &goal}}
	if err = db.SaveRuntime(&s, "owner", nil, false); err != nil {
		t.Fatal(err)
	}
	previous := append([]taskstate.Message(nil), s.Messages...)
	prevSeqs := append([]int64(nil), s.MessageSeqs...)
	page, e := files.ReadActive(s.SessionID, 1)
	if e != nil || len(page) != 1 {
		t.Fatal(page, e)
	}
	obj, raw, e := files.PutSegment(ctx, s.SessionID, page)
	if e != nil {
		t.Fatal(e)
	}
	if e = db.PublishSegment(ctx, s.SessionID, obj); e != nil {
		t.Fatal(e)
	}
	if e = files.CommitSealedSegment(s.SessionID, obj, raw); e != nil {
		t.Fatal(e)
	}
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{{ID: "write", Type: "function", Function: taskstate.FunctionCall{Name: "send", Arguments: `{"text":"hello"}`}}}})
	s.MessageSeqs = append(s.MessageSeqs, 0)
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1, Calls: []taskstate.Call{{ID: "write", Tool: "send", Status: "inflight", Attempts: 1, Arguments: json.RawMessage(`{"text":"hello"}`)}}}
	s.Revision = 2
	s.Status = "paused"
	s.PauseReason = "recovery"
	if e = db.SaveRuntime(&s, "owner", nil, false); e != nil {
		t.Fatal(e)
	}
	delete(store, obj.Key)
	restored, e := db.RuntimeCheckpointFromPreviousMessages(id, 1, previous, prevSeqs)
	if e != nil || restored.Revision != 2 || restored.Status != "paused" || !restored.Blocked() || !reflect.DeepEqual(restored.Messages, s.Messages) {
		t.Fatal("older snapshot must not rewind pending side effects", restored.ID, e)
	}
	if _, e = db.RuntimeCheckpointFromPreviousMessages(id, 3, previous, prevSeqs); !errors.Is(e, ErrConflict) {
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
	seqs := []int64{1}
	recs := []sessionarchive.Record{{Seq: 1, TaskID: id, Step: 0, Position: 0, Message: messages[0]}}
	const steps = 12
	for i := 1; i <= steps; i++ {
		body := fmt.Sprintf("output %d", i)
		m := taskstate.Message{Role: "assistant", Content: &body}
		messages = append(messages, m)
		seqs = append(seqs, int64(i+1))
		recs = append(recs, sessionarchive.Record{Seq: int64(i + 1), TaskID: id, Step: i, Position: 0, Message: m})
	}
	if err = files.AppendCommitted(session, 0, recs); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE sessions SET committed_seq=? WHERE id=?", len(recs), session); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE tasks SET status='completed',step=?,closed_step=?,reported_revision=1,first_seq=1,last_seq=? WHERE id=?", steps, steps, len(recs), id); err != nil {
		t.Fatal(err)
	}
	for _, row := range recs {
		ref, _, e := files.PutSegment(ctx, session, []sessionarchive.Record{row})
		if e != nil {
			t.Fatal(e)
		}
		if e = db.PublishSegment(ctx, session, ref); e != nil {
			t.Fatal(e)
		}
	}
	through := recs[len(recs)-1].Seq
	extra := "from an old prompt"
	view := SnapshotView{
		Session:     session,
		Task:        id,
		Revision:    1,
		Through:     through,
		Messages:    append([]taskstate.Message{{Role: "system", Content: &extra}}, messages...),
		MessageSeqs: append([]int64{0}, seqs...),
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	o, err := files.WriteSnapshot(ctx, session, 1<<32|1, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.PublishSnapshot(ctx, session, SnapshotRef{TaskID: id, TaskSeq: 1, Revision: 1, Through: through, Object: o}); err != nil {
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
		if r.TaskID != id || r.Seq != recs[i].Seq || !reflect.DeepEqual(r.Message, messages[i]) {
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
	if _, e = tx.Exec("UPDATE sessions SET summary_version=1,summary_covered_seq=1,summary_ref=?,memory_ref='' WHERE id=?", sha, state.SessionID); e != nil {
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
	_, _, e = db.SessionTail(id)
	if !errors.Is(e, ErrPublishedContentUnavailable) || errors.Is(e, sessionarchive.ErrContentUnavailable) {
		t.Fatal("summary downgraded", e)
	}
}
