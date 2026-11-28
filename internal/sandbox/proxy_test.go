package sandbox

import (
	"net"
	"net/http/httptest"
	"testing"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func TestPermissionSchemaAndProxyDestinations(t *testing.T) {
	tool := toolspec.PermissionDefinition()
	if tool.Approval != toolspec.ApprovalReview {
		t.Fatal("permission request bypasses review")
	}
	for _, args := range []map[string]any{{"reason": "need", "network": []any{"example.com:443"}}, {"reason": "read", "filesystem": []any{map[string]any{"path": "/project/data", "access": "read"}}, "scope": "call"}} {
		if err := tool.Tool.InputSchema.Validate(args, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, address := range []string{"127.0.0.1:443", "169.254.169.254:80", "foo.com:22", "*.foo.com:443", "user@foo.com:443", "localhost:80", "foo.com:443/path"} {
		if validNetworkDestination(address) == nil {
			t.Fatal(address)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.200", "198.18.0.1", "192.0.2.1", "240.0.0.1", "::1", "fc00::1", "fe80::1", "64:ff9b::7f00:1", "2002:7f00:1::1", "2001:db8::1", "0.0.0.0"} {
		if publicIP(net.ParseIP(ip)) {
			t.Fatal(ip)
		}
	}
	if !publicIP(net.ParseIP("1.1.1.1")) {
		t.Fatal("public IP rejected")
	}
	p := &permissionProxy{allowed: map[string]bool{}}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("CONNECT", "http://example.com:443", nil))
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}
