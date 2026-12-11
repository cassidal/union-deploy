// Package repository constrains the pinned rest-server handler to one repository.
package repository

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"uniondeploy/internal/privatefs"

	restserver "github.com/restic/rest-server"
	"uniondeploy/internal/spec"
)

const Image = "restic/rest-server@sha256:d2aff06f47eb38637dff580c3e6bce4af98f386c396a25d32eb6727ec96214a5"

// Only protocol objects under /<id>/ are exposed: one BackupRepository owns
// exactly one encrypted repository, not an arbitrary directory namespace.
func Restrict(id string, next http.Handler) http.Handler {
	var writes sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		clean := strings.TrimSuffix(p, "/")
		if r.URL.RawPath != "" || strings.ContainsAny(p, "\\\x00") || path.Clean(clean) != clean || !strings.HasPrefix(clean, "/"+id) {
			http.NotFound(w, r)
			return
		}
		parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
		allowed := len(parts) >= 1 && parts[0] == id
		if len(parts) == 1 {
			allowed = allowed && r.Method == http.MethodPost && r.URL.RawQuery == "create=true"
		} else {
			allowed = allowed && r.URL.RawQuery == "" && len(parts) <= 3
			switch parts[1] {
			case "config":
				allowed = allowed && len(parts) == 2 && !strings.HasSuffix(p, "/")
			case "data", "index", "keys", "locks", "snapshots":
				if len(parts) == 3 {
					allowed = allowed && spec.ValidSHA256(parts[2]) && !strings.HasSuffix(p, "/")
				}
			default:
				allowed = false
			}
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
		// Upstream quota checks space before incrementing its counter. Serialize
		// mutations so concurrent uploads cannot race that check.
		if r.Method == http.MethodPost || r.Method == http.MethodDelete {
			writes.Lock()
			defer writes.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func Handler(id, dir, htpasswd string, quota int64) (http.Handler, error) {
	if spec.ValidateRepositoryID(id) != nil || quota <= 0 {
		return nil, errors.New("invalid repository settings")
	}
	return gate(dir, func() (http.Handler, error) {
		h, err := restserver.NewHandler(&restserver.Server{Path: dir, HtpasswdPath: htpasswd, AppendOnly: true, MaxRepoSize: quota})
		if err != nil {
			return nil, errors.New("repository initialization failed")
		}
		return Restrict(id, configBoundary(id, dir, h)), nil
	})
}

// Serve is a private container entry point, not the agent's command API.
func Serve(ctx context.Context, id string, quota int64) error {
	log.SetOutput(io.Discard) // upstream errors may include request paths; no access log
	h, err := Handler(id, "/data", "/config/auth", quota)
	if err != nil {
		return err
	}
	pair, err := tls.LoadX509KeyPair("/config/cert", "/config/key")
	if err != nil {
		return errors.New("repository TLS unavailable")
	}
	listener, err := net.Listen("tcp", ":8443")
	if err != nil {
		return errors.New("repository listen failed")
	}
	server := HTTPServer(h)
	server.TLSConfig.Certificates = []tls.Certificate{pair}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	select {
	case err = <-done:
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = server.Shutdown(stop)
		server.Close()
		<-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Upstream saveConfig does not use its quota writer or fsync. Bound the small
// format header separately and persist it before acknowledging repository init.
func configBoundary(id, dir string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/"+id+"/config" {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		r.Body.Close()
		if err != nil {
			http.Error(w, "invalid repository config", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		response := &deferredResponse{header: make(http.Header), status: http.StatusOK}
		next.ServeHTTP(response, r)
		if response.status >= 200 && response.status < 300 {
			f, e := os.Open(filepath.Join(dir, id, "config"))
			if e == nil {
				e = f.Sync()
				closeErr := f.Close()
				if e == nil {
					e = closeErr
				}
			}
			if e == nil {
				e = privatefs.SyncDir(filepath.Join(dir, id))
			}
			if e == nil {
				e = privatefs.SyncDir(dir)
			}
			if e != nil {
				http.Error(w, "repository write failed", http.StatusInternalServerError)
				return
			}
		}
		for key, values := range response.header {
			w.Header()[key] = values
		}
		w.WriteHeader(response.status)
		w.Write(response.body.Bytes())
	})
}

type deferredResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *deferredResponse) Header() http.Header         { return w.header }
func (w *deferredResponse) WriteHeader(status int)      { w.status = status }
func (w *deferredResponse) Write(p []byte) (int, error) { return w.body.Write(p) }

// HTTPServer uses independent HTTP/1.1 connections: serial quota writes must not
// wait for a different multiplexed body's shared HTTP/2 flow-control window.
func HTTPServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}
}
