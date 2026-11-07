package webapp

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPRawToolNumbersAndDuplicates(t *testing.T) {
	s := fixture(t)
	for _, raw := range []string{
		`{"mode":"tool","plugin_id":"workspace","tool":"search","arguments":{"query":"第三题","limit":5.0000000000000001}}`,
		`{"mode":"tool","plugin_id":"workspace","tool":"search","arguments":{"query":"x","query":"第三题"}}`,
	} {
		q := httptest.NewRequest("POST", "http://"+s.config.Address+"/api/runs", strings.NewReader(raw))
		q.Header.Set("X-Harness-Token", s.token)
		q.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, q)
		if w.Code != 400 {
			t.Fatal("invalid raw arguments accepted", w.Code, w.Body.String())
		}
		s.mu.Lock()
		active := s.active
		s.mu.Unlock()
		if active != nil {
			t.Fatal("invalid request started task")
		}
	}
	raw := `{"mode":"tool","plugin_id":"workspace","tool":"search","arguments":{"query":"第三题","limit":5e0}}`
	q := httptest.NewRequest("POST", "http://"+s.config.Address+"/api/runs", strings.NewReader(raw))
	q.Header.Set("X-Harness-Token", s.token)
	q.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, q)
	if w.Code != 202 {
		t.Fatal("valid integer rejected", w.Body.String())
	}
	id := object(t, w)["id"].(string)
	a := await(t, s, id, func(a map[string]any) bool { return a["done"] == true })
	if a["status"] != "completed" {
		t.Fatal("normalized integer failed in actual plugin", a)
	}
}
