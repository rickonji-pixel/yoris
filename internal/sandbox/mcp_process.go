package sandbox

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func execSandboxMCP(ctx context.Context, id string, args, env []string) error {
	// Docker exec may make this launcher a session leader: create a child process
	// group instead of trying to change the launcher's own group (EPERM).
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 300 * time.Millisecond
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := os.MkdirAll("/tmp/harness-jobs", 0700); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Cancel()
	pidfile := "/tmp/harness-jobs/" + id
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(cmd.Process.Pid)), 0600); err != nil {
		cmd.Cancel()
		cmd.Wait()
		return err
	}
	defer os.Remove(pidfile)
	return cmd.Wait()
}
