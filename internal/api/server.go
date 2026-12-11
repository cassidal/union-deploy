package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
)

const DefaultSocket = "/run/union-agent/agent.sock"

func SocketForState(dir string) string {
	if dir == "/var/lib/union-agent" {
		return DefaultSocket
	}
	return filepath.Join(dir, "agent.sock")
}

type Server struct {
	http    *http.Server
	handler *Handler
	lock    *os.File
	done    chan error
}

// Start locks the socket name before inspecting stale files. This also prevents
// two agents with different state directories from unlinking each other's socket.
func Start(path string, handler *Handler) (*Server, error) {
	started := false
	defer func() {
		if !started {
			handler.stopAdmission()
			handler.finish()
		}
	}()
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > 100 {
		return nil, errors.New("invalid or too long Unix socket path")
	}
	if err := privatefs.Directory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	lock, err := privatefs.Lock(path + ".lock")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	if info, err := os.Lstat(path); err == nil {
		var stat unix.Stat_t
		if info.Mode()&os.ModeSocket == 0 || unix.Lstat(path, &stat) != nil || stat.Uid != uint32(os.Geteuid()) {
			return nil, errors.New("socket path is occupied by an unsafe file")
		}
		connection, dialErr := net.DialTimeout("unix", path, 200*time.Millisecond)
		if dialErr == nil {
			connection.Close()
			return nil, errors.New("socket is in use")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, errors.New("cannot verify stale socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	s := &Server{handler: handler, lock: lock, done: make(chan error, 1)}
	s.http = &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		err := s.http.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		s.done <- err
	}()
	ok = true
	started = true
	return s, nil
}

func (s *Server) Done() <-chan error { return s.done }

func (s *Server) Shutdown(ctx context.Context) error {
	s.handler.stopAdmission()
	err := s.http.Shutdown(ctx)
	if err != nil {
		_ = s.http.Close()
	}
	// Closing HTTP connections is not enough: detached admissions must finish
	// before the owning agent can close SQLite and release the state lock.
	s.handler.finish()
	return errors.Join(err, s.lock.Close())
}
