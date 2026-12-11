package repository

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func repositoryFixture(t *testing.T, quota int64) (http.Handler, string) {
	t.Helper()
	root := t.TempDir()
	password, err := bcrypt.GenerateFromPassword([]byte("fixture-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(root, "auth")
	os.WriteFile(auth, append([]byte("writer:"), password...), 0600)
	data := filepath.Join(root, "data")
	os.Mkdir(data, 0700)
	h, err := Handler("vault", data, auth, quota)
	if err != nil {
		t.Fatal(err)
	}
	return h, data
}
func TestRepositoryIsolationAppendOnlyAndQuota(t *testing.T) {
	h, data := repositoryFixture(t, 1024)
	request := func(method, path string, body []byte, auth bool) int {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		if auth {
			r.SetBasicAuth("writer", "fixture-password")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if status := request("POST", "/vault/?create=true", nil, false); status != 401 {
		t.Fatal(status)
	}
	if status := request("POST", "/vault/?create=true", nil, true); status != 200 {
		t.Fatal(status)
	}
	config := []byte("encrypted config fixture")
	if status := request("POST", "/vault/config", config, true); status != 200 {
		t.Fatal(status)
	}
	if status := request("POST", "/vault/config", []byte("replacement"), true); status < 400 {
		t.Fatal("config overwritten")
	}
	payload := []byte("encrypted snapshot fixture")
	id := fmt.Sprintf("%x", sha256.Sum256(payload))
	if status := request("POST", "/vault/snapshots/"+id, payload, true); status != 200 {
		t.Fatal(status)
	}
	if status := request("DELETE", "/vault/snapshots/"+id, nil, true); status < 400 {
		t.Fatal("history deleted")
	}
	if status := request("POST", "/vault/snapshots/"+id, payload, true); status < 400 {
		t.Fatal("history overwritten")
	}
	// Lock removal remains possible, as required by normal restic operations.
	if status := request("POST", "/vault/locks/"+id, payload, true); status != 200 {
		t.Fatal(status)
	}
	if status := request("DELETE", "/vault/locks/"+id, nil, true); status != 200 {
		t.Fatal(status)
	}
	oversized := bytes.Repeat([]byte("x"), 2000)
	largeID := fmt.Sprintf("%x", sha256.Sum256(oversized))
	if status := request("POST", "/vault/data/"+largeID, oversized, true); status < 400 {
		t.Fatal("quota ignored")
	}
	for _, path := range []string{"/another/?create=true", "/vault/nested/?create=true", "/vault/../other/?create=true", "/vault/data/../nested/?create=true", "/vault%2fnested/?create=true", "/vault/config?create=true", "/vault//config"} {
		if status := request("POST", path, nil, true); status < 400 {
			t.Fatal("path escaped", path, status)
		}
	}
	if b, err := os.ReadFile(filepath.Join(data, "vault", "config")); err != nil || !bytes.Equal(b, config) {
		t.Fatal("config changed", err)
	}
}
func TestRepositoryRestrictsRawPaths(t *testing.T) {
	h := Restrict("vault", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201) }))
	for _, path := range []string{"/vault/config", "/vault/data/", "/vault/snapshots/" + strings.Repeat("a", 64)} {
		r := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 201 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestConfigBoundRejectsChunkedOversizeBeforeCreation(t *testing.T) {
	h, data := repositoryFixture(t, 1024)
	call := func(path string, body []byte) int {
		r := httptest.NewRequest("POST", path, bytes.NewReader(body))
		r.ContentLength = -1
		r.SetBasicAuth("writer", "fixture-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if status := call("/vault/?create=true", nil); status != 200 {
		t.Fatal(status)
	}
	if status := call("/vault/config", bytes.Repeat([]byte("x"), (64<<10)+1)); status != 413 {
		t.Fatal(status)
	}
	if _, err := os.Stat(filepath.Join(data, "vault", "config")); !os.IsNotExist(err) {
		t.Fatal("oversized config created", err)
	}
	if status := call("/vault/config", []byte("valid small config")); status != 200 {
		t.Fatal(status)
	}
}
func TestConcurrentUploadsRespectQuota(t *testing.T) {
	h, _ := repositoryFixture(t, 1024)
	init := httptest.NewRequest("POST", "/vault/?create=true", nil)
	init.SetBasicAuth("writer", "fixture-password")
	h.ServeHTTP(httptest.NewRecorder(), init)
	results := make(chan int, 2)
	start := make(chan struct{})
	for _, value := range []byte{'x', 'y'} {
		go func(value byte) {
			payload := bytes.Repeat([]byte{value}, 600)
			r := httptest.NewRequest("POST", fmt.Sprintf("/vault/data/%x", sha256.Sum256(payload)), bytes.NewReader(payload))
			r.ContentLength = -1
			r.SetBasicAuth("writer", "fixture-password")
			w := httptest.NewRecorder()
			<-start
			h.ServeHTTP(w, r)
			results <- w.Code
		}(value)
	}
	close(start)
	a, b := <-results, <-results
	if (a == 200) == (b == 200) {
		t.Fatal("quota must allow exactly one upload", a, b)
	}
}
