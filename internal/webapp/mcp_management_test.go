package webapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func TestMCPManagementDiscoveryAndBrokenServiceIsolation(t *testing.T) {
	s := fixture(t)
	// A management list reads disk without spawning even a broken executable.
	file := filepath.Join(s.config.Store.PluginDir("reports"), "main.py")
	os.WriteFile(file, []byte("raise RuntimeError('broken fixture')\n"), 0600)
	w := request(s, "GET", "/api/mcp/servers", nil)
	var rows []harness.MCPServerView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != 2 {
		t.Fatal(w.Body.String())
	}
	w = request(s, "POST", "/api/mcp/check", map[string]string{"id": "reports"})
	if w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = request(s, "POST", "/api/mcp/check", map[string]string{"id": "workspace"})
	var probe harness.MCPProbe
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &probe) != nil || len(probe.Tools) != 2 || probe.ProtocolVersion == "" {
		t.Fatal(w.Body.String())
	}
	// Malformed manifests remain visible and can be disabled to recover.
	os.WriteFile(filepath.Join(s.config.Store.PluginDir("reports"), "plugin.json"), []byte("broken"), 0600)
	w = request(s, "GET", "/api/mcp/servers", nil)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || rows[0].Error == "" || rows[1].Error != "" {
		t.Fatal(w.Body.String())
	}
	w = request(s, "POST", "/api/plugins/enable", map[string]any{"plugin_id": "reports", "enabled": false})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}
func TestMCPProbeDoesNotCallOrEnableTools(t *testing.T) {
	s := fixture(t)
	if err := s.config.Store.Enable("reports", false); err != nil {
		t.Fatal(err)
	}
	w := request(s, "POST", "/api/mcp/check", map[string]string{"id": "reports"})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	p, _ := s.config.Store.Get("reports")
	if p.Enabled {
		t.Fatal("probe enabled server")
	}
	if _, err := os.Stat(filepath.Join(s.config.Store.Workspace, "outputs", "reports")); !os.IsNotExist(err) {
		t.Fatal("probe produced report files")
	}
}
func TestMCPManagementRouteSecurityAndConcurrency(t *testing.T) {
	s := fixture(t)
	if w := request(s, "GET", "/mcp", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "MCP 服务") {
		t.Fatal(w.Code)
	}
	r := httptest.NewRequest("GET", "http://"+s.config.Address+"/api/mcp/servers", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("missing token accepted")
	}
	if w := request(s, "GET", "/api/mcp/check", nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatal(w.Code)
	}
	for i := 0; i < cap(s.checkSlots); i++ {
		s.checkSlots <- struct{}{}
	}
	w = request(s, "POST", "/api/mcp/check", map[string]string{"id": "workspace"})
	if w.Code != 429 {
		t.Fatal(w.Code)
	}
	for i := 0; i < cap(s.checkSlots); i++ {
		<-s.checkSlots
	}
	if w := request(s, "POST", "/api/mcp/check", map[string]string{"id": "../escape"}); w.Code != 400 {
		t.Fatal(w.Code)
	}
}
