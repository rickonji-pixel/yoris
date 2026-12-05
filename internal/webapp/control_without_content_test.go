package webapp

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

type controlContentCloud struct {
	data    map[string][]byte
	offline bool
	reads   int
}

func (c *controlContentCloud) Put(_ context.Context, key string, body []byte) error {
	c.data[key] = append([]byte(nil), body...)
	return nil
}
func (c *controlContentCloud) Get(_ context.Context, key string) ([]byte, error) {
	c.reads++
	if c.offline {
		return nil, errors.New("COS temporarily unavailable")
	}
	b, ok := c.data[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func TestMySQLCancelDoesNotLoadTaskContent(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	t.Setenv("HARNESS_REDIS_URL", "")
	for _, route := range []string{"task-controls", "run-cancel"} {
		t.Run(route, func(t *testing.T) {
			s := fixture(t)
			cloud := &controlContentCloud{data: map[string][]byte{}}
			s.db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: "test/control", Store: cloud})
			id := "control-" + randomID()
			largeGoal := strings.Repeat("a durable oversized user question ", 1200) // > 32 KiB spills to COS
			if _, _, err := s.db.Submit(taskdb.DefaultProjectID, "", id, id, largeGoal); err != nil {
				t.Fatal(err)
			}
			row, err := s.db.TaskMetadata(id)
			if err != nil || row.ID != id || row.Goal != "" {
				t.Fatal("metadata must not expose a content hash as the question", row, err)
			}
			// This access node has never cached the input; the worker may still run elsewhere.
			s.db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: "test/control", Store: cloud})
			cloud.offline = true
			if _, err := s.db.Task(id); err == nil {
				t.Fatal("fixture must make full task loading fail")
			}
			before := cloud.reads
			path := "/api/runs/" + id + "/cancel"
			payload := map[string]string{"project_id": row.ProjectID, "session_id": row.SessionID}
			if route == "task-controls" {
				path = "/api/task-controls"
				payload["task_id"], payload["decision"] = id, "cancel"
			}
			payload["project_id"] = "wrong-project"
			if w := request(s, "POST", path, payload); w.Code != 404 {
				t.Fatalf("wrong scope was accepted: %d %s", w.Code, w.Body.String())
			}
			if cancelled, err := s.db.Cancelled(id); err != nil || cancelled {
				t.Fatal("wrong scope changed task", cancelled, err)
			}
			payload["project_id"] = row.ProjectID
			if w := request(s, "POST", path, payload); w.Code != 200 {
				t.Fatalf("cancel depends on COS: %d %s", w.Code, w.Body.String())
			}
			if cancelled, err := s.db.Cancelled(id); err != nil || !cancelled || cloud.reads != before {
				t.Fatal("cancel must persist without reading content", cancelled, err, cloud.reads-before)
			}
		})
	}
}
