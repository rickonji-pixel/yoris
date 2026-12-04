package sessionarchive

import (
	"context"
	"errors"
	"testing"
)

type deletableStore struct {
	*testStore
	deleted []string
}

func (s *deletableStore) Delete(_ context.Context, key string) error {
	if s.fail {
		return errors.New("delete failed")
	}
	s.deleted = append(s.deleted, key)
	delete(s.data, key)
	return nil
}

func TestDeleteOnlySupersededSessionSnapshot(t *testing.T) {
	ctx := context.Background()
	files, store := setup(t)
	c := &deletableStore{testStore: store}
	files.Store = c
	makeSnap := func(session string, v int64) Object {
		t.Helper()
		o, err := files.WriteSnapshot(ctx, session, v, []byte(`{"v":1}`))
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	old, latest, foreign := makeSnap("s", 1), makeSnap("s", 2), makeSnap("other", 1)
	log, _, err := files.PutSegment(ctx, "s", []Record{rec(1, "keep")})
	if err != nil {
		t.Fatal(err)
	}
	// Staging a candidate cannot collect anything; only the explicit
	// post-publication step may remove the previous committed generation.
	if len(c.data) != 4 || len(c.deleted) != 0 {
		t.Fatal("premature collection")
	}
	for _, pair := range [][2]Object{{latest, old}, {log, latest}, {foreign, latest}, {old, foreign}} {
		if err = files.DeleteReplacedSnapshot(ctx, "s", pair[0], pair[1]); err == nil {
			t.Fatal("unsafe deletion", pair)
		}
	}
	for _, pair := range [][2]Object{{Object{}, latest}, {latest, latest}} {
		if err = files.DeleteReplacedSnapshot(ctx, "s", pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	c.fail = true
	if err = files.DeleteReplacedSnapshot(ctx, "s", old, latest); err == nil || len(c.data) != 4 {
		t.Fatal("lost object on failed cleanup", err)
	}
	c.fail = false
	if err = files.DeleteReplacedSnapshot(ctx, "s", old, latest); err != nil {
		t.Fatal(err)
	}
	if len(c.deleted) != 1 || c.deleted[0] != old.Key || len(c.data) != 3 {
		t.Fatal("wrong object removed", c.deleted)
	}
	fresh := &Files{Root: t.TempDir(), Prefix: files.Prefix, Store: c}
	if _, err = fresh.ReadSnapshot(ctx, "s", old); err == nil {
		t.Fatal("old snapshot still present")
	}
	if _, err = fresh.ReadSnapshot(ctx, "s", latest); err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.ReadSnapshot(ctx, "other", foreign); err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.ReadSegment(ctx, "s", log); err != nil {
		t.Fatal(err)
	}
}
