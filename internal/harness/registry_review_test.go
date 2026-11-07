package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryReviewRejectsOversizedConfig(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	path := filepath.Join(s.Home, "registry.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Configure("fixture", "root", strings.Repeat("x", 1024*1024+1)); err == nil || !strings.Contains(err.Error(), "registry too large") {
		t.Fatalf("expected clear registry size error, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("oversized config changed registry bytes")
	}
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal("old registry is unreadable:", err)
	}
	if p.Config["root"] != "." {
		t.Fatal("oversized config replaced old root")
	}
}

func TestRegistryReviewSizeLimitIncludesNewline(t *testing.T) {
	const limit = 1024 * 1024
	s, _ := fixture(t, successfulScript, false)
	if err := s.Configure("fixture", "root", ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Home, "registry.json")
	empty, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// ASCII adds exactly one serialized byte per character; the file already includes its newline.
	root := strings.Repeat("x", limit-len(empty))
	if err = s.Configure("fixture", "root", root); err != nil {
		t.Fatal("rejected exact-size registry:", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != limit || before[len(before)-1] != '\n' {
		t.Fatalf("expected %d bytes including newline, got %d", limit, len(before))
	}
	if err = s.Configure("fixture", "root", root+"x"); err == nil || !strings.Contains(err.Error(), "registry too large") {
		t.Fatalf("expected newline-inclusive size rejection, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("one-byte overflow changed registry bytes")
	}
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal("exact-size registry is unreadable:", err)
	}
	if p.Config["root"] != root {
		t.Fatal("one-byte overflow replaced exact-size root")
	}
}
