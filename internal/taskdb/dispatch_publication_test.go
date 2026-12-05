package taskdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type dispatchCloud struct {
	mu               sync.Mutex
	objects          map[string][]byte
	puts             int
	entered, release chan struct{}
	uploadErr        error
}

func (c *dispatchCloud) Put(ctx context.Context, key string, b []byte) error {
	c.mu.Lock()
	c.puts++
	entered, release, err := c.entered, c.release, c.uploadErr
	c.mu.Unlock()
	if entered != nil {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.objects[key] = append([]byte(nil), b...)
	c.mu.Unlock()
	return nil
}
func (c *dispatchCloud) Get(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}

func dispatchFixture(t *testing.T) (*DB, Lease, taskstate.State, *dispatchCloud) {
	t.Helper()
	db, err := openMySQL(isolatedQueueDSN(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cloud := &dispatchCloud{objects: make(map[string][]byte)}
	db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: "test/dispatch", Store: cloud})
	if _, _, err = db.Submit(DefaultProjectID, "", "dispatch", "request", "write a report"); err != nil {
		t.Fatal(err)
	}
	l, err := db.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.RuntimeCheckpoint(l.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("original-report-line\n", 2000) // > 32 KiB so it spills to COS on dispatch
	args, _ := json.Marshal(map[string]string{"path": "report.txt", "content": large})
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{{ID: "write", Type: "function", Function: taskstate.FunctionCall{Name: "write_file", Arguments: string(args)}}}})
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: len(s.Messages) - 1, Calls: []taskstate.Call{{ID: "write", Tool: "write_file", Arguments: args, Status: "pending", Semantics: "idempotent", Invocation: &tool.Invocation{Tool: "write_file", Arguments: map[string]any{"path": "report.txt", "content": large}}}}}
	s.Status = "running"
	s.Revision++
	if err = db.SaveRuntime(&s, l.Owner, nil, false); err != nil {
		t.Fatal(err)
	}
	return db, l, s, cloud
}

func TestMySQLDispatchPublicationDoesNotBlockLeaseOrCancellation(t *testing.T) {
	for _, scenario := range []string{"success", "cancel", "expired", "new_owner", "changed_input", "upload_failure"} {
		t.Run(scenario, func(t *testing.T) {
			db, l, s, cloud := dispatchFixture(t)
			before := s.Revision
			s.Revision++
			s.CurrentStep.Calls[0].Status = "inflight"
			cloud.entered, cloud.release = make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			release := func() { unblock.Do(func() { close(cloud.release) }) }
			defer release()
			if scenario == "upload_failure" {
				cloud.uploadErr = errors.New("object service unavailable")
			}
			saved := make(chan error, 1)
			go func() { saved <- db.SaveRuntime(&s, l.Owner, nil, true) }()
			select {
			case <-cloud.entered:
			case err := <-saved:
				t.Fatalf("save finished without publishing dispatch evidence: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("save never started uploading")
			}
			// The upload stays blocked. A heartbeat and user cancellation must be
			// able to commit through the very same task row in the meantime.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := db.RenewLease(ctx, l, time.Minute)
			cancel()
			if err != nil {
				release()
				<-saved
				t.Fatalf("upload blocked renewal: %v", err)
			}
			control := make(chan error, 1)
			go func() {
				var err error
				switch scenario {
				case "cancel":
					err = db.Cancel(l.TaskID)
				case "expired":
					_, err = db.Exec("UPDATE tasks SET lease_until=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", l.TaskID)
				case "new_owner":
					_, err = db.Exec("UPDATE tasks SET owner='replacement',lease_epoch=lease_epoch+1 WHERE id=?", l.TaskID)
				case "changed_input":
					// Publication acknowledgement must not authorize changed bytes.
					s.CurrentStep.Calls[0].Invocation.Arguments["content"] = "changed while uploading"
				}
				control <- err
			}()
			select {
			case err = <-control:
			case <-time.After(time.Second):
				release()
				<-saved
				t.Fatal("upload blocked task control")
			}
			if err != nil {
				release()
				<-saved
				t.Fatal(err)
			}
			release()
			err = <-saved
			if (err == nil) != (scenario == "success") {
				t.Fatalf("dispatch commit after %s: %v", scenario, err)
			}
			if scenario == "cancel" && !errors.Is(err, ErrDispatchCancelled) {
				t.Fatalf("cancelled upload returned the wrong failure: %v", err)
			}
			persisted, err := db.RuntimeCheckpoint(l.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			wantRevision, wantStatus := before, "pending"
			if scenario == "success" {
				wantRevision, wantStatus = before+1, "inflight"
			}
			if persisted.Revision != wantRevision || persisted.CurrentStep.Calls[0].Status != wantStatus {
				t.Fatalf("unexpected durable intent: revision=%d call=%s", persisted.Revision, persisted.CurrentStep.Calls[0].Status)
			}
			if s.CurrentStep.Calls[0].Invocation == nil || len(s.CurrentStep.Calls[0].Arguments) == 0 {
				t.Fatal("checkpoint encoding mutated the caller's invocation")
			}
			if scenario == "success" {
				// A cold worker can recover the exact published dispatch input.
				db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: "test/dispatch", Store: cloud})
				cold, _, err := db.RecoveryControl(l.TaskID)
				if err != nil || !strings.HasPrefix(fmt.Sprint(cold.CurrentStep.Calls[0].Invocation.Arguments["content"]), "original-report-line") {
					t.Fatalf("cold recovery of dispatch evidence failed: %v", err)
				}
			}
		})
	}
}

func TestMySQLNoEffectDispatchDoesNotPublish(t *testing.T) {
	db, l, s, cloud := dispatchFixture(t)
	s.CurrentStep.Calls[0].Semantics = "no_effect"
	s.CurrentStep.Calls[0].Status = "inflight"
	s.Revision++
	before := cloud.puts
	cloud.uploadErr = fmt.Errorf("COS must not be needed for no-effect dispatch")
	if err := db.SaveRuntime(&s, l.Owner, nil, true); err != nil {
		t.Fatal(err)
	}
	if cloud.puts != before {
		t.Fatalf("no-effect dispatch published %d objects", cloud.puts-before)
	}
}
