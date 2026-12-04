package sessionpersist

import (
	"context"
	"errors"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type offlineRestoreCloud struct {
	testCloud
	offline bool
}

func (c *offlineRestoreCloud) Get(ctx context.Context, key string) ([]byte, error) {
	if c.offline {
		return nil, errors.New("COS temporarily unavailable")
	}
	return c.testCloud.Get(ctx, key)
}

func TestLocalRestartAfterSegmentWithoutCOS(t *testing.T) {
	db, home := isolatedArchiveDB(t)
	ctx := context.Background()
	cloud := &offlineRestoreCloud{testCloud: testCloud{objects: map[string][]byte{}, reads: map[string]int{}}}
	a := New(db, home, "test/local-restore", cloud, serviceconfig.SessionArchiveConfig{MaxEntries: 1})
	db.SetArchiveReader(a.files)
	s := taskstate.State{Version: 3, ID: "local-restart", SessionID: "local-restart", Goal: "local files must be sufficient", Status: "queued"}
	if err := db.Claim(s, "writer"); err != nil {
		t.Fatal(err)
	}
	system := "system"
	s.Status, s.Revision = "running", 1
	s.Messages = []taskstate.Message{{Role: "system", Content: &system}, {Role: "user", Content: &s.Goal}}
	if err := db.SaveRuntime(&s, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	cloud.offline = true
	if _, err := LoadCheckpoint(home, a.files.Prefix, s.ID, db, cloud); err != nil {
		t.Fatal("local recovery before archive", err)
	}
	cloud.offline = false
	if err := a.Flush(ctx, s.SessionID, false); err != nil {
		t.Fatal(err)
	}
	ref, err := db.ArchiveSnapshot(ctx, s.SessionID)
	if err != nil || ref.Object.Key != "" {
		t.Fatal("fixture must have a sealed segment but no snapshot", ref, err)
	}
	cloud.offline = true
	restored, err := LoadCheckpoint(home, a.files.Prefix, s.ID, db, cloud)
	if err != nil || len(restored.Messages) != 2 || restored.Messages[1].Content == nil || *restored.Messages[1].Content != s.Goal {
		t.Fatal("same-disk recovery after archive must not depend on COS", restored.Messages, err)
	}
}
