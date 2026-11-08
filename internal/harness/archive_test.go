package harness

import (
	"context"
	"fmt"
	"localharness/internal/taskstate"
	"os"
	"path/filepath"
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
