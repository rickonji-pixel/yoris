package sessionpersist

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

type interruptedRead struct {
	testCloud
	err     error
	corrupt bool
}

func (s *interruptedRead) Get(ctx context.Context, k string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.corrupt {
		return []byte("damaged"), nil
	}
	return s.testCloud.Get(ctx, k)
}

func TestClaimUnavailableInput(t *testing.T) {
	for _, sc := range []struct {
		name               string
		err                error
		corrupt, temporary bool
	}{
		{name: "deleted", err: fs.ErrNotExist}, {name: "forbidden", err: fs.ErrPermission}, {name: "corrupt", corrupt: true}, {name: "temporary", err: errors.New("temporary connection error"), temporary: true},
	} {
		t.Run(sc.name, func(t *testing.T) {
			db, home := isolatedArchiveDB(t)
			ctx := context.Background()
			cloud := &interruptedRead{testCloud: testCloud{objects: map[string][]byte{}, reads: map[string]int{}}}
			const prefix = "qa/claim"
			db.SetArchiveReader(New(db, home, prefix, cloud, serviceconfig.SessionArchiveConfig{}).files)
			const id = "cold-input"
			largeGoal := strings.Repeat("accepted oversized goal ", 2000) // > 32 KiB spills to COS
			if _, _, e := db.SubmitOrSteer(taskdb.DefaultProjectID, "", id, "req", largeGoal); e != nil {
				t.Fatal(e)
			}
			if e := db.Request(taskdb.Control{ID: "review", TaskID: id, Kind: "approval", Payload: []byte(`{"call_id":"r"}`)}); e != nil {
				t.Fatal(e)
			}
			cold := t.TempDir()
			db.SetArchiveReader(New(db, cold, prefix, cloud, serviceconfig.SessionArchiveConfig{}).files)
			cloud.err, cloud.corrupt = sc.err, sc.corrupt
			// Approval previews live purely in MySQL and remain readable even during COS outages.
			if _, e := db.Control("review"); e != nil {
				t.Fatal("DB-resident approval failed during COS outage", e)
			}
			l, e := db.ClaimNext(ctx, "worker", time.Minute)
			if e == nil || l.Owner != "" {
				t.Fatal("invalid claim", l, e)
			}
			row, e := db.Task(id)
			if e != nil || row.Error == "" || row.Owner != "" {
				t.Fatal("lost task status", row, e)
			}
			if sc.temporary && (row.Status != "queued" || row.PauseReason != "input_retry") || !sc.temporary && (row.Status != "paused" || row.PauseReason != "input_unavailable") {
				t.Fatal(row)
			}
			if _, e = db.ClaimNext(ctx, "another", time.Minute); !errors.Is(e, sql.ErrNoRows) {
				t.Fatal("retry storm", e)
			}
			cloud.err, cloud.corrupt = nil, false
			if sc.temporary {
				if _, e := db.Exec("UPDATE tasks SET lease_until=TIMESTAMPADD(SECOND,-1,UTC_TIMESTAMP(6)) WHERE id=?", id); e != nil {
					t.Fatal(e)
				}
			} else if e := db.EnqueueResume(id); e != nil {
				t.Fatal(e)
			}
			if l, e = db.ClaimNext(ctx, "healthy", time.Minute); e != nil || l.Goal != largeGoal {
				t.Fatal("restored input", l, e)
			}
			row, e = db.Task(id)
			if e != nil || row.Error != "" || row.PauseReason != "" {
				t.Fatal("stale error after recovery", row, e)
			}
		})
	}
}
