package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitPIDs(t *testing.T, path string) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			fields := strings.Fields(string(b))
			result := make([]int, 0, len(fields))
			for _, field := range fields {
				pid, err := strconv.Atoi(field)
				if err == nil {
					result = append(result, pid)
				}
			}
			if len(result) == 2 {
				return result
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("child processes did not start")
	return nil
}

func terminated(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	if runtime.GOOS == "linux" {
		// A killed grandchild can briefly remain a zombie awaiting PID 1's reap.
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err == nil {
			end := strings.LastIndex(string(b), ") ")
			if end >= 0 && len(b) > end+2 && b[end+2] == 'Z' {
				return true
			}
		}
	}
	return false
}

func TestShutdownKillsUncooperativeProcessGroup(t *testing.T) {
	m := New(100 * time.Millisecond)
	pidfile := filepath.Join(t.TempDir(), "pids")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Run(ctx, "/bin/sh", []string{"-c", `trap '' TERM; sleep 30 & printf '%s %s' "$$" "$!" > "$1"; wait`, "helper", pidfile})
		done <- err
	}()
	pids := waitPIDs(t, pidfile)
	t.Cleanup(func() { _ = syscall.Kill(-pids[0], syscall.SIGKILL) })
	stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	if err := m.Shutdown(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	for _, pid := range pids {
		deadline := time.Now().Add(time.Second)
		for !terminated(pid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !terminated(pid) {
			t.Fatalf("process %d survived shutdown", pid)
		}
	}
	if _, err := m.Run(context.Background(), "/bin/true", nil); !errors.Is(err, ErrClosed) {
		t.Fatal("command accepted during shutdown")
	}
}

func TestOutputBoundAndEnvironmentIsolation(t *testing.T) {
	t.Setenv("UNION_TEST_SECRET", "must-not-inherit")
	m := New(100 * time.Millisecond)
	defer m.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := m.Run(ctx, "/bin/sh", []string{"-c", `printf '%s' "${UNION_TEST_SECRET-unset}"`})
	if err != nil || string(result.Stdout) != "unset" {
		t.Fatalf("unexpected environment: %v", err)
	}
	result, err = m.Run(ctx, "/bin/sh", []string{"-c", "head -c 100000 /dev/zero"})
	if err != nil || !result.Truncated || len(result.Stdout) != 64*1024 {
		t.Fatalf("output was not bounded: %d %v", len(result.Stdout), err)
	}
}
