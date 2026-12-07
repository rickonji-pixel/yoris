package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// Worker is only entered inside the fixed, read-only container image.
// No credentials or container-management interfaces are available here.
func Worker(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "invoke" && taskIdentifier.MatchString(args[1]) {
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		child := exec.Command(binary, "sandbox-worker")
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		child.Env = os.Environ()
		return runSupervised(ctx, args[1], child)
	}
	if len(args) > 0 && args[0] == "command" {
		if len(args) != 4 || !taskIdentifier.MatchString(args[1]) {
			return fmt.Errorf("invalid command")
		}
		seconds, err := strconv.Atoi(args[2])
		if err != nil || seconds < 1 || seconds > 600 {
			return fmt.Errorf("invalid timeout")
		}
		ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", args[3])
		cmd.Dir = "/workspace"
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Env = os.Environ()
		err = runSupervised(ctx, args[1], cmd)
		if err != nil {
			if cmd.ProcessState == nil {
				return err
			}
			code := cmd.ProcessState.ExitCode()
			if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				code = 128 + int(status.Signal())
			}
			return &SandboxExitError{Code: code}
		}
		return nil
	}
	if len(args) == 2 && args[0] == "stop" {
		if !taskIdentifier.MatchString(args[1]) {
			return fmt.Errorf("invalid job")
		}
		return stopSupervised(args[1])
	}
	var in toolspec.Invocation
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 512*1024+1))
	if err != nil || len(data) > 512*1024 {
		return fmt.Errorf("input limit")
	}
	if err = toolspec.DecodeStrict(data, &in); err != nil {
		return err
	}
	var result any
	if in.Tool == "current_time" {
		now := time.Now()
		result = map[string]any{"local_time": now.Format(time.RFC3339), "utc_time": now.UTC().Format(time.RFC3339), "unix_seconds": now.Unix()}
	} else {
		def, ok := toolspec.Definitions(true)[in.Tool]
		if !ok {
			return fmt.Errorf("unsupported worker tool")
		}
		if err = def.Tool.InputSchema.Validate(in.Arguments, true); err != nil {
			return err
		}
		p, _ := in.Arguments["path"].(string)
		if p == "" && in.Tool == "grep" {
			p = "."
		}
		base := "/workspace"
		if strings.HasPrefix(p, "/workspace/") {
			p = strings.TrimPrefix(p, "/workspace/")
		}
		if strings.HasPrefix(p, "/extra/") {
			parts := strings.SplitN(strings.TrimPrefix(p, "/extra/"), "/", 2)
			if _, e := strconv.Atoi(parts[0]); e != nil {
				return fmt.Errorf("invalid extra mount")
			}
			base = "/extra/" + parts[0]
			p = "."
			if len(parts) == 2 {
				p = parts[1]
			}
		}
		if !fs.ValidPath(p) {
			return fmt.Errorf("path outside granted directories")
		}
		cleanBase := filepath.Clean(base)
		root, e := os.OpenRoot(cleanBase)
		if e != nil {
			return e
		}
		defer root.Close()
		in.Arguments["path"] = p
		result, err = runFilePolicy(ctx, in, root, cleanBase, "/usr/bin/rg", true)
	}
	v := toolspec.Response{ProtocolVersion: 1, CallID: in.CallID, Source: "sandbox", OK: err == nil}
	if err != nil {
		v.Error = &toolspec.ToolError{Code: "EXECUTION_ERROR", Message: err.Error()}
		v.EffectsUnknown = strings.Contains(err.Error(), "result uncertain")
	} else {
		v.Result, _ = json.Marshal(result)
	}
	return json.NewEncoder(os.Stdout).Encode(v)
}

type SandboxExitError struct{ Code int }

func (e *SandboxExitError) Error() string {
	return fmt.Sprintf("command exited with status %d", e.Code)
}
