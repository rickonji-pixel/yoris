package taskdb

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestSQLiteHierarchyAndAdmission(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	checkHierarchy(t)
}

func TestMySQLHierarchyAndAdmission(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set TASKDB_TEST_MYSQL_DSN to a disposable MySQL 8.4 database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	checkHierarchy(t)
}

// Two independent pools simulate simultaneous HTTP submissions from separate servers.
func checkHierarchy(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	open := func() *DB {
		db, err := Open(home)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	d, other := open(), open()
	p := fmt.Sprintf("p%d", time.Now().UnixNano())
	s := p + "s"
	if err := d.CreateProject(p, "项目"); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateSession(p, s, "会话"); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateSession("missing-"+p, s+"missing", "无"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, _, err := d.Submit(DefaultProjectID, s, p+"wrong", "", "goal"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if err := d.Claim(taskstate.State{ID: p + "intruder", SessionID: s, Goal: "intruder", Status: "queued"}, "owner"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type result struct {
		id     string
		replay bool
		err    error
	}
	results := make(chan result, 2)
	for i, db := range []*DB{d, other} {
		go func() {
			<-start
			id, replay, err := db.Submit(p, s, fmt.Sprintf("%st%d", p, i), p+"once", "第一轮")
			results <- result{id, replay, err}
		}()
	}
	close(start)
	r1, r2 := <-results, <-results
	if r1.err != nil || r2.err != nil || r1.id != r2.id || r1.replay == r2.replay {
		t.Fatalf("concurrent replay: %+v %+v", r1, r2)
	}
	first := r1.id
	if _, _, err := d.Submit(p, s, p+"different", p+"once", "different"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err := d.Submit(DefaultProjectID, "", p+"different", p+"once", "第一轮"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, _, err := d.Submit(p, s, p+"second", p+"retry", "第二轮"); !errors.Is(err, ErrSessionBusy) {
		t.Fatal(err)
	}
	if err := d.Cancel(first); err != nil {
		t.Fatal(err)
	}
	stale := taskstate.State{Version: 3, ID: first, SessionID: s, Goal: "第一轮", Status: "queued"}
	if err := d.Claim(stale, "late"); !errors.Is(err, ErrConflict) {
		t.Fatalf("late claim: %v", err)
	}
	if d.IsMySQL() {
		state, err := d.RuntimeCheckpoint(first)
		if err != nil || state.Status != "cancelled" {
			t.Fatal(state.Status, err)
		}
	}
	// Losing a race must roll back its request key. Retrying it after the prior turn closes is valid.
	next, replayed, err := d.Submit(p, s, p+"second", p+"retry", "第二轮")
	if err != nil || replayed {
		t.Fatal(next, replayed, err)
	}
	list, err := other.ListSessionTasks(p, s)
	if err != nil || len(list) != 2 || list[0].ID != first || list[0].Status != "cancelled" || list[1].ProjectID != p || list[1].ID != next {
		t.Fatal(list, err)
	}
	if _, err := d.ListSessionTasks(DefaultProjectID, s); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if err := d.FailQueued(next, "startup error"); err != nil {
		t.Fatal(err)
	}
	c := Control{ID: p + "approval", TaskID: next, Kind: "approval", Step: 2, Binding: "绑定", Payload: []byte(`{"call_id":"abc"}`)}
	if err := d.Request(c); err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteApprovals(next, 2, "abc"); err != nil {
		t.Fatal(err)
	}
	saved, err := d.Control(c.ID)
	if err != nil || !saved.Applied {
		t.Fatal(saved, err)
	}
	// A failed task may be claimed before a new turn arrives. Its first
	// running checkpoint must still lose to that newer admission.
	restarting := taskstate.State{Version: 3, ID: next, SessionID: s, Status: "failed", Goal: "第二轮"}
	if err = d.Claim(restarting, "retry-owner"); err != nil {
		t.Fatal(err)
	}
	// Distinct request keys in the same session must still yield just one winner.
	start = make(chan struct{})
	for i, db := range []*DB{d, other} {
		go func() {
			<-start
			id := fmt.Sprintf("%sr%d", p, i)
			id, replay, err := db.Submit(p, s, id, id, "任务")
			results <- result{id, replay, err}
		}()
	}
	close(start)
	r1, r2 = <-results, <-results
	if r1.err != nil {
		r1, r2 = r2, r1
	}
	if r1.err != nil || !errors.Is(r2.err, ErrSessionBusy) {
		t.Fatalf("concurrent admission: %+v %+v", r1, r2)
	}
	restarting.Revision, restarting.Status = 1, "running"
	if d.mysql {
		err = d.SaveRuntime(&restarting, "retry-owner", nil, false)
	} else {
		err = d.ProjectWithCheckpoint(&restarting, "retry-owner", func() error { t.Fatal("stale turn overwrote its checkpoint"); return nil }, false)
	}
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("late failed-task restart: %v", err)
	}
	paused := taskstate.State{Version: 3, ID: r1.id, SessionID: s, Goal: "任务", Status: "queued"}
	if err := d.Claim(paused, "active"); err != nil {
		t.Fatal(err)
	}
	paused.Revision, paused.Status = 1, "paused"
	if d.mysql {
		err = d.SaveRuntime(&paused, "active", nil, false)
	} else {
		err = d.Project(paused, "active")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Release(paused.ID, "active"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = d.Submit(p, s, p+"later", "", "later"); !errors.Is(err, ErrSessionBusy) {
		t.Fatal(err)
	}
	if err = d.Cancel(paused.ID); err != nil {
		t.Fatal(err)
	}
	if task, err := d.Task(paused.ID); err != nil || task.Status != "cancelled" {
		t.Fatal(task, err)
	}
	original, replayed, err := d.Submit(p, "", p+"auto", p+"auto-key", "新会话")
	if err != nil || replayed {
		t.Fatal(original, replayed, err)
	}
	retry, replayed, err := other.Submit(p, "", p+"retryauto", p+"auto-key", "新会话")
	if err != nil || !replayed || retry != original {
		t.Fatal(retry, replayed, err)
	}
	if _, err := d.GetSession(p + "retryauto"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	latest, cursor, err := d.ListTaskPage(p, s, "", 2)
	if err != nil || len(latest) != 2 || latest[0].ID != next || latest[1].ID != paused.ID || cursor != next {
		t.Fatal(latest, cursor, err)
	}
	earlier, cursor, err := d.ListTaskPage(p, s, cursor, 2)
	if err != nil || len(earlier) != 1 || earlier[0].ID != first || cursor != "" {
		t.Fatal(earlier, cursor, err)
	}
	if _, _, err := d.ListTaskPage(p, s, original, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	projectTasks, cursor, err := d.ListTaskPage(p, "", "", 4)
	if err != nil || len(projectTasks) != 4 || cursor != "" {
		t.Fatal(projectTasks, cursor, err)
	}
	if _, _, err = d.ListTaskPage(DefaultProjectID, "", first, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}

	// Two independent clients submit success and cancellation in both orders.
	// Only the first terminal outcome is published, including after reconnect.
	for _, cancelFirst := range []bool{false, true} {
		id := fmt.Sprintf("%s-final-%t", p, cancelFirst)
		if _, _, err := d.Submit(p, "", id, "", "final"); err != nil {
			t.Fatal(err)
		}
		row, err := d.Task(id)
		if err != nil {
			t.Fatal(err)
		}
		state := taskstate.State{Version: 3, ID: id, SessionID: row.SessionID, Status: "queued", Goal: "final"}
		if err := d.Claim(state, "final-owner"); err != nil {
			t.Fatal(err)
		}
		if cancelFirst {
			if err := other.Cancel(id); err != nil {
				t.Fatal(err)
			}
		}
		state.Status, state.Revision = "completed", 1
		if d.IsMySQL() {
			err = d.SaveRuntime(&state, "final-owner", nil, false)
		} else {
			err = d.ProjectWithCheckpoint(&state, "final-owner", func() error {
				if cancelFirst {
					t.Fatal("rejected completion rewrote local snapshot")
				}
				return nil
			}, false)
		}
		if cancelFirst {
			if !errors.Is(err, ErrCompletionCancelled) {
				t.Fatalf("final save after cancel: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if err := other.Cancel(id); err != nil {
			t.Fatal(err)
		}
		cancelled, err := other.Cancelled(id)
		if err != nil || cancelled != cancelFirst {
			t.Fatalf("cancel decision recorded=%t, want %t: %v", cancelled, cancelFirst, err)
		}
		if err := d.Release(id, "final-owner"); err != nil {
			t.Fatal(err)
		}
		want := "completed"
		if cancelFirst {
			want = "cancelled"
		}
		row, err = other.Task(id)
		if err != nil || row.Status != want {
			t.Fatalf("status=%q want %q: %v", row.Status, want, err)
		}
	}

}

func TestSQLiteUpgradeLegacyRowsAndControl(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	home := t.TempDir()
	raw, err := sql.Open("sqlite", filepath.Join(home, "runtime.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE sessions(id TEXT PRIMARY KEY,title TEXT NOT NULL,created_at TEXT NOT NULL);
CREATE TABLE tasks(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,goal TEXT NOT NULL,status TEXT NOT NULL,pause_reason TEXT NOT NULL DEFAULT '',step INTEGER NOT NULL DEFAULT 0,phase TEXT NOT NULL DEFAULT '',owner TEXT NOT NULL DEFAULT '',reported_revision INTEGER NOT NULL DEFAULT 0,archive_key TEXT NOT NULL DEFAULT '',archived_revision INTEGER NOT NULL DEFAULT 0,archive_hash TEXT NOT NULL DEFAULT '',archive_status TEXT NOT NULL DEFAULT 'local',upload_revision INTEGER NOT NULL DEFAULT 0,upload_hash TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL);
CREATE TABLE control_requests(id TEXT PRIMARY KEY,task_id TEXT NOT NULL,kind TEXT NOT NULL,binding TEXT NOT NULL,payload TEXT NOT NULL,decision TEXT NOT NULL DEFAULT '',applied INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL);
INSERT INTO sessions VALUES('s','saved','2020');
INSERT INTO tasks(id,session_id,goal,status,updated_at) VALUES('z','s','first','completed','2023'),('a','s','second','completed','2021');
INSERT INTO control_requests(id,task_id,kind,binding,payload,created_at) VALUES('c','z','approval','saved','{}','2022');`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.ListSessionTasks(DefaultProjectID, "s")
	if err != nil || len(rows) != 2 || rows[0].Goal != "first" || rows[1].Goal != "second" || rows[0].Created != "2023" {
		t.Fatal(rows, err)
	}
	control, err := d.Control("c")
	if err != nil || control.Step != 0 || control.Binding != "saved" {
		t.Fatal(control, err)
	}
}

func TestConcurrentSQLiteInitialization(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	home := t.TempDir()
	start := make(chan struct{})
	results := make(chan error, 6)
	for i := 0; i < cap(results); i++ {
		go func() {
			<-start
			db, err := Open(home)
			if err == nil {
				_, err = db.GetProject(DefaultProjectID)
				db.Close()
			}
			results <- err
		}()
	}
	close(start)
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

// A failed startup or a cancellation before the first save has no snapshot.
// Older rows like these must never fill the entire background upload batch.
func TestSQLiteArchiveQueueSkipsTasksWithoutSnapshot(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	base := DefaultProjectID
	if err = d.CreateSession(base, "archive-s", "archive"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("early-%d", i)
		if _, _, err = d.Submit(base, "archive-s", id, "", "goal"); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			err = d.Cancel(id)
		} else {
			err = d.FailQueued(id, "fixture startup failed")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	s := taskstate.State{ID: "saved", SessionID: "archive-s", Goal: "goal", Status: "running", Revision: 1}
	if err = d.Claim(s, "worker"); err != nil {
		t.Fatal(err)
	}
	s.Status = "completed"
	if err = d.Project(s, "worker"); err != nil {
		t.Fatal(err)
	}
	if err = d.Release(s.ID, "worker"); err != nil {
		t.Fatal(err)
	}
	// A newer active task must not block uploading older state. A stale file
	// cannot replace a DB cancellation, even when the archive path owns the lock.
	if _, _, err = d.Submit(base, "archive-s", "new-turn", "", "new"); err != nil {
		t.Fatal(err)
	}
	if err = d.ClaimForArchive(s, "archive"); err != nil {
		t.Fatal(err)
	}
	if err = d.Release(s.ID, "archive"); err != nil {
		t.Fatal(err)
	}
	s.Status = "paused"
	if err = d.ClaimForArchive(s, "stale"); err == nil {
		t.Fatal("archived an old state over terminal metadata")
	}
	pending, err := d.PendingArchivesAfter("", 100)
	if err != nil || len(pending) != 1 || pending[0].ID != s.ID {
		t.Fatalf("expected the saved task to be visible for upload, got %d candidate(s), err=%v", len(pending), err)
	}
	other := s
	other.ID, other.SessionID, other.Status = "saved-z", "other-session", "paused"
	if err = d.Claim(other, "worker2"); err != nil {
		t.Fatal(err)
	}
	if err = d.Project(other, "worker2"); err != nil {
		t.Fatal(err)
	}
	if err = d.Release(other.ID, "worker2"); err != nil {
		t.Fatal(err)
	}
	if err = d.ClaimForArchive(other, "upload"); err != nil {
		t.Fatal(err)
	}
	if err = d.BeginArchive(other.ID, "upload", "old-key", other.Revision, "old-hash"); err != nil {
		t.Fatal(err)
	}
	if err = d.FinishArchive(other.ID, other.Revision, "old-hash"); err != nil {
		t.Fatal(err)
	}
	if err = d.Release(other.ID, "upload"); err != nil {
		t.Fatal(err)
	}
	if err = d.Cancel(other.ID); err != nil {
		t.Fatal(err)
	}
	dirty, err := d.Task(other.ID)
	if err != nil || dirty.Status != "cancelled" || dirty.ArchiveStatus != "local" || dirty.ArchivedRevision != other.Revision || dirty.Key != "old-key" || dirty.Hash != "old-hash" {
		t.Fatalf("cancelled snapshot should be queued again with prior archive readable: %+v, %v", dirty, err)
	}

	// Even if the first file stays pending (e.g. unreadable), the next page
	// reaches the second file without changing business timestamps or metadata.
	first, err := d.PendingArchivesAfter("", 1)
	if err != nil || len(first) != 1 || first[0].ID != s.ID {
		t.Fatal(first, err)
	}
	second, err := d.PendingArchivesAfter(first[0].ID, 1)
	if err != nil || len(second) != 1 || second[0].ID != other.ID {
		t.Fatal(second, err)
	}
}
