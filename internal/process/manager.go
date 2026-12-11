// Package process owns bounded subprocesses. Callers supply an executable and
// argv, never a shell command. Arguments, environment and output are not logged.
package process

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

var ErrClosed = errors.New("process manager is shutting down")

type Manager struct {
	mu     sync.Mutex
	closed bool
	active map[uint64]context.CancelFunc
	next   uint64
	wg     sync.WaitGroup
	grace  time.Duration
}

func New(grace time.Duration) *Manager {
	return &Manager{active: make(map[uint64]context.CancelFunc), grace: grace}
}

type Result struct {
	Stdout    []byte
	Stderr    []byte
	Truncated bool
}

type limitedBuffer struct {
	data      []byte
	truncated bool
	limit     int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	limit := b.limit
	if limit <= 0 {
		limit = 64 * 1024
	}
	n := len(p)
	remaining := limit - len(b.data)
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	b.data = append(b.data, p...)
	return n, nil
}

// Run returns only after the child is reaped and its remaining process group is
// killed. systemd's control-group policy is the outer boundary for SIGKILL of
// the agent and children that deliberately create another process group.
func (m *Manager) Run(ctx context.Context, executable string, args []string) (Result, error) {
	return m.RunCommand(ctx, Command{Executable: executable, Args: args})
}

type Command struct {
	Directory   string
	Executable  string
	Args        []string
	Input       []byte
	Stdin       io.Reader
	Environment []string
	OutputLimit int
}

func (m *Manager) RunCommand(ctx context.Context, command Command) (Result, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Result{}, ErrClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	m.next++
	id := m.next
	m.active[id] = cancel
	m.wg.Add(1)
	m.mu.Unlock()
	defer func() { cancel(); m.mu.Lock(); delete(m.active, id); m.mu.Unlock(); m.wg.Done() }()
	cmd := exec.CommandContext(ctx, command.Executable, command.Args...)
	cmd.Dir = command.Directory
	cmd.Env = append([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}, command.Environment...)
	configure(cmd)
	limit := command.OutputLimit
	if limit <= 0 {
		limit = 64 * 1024
	}
	stdout, stderr := limitedBuffer{limit: limit}, limitedBuffer{limit: 64 * 1024}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Stdin = command.Stdin
	if cmd.Stdin == nil {
		cmd.Stdin = bytes.NewReader(command.Input)
	}
	var timerMu sync.Mutex
	var timer *time.Timer
	finished := false
	cmd.Cancel = func() error {
		timerMu.Lock()
		defer timerMu.Unlock()
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		timer = time.AfterFunc(m.grace, func() {
			timerMu.Lock()
			defer timerMu.Unlock()
			if !finished {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		})
		return err
	}
	cmd.WaitDelay = m.grace
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
		timerMu.Lock()
		finished = true
		if timer != nil {
			timer.Stop()
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		timerMu.Unlock()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return Result{Stdout: stdout.data, Stderr: stderr.data, Truncated: stdout.truncated || stderr.truncated}, err
}

func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	for _, cancel := range m.active {
		cancel()
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var _ io.Writer = (*limitedBuffer)(nil)
