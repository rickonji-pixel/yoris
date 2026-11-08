package webapp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConcurrentTasksKeepIndependentApprovalsAndCancellation(t *testing.T) {
	s := fixture(t)
	s.config.Timeout = 30 * time.Second
	ids := []string{}
	pending := []map[string]any{}
	for i := 0; i < 7; i++ {
		id := startSave(t, s, fmt.Sprintf("concurrent-%d.md", i))
		ids = append(ids, id)
		state := await(t, s, id, func(v map[string]any) bool { return v["pending"] != nil })
		pending = append(pending, state["pending"].(map[string]any))
	}
	listing := object(t, request(s, "GET", "/api/runs", nil))
	if len(listing["active_ids"].([]any)) != 7 {
		t.Fatal("live tasks were rejected or evicted", listing)
	}
	wrong := request(s, "POST", "/api/runs/"+ids[1]+"/approve", map[string]any{"approval_id": pending[0]["id"], "approve": true})
	if wrong.Code != 409 {
		t.Fatal("approval crossed task boundary", wrong.Body.String())
	}
	request(s, "POST", "/api/runs/"+ids[0]+"/cancel", map[string]any{})
	await(t, s, ids[0], func(v map[string]any) bool { return v["done"] == true })
	state := object(t, request(s, "GET", "/api/runs/"+ids[1], nil))
	if state["status"] != "waiting_approval" {
		t.Fatal("cancellation affected another task", state)
	}
	approved := request(s, "POST", "/api/runs/"+ids[1]+"/approve", map[string]any{"approval_id": pending[1]["id"], "approve": true})
	if approved.Code != 200 {
		t.Fatal(approved.Body.String())
	}
	state = await(t, s, ids[1], func(v map[string]any) bool { return v["done"] == true })
	if state["status"] != "completed" {
		t.Fatal(state)
	}
	if _, err := os.Stat(filepath.Join(s.config.Store.Workspace, "outputs/reports/concurrent-1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.config.Store.Workspace, "outputs/reports/concurrent-0.md")); !os.IsNotExist(err) {
		t.Fatal("cancelled write executed", err)
	}
}
