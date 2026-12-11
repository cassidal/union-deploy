package dashboard

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
)

// A request is durable before SSH. Its exact payload and connection metadata
// survive a lost response or UI restart; retries never invent a new request ID.
type Record struct {
	Host      inventory.Host `json:"host"`
	Request   api.Request    `json:"request"`
	CreatedAt time.Time      `json:"createdAt"`
	Response  *api.Response  `json:"response,omitempty"`
	Unknown   bool           `json:"unknown"`
}

type journal struct {
	mu      sync.Mutex
	dir     string
	lock    *os.File
	records map[string]Record
	busy    map[string]bool
}

func openJournal(dir string) (*journal, error) {
	if err := privatefs.Directory(dir); err != nil {
		return nil, err
	}
	lock, err := privatefs.Lock(filepath.Join(dir, "ui.lock"))
	if err != nil {
		return nil, err
	}
	j := &journal{dir: dir, lock: lock, records: map[string]Record{}, busy: map[string]bool{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		lock.Close()
		return nil, err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		f, err := privatefs.File(filepath.Join(dir, e.Name()), false)
		if err != nil {
			lock.Close()
			return nil, err
		}
		var r Record
		err = json.NewDecoder(f).Decode(&r)
		f.Close()
		if err != nil || spec.ValidateID(r.Request.RequestID) != nil || r.Host.Validate() != nil || e.Name() != r.Request.RequestID+".json" {
			lock.Close()
			return nil, errors.New("invalid UI journal")
		}
		if _, err = api.EncodeRequest(r.Request); err != nil {
			lock.Close()
			return nil, err
		}
		j.records[r.Request.RequestID] = r
	}
	return j, nil
}

// Called with j.mu held. fsync + rename + directory fsync precede admission.
func (j *journal) save(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, ".request-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(j.dir, r.Request.RequestID+".json")); err != nil {
		return err
	}
	if err = privatefs.SyncDir(j.dir); err != nil {
		return err
	}
	j.records[r.Request.RequestID] = r
	return nil
}

func (j *journal) list() []Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]Record, 0, len(j.records))
	for _, r := range j.records {
		out = append(out, r)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].CreatedAt.After(out[k].CreatedAt) })
	return out
}
