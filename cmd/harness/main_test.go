package main

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestConfirmInputRules(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        bool
	}{
		{"yes", "y\n", true}, {"uppercase yes", "YES\n", true}, {"no", "n\n", false},
		{"empty line", "\n", false}, {"other input", "anything\n", false}, {"eof", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := confirm(context.Background(), bufio.NewReader(strings.NewReader(tc.input)), "test approval"); got != tc.want {
				t.Fatalf("got=%v want=%v", got, tc.want)
			}
		})
	}
}
func TestConfirmWaitsForInputRatherThanGeneratingNo(t *testing.T) {
	read, write := io.Pipe()
	defer read.Close()
	defer write.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result := make(chan bool, 1)
	go func() { result <- confirm(ctx, bufio.NewReader(read), "test waiting approval") }()
	select {
	case got := <-result:
		t.Fatalf("approval returned before any input: %v", got)
	case <-time.After(80 * time.Millisecond):
	}
	if _, err := io.WriteString(write, "y\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		if !got {
			t.Fatal("explicit y was not approved")
		}
	case <-ctx.Done():
		t.Fatal("approval did not receive input")
	}
}
func TestConfirmReturnsOnContextCancellation(t *testing.T) {
	read, write := io.Pipe()
	defer read.Close()
	defer write.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan bool, 1)
	go func() { result <- confirm(ctx, bufio.NewReader(read), "test cancelled approval") }()
	cancel()
	select {
	case got := <-result:
		if got {
			t.Fatal("cancelled approval was granted")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not stop waiting")
	}
}
