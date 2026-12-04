package taskdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type localReadCloud struct {
	archiveTestObjects
	offline bool
	reads   []string
}

func (c *localReadCloud) Get(ctx context.Context, key string) ([]byte, error) {
	c.reads = append(c.reads, key)
	if c.offline {
		return nil, errors.New("COS temporarily unavailable")
	}
	return c.archiveTestObjects.Get(ctx, key)
}

func TestArchivedSegmentPrefersVerifiedLocalCache(t *testing.T) {
	ctx := context.Background()
	cloud := &localReadCloud{archiveTestObjects: archiveTestObjects{}}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/local-first", Store: cloud}
	text := "already accepted message"
	m := taskstate.Message{Role: "user", Content: &text}
	segment, raw, err := files.PutSegment(ctx, "session", []sessionarchive.Record{{Seq: 1, TaskID: "task", Message: m}})
	if err != nil {
		t.Fatal(err)
	}
	if err := files.CommitSealedSegment("session", segment, raw); err != nil {
		t.Fatal(err)
	}
	read := func() (taskstate.Message, error) {
		recs, err := files.ReadSegment(ctx, "session", segment)
		if err != nil {
			return taskstate.Message{}, err
		}
		return recs[0].Message, nil
	}
	// Intact local sealed cache must not depend on COS.
	cloud.offline = true
	if got, err := read(); err != nil || got.Content == nil || *got.Content != text || len(cloud.reads) != 0 {
		t.Fatal("intact local sealed segment must not depend on COS", got, err, cloud.reads)
	}
	// Remove local sealed cache -> cold read falls back to COS segment and repopulates local cache.
	localSeg := filepath.Join(files.Root, "sessions", taskstate.Hash([]byte("session")), "sealed_00000000000000000001_00000000000000000001.jsonl")
	if err := os.Remove(localSeg); err != nil {
		t.Fatal(err)
	}
	cloud.offline = false
	if got, err := read(); err != nil || got.Content == nil || *got.Content != text {
		t.Fatal("cold read must fall back to the COS segment", got, err)
	}
	if len(cloud.reads) != 1 || cloud.reads[0] != segment.Key {
		t.Fatal("unexpected COS reads", cloud.reads)
	}
	// Corrupt local cache -> falls back to verified COS copy.
	if err := os.WriteFile(localSeg, []byte("damaged local cache"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := read(); err != nil || got.Content == nil || *got.Content != text {
		t.Fatal("corrupt cache must not override the verified archive", got, err)
	}
	// Corrupt both local and COS -> must fail.
	if err := os.WriteFile(localSeg, []byte("damaged local cache"), 0600); err != nil {
		t.Fatal(err)
	}
	cloud.archiveTestObjects[segment.Key] = []byte("damaged archive")
	if _, err := read(); err == nil {
		t.Fatal("accepted corrupt local and remote copies")
	}
}
