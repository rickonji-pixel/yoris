package sessionarchive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestContentLocalPublishAndColdRead(t *testing.T) {
	ctx := context.Background()
	src, store := setup(t)
	body := []byte("model input")
	hash, err := src.PutContent(ctx, body)
	if err != nil || hash != taskstate.Hash(body) || len(store.data) != 0 || store.gets != 0 {
		t.Fatal("local write", hash, err)
	}
	if data, err := src.GetContent(ctx, hash); err != nil || !bytes.Equal(data, body) || store.gets != 0 {
		t.Fatal("local read", err)
	}
	cold := &Files{Root: t.TempDir(), Prefix: src.Prefix, Store: store}
	if _, err := cold.GetContent(ctx, hash); !errors.Is(err, ErrContentUnavailable) {
		t.Fatalf("unpublished cold read: %v", err)
	}
	before := store.gets
	if err := src.ArchiveContents(ctx, []string{hash, hash}); err != nil || store.gets != before+1 {
		t.Fatalf("publish: %v, readbacks %d", err, store.gets-before)
	}
	if err := cold.PublishContent(ctx, hash); err != nil {
		t.Fatalf("publication retry from cold host: %v", err)
	}
	store.fail = true
	if data, err := cold.GetContent(ctx, hash); err != nil || !bytes.Equal(data, body) {
		t.Fatal("offline cached read", err)
	}
	missing := taskstate.Hash([]byte("missing"))
	if _, err := cold.GetContent(ctx, missing); err == nil || errors.Is(err, ErrContentUnavailable) {
		t.Fatal("outage should be distinct from data loss", err)
	}
	if _, err := cold.GetContent(ctx, "../escape"); err == nil {
		t.Fatal("invalid address accepted")
	}
}

type corruptingStore struct{ *testStore }

func (s corruptingStore) Put(ctx context.Context, key string, data []byte) error {
	return s.testStore.Put(ctx, key, append([]byte("damaged"), data...))
}

func TestContentIntegrityAndRepair(t *testing.T) {
	ctx := context.Background()
	files, store := setup(t)
	body := []byte("checkpoint with exact method and parameters")
	hash, err := files.PutContent(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	files.Store = corruptingStore{store}
	if err := files.PublishContent(ctx, hash); !errors.Is(err, ErrContentCorrupt) {
		t.Fatalf("corrupt upload accepted: %v", err)
	}
	files.Store = store
	if err := files.PublishContent(ctx, hash); err != nil {
		t.Fatal(err)
	}
	name, _ := files.contentFile(hash)
	if err := os.WriteFile(name, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	before := store.gets
	if data, err := files.GetContent(ctx, hash); err != nil || !bytes.Equal(data, body) {
		t.Fatal("repair", err)
	}
	if _, err := files.GetContent(ctx, hash); err != nil || store.gets != before+1 {
		t.Fatal("repair was not cached", err)
	}
	if err := os.WriteFile(name, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	key, _ := files.contentKey(hash)
	delete(store.data, key)
	if _, err := files.GetContent(ctx, hash); !errors.Is(err, ErrContentCorrupt) {
		t.Fatalf("corrupt local and absent cloud: %v", err)
	}
}

func TestConcurrentPutContent(t *testing.T) {
	ctx := context.Background()
	files, _ := setup(t)
	body := bytes.Repeat([]byte("parallel"), 1024)
	var group sync.WaitGroup
	for i := 0; i < 12; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if hash, err := files.PutContent(ctx, body); err != nil || hash != taskstate.Hash(body) {
				t.Errorf("put = %q: %v", hash, err)
			}
		}()
	}
	group.Wait()
}

func TestSealedMissingBodyMarker(t *testing.T) {
	ctx := context.Background()
	files, _ := setup(t)
	missing := Record{Seq: 2, TaskID: "T1", MissingSHA: taskstate.Hash([]byte("lost raw body"))}
	obj, err := files.PutSegment(ctx, "S1", []Record{rec(1, "original"), missing})
	if err != nil {
		t.Fatal(err)
	}
	actual, err := files.ReadSegment(ctx, "S1", obj)
	if err != nil || len(actual) != 2 || actual[1].MissingSHA != missing.MissingSHA || actual[1].Message.Content != nil {
		t.Fatalf("missing marker round trip: %+v, %v", actual, err)
	}
	missing.Message.Reasoning = "looks like original"
	if _, err := files.PutSegment(ctx, "S1", []Record{missing}); err == nil {
		t.Fatal("accepted body combined with a missing marker")
	}
	missing.Message = taskstate.Message{}
	missing.MissingSHA = "bad"
	if _, err := files.PutSegment(ctx, "S1", []Record{missing}); err == nil {
		t.Fatal("accepted invalid missing-body hash")
	}
}
