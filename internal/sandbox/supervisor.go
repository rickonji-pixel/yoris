package sandbox

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const jobControlDir = "/tmp/harness-jobs"

// One worker owns one process family. These handles coordinate trusted workers;
// they are not an isolation boundary against another program with the same UID.
func runSupervised(ctx context.Context, id string, cmd *exec.Cmd) error {
	if err := enableSubreaper(); err != nil {
		return err
	}
	if err := os.MkdirAll(jobControlDir, 0700); err != nil {
		return err
	}
	base := filepath.Join(jobControlDir, id)
	listener, err := net.Listen("unix", base+".sock")
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			conn.Close()
			cancel()
		}
	}()
	// Preserve command arguments/streams, but bind cancellation to this supervisor.
	child := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	child.Dir, child.Env = cmd.Dir, cmd.Env
	child.Stdin, child.Stdout, child.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	child.WaitDelay = 300 * time.Millisecond
	child.Cancel = func() error { return syscall.Kill(-child.Process.Pid, syscall.SIGKILL) }
	// A stop can arrive before docker exec has started this worker.
	if _, err := os.Stat(base + ".cancel"); err == nil {
		cancel()
	}
	err = child.Start()
	if err == nil {
		if _, e := os.Stat(base + ".cancel"); e == nil {
			cancel()
		}
		err = child.Wait()
	}
	cmd.ProcessState = child.ProcessState
	cleanupErr := reapDescendants()
	result := "ok"
	if cleanupErr != nil {
		result = cleanupErr.Error()
	}
	// A completion receipt is written only after all adopted descendants are gone.
	if e := os.WriteFile(base+".result", []byte(result), 0600); e != nil {
		return e
	}
	if e := os.Rename(base+".result", base+".done"); e != nil {
		return e
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return err
}

func stopSupervised(id string) error {
	if err := os.MkdirAll(jobControlDir, 0700); err != nil {
		return err
	}
	base := filepath.Join(jobControlDir, id)
	if err := os.WriteFile(base+".cancel", nil, 0600); err != nil {
		return err
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(base + ".done"); err == nil {
			if string(b) == "ok" {
				return nil
			}
			return fmt.Errorf("worker cleanup not confirmed: %s", b)
		}
		if conn, err := net.DialTimeout("unix", base+".sock", 100*time.Millisecond); err == nil {
			conn.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("worker stop not confirmed")
}
