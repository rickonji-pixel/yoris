package sessionpersist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type testCloud struct {
	objects map[string][]byte
	reads   map[string]int
	fail    bool
	puts    int
}

func (c *testCloud) Put(_ context.Context, k string, b []byte) error {
	c.puts++
	c.objects[k] = bytes.Clone(b)
	if c.fail {
		return errors.New("upload succeeded but acknowledgement was lost")
	}
	return nil
}
func (c *testCloud) Get(_ context.Context, k string) ([]byte, error) {
	c.reads[k]++
	b, ok := c.objects[k]
	if !ok {
		return nil, os.ErrNotExist
	}
	return bytes.Clone(b), nil
}

func archiveTestDB(t *testing.T) (*taskdb.DB, string) {
	t.Helper()
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	cfg := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CONFIG", cfg)
	home := t.TempDir()
	db, err := taskdb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, home
}

func TestArchiveColdTakeoverKeepsUnknownCall(t *testing.T) {
	db, home := archiveTestDB(t)
	ctx := context.Background()
	id := fmt.Sprintf("arch-%d", time.Now().UnixNano())
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	a := New(db, home, "qa/session-storage", cloud, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)
	state := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "recover previous result", Status: "queued"}
	if err := db.Claim(state, "writer"); err != nil {
		t.Fatal(err)
	}
	sys := "system"
	tc := taskstate.ToolCall{ID: "r1", Type: "function", Function: taskstate.FunctionCall{Name: "refund", Arguments: `{"amount":3}`}}
	state.Status = "running"
	state.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &state.Goal}, {Role: "assistant", ToolCalls: []taskstate.ToolCall{tc}}}
	state.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{{ID: "r1", Tool: "refund", Status: "inflight", Arguments: []byte(tc.Function.Arguments)}}}
	state.Revision = 1
	if err := db.SaveRuntime(&state, "writer", nil, true); err != nil {
		t.Fatal(err)
	}
	admissionPuts := cloud.puts
	if err := a.Flush(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if raw, err := a.files.ReadActive(id, 2); err != nil || len(raw) != 2 || cloud.puts != admissionPuts {
		t.Fatal("hot staging", len(raw), len(cloud.objects), err)
	}
	cloud.fail = true
	if err := a.Flush(ctx, id, true); err == nil {
		t.Fatal("missing lost ack")
	}
	if head, err := db.ArchiveHead(ctx, id); err != nil || head != 0 {
		t.Fatal("published before COS ack", head, err)
	}
	cloud.fail = false
	if err := a.Flush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	readCount := func() int {
		n := 0
		for _, cnt := range cloud.reads {
			n += cnt
		}
		return n
	}
	beforeIdleFlush := readCount()
	if err := a.Flush(ctx, id, true); err != nil {
		t.Fatal("duplicate flush", err)
	}
	if readCount() != beforeIdleFlush {
		t.Fatal("idle flush re-read archived context")
	}
	ref, err := db.ArchiveSnapshot(ctx, id)
	if err != nil || ref.TaskID != id || ref.Through != 2 {
		t.Fatal(ref, err)
	}
	fresh := t.TempDir()
	other, err := taskdb.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	second := New(other, fresh, a.files.Prefix, cloud, serviceconfig.SessionArchiveConfig{})
	other.SetArchiveReader(second.files)
	before := cloud.reads[ref.Object.Key]
	resume := func(home string) {
		got, e := LoadCheckpoint(home, a.files.Prefix, id, other, cloud)
		if e != nil || !reflect.DeepEqual(state.Messages, got.Messages) || got.Blocked() != state.Blocked() || got.Revision != state.Revision {
			t.Fatal("cold checkpoint lost context or in-flight tool", e, got)
		}
	}
	resume(fresh)
	if cloud.reads[ref.Object.Key] != before+1 {
		t.Fatal("fresh machine did not fetch snapshot")
	}
	resume(fresh)
	if cloud.reads[ref.Object.Key] != before+1 {
		t.Fatal("local snapshot not reused")
	}
	segments, err := other.ArchiveSegments(ctx, id, 0)
	if err != nil || len(segments) != 1 {
		t.Fatal(segments, err)
	}
	// The owner received the outcome after the last uploaded snapshot. Reuse
	// its valid prefix but reconstruct the receipt and the resolved call from SQL.
	state.Revision++
	result := &tool.Response{ProtocolVersion: 1, CallID: "r1", OK: true, Result: json.RawMessage(`{"refund":"accepted"}`)}
	state.CurrentStep.Calls[0].Status, state.CurrentStep.Calls[0].Result = "done", result
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	reply := string(data)
	state.Messages = append(state.Messages, taskstate.Message{Role: "tool", ToolCallID: "r1", Content: &reply})
	state.MessageSeqs = append(state.MessageSeqs, 0)
	if err := db.SaveRuntime(&state, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, e := LoadCheckpoint(t.TempDir(), a.files.Prefix, id, other, cloud); !errors.Is(e, sessionarchive.ErrContentUnavailable) {
		t.Fatal("unarchived local reply unexpectedly available after pod loss", e)
	}
	a.limits.MaxEntries = 1
	if e := a.Flush(ctx, id, false); e != nil {
		t.Fatal(e)
	}
	before = cloud.reads[segments[0].Key]
	resume(t.TempDir())
	if cloud.reads[segments[0].Key] != before {
		t.Fatal("stale snapshot prefix fetched again from raw segments")
	}
	cloud.objects[ref.Object.Key] = []byte("corrupt snapshot")
	resume(t.TempDir()) // Fresh worker rejects the damaged snapshot and rebuilds from raw records.
	cloud.objects[segments[0].Key] = []byte("corrupt segment")
	coldHome := t.TempDir()
	coldDB, err := taskdb.Open(coldHome)
	if err != nil {
		t.Fatal(err)
	}
	defer coldDB.Close()
	coldArchiver := New(coldDB, coldHome, a.files.Prefix, cloud, serviceconfig.SessionArchiveConfig{})
	coldDB.SetArchiveReader(coldArchiver.files)
	if _, err = LoadCheckpoint(coldHome, a.files.Prefix, id, coldDB, cloud); err == nil {
		t.Fatal("lost both sources yet resumed")
	}
}

func TestArchiveTimerPublishesIdleSession(t *testing.T) {
	db, home := archiveTestDB(t)
	id := fmt.Sprintf("idle-%d", time.Now().UnixNano())
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	a := New(db, home, "qa/session-storage", cloud, serviceconfig.SessionArchiveConfig{MaxAgeSeconds: 1})
	db.SetArchiveReader(a.files)
	state := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "one short prompt", Status: "queued"}
	if err := db.Claim(state, "writer"); err != nil {
		t.Fatal(err)
	}
	state.Status, state.Revision = "running", 1
	state.Messages = []taskstate.Message{{Role: "user", Content: &state.Goal}}
	if err := db.SaveRuntime(&state, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	l, stop := Start(context.Background(), a, id)
	defer stop()
	l.Notify(id, false)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		ref, err := db.ArchiveSnapshot(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if ref.TaskID == id && ref.Through == 1 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("idle session was not published on timer")
}

func TestArchiveCutsBeforeNextRecordWouldOverflow(t *testing.T) {
	db, home := archiveTestDB(t)
	ctx := context.Background()
	id := fmt.Sprintf("size-%d", time.Now().UnixNano())
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	a := New(db, home, "qa/session-storage", cloud, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)
	s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "keep all raw records", Status: "queued"}
	if err := db.Claim(s, "writer"); err != nil {
		t.Fatal(err)
	}
	answer := "confirmed"
	s.Status, s.Revision = "running", 1
	call := taskstate.ToolCall{ID: "s1", Type: "function", Function: taskstate.FunctionCall{Name: "list", Arguments: "{}"}}
	s.Messages = []taskstate.Message{{Role: "user", Content: &s.Goal}, {Role: "assistant", Content: &answer, ToolCalls: []taskstate.ToolCall{call}}}
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 1, Calls: []taskstate.Call{{ID: "s1", Tool: "list", Status: "pending", Arguments: []byte("{}")}}}
	if err := db.SaveRuntime(&s, "writer", nil, false); err != nil {
		t.Fatal(err)
	}
	raw, err := a.files.ReadActive(id, 2)
	if err != nil || len(raw) != 2 {
		t.Fatal("staged records", err, len(raw))
	}
	limit := 0
	for _, r := range raw {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		limit = max(limit, len(line)+2)
	}
	a.limits.MaxBytes = limit
	if err := a.Flush(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	head, err := db.ArchiveHead(ctx, id)
	if err != nil || head != 1 {
		t.Fatal("expected first record sealed and second still active", head, err)
	}
	if err := a.Flush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	segments, err := db.ArchiveSegments(ctx, id, 0)
	if err != nil || len(segments) != 2 || segments[0].Bytes > int64(limit) || segments[1].Bytes > int64(limit) {
		t.Fatal("unexpected rollover", segments, err)
	}
}
