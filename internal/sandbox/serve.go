package sandbox

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

// Serve is a standalone process entry point; credentials are never command-line arguments.
func Serve(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("executor", flag.ContinueOnError)
	addr := f.String("addr", "127.0.0.1:8770", "listen address (numeric loopback; place TLS proxy/tunnel in front)")
	workspace := f.String("workspace", "", "fixed workspace")
	id := f.String("id", "", "executor identity")
	backend := f.String("backend", "docker", "docker sandbox (default) or explicitly trusted-host")
	image := f.String("image", "localharness-sandbox:dev", "prebuilt sandbox image")
	cpus := f.String("cpus", "2", "CPU usage limit per environment")
	memory := f.String("memory", "4g", "memory limit per environment")
	commands := f.Bool("allow-commands", false, "enable shell commands (model review still required)")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *workspace == "" {
		return fmt.Errorf("executor requires --workspace and --id")
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("executor listens on numeric loopback only; use HTTPS proxy or SSH tunnel")
	}
	e, err := NewServer(Config{Workspace: *workspace, ID: *id, Token: os.Getenv("HARNESS_EXECUTOR_TOKEN"), AllowCommands: *commands, Backend: *backend, Image: *image, CPUs: *cpus, Memory: *memory})
	if err != nil {
		return err
	}
	defer e.Close()
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	if raw := os.Getenv("HARNESS_EXECUTOR_READY_FD"); raw != "" {
		fd, err := strconv.Atoi(raw)
		if err != nil || fd < 3 {
			listener.Close()
			return fmt.Errorf("invalid readiness descriptor")
		}
		pipe := os.NewFile(uintptr(fd), "readiness")
		err = json.NewEncoder(pipe).Encode(map[string]string{"address": listener.Addr().String()})
		pipe.Close()
		if err != nil {
			listener.Close()
			return err
		}
	}
	server := &http.Server{Handler: e, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			server.Close()
		case <-done:
		}
	}()
	fmt.Fprintf(os.Stderr, "Executor %s listening on %s; workspace=%s; commands=%t\n", *id, listener.Addr(), e.info.Workspace, *commands)
	err = server.Serve(listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}
