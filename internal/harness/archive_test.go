package harness

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memoryArchive struct {
	data map[string][]byte
	fail bool
}

func (m *memoryArchive) Put(_ context.Context, key string, b []byte) error {
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = append([]byte(nil), b...)
	if m.fail {
		return fmt.Errorf("response lost after upload")
	}
	return nil
}
func (m *memoryArchive) Get(_ context.Context, key string) ([]byte, error) {
	b, ok := m.data[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}
func TestArchiveOverwriteRestoreAndRejectStale(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "archived", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	cloud := &memoryArchive{}
	d.Archive = cloud
	d.prefix = "synthetic-runtime"
	d.State.Status = "paused"
	d.State.Goal = "synthetic"
	if e = d.Save(); e != nil {
		t.Fatal(e)
	}
	if e = d.ArchiveNow(context.Background()); e != nil {
		t.Fatal(e)
	}
	row, _ := d.DB.Task(d.State.ID)
	key := row.Key
	first := append([]byte(nil), cloud.data[key]...)
	d.State.Status = "completed"
	d.State.Messages = []Message{textMessage("assistant", "done")}
	if e = d.Save(); e != nil {
		t.Fatal(e)
	}
	if e = d.ArchiveNow(context.Background()); e != nil {
		t.Fatal(e)
	}
	row, _ = d.DB.Task(d.State.ID)
	if row.Key != key || len(cloud.data) != 1 || row.ArchivedRevision != d.State.Revision {
		t.Fatal(row)
	}
	d.DB.Release(d.State.ID, d.owner)
	path := filepath.Join(d.dir, "state.json")
	os.Remove(path)
	st, e := loadTask(s, d.State.ID, d.DB, cloud, false)
	if e != nil || st.Status != "completed" {
		t.Fatal(st, e)
	}
	if _, e = os.Stat(path); !os.IsNotExist(e) {
		t.Fatal("read-only task listing installed a snapshot")
	}
	st, e = loadTask(s, d.State.ID, d.DB, cloud, true)
	if e != nil || st.Revision != d.State.Revision {
		t.Fatal(st, e)
	}
	os.Remove(path)
	cloud.data[key] = first
	if _, e = loadTask(s, d.State.ID, d.DB, cloud, true); e == nil {
		t.Fatal("accepted stale cloud bytes")
	}
	if _, e = os.Stat(path); !os.IsNotExist(e) {
		t.Fatal("installed stale snapshot")
	}
}
func TestArchiveLostResponseAndLocalProgress(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "lost-upload", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	cloud := &memoryArchive{fail: true}
	d.Archive = cloud
	d.prefix = "synthetic-runtime"
	d.State.Status = "paused"
	d.Save()
	if e = d.ArchiveNow(context.Background()); e == nil {
		t.Fatal("expected interrupted response")
	}
	row, _ := d.DB.Task(d.State.ID)
	if row.ArchiveStatus != "uploading" {
		t.Fatal(row)
	}
	d.DB.Release(d.State.ID, d.owner)
	os.Remove(filepath.Join(d.dir, "state.json"))
	if _, e = loadTask(s, d.State.ID, d.DB, cloud, true); e != nil {
		t.Fatal(e)
	}
	row, _ = d.DB.Task(d.State.ID)
	if row.ArchiveStatus != "archived" {
		t.Fatal(row)
	}
	d.DB.Claim(d.State, d.owner)
	d.State.Goal = "new progress"
	d.Save()
	os.Remove(filepath.Join(d.dir, "state.json"))
	d.DB.Release(d.State.ID, d.owner)
	if _, e = loadTask(s, d.State.ID, d.DB, cloud, true); e == nil {
		t.Fatal("used old archive after local progress was lost")
	}
}
func TestLocalSnapshotOlderThanDatabaseRejected(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "old-local", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	d.Save()
	old, _ := taskstate.Read(filepath.Join(d.dir, "state.json"))
	d.Save()
	taskstate.AtomicWrite(filepath.Join(d.dir, "state.json"), old)
	if _, e = loadTask(s, d.State.ID, d.DB, nil, false); e == nil {
		t.Fatal("accepted stale local checkpoint")
	}
}

func TestArchiveContinuesAfterFailureAndPreservesIdleCancellation(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	s, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := taskdb.Open(s.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Earlier failed uploads must not prevent a later cancelled task from
	// reaching object storage, even when its session already has a new task.
	for _, id := range []string{"a-bad", "b-cancelled"} {
		task, err := OpenTask(s, id, false)
		if err != nil {
			t.Fatal(err)
		}
		task.State.Status = "paused"
		if err = task.Save(); err != nil {
			t.Fatal(err)
		}
		task.Close()
	}
	if err = db.Cancel("b-cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.Submit(taskdb.DefaultProjectID, "b-cancelled", "follow-up", "new-request", "追问"); err != nil {
		t.Fatal(err)
	}
	cloud := &memoryArchive{}
	err = retryPendingArchives(context.Background(), s, db, func(ctx context.Context, task *TaskStore) error {
		if task.State.ID == "a-bad" {
			return fmt.Errorf("unavailable")
		}
		task.Archive = cloud
		return task.ArchiveNow(ctx)
	})
	if err == nil || !strings.Contains(err.Error(), "a-bad") {
		t.Fatal(err)
	}
	row, err := db.Task("b-cancelled")
	if err != nil || row.ArchiveStatus != "archived" || row.ArchivedRevision != row.Revision || row.Revision < 2 {
		t.Fatal(row, err)
	}
	st, err := taskstate.Decode(cloud.data[row.Key], row.ID)
	if err != nil || st.Status != "cancelled" || st.Revision != row.Revision {
		t.Fatal(st.Status, err)
	}
}

func TestArchiveRepairsCatalogAfterLocalRename(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	store, err := NewStore(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := OpenTask(store, "interrupted-save", false)
	if err != nil {
		t.Fatal(err)
	}
	task.State.Status = "paused"
	if err := task.Save(); err != nil {
		t.Fatal(err)
	}
	// Same boundary as a process exit after renaming state.json but before SQL commit.
	if err := taskstate.Save(filepath.Join(task.dir, "state.json"), &task.State); err != nil {
		t.Fatal(err)
	}
	task.Close()
	task, err = OpenArchiveTask(store, "interrupted-save")
	if err != nil {
		t.Fatal(err)
	}
	defer task.Close()
	task.Archive = &memoryArchive{}
	if err := task.ArchiveNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, err := task.DB.Task(task.State.ID)
	if err != nil || row.Revision != 2 || row.ArchivedRevision != row.Revision {
		t.Fatal(row, err)
	}
}

func TestCancelledArchivedTaskCanRestoreBaseAndRearchive(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	for _, lostAck := range []bool{false, true} {
		t.Run(fmt.Sprintf("lostAck=%t", lostAck), func(t *testing.T) {
			store, err := NewStore(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			task, err := OpenTask(store, "paused", false)
			if err != nil {
				t.Fatal(err)
			}
			task.State.Status = "paused"
			cloud := &memoryArchive{fail: lostAck}
			task.Archive = cloud
			if err = task.Save(); err != nil {
				t.Fatal(err)
			}
			if err = task.ArchiveNow(context.Background()); (err != nil) != lostAck {
				t.Fatal(err)
			}
			file := filepath.Join(task.dir, "state.json")
			task.Close()
			db, err := taskdb.Open(store.Home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.Cancel("paused"); err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(file); err != nil {
				t.Fatal(err)
			}
			st, err := loadTask(store, "paused", db, cloud, true)
			if err != nil || st.Status != "cancelled" {
				t.Fatal(st.Status, err)
			}
			row, err := db.Task("paused")
			if err != nil || row.ArchiveStatus == "archived" {
				t.Fatal(row, err)
			}
			task, err = OpenArchiveTask(store, "paused")
			if err != nil {
				t.Fatal(err)
			}
			defer task.Close()
			cloud.fail = false
			task.Archive = cloud
			if err = task.ArchiveNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			archived, err := taskstate.Decode(cloud.data[row.Key], "paused")
			if err != nil || archived.Status != "cancelled" || archived.Revision != 2 {
				t.Fatal(archived.Status, archived.Revision, err)
			}
		})
	}
}
