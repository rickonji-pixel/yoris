package webapp

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func TestHTTPPollingReadsLiveStreamAndResumesCursor(t *testing.T) {
	for _, cancelTask := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancelTask), func(t *testing.T) {
			s := fixture(t)
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			s.config.Client = &harness.ModelClient{Key: "test", HTTP: &http.Client{Transport: transportFunc(func(q *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
			})}}
			w := request(s, "POST", "/api/runs", map[string]any{"mode": "agent", "goal": "test stream"})
			if w.Code != 202 {
				t.Fatal(w.Body.String())
			}
			id := object(t, w)["id"].(string)
			fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"第一段\"}}]}\n\n")
			first := await(t, s, id, func(a map[string]any) bool {
				for _, raw := range a["events"].([]any) {
					if raw.(map[string]any)["type"] == "assistant_delta" {
						return true
					}
				}
				return false
			})
			if first["done"] != false || first["final"] != "" {
				t.Fatal("partial stream treated as completed", first)
			}
			if first["goal"] != "test stream" {
				t.Fatal("snapshot did not preserve raw user goal", first["goal"])
			}
			listing := object(t, request(s, "GET", "/api/runs", nil))
			tasks := listing["tasks"].([]any)
			if listing["active_id"] != id || len(tasks) != 1 || tasks[0].(map[string]any)["goal"] != "test stream" {
				t.Fatal("task list lost active task or exposed appended runtime context", listing)
			}
			if w := request(s, "POST", "/api/runs", map[string]any{"mode": "agent", "resume_id": id}); w.Code != 409 {
				t.Fatal("same task resumed concurrently", w.Body.String())
			}
			cursor := int(first["next"].(float64))
			empty := object(t, request(s, "GET", "/api/runs/"+id+"?after="+strconv.Itoa(cursor), nil))
			if len(empty["events"].([]any)) != 0 || int(empty["next"].(float64)) != cursor {
				t.Fatal("cursor repeated earlier events", empty)
			}
			if cancelTask {
				request(s, "POST", "/api/runs/"+id+"/cancel", map[string]any{})
			} else {
				fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"第二段\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}
			last := await(t, s, id, func(a map[string]any) bool { return a["done"] == true })
			tail := object(t, request(s, "GET", "/api/runs/"+id+"?after="+strconv.Itoa(cursor), nil))
			if cancelTask {
				if last["status"] != "cancelled" || last["final"] != "" {
					t.Fatal(last)
				}
				found := false
				for _, raw := range tail["events"].([]any) {
					if raw.(map[string]any)["type"] == "assistant_incomplete" {
						found = true
					}
				}
				if !found {
					t.Fatal("cancelled partial message not marked incomplete")
				}
			} else {
				if last["status"] != "completed" || last["final"] != "第一段第二段" {
					t.Fatal(last)
				}
				text := ""
				for _, raw := range tail["events"].([]any) {
					e := raw.(map[string]any)
					if e["type"] == "assistant_delta" {
						text += e["message"].(string)
					}
				}
				if text != "第二段" {
					t.Fatal("cursor lost or duplicated text", text)
				}
			}
		})
	}
}
