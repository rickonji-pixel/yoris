package sessionpersist

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
	"github.com/go-sql-driver/mysql"
)

func isolatedArchiveDB(t *testing.T) (*taskdb.DB, string) {
	t.Helper()
	// ClaimNext reads the entire queue. Give each crashed worker fixture
	// its own queue, including on repeated or concurrent package runs.
	dsn := os.Getenv("TASKDB_MIGRATION_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL server with database creation enabled")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("qa_yoris_takeover_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	t.Setenv("TASKDB_TEST_MYSQL_DSN", cfg.FormatDSN())
	return archiveTestDB(t)
}

func TestLeaseTakesOverAfterPodDiskLoss(t *testing.T) {
	for _, effect := range []bool{false, true} {
		t.Run(fmt.Sprintf("effect=%v", effect), func(t *testing.T) {
			db, home := isolatedArchiveDB(t)
			ctx := context.Background()
			id := fmt.Sprintf("takeover-%d", time.Now().UnixNano())
			c := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
			const prefix = "qa/podloss"
			a := New(db, home, prefix, c, serviceconfig.SessionArchiveConfig{})
			db.SetArchiveReader(a.files)
			s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "test a cold takeover", Status: "queued"}
			if err := db.Claim(s, "old"); err != nil {
				t.Fatal(err)
			}
			sys := "system"
			s.Status, s.Revision = "running", 1
			s.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &s.Goal}}
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			if err := a.Flush(ctx, id, true); err != nil {
				t.Fatal(err)
			}
			// The segmenter seals a completed read between snapshots; its
			// assistant and tool response must both survive the later disk loss.
			frozen := taskstate.Call{ID: "kept", Tool: "builtin__list", Status: "done", Arguments: []byte("{}"), Semantics: "no_effect",
				Result: &tool.Response{ProtocolVersion: 1, CallID: "kept", OK: true, Result: json.RawMessage(`{"kept":"original"}`)}}
			frozenWire := taskstate.ToolCall{ID: frozen.ID, Type: "function", Function: taskstate.FunctionCall{Name: frozen.Tool, Arguments: "{}"}}
			result, _ := json.Marshal(frozen.Result)
			frozenResult := string(result)
			s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{frozenWire}}, taskstate.Message{Role: "tool", ToolCallID: frozen.ID, Content: &frozenResult})
			s.MessageSeqs = append(s.MessageSeqs, 0, 0)
			s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{frozen}}
			s.Revision++
			s.Calls, s.Successful = 1, 1
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			a.limits.MaxEntries = 2
			if err := a.Flush(ctx, id, false); err != nil {
				t.Fatal(err)
			}
			s.CurrentStep = nil
			s.CompletedSteps = 1
			s.Revision++
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			baseline := append([]taskstate.Message(nil), s.Messages...)
			before := c.puts
			s.Revision++
			private := "reasoning-kept-off-sql-" + id
			call := taskstate.Call{ID: "t1", Tool: "builtin__list", Status: "done", Arguments: []byte("{}"), Semantics: "no_effect"}
			lastEffect := 0
			if effect {
				call.Tool, call.Status, call.Semantics = "refund", "inflight", "unknown"
				lastEffect = 2
			}
			s.LastEffectStep = &lastEffect
			wire := taskstate.ToolCall{ID: call.ID, Type: "function", Function: taskstate.FunctionCall{Name: call.Tool, Arguments: "{}"}}
			s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ReasoningContent: private, ToolCalls: []taskstate.ToolCall{wire}})
			s.MessageSeqs = append(s.MessageSeqs, 0)
			if !effect {
				call.Result = &tool.Response{ProtocolVersion: 1, CallID: call.ID, OK: true, Result: json.RawMessage(`{"rows":42}`)}
				body, _ := json.Marshal(call.Result)
				text := string(body)
				s.Messages = append(s.Messages, taskstate.Message{Role: "tool", ToolCallID: call.ID, Content: &text})
				s.MessageSeqs = append(s.MessageSeqs, 0)
				s.Calls, s.Successful = 2, 2
			}
			s.CurrentStep = &taskstate.Step{Number: 2, Phase: "tools", AssistantIndex: len(baseline), Calls: []taskstate.Call{call}}
			if !effect {
				resultMessage := s.Messages[len(s.Messages)-1]
				s.Messages = s.Messages[:len(s.Messages)-1]
				s.MessageSeqs = s.MessageSeqs[:len(s.MessageSeqs)-1]
				s.Calls, s.Successful = 1, 1
				s.CurrentStep.Calls[0].Status, s.CurrentStep.Calls[0].Result = "pending", nil
				if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
					t.Fatal(err)
				}
				s.Revision++
				s.CurrentStep.Calls[0].Status = "inflight"
				if err := db.SaveRuntime(&s, "old", nil, true); err != nil {
					t.Fatal(err)
				}
				s.Revision++
				s.CurrentStep.Calls[0] = call
				s.Messages = append(s.Messages, resultMessage)
				s.MessageSeqs = append(s.MessageSeqs, 0)
				s.Calls, s.Successful = 2, 2
			}
			if err := db.SaveRuntime(&s, "old", nil, effect); err != nil {
				t.Fatal(err)
			}
			if !effect && c.puts != before {
				t.Fatal("ordinary journal save uploaded full context")
			}
			var sqlPayload []byte
			if err := db.QueryRow("SELECT payload FROM task_checkpoints WHERE task_id=?", id).Scan(&sqlPayload); err != nil || strings.Contains(string(sqlPayload), private) {
				t.Fatal("SQL checkpoint contains reasoning", err)
			}
			reopened, err := taskdb.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			same := New(reopened, home, prefix, c, serviceconfig.SessionArchiveConfig{})
			reopened.SetArchiveReader(same.files)
			exact, err := reopened.RuntimeCheckpoint(id)
			reopened.Close()
			if err != nil || !reflect.DeepEqual(exact.Messages, s.Messages) {
				t.Fatal("same disk restart lost model protocol", err)
			}
			fresh := t.TempDir()
			next, err := taskdb.Open(fresh)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			b := New(next, fresh, prefix, c, serviceconfig.SessionArchiveConfig{})
			next.SetArchiveReader(b.files)
			if _, err := db.Exec("UPDATE tasks SET lease_until=TIMESTAMPADD(SECOND,-1,UTC_TIMESTAMP(6)) WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			l, err := next.ClaimNext(ctx, "replacement", time.Minute)
			if err != nil || l.TaskID != id {
				t.Fatal("cold lease", l, err)
			}
			defer next.Release(l.TaskID, l.Owner)
			resumed, err := b.RecoverLeased(ctx, l)
			if effect {
				row, e := next.Task(id)
				guard, _, eg := next.RecoveryControl(id)
				if err == nil || e != nil || eg != nil || row.Status != "paused" || !guard.Blocked() {
					t.Fatal("unknown refund not fenced", err, e, eg, row.Status)
				}
				return
			}
			noticeText := ColdTakeoverNoticeText
			wantResumed := append(append([]taskstate.Message(nil), baseline...), taskstate.Message{Role: "user", Content: &noticeText})
			if err != nil || resumed.CurrentStep != nil || !reflect.DeepEqual(resumed.Messages, wantResumed) || resumed.CompletedSteps != 2 {
				t.Fatal("ordinary recovery", resumed, err)
			}
			resumed.Revision++
			if err := next.SaveRuntime(&resumed, l.Owner, nil, false); err != nil {
				t.Fatal("new owner cannot continue", err)
			}
			if err := b.Flush(ctx, id, true); err != nil {
				t.Fatal("subsequent checkpoint blocked on unavailable range", err)
			}
			segments, err := next.ArchiveSegments(ctx, id, 3)
			if err != nil || len(segments) != 1 {
				t.Fatal("expected gap segment", segments, err)
			}
			lines, err := b.files.ReadSegment(ctx, id, segments[0])
			if err != nil || len(lines) != 3 || !lines[0].Missing || !lines[1].Missing || lines[2].Missing || lines[2].Message.Content == nil || *lines[2].Message.Content != ColdTakeoverNoticeText {
				t.Fatal("missing explicit gap markers and ordinary notice record", lines, err)
			}
		})
	}
}
