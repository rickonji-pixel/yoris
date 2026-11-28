package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
)

// One application entry point, separate processes. The child receives Docker
// configuration and its own token, never model/reviewer credentials.
func startExecutor(ctx context.Context, store *harness.Store, o options) (context.Context, func(), error) {
	if sandbox.Within(store.Workspace, store.Home) {
		return nil, nil, fmt.Errorf("start requires --home outside workspace")
	}
	if os.Getenv("HARNESS_EXECUTOR_URL") != "" {
		return nil, nil, fmt.Errorf("start owns its executor; use serve to connect an existing executor")
	}
	binary, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()
	defer writer.Close()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, nil, err
	}
	token := hex.EncodeToString(secret[:])
	child := exec.Command(binary, "executor", "--workspace", store.Workspace, "--id", "local", "--addr", "127.0.0.1:0", "--allow-commands", "--image", o.sandboxImage, "--cpus", o.sandboxCPUs, "--memory", o.sandboxMemory)
	child.Env = mcpclient.ProcessEnv()
	// Colima does not normally share macOS's per-user /var/folders directory.
	// Keep manager scratch outside the workspace and in a VM-visible location.
	scratch := os.Getenv("HARNESS_SANDBOX_TMPDIR")
	if scratch == "" && runtime.GOOS == "darwin" {
		scratch = "/tmp"
	}
	if scratch != "" {
		child.Env = append(child.Env, "TMPDIR="+scratch)
	}
	for _, key := range []string{"HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"} {
		if v, ok := os.LookupEnv(key); ok {
			child.Env = append(child.Env, key+"="+v)
		}
	}
	child.Env = append(child.Env, "HARNESS_EXECUTOR_TOKEN="+token, "HARNESS_EXECUTOR_READY_FD=3")
	child.ExtraFiles = []*os.File{writer}
	child.Stdout, child.Stderr = os.Stderr, os.Stderr
	if err := child.Start(); err != nil {
		return nil, nil, err
	}
	writer.Close()
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = child.Wait(); close(done); cancel() }()
	cleanup := func() {
		cancel()
		_ = child.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = child.Process.Kill()
			<-done
			fmt.Fprintln(os.Stderr, "Executor forced to stop; sandbox cleanup not confirmed")
		}
	}
	type ready struct {
		Address string `json:"address"`
	}
	result := make(chan ready, 1)
	go func() { var v ready; _ = json.NewDecoder(reader).Decode(&v); result <- v }()
	select {
	case v := <-result:
		if v.Address == "" {
			cleanup()
			return nil, nil, fmt.Errorf("executor failed before readiness")
		}
		os.Setenv("HARNESS_EXECUTOR_URL", "http://"+v.Address)
		os.Setenv("HARNESS_EXECUTOR_ID", "local")
		os.Setenv("HARNESS_EXECUTOR_TOKEN", token)
		return runCtx, cleanup, nil
	case <-runCtx.Done():
		cleanup()
		return nil, nil, fmt.Errorf("executor startup interrupted")
	case <-time.After(45 * time.Second):
		cleanup()
		return nil, nil, fmt.Errorf("executor startup timed out")
	}
}
