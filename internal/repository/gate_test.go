package repository

import (
	"context"
	"golang.org/x/sys/unix"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uniondeploy/internal/privatefs"
)

func TestGateExcludesActiveRequestsAndRefreshesQuota(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	entered := make(chan struct{})
	finish := make(chan struct{})
	var builds atomic.Int32
	h, err := gate(dir, func() (http.Handler, error) {
		builds.Add(1)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hold" {
				close(entered)
				<-finish
			}
			io.WriteString(w, "ok")
		}), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/hold", nil))
	}()
	<-entered
	if f, err := LockMaintenance(dir); err == nil {
		f.Close()
		t.Fatal("locked during request")
	}
	close(finish)
	<-done
	f, err := LockMaintenance(dir)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest("GET", "/", nil))
	if response.Code != 503 {
		t.Fatal(response.Code)
	}
	f.Write([]byte("new epoch"))
	f.Sync()
	f.Close()
	// Explicit time change makes the test independent of filesystem precision.
	os.Chtimes(filepath.Join(dir, GateFile), time.Now().Add(time.Second), time.Now().Add(time.Second))
	response = httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest("GET", "/", nil))
	if response.Code != 200 || builds.Load() != 2 {
		t.Fatal(response.Code, builds.Load())
	}
}

func TestSpaceDistinguishesUploadFromMaintenance(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	os.Mkdir(filepath.Join(dir, "vault"), 0700)
	os.WriteFile(filepath.Join(dir, "vault", "config"), []byte("config"), 0600)
	lock, err := privatefs.File(filepath.Join(dir, GateFile), true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	v := ObserveSpace(context.Background(), dir, "vault", 100)
	if v.Maintenance != "operator_required" || v.UsedBytes != 6 || v.QuotaRemainingBytes != 94 {
		t.Fatal(v)
	}
	unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	v = ObserveSpace(context.Background(), dir, "vault", 100)
	if v.Maintenance != "running" {
		t.Fatal(v)
	}
}
