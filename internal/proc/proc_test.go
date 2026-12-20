package proc

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A cancelled git push left its ssh running, holding the stderr pipe, and
// Wait blocked until ssh exited, two hours later. Cancelling must stop the
// tool's children too and return promptly.
func TestCancelStopsTheToolsChildren(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The tool starts a child that inherits stdout and stderr, as git does
	// with ssh, then waits on it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", pidFile)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	done := make(chan error, 1)
	go func() { done <- Run(cmd) }()
	child := waitPID(t, pidFile)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled tool reported success")
		}
	case <-time.After(WaitDelay + 5*time.Second):
		t.Fatal("Run still waiting after the cancel")
	}
	// Killed, it may linger as a zombie until init reaps it.
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(child, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatal("the tool's child survived the cancel")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A tool that succeeds but leaves something behind holding its pipes (a
// daemon in a session of its own) still succeeds, once WaitDelay is up.
func TestStragglerAfterSuccess(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not installed")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	cmd := exec.CommandContext(context.Background(), "sh", "-c", `setsid sleep 60 & echo $! > "$1"; echo out`, "sh", pidFile)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	start := time.Now()
	err := Run(cmd)
	if child, perr := readPID(pidFile); perr == nil {
		_ = syscall.Kill(child, syscall.SIGKILL)
	}
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "out" {
		t.Errorf("stdout = %q", got)
	}
	if took := time.Since(start); took > WaitDelay+5*time.Second {
		t.Errorf("Run took %s", took)
	}
}

func waitPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pid, err := readPID(path); err == nil {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the tool never started its child")
	return 0
}

func readPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}
