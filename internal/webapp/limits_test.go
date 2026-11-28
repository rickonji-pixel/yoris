package webapp

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func TestZIPPreservesExecutableScriptMetadata(t *testing.T) {
	files := echoFiles(t)
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, data := range files {
		h := &zip.FileHeader{Name: name}
		h.SetMode(0600)
		if name == "main.py" {
			h.SetMode(0755)
		}
		w, _ := z.CreateHeader(h)
		w.Write(data)
	}
	z.Close()
	source := t.TempDir()
	if _, err := extractZIP(b.Bytes(), source); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(source, "main.py"))
	if info.Mode().Perm() != 0700 {
		t.Fatalf("execution bit lost or public permissions restored: %v", info.Mode())
	}
	store, _ := harness.NewStore(t.TempDir(), "")
	if _, err := store.Install(source); err != nil {
		t.Fatal(err)
	}
	if err := store.Enable("echo", true); err != nil {
		t.Fatal(err)
	}
	tools, _ := store.Tools()
	result := (&harness.Runner{Store: store, Reviewer: func(context.Context, harness.ReviewInput) harness.Decision {
		return harness.Decision{Action: harness.Allow}
	}}).Call(context.Background(), tools["echo__echo"], map[string]any{"text": "executable script metadata"}, "exec-script")
	var output struct{ Text string }
	data, _ := json.Marshal(result.Result)
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	if !result.OK || output.Text != "[echo]executable script metadata" {
		t.Fatal("installed interpreter/script plugin did not run", result)
	}
}
func TestRunEventHistoryLimitCancelsWithoutUnboundedAppend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &run{cancel: cancel}
	for i := 0; i < 10001; i++ {
		r.record(harness.Event{Type: "tool_start", Tool: "demo__tool"})
	}
	if len(r.events) != 10000 || ctx.Err() == nil || r.err == "" {
		t.Fatal("event limit not enforced")
	}
	r = &run{cancel: cancel}
	r.record(harness.Event{Type: "assistant", Message: string(bytes.Repeat([]byte("x"), 8*1024*1024))})
	if len(r.events) != 0 || r.err == "" {
		t.Fatal("large event accepted")
	}
}
