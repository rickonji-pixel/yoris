package webapp

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func fixture(t *testing.T) *Server {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	store, _ := harness.NewStore(workspace, "")
	for _, id := range []string{"workspace", "reports"} {
		if _, err = store.Install(filepath.Join(root, "plugins", id)); err != nil {
			t.Fatal(err)
		}
		if err = store.Enable(id, true); err != nil {
			t.Fatal(err)
		}
	}
	setReportEffect(t, store, harness.EffectDestructive) // 审批生命周期测试夹具
	sample := filepath.Join(workspace, "examples/workspace")
	os.MkdirAll(sample, 0700)
	os.WriteFile(filepath.Join(sample, "brief.md"), []byte("第三题要求：真实工具与审批"), 0600)
	s, err := New(context.Background(), Config{Reviewer: func(_ context.Context, in harness.ReviewInput) harness.Decision {
		a := harness.Allow
		if in.Effect == harness.EffectUnknown || in.Effect == harness.EffectDestructive {
			a = harness.Ask
		}
		return harness.Decision{Action: a, Source: "test", Reason: "fixture"}
	}, Store: store, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}
func request(s *Server, method, path string, value any) *httptest.ResponseRecorder {
	var b []byte
	if value != nil {
		b, _ = json.Marshal(value)
	}
	r := httptest.NewRequest(method, "http://"+s.config.Address+path, bytes.NewReader(b))
	r.Header.Set("X-Harness-Token", s.token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func object(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var a map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatal(err, w.Body.String())
	}
	return a
}
func await(t *testing.T, s *Server, id string, condition func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		a := object(t, request(s, "GET", "/api/runs/"+id, nil))
		if condition(a) {
			return a
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("run did not reach expected state", request(s, "GET", "/api/runs/"+id, nil).Body.String())
	return nil
}
func startSave(t *testing.T, s *Server, name string) string {
	t.Helper()
	w := request(s, "POST", "/api/runs", map[string]any{"mode": "tool", "plugin_id": "reports", "tool": "save", "arguments": map[string]any{"filename": name, "content": "actual approved output"}})
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	return object(t, w)["id"].(string)
}
func TestLocalSecurityAndKeyNeverExposed(t *testing.T) {
	s := fixture(t)
	s.config.Client = &harness.ModelClient{Key: "SECRET_SENTINEL"}
	for _, a := range []string{"0.0.0.0:8763", "localhost:8763", "127.0.0.1:-1", "127.0.0.1:65536", "evil.test:8763"} {
		if _, err := New(context.Background(), Config{Store: s.config.Store, Address: a}); err == nil {
			t.Fatalf("accepted public/bad address %s", a)
		}
	}
	for _, tc := range []struct {
		host, origin, token string
		code                int
	}{
		{s.config.Address, "", s.token, 200}, {"evil.test:8763", "", s.token, 403}, {s.config.Address, "http://evil.test", s.token, 403}, {s.config.Address, "", "", 403},
	} {
		q := httptest.NewRequest("GET", "http://"+s.config.Address+"/api/plugins", nil)
		q.Host = tc.host
		q.Header.Set("Origin", tc.origin)
		q.Header.Set("X-Harness-Token", tc.token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, q)
		if w.Code != tc.code {
			t.Fatal(tc, w.Code)
		}
	}
	for _, path := range []string{"/api/bootstrap", "/api/plugins", "/", "/manus-routes.json"} {
		w := request(s, "GET", path, nil)
		if w.Code != 200 || strings.Contains(w.Body.String(), "SECRET_SENTINEL") {
			t.Fatal(path, w.Code, "missing page or leaked key")
		}
	}
	if w := request(s, "GET", "/api/plugins/enable", nil); w.Code != 405 {
		t.Fatal("GET modified state", w.Code)
	}
	q := httptest.NewRequest("POST", "http://"+s.config.Address+"/api/plugins/enable", strings.NewReader(`{"plugin_id":"reports","enabled":false}`))
	q.Header.Set("X-Harness-Token", s.token)
	q.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, q)
	if w.Code != 415 {
		t.Fatal("simple form accepted")
	}
}
func TestWebApprovalReloadWrongIDAndExactlyOnce(t *testing.T) {
	s := fixture(t)
	id := startSave(t, s, "approved.md")
	a := await(t, s, id, func(a map[string]any) bool { return a["pending"] != nil })
	p := a["pending"].(map[string]any)
	file := filepath.Join(s.config.Store.Workspace, "outputs/reports/approved.md")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("write happened before approval")
	}
	// A fresh page can pull from cursor zero without restarting the job.
	again := object(t, request(s, "GET", "/api/runs/"+id+"?after=0", nil))
	if again["pending"].(map[string]any)["id"] != p["id"] {
		t.Fatal("pending approval lost on reload")
	}
	if w := request(s, "POST", "/api/runs/"+id+"/approve", map[string]any{"approval_id": "wrong", "approve": true}); w.Code != 409 {
		t.Fatal("wrong approval accepted")
	}
	if w := request(s, "POST", "/api/runs", map[string]any{"mode": "tool", "plugin_id": "workspace", "tool": "search", "arguments": map[string]any{"query": "第三题"}}); w.Code != 202 {
		t.Fatal("independent simultaneous task rejected")
	}
	payload := map[string]any{"approval_id": p["id"], "approve": true}
	if w := request(s, "POST", "/api/runs/"+id+"/approve", payload); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := request(s, "POST", "/api/runs/"+id+"/approve", payload); w.Code != 409 {
		t.Fatal("duplicate approval accepted")
	}
	a = await(t, s, id, func(a map[string]any) bool { return a["done"] == true })
	if a["status"] != "completed" {
		t.Fatal(a)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "actual approved output" {
		t.Fatal("actual file not written", err)
	}
	if w := request(s, "GET", "/api/runs/"+id+"?after=-1", nil); w.Code != 400 {
		t.Fatal("bad cursor accepted")
	}
}
func TestWebDenialCancelAndConfigChangeDoNotWrite(t *testing.T) {
	for _, action := range []string{"deny", "cancel", "change"} {
		t.Run(action, func(t *testing.T) {
			s := fixture(t)
			id := startSave(t, s, "denied.md")
			a := await(t, s, id, func(a map[string]any) bool { return a["pending"] != nil })
			p := a["pending"].(map[string]any)
			if action == "cancel" {
				request(s, "POST", "/api/runs/"+id+"/cancel", map[string]any{})
			} else {
				if action == "change" {
					w := request(s, "POST", "/api/plugins/config", map[string]any{"plugin_id": "reports", "key": "root", "value": "changed"})
					if w.Code != 200 {
						t.Fatal(w.Body.String())
					}
				}
				request(s, "POST", "/api/runs/"+id+"/approve", map[string]any{"approval_id": p["id"], "approve": action == "change"})
			}
			a = await(t, s, id, func(a map[string]any) bool { return a["done"] == true })
			code := map[string]string{"deny": "USER_DENIED", "cancel": "CANCELLED", "change": "PLUGIN_CHANGED"}[action]
			if !strings.Contains(a["error"].(string), code) {
				t.Fatal(a)
			}
			for _, dir := range []string{"outputs/reports", "changed"} {
				if _, err := os.Stat(filepath.Join(s.config.Store.Workspace, dir, "denied.md")); !os.IsNotExist(err) {
					t.Fatal("unapproved write occurred")
				}
			}
		})
	}
}
func makeZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, data := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func echoFiles(t *testing.T) map[string][]byte {
	t.Helper()
	root, _ := filepath.Abs("../..")
	files := map[string][]byte{}
	for _, name := range []string{"plugin.json", "main.py", "mcp_server.py"} {
		b, err := os.ReadFile(filepath.Join(root, "examples/echo-plugin", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	return files
}
func upload(t *testing.T, s *Server, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	f, _ := form.CreateFormFile("file", "echo.zip")
	f.Write(data)
	form.Close()
	q := httptest.NewRequest("POST", "http://"+s.config.Address+"/api/plugins/preview", &b)
	q.Header.Set("X-Harness-Token", s.token)
	q.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	s.ServeHTTP(w, q)
	return w
}
func TestWebZIPImportExtendsRealHost(t *testing.T) {
	s := fixture(t)
	w := upload(t, s, makeZip(t, echoFiles(t)))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	previewID := object(t, w)["id"]
	if _, err := s.config.Store.Get("echo"); err == nil {
		t.Fatal("preview installed code")
	}
	w = request(s, "POST", "/api/plugins/install", map[string]any{"preview_id": previewID, "trust": false})
	if w.Code != 400 {
		t.Fatal("no-trust install accepted")
	}
	w = request(s, "POST", "/api/plugins/install", map[string]any{"preview_id": previewID, "trust": true})
	if w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	p, _ := s.config.Store.Get("echo")
	if p.Enabled {
		t.Fatal("new plugin auto enabled")
	}
	w = request(s, "POST", "/api/plugins/enable", map[string]any{"plugin_id": "echo", "enabled": true})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w = request(s, "POST", "/api/runs", map[string]any{"mode": "tool", "plugin_id": "echo", "tool": "echo", "arguments": map[string]any{"text": "new capability"}})
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	a := await(t, s, object(t, w)["id"].(string), func(a map[string]any) bool { return a["done"] == true })
	b, _ := json.Marshal(a)
	if a["status"] != "completed" || !bytes.Contains(b, []byte("new capability")) {
		t.Fatal("imported tool did not run", a)
	}
	w = upload(t, s, makeZip(t, echoFiles(t)))
	w = request(s, "POST", "/api/plugins/install", map[string]any{"preview_id": object(t, w)["id"], "trust": true})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "already installed") {
		t.Fatal("plugin overwritten")
	}
}
func TestZIPRejectsTraversalSymlinkDuplicatesAndBomb(t *testing.T) {
	files := echoFiles(t)
	for _, bad := range []string{"../evil.txt", "/tmp/evil.txt", "a/../../evil.txt", "C:/evil.txt", "a\\evil.txt", "a/./evil.txt"} {
		t.Run(bad, func(t *testing.T) {
			m := map[string][]byte{}
			for k, v := range files {
				m[k] = v
			}
			m[bad] = []byte("bad")
			if _, err := extractZIP(makeZip(t, m), t.TempDir()); err == nil {
				t.Fatal("unsafe path accepted")
			}
		})
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for k, v := range files {
		w, _ := z.Create(k)
		w.Write(v)
	}
	h := &zip.FileHeader{Name: "link"}
	h.SetMode(os.ModeSymlink | 0600)
	w, _ := z.CreateHeader(h)
	w.Write([]byte("/tmp"))
	z.Close()
	if _, err := extractZIP(b.Bytes(), t.TempDir()); err == nil {
		t.Fatal("symlink accepted")
	}
	b.Reset()
	z = zip.NewWriter(&b)
	for k, v := range files {
		w, _ := z.Create(k)
		w.Write(v)
	}
	w, _ = z.Create("main.py")
	w.Write([]byte("duplicate"))
	z.Close()
	if _, err := extractZIP(b.Bytes(), t.TempDir()); err == nil {
		t.Fatal("duplicate accepted")
	}
	files["bomb.txt"] = bytes.Repeat([]byte("x"), maxPluginBytes+1)
	if _, err := extractZIP(makeZip(t, files), t.TempDir()); err == nil {
		t.Fatal("expanded bomb accepted")
	}
	nested := map[string][]byte{}
	delete(files, "bomb.txt")
	for k, v := range files {
		nested["echo-plugin/"+k] = v
	}
	if _, err := extractZIP(makeZip(t, nested), t.TempDir()); err != nil {
		t.Fatal("valid wrapped ZIP rejected", err)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestWebAgentUsesModelAndScopeThenRealApproval(t *testing.T) {
	s := fixture(t)
	turn := 0
	httpClient := &http.Client{Transport: transportFunc(func(q *http.Request) (*http.Response, error) {
		turn++
		bodyBytes, _ := io.ReadAll(q.Body)
		if turn == 1 && (!bytes.Contains(bodyBytes, []byte("relative_path_base")) || bytes.Contains(bodyBytes, []byte("Host capability scope"))) {
			t.Error("neutral runtime context missing or global directory boundary restored")
		}
		answer := `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"saved via actual result"}}]}`
		if turn == 1 {
			answer = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"save","tool_calls":[{"id":"save","type":"function","function":{"name":"reports__save","arguments":"{\"filename\":\"agent.md\",\"content\":\"actual agent output\"}"}}]}}]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}
	s.config.Client = &harness.ModelClient{Key: "test", HTTP: httpClient}
	w := request(s, "POST", "/api/runs", map[string]any{"mode": "agent", "goal": "save report"})
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	id := object(t, w)["id"].(string)
	a := await(t, s, id, func(a map[string]any) bool { return a["pending"] != nil })
	p := a["pending"].(map[string]any)
	request(s, "POST", "/api/runs/"+id+"/approve", map[string]any{"approval_id": p["id"], "approve": true})
	a = await(t, s, id, func(a map[string]any) bool { return a["done"] == true })
	if a["status"] != "completed" || a["final"] != "saved via actual result" {
		t.Fatal(a)
	}
	content, err := os.ReadFile(filepath.Join(s.config.Store.Workspace, "outputs/reports/agent.md"))
	if err != nil || string(content) != "actual agent output" {
		t.Fatal(err)
	}
}

func setReportEffect(t *testing.T, store *harness.Store, effect harness.Effect) {
	t.Helper()
	p, err := store.Get("reports")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.Tools[0].Effect = effect
	data, err := json.Marshal(p.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(store.PluginDir("reports"), "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
