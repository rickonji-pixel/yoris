package sessionarchive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type testStore struct {
	data map[string][]byte
	gets int
	fail bool
}

func (s *testStore) Put(_ context.Context, key string, b []byte) error {
	if s.fail {
		return errors.New("offline")
	}
	s.data[key] = append([]byte(nil), b...)
	return nil
}
func (s *testStore) Get(_ context.Context, key string) ([]byte, error) {
	s.gets++
	if s.fail {
		return nil, errors.New("offline")
	}
	b, ok := s.data[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}
func setup(t *testing.T) (*Files, *testStore) {
	t.Helper()
	store := &testStore{data: make(map[string][]byte)}
	return &Files{Root: t.TempDir(), Prefix: "archive/v1", Store: store}, store
}
func rec(seq int64, body string) Record {
	return Record{Seq: seq, TaskID: "T1", Message: taskstate.Message{Role: "tool", Content: &body, ToolCallID: "c1"}}
}

func TestLocalJournalCrashDirtyTailAndReconcile(t *testing.T) {
	f, _ := setup(t)
	first, second, third := rec(11, "first\nline"), rec(12, "second"), rec(13, "third")
	if err := f.AppendCommitted("s", 10, []Record{first, second}); err != nil {
		t.Fatal(err)
	}
	// Simulate a rolled-back SQL commit where seq 12 was never committed:
	// reading with committedSeq=11 ignores seq 12, and appending a replacement
	// seq 12 truncates the dirty tail cleanly.
	got, err := f.ReadActive("s", 11)
	if err != nil || len(got) != 1 || got[0].Seq != 11 {
		t.Fatalf("dirty tail leaked: %+v, %v", got, err)
	}
	if err := f.AppendCommitted("s", 11, []Record{rec(12, "rolled-back-replacement")}); err != nil {
		t.Fatal(err)
	}
	// Reset back to first, second, third for idempotency / gap / torn-line tests.
	if err := f.ResetActive("s", []Record{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendCommitted("s", 12, []Record{second, third}); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendCommitted("s", 13, []Record{rec(13, "changed")}); err == nil {
		t.Fatal("accepted changed committed record")
	}
	if err := f.AppendCommitted("s", 13, []Record{rec(15, "gap")}); err == nil {
		t.Fatal("accepted gap")
	}
	if err := f.locked("s", func(dir string) error {
		fd, err := os.OpenFile(filepath.Join(dir, activeName), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer fd.Close()
		_, err = fd.WriteString("{unfinished")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendCommitted("s", 13, []Record{rec(14, "after restart")}); err != nil {
		t.Fatal(err)
	}
	if err := f.TrimActive("s", 12); err != nil {
		t.Fatal(err)
	}
	got, err = f.ReadActive("s", 14)
	if err != nil || len(got) != 2 || got[0].Seq != 13 || got[1].Seq != 14 {
		t.Fatal(got, err)
	}
	if err := f.locked("s", func(dir string) error {
		return os.WriteFile(filepath.Join(dir, activeName), []byte("{broken}\n"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadActive("s", 14); err == nil {
		t.Fatal("silently accepted corrupt committed line")
	}
	if err := f.ResetActive("s", []Record{third}); err != nil {
		t.Fatal(err)
	}
	if err := f.TrimActive("s", 13); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendCommitted("../s", 0, []Record{first}); err == nil {
		t.Fatal("accepted invalid session ID")
	}
}

func TestConcurrentJournalRetry(t *testing.T) {
	f, _ := setup(t)
	r := []Record{rec(1, "same")}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < cap(errs); i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- f.AppendCommitted("s", 1, r) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.ReadActive("s", 1)
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
}

func TestSealedSegmentIntegrityOfflineCacheAndEviction(t *testing.T) {
	ctx := context.Background()
	f, store := setup(t)
	f.MaxLocalSegments = 2
	rows := []Record{rec(12, "x"), rec(13, "y")}
	ref, raw, err := f.PutSegment(ctx, "s", rows)
	if err != nil {
		t.Fatal(err)
	}
	same, _, err := f.PutSegment(ctx, "s", rows)
	if err != nil || same != ref {
		t.Fatal(same, err)
	}
	if store.gets != 0 {
		t.Fatal("segment staging reread bytes before catalog verification")
	}
	if err := f.CommitSealedSegment("s", ref, raw); err != nil {
		t.Fatal(err)
	}
	// Local sealed cache serves offline reads without touching COS.
	store.fail = true
	got, err := f.ReadSegment(ctx, "s", ref)
	if err != nil || len(got) != 2 || *got[1].Message.Content != "y" || store.gets != 0 {
		t.Fatalf("offline local sealed read failed: %+v, %v, gets=%d", got, err, store.gets)
	}
	store.fail = false

	// Cold host validates cross-session, range, and corruption.
	cold := &Files{Root: t.TempDir(), Prefix: f.Prefix, Store: store}
	if _, err := cold.ReadSegment(ctx, "other", ref); err == nil {
		t.Fatal("cross-session reference accepted")
	}
	invalid := ref
	invalid.Last++
	if _, err := cold.ReadSegment(ctx, "s", invalid); err == nil {
		t.Fatal("forged range accepted")
	}
	if _, _, err := f.PutSegment(ctx, "s", []Record{rows[1], rows[0]}); err == nil {
		t.Fatal("accepted out-of-order batch")
	}
	store.data[ref.Key][0] = 'X'
	if _, err := cold.ReadSegment(ctx, "s", ref); err == nil {
		t.Fatal("silently used corrupted object")
	}

	// Eviction keeps at most MaxLocalSegments=2 newest sealed files locally.
	for i := int64(0); i < 3; i++ {
		seq := int64(20) + i
		obj, b, err := f.PutSegment(ctx, "s", []Record{rec(seq, "v")})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.CommitSealedSegment("s", obj, b); err != nil {
			t.Fatal(err)
		}
	}
	dir, _ := f.sessionDir("s")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	sealedCount := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), sealedFilePrefix) {
			sealedCount++
		}
	}
	if sealedCount != 2 {
		t.Fatalf("expected 2 cached sealed segments after eviction, got %d", sealedCount)
	}
}

func TestSnapshotRollbackAndColdRead(t *testing.T) {
	ctx := context.Background()
	f, store := setup(t)
	old, err := f.WriteSnapshot(ctx, "s", 1, []byte(`{"summary":"old"}`))
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.WriteSnapshot(ctx, "s", 2, []byte(`{"summary":"new"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteSnapshot(ctx, "s", 1, []byte(`{"summary":"old"}`)); err != nil {
		t.Fatal(err)
	}
	reads := store.gets
	b, err := f.ReadSnapshot(ctx, "s", current)
	if err != nil || !strings.Contains(string(b), "new") || store.gets != reads {
		t.Fatal(string(b), err)
	}
	store.fail = true
	if _, err := f.WriteSnapshot(ctx, "s", 3, []byte(`{"summary":"pending"}`)); err == nil {
		t.Fatal("publication succeeded despite upload failure")
	}
	store.fail = false
	cold := &Files{Root: t.TempDir(), Prefix: f.Prefix, Store: store}
	b, err = cold.ReadSnapshot(ctx, "s", current)
	if err != nil || !strings.Contains(string(b), "new") {
		t.Fatal(string(b), err)
	}
	b, err = cold.ReadSnapshot(ctx, "s", old)
	if err != nil || !strings.Contains(string(b), "old") {
		t.Fatal(string(b), err)
	}
	reads = store.gets
	b, err = cold.ReadSnapshot(ctx, "s", current)
	if err != nil || !strings.Contains(string(b), "new") || store.gets != reads {
		t.Fatal(string(b), err)
	}
	if _, err = cold.ReadSnapshot(ctx, "other", current); err == nil {
		t.Fatal("cross-session snapshot accepted")
	}
	if _, err = f.WriteSnapshot(ctx, "s", 2, []byte(`{"summary":"fork"}`)); err != nil {
		t.Fatal(err)
	}
	before := store.gets
	b, err = f.ReadSnapshot(ctx, "s", current)
	if err != nil || !strings.Contains(string(b), "new") || store.gets != before+1 {
		t.Fatal(string(b), err, store.gets)
	}
	if _, err = f.ReadSnapshot(ctx, "s", current); err != nil || store.gets != before+1 {
		t.Fatal("verified cache was not repaired", err)
	}
}
