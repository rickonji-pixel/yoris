package sessionpersist

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type cleanupCloud struct {
	testCloud
	deletes []string
}

func (c *cleanupCloud) Delete(_ context.Context, key string) error {
	delete(c.objects, key)
	c.deletes = append(c.deletes, key)
	return nil
}

func TestCollectSnapshotOnlyAfterCatalogCommit(t *testing.T) {
	db, home := archiveTestDB(t)
	ctx := context.Background()
	id := fmt.Sprintf("collect-%d", time.Now().UnixNano())
	s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "test snapshot replacement", Status: "queued"}
	c := &cleanupCloud{testCloud: testCloud{objects: map[string][]byte{}, reads: map[string]int{}}}
	a := New(db, home, "qa/snapshot-cleanup", c, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)
	if err := db.Claim(s, "writer"); err != nil {
		t.Fatal(err)
	}
	s.Status, s.Revision = "running", 1
	s.Messages = []taskstate.Message{{Role: "user", Content: &s.Goal}}
	if err := db.SaveRuntime(&s, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	prev, err := db.ArchiveSnapshot(ctx, id)
	if err != nil || prev.Object.Key == "" {
		t.Fatal("missing first pointer", prev, err)
	}
	s, ord, through, err := db.ArchiveView(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	s.Revision++
	// The candidate uploads successfully, but SQL rejects its unpublished task revision.
	if err = a.publishCurrent(ctx, id, s, ord, through); !errors.Is(err, taskdb.ErrConflict) {
		t.Fatal("expected publication conflict", err)
	}
	ref, err := db.ArchiveSnapshot(ctx, id)
	if err != nil || ref != prev || len(c.deletes) != 0 || c.objects[prev.Object.Key] == nil {
		t.Fatal("failed publication removed authoritative snapshot", ref, err)
	}
	s.Status = "completed"
	answer := "done"
	s.CompletedSteps = 1
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", Content: &answer})
	s.MessageSeqs = append(s.MessageSeqs, 0)
	if err = db.SaveRuntime(&s, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	if err = a.Flush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	next, err := db.ArchiveSnapshot(ctx, id)
	if err != nil || next.Object.Key == prev.Object.Key || c.objects[next.Object.Key] == nil || len(c.deletes) != 1 || c.deletes[0] != prev.Object.Key {
		t.Fatal("wrong post-commit cleanup", next, err, c.deletes)
	}
}
