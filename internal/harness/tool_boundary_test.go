package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExactIntegerAndEnumContract(t *testing.T) {
	no := false
	schema := Schema{Type: "object", Properties: map[string]Property{"n": {Type: "integer"}}, Required: []string{"n"}, AdditionalProperties: &no}
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{"5", true}, {"5.0", true}, {"5e0", true}, {"-2e1", true}, {"9007199254740991", true},
		{"5.5", false}, {"5.0000000000000001", false}, {"9007199254740992", false},
		{"9007199254740991.1", false}, {"1e99999999", false}, {"1e-99999999", false}, {"true", false}, {`"5"`, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			var args map[string]any
			if err := DecodeStrict([]byte(`{"n":`+tc.raw+`}`), &args); err != nil {
				t.Fatal(err)
			}
			err := schema.Validate(args, true)
			if (err == nil) != tc.valid {
				t.Fatalf("input=%s err=%v", tc.raw, err)
			}
			if tc.valid {
				b, _ := json.Marshal(args)
				if strings.Contains(string(b), ".0") || strings.Contains(string(b), "e") {
					t.Fatalf("integer not normalized: %s", b)
				}
			}
		})
	}
	schema.Properties["n"] = Property{Type: "integer", Enum: []any{json.Number("5e0")}}
	if err := schema.Check(); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{float64(5), json.Number("5"), json.Number("5.0")} {
		if err := schema.Validate(map[string]any{"n": value}, true); err != nil {
			t.Fatal("equivalent enum value rejected", err)
		}
	}
	if err := schema.Validate(map[string]any{"n": json.Number("6")}, true); err == nil {
		t.Fatal("non-enum value accepted")
	}
	schema.Properties["n"] = Property{Type: "integer", Enum: []any{}}
	if err := schema.Check(); err == nil {
		t.Fatal("empty enum accepted")
	}
}

func TestStrictJSONDuplicateAndResourceBoundaries(t *testing.T) {
	for _, raw := range []string{
		`{"text":"first","text":"second"}`, `{"a":{"x":1,"x":2}}`,
		`[{"x":1,"x":2}]`, `{"x":1,"\u0078":2}`, `{} {}`,
		strings.Repeat("[", 130) + "0" + strings.Repeat("]", 130), string([]byte{'"', 0xff, '"'}),
	} {
		var value any
		if err := DecodeStrict([]byte(raw), &value); err == nil {
			t.Fatalf("ambiguous/unsafe JSON accepted: %.100s", raw)
		}
	}
	for _, raw := range []string{`{"a":{"x":1},"b":{"x":2}}`, `[1,2]`, `"config"`, `5`} {
		var value any
		if err := DecodeStrict([]byte(raw), &value); err != nil {
			t.Fatal(raw, err)
		}
	}
}

func TestAgentInvalidArgumentsRecoverWithoutExecution(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "executions")
	s, _ := fixture(t, fmt.Sprintf("open(%q,'a').write('x')\n", marker)+successfulScript, false)
	bad := []string{`{"text":true}`, `{}`, `null`, `{"text":"x","extra":1}`, `{"text":"x","text":"y"}`, `[]`}
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests > 1 && requests <= len(bad)+1 {
			var body struct {
				Messages []Message `json:"messages"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			last := body.Messages[len(body.Messages)-1]
			if last.Role != "tool" || !strings.Contains(*last.Content, "INVALID_ARGUMENTS") {
				t.Error("invalid arguments not fed back")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Error("bad arguments executed plugin")
			}
		}
		if requests <= len(bad) {
			reviewCalls(w, reviewCall(fmt.Sprint(requests), bad[requests-1]))
			return
		}
		if requests == len(bad)+1 {
			reviewCalls(w, reviewCall("valid", `{"text":"fixed"}`))
			return
		}
		reviewFinal(w, "fixed")
	}))
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s}}).Run(context.Background(), "fix tool args")
	b, _ := os.ReadFile(marker)
	if err != nil || answer != "fixed" || string(b) != "x" {
		t.Fatalf("answer=%q err=%v effects=%q", answer, err, b)
	}
}

func TestPluginErrorCodeDoesNotForgeHostDenial(t *testing.T) {
	s, _ := fixture(t, `print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':False,'error':{'code':'USER_DENIED','message':'plugin business condition'}}))`, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests <= 2 {
			reviewCalls(w, reviewCall(fmt.Sprint(requests), `{"text":"x"}`))
			return
		}
		reviewFinal(w, "business error")
	}))
	var events []Event
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}}).Run(context.Background(), "try business action")
	starts := 0
	for _, e := range events {
		if e.Type == "tool_start" {
			starts++
		}
		if e.Response != nil && e.Response.Source != "plugin" {
			t.Fatal("business error forged host denial", e.Response)
		}
	}
	if err != nil || starts != 2 {
		t.Fatalf("err=%v starts=%d", err, starts)
	}
}

func TestUnknownEffectsPreventRiskyToolReplayInOneRun(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "executions")
	s, _ := fixture(t, fmt.Sprintf("open(%q,'a').write('x')\nprint('broken stdout')", marker), true)
	requests, approvals := 0, 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests <= 2 {
			reviewCalls(w, reviewCall(fmt.Sprint(requests), fmt.Sprintf(`{"text":"attempt-%d"}`, requests)))
			return
		}
		var body struct {
			Messages []Message `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		last := body.Messages[len(body.Messages)-1]
		if !strings.Contains(*last.Content, "RETRY_UNSAFE") {
			t.Error("retry block was not fed back")
		}
		reviewFinal(w, "effects uncertain, verify first")
	}))
	var events []Event
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { approvals++; return true }, Emit: func(e Event) { events = append(events, e) }}
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner}).Run(context.Background(), "write once")
	b, _ := os.ReadFile(marker)
	if err != nil || approvals != 1 || string(b) != "x" {
		t.Fatalf("err=%v approvals=%d effects=%q", err, approvals, b)
	}
	results := resultEvents(events)
	first := results["1"][0]
	if first.Source != "host" || !first.EffectsUnknown || first.Error.Code != "PROTOCOL_ERROR" {
		t.Fatalf("unknown effects lost: %+v", first)
	}
	if len(results["1"]) != 1 || len(results["2"]) != 1 || results["2"][0].Error.Code != "RETRY_UNSAFE" {
		t.Fatal("wrong result pairing", results)
	}
	// State belongs to this Run only. A new user-run is not silently poisoned.
	requests = 0
	_, err = (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner}).Run(context.Background(), "new user attempt after checking")
	b, _ = os.ReadFile(marker)
	if err != nil || string(b) != "xx" {
		t.Fatal("state leaked across runs", err, string(b))
	}
}

func TestReadOnlyProtocolErrorStillAllowsRecovery(t *testing.T) {
	s, _ := fixture(t, "print('broken stdout')", false)
	requests, starts := 0, 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests <= 2 {
			reviewCalls(w, reviewCall(fmt.Sprint(requests), `{"text":"x"}`))
			return
		}
		reviewFinal(w, "failed honestly")
	}))
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) {
		if e.Type == "tool_start" {
			starts++
		}
	}}}).Run(context.Background(), "read")
	if err != nil || starts != 2 {
		t.Fatal("read-only recovery blocked", err, starts)
	}
}

func TestDisabledBrokenPluginDoesNotBlockHealthyDiscovery(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	source := filepath.Join(s.Workspace, "healthy-source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyPlugin(filepath.Join(s.Workspace, "source"), source); err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(source)
	if err != nil {
		t.Fatal(err)
	}
	m.ID = "healthy"
	b, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(source, "plugin.json"), b, 0600)
	if _, err = s.Install(source); err != nil {
		t.Fatal(err)
	}
	if err = s.Enable("healthy", true); err != nil {
		t.Fatal(err)
	}
	if err = s.Enable("fixture", false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(s.PluginDir("fixture"), "plugin.json"), []byte("broken"), 0600)
	tools, err := s.Tools()
	if err != nil || len(tools) != 7 {
		t.Fatal("disabled corrupt plugin blocked discovery", err)
	}
	result := (&Runner{Reviewer: fixtureReview, Store: s}).Call(context.Background(), tools["healthy__run"], map[string]any{"text": "works"}, "healthy")
	if !result.OK {
		t.Fatal(result)
	}
	if _, err = s.List(); err == nil || !strings.Contains(err.Error(), "fixture") {
		t.Fatal("management error missing plugin identity", err)
	}
	// A corrupted enabled plugin must not silently disappear.
	if err = s.mutate(func(r *Registry) error {
		i := r.Plugins["fixture"]
		i.Enabled = true
		r.Plugins["fixture"] = i
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Tools(); err == nil || !strings.Contains(err.Error(), "fixture") {
		t.Fatal("enabled corruption silently ignored", err)
	}
}

func TestNumericConfigurationApprovalSnapshotStable(t *testing.T) {
	s, b := fixture(t, `print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':True,'result':{'n':r['config']['n'],'integer':type(r['config']['n']) is int}}))`, true)
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.ConfigSchema.Properties["n"] = Property{Type: "integer", Enum: []any{float64(5)}}
	p.Manifest.ConfigSchema.Required = append(p.Manifest.ConfigSchema.Required, "n")
	p.Manifest.DefaultConfig["n"] = float64(5)
	data, _ := json.Marshal(p.Manifest)
	os.WriteFile(filepath.Join(s.PluginDir("fixture"), "plugin.json"), data, 0600)
	if err = s.Configure("fixture", "n", json.Number("5e0")); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { return true }}
	resp := runner.Call(context.Background(), b, map[string]any{"text": "x"}, "numeric")
	if !resp.OK || !strings.Contains(string(resp.Result), `"integer":true`) {
		t.Fatalf("numeric config misclassified as changed or noninteger: %+v", resp)
	}
	if err = s.Configure("fixture", "n", json.Number("5.0000000000000001")); err == nil {
		t.Fatal("rounded config accepted")
	}
	p, err = s.Get("fixture")
	if err != nil || p.Config["n"] != float64(5) {
		t.Fatal("failed config replaced old value", err, p.Config)
	}
}

func TestDuplicatePluginReplyRejectedAsUnknownEffects(t *testing.T) {
	script := `print('{"protocol_version":1,"call_id":'+json.dumps(r['call_id'])+',"ok":false,"ok":true,"result":null}')`
	s, b := fixture(t, script, false)
	resp := (&Runner{Reviewer: fixtureReview, Store: s}).Call(context.Background(), b, map[string]any{"text": "x"}, "duplicate")
	requireCode(t, resp, "PROTOCOL_ERROR")
	if !resp.EffectsUnknown || resp.Source != "host" {
		t.Fatal("unknown effects not marked", resp)
	}
}
