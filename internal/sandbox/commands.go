package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type commandJob struct {
	mu              sync.Mutex
	output          []byte
	truncated       bool
	done            chan struct{}
	cancel          context.CancelFunc
	exitCode        int
	reason          string
	finished        time.Time
	session         string
	stopUnconfirmed bool
}

func (j *commandJob) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := len(p)
	remaining := 256*1024 - len(j.output)
	if len(p) > remaining {
		j.output = append(j.output, p[:remaining]...)
		j.truncated = true
		j.reason = "output_limit"
		j.cancel()
	} else {
		j.output = append(j.output, p...)
	}
	return n, nil
}
func (e *Server) command(ctx context.Context, in toolspec.Invocation) (any, error) {
	id, _ := in.Arguments["job_id"].(string)
	var j *commandJob
	if in.Tool == "exec_command" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.sandbox == nil {
			current, err := os.Stat(e.info.Workspace)
			if err != nil {
				return nil, err
			}
			original, err := e.root.Stat(".")
			if err != nil || !os.SameFile(current, original) {
				return nil, fmt.Errorf("workspace identity changed")
			}

		}
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return nil, fmt.Errorf("executor is closing")
		}
		for key, v := range e.jobs {
			v.mu.Lock()
			expired := !v.finished.IsZero() && time.Since(v.finished) > 10*time.Minute
			v.mu.Unlock()
			if expired {
				delete(e.jobs, key)
			}
		}
		if len(e.jobs) >= 64 {
			// Retain recent results without blocking new work behind completed jobs.
			oldestID := ""
			var oldest time.Time
			for key, v := range e.jobs {
				select {
				case <-v.done:
				default:
					continue
				}
				v.mu.Lock()
				if !v.stopUnconfirmed && (oldestID == "" || v.finished.Before(oldest)) {
					oldestID, oldest = key, v.finished
				}
				v.mu.Unlock()
			}
			if oldestID != "" {
				delete(e.jobs, oldestID)
			}
		}
		if len(e.jobs) >= 64 {
			e.mu.Unlock()
			return nil, fmt.Errorf("command capacity reached; inspect unresolved jobs")
		}
		active := 0
		for _, v := range e.jobs {
			select {
			case <-v.done:
			default:
				active++
			}
		}
		if active >= 4 {
			e.mu.Unlock()
			return nil, fmt.Errorf("at most 4 commands may run concurrently")
		}
		runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(toolspec.IntegerArg(in.Arguments, "timeout_seconds", 120))*time.Second)
		j = &commandJob{done: make(chan struct{}), cancel: cancel, exitCode: -1}
		id = toolspec.NewID()
		cmd := exec.CommandContext(runCtx, "/bin/sh", "-c", in.Arguments["command"].(string))
		cmd.Dir = e.info.Workspace
		cmd.Env = append(mcpclient.ProcessEnv(), "HOME="+e.info.Workspace, "XDG_CACHE_HOME="+filepath.Join(e.info.Workspace, ".cache"))
		cmd.Stdout = j
		cmd.Stderr = j
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 300 * time.Millisecond
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		var executionEnv *environment
		if e.sandbox != nil {
			env, _ := in.Config["sandbox_env"].(*environment)
			if env == nil {
				cancel()
				e.mu.Unlock()
				return nil, fmt.Errorf("missing sandbox environment")
			}
			j.session, _ = in.Config["sandbox_session"].(string)
			var err error
			executionEnv, err = e.sandbox.execution(ctx, j.session, env, id)
			if err != nil {
				cancel()
				e.mu.Unlock()
				return nil, err
			}
			env = executionEnv
			cmd = e.sandbox.command(runCtx, "exec", env.id, "/usr/local/bin/harness", "sandbox-worker", "command", id, fmt.Sprint(toolspec.IntegerArg(in.Arguments, "timeout_seconds", 120)), in.Arguments["command"].(string))
			cmd.Stdout = j
			cmd.Stderr = j
			cmd.Cancel = func() error {
				// Shared workers clean only their own descendants; grants retain dedicated containers.
				if err := e.sandbox.remove(env); err != nil {
					return err
				}
				return cmd.Process.Kill()
			}
		}
		if err := cmd.Start(); err != nil {
			cancel()
			e.mu.Unlock()
			if executionEnv != nil {
				e.sandbox.finishExecution(j.session, executionEnv)
			}
			return nil, err
		}
		e.jobs[id] = j
		e.mu.Unlock()
		go func() {
			err := cmd.Wait()
			if e.sandbox == nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			} else {
				if cleanupErr := e.sandbox.finishExecution(j.session, executionEnv); cleanupErr != nil {
					j.mu.Lock()
					j.reason = "sandbox stop not confirmed: " + cleanupErr.Error()
					j.stopUnconfirmed = true
					j.mu.Unlock()
				}
				env, _ := in.Config["sandbox_env"].(*environment)
				if env != nil && env.scope == "call" {
					if err := e.sandbox.release(j.session, env); err != nil {
						j.mu.Lock()
						j.reason = "permission cleanup not confirmed"
						j.stopUnconfirmed = true
						j.mu.Unlock()
					}
				}
			}
			j.mu.Lock()
			j.exitCode = cmd.ProcessState.ExitCode()
			if j.reason == "" && runCtx.Err() != nil {
				j.reason = runCtx.Err().Error()
			}
			if err != nil && j.reason == "" {
				j.reason = err.Error()
			}
			j.finished = time.Now()
			j.mu.Unlock()
			cancel()
			close(j.done)
		}()
		timer := time.NewTimer(time.Duration(toolspec.IntegerArg(in.Arguments, "yield_ms", 1000)) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			cancel()
			<-j.done
			return nil, fmt.Errorf("command result uncertain after cancellation; inspect workspace")
		case <-j.done:
		case <-timer.C:
		}
	} else {
		e.mu.Lock()
		j = e.jobs[id]
		e.mu.Unlock()
		session, _ := in.Config["sandbox_session"].(string)
		if j == nil || e.sandbox != nil && j.session != session {
			return nil, fmt.Errorf("unknown/expired command; never restart automatically")
		}
		if in.Tool == "stop_command" {
			j.cancel()
			select {
			case <-j.done:
			case <-ctx.Done():
				return nil, fmt.Errorf("stop result uncertain")
			}
		}
		if in.Tool == "poll_command" {
			timer := time.NewTimer(time.Duration(toolspec.IntegerArg(in.Arguments, "wait_ms", 0)) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-j.done:
			case <-timer.C:
			}
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.stopUnconfirmed {
		return nil, fmt.Errorf("stop result uncertain: %s", j.reason)
	}
	cursor := toolspec.IntegerArg(in.Arguments, "cursor", 0)
	if cursor > len(j.output) {
		return nil, fmt.Errorf("cursor exceeds output size")
	}
	// Bound each JSON response even when escaping binary output.
	end := cursor + 32*1024
	if end > len(j.output) {
		end = len(j.output)
	}
	result := map[string]any{"job_id": id, "output": string(j.output[cursor:end]), "next_cursor": end, "has_more": end < len(j.output), "running": j.finished.IsZero(), "truncated": j.truncated, "reason": j.reason}
	if !j.finished.IsZero() {
		result["exit_code"] = j.exitCode
	}
	return result, nil
}
