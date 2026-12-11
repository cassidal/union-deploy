package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
)

type Store struct {
	db         *sql.DB
	lock       *os.File
	closeOnce  sync.Once
	closeErr   error
	executorMu sync.Mutex
	executing  bool
}

// AcquireExecutor supplements the process-level state lock: even two engines
// sharing the same Store cannot observe/retry an effect concurrently.
func (s *Store) AcquireExecutor() (func(), error) {
	s.executorMu.Lock()
	defer s.executorMu.Unlock()
	if s.executing {
		return nil, ErrLocked
	}
	s.executing = true
	var once sync.Once
	return func() { once.Do(func() { s.executorMu.Lock(); s.executing = false; s.executorMu.Unlock() }) }, nil
}

func Open(ctx context.Context, dir string) (_ *Store, err error) {
	lock, err := lockDirectory(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{lock: lock}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	for _, name := range []string{"secrets", "nepods", "staging", "repositories", "artifacts"} {
		if err := PrivateDirectory(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}
	marker := filepath.Join(dir, "initialized")
	_, markerErr := os.Lstat(marker)
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return nil, markerErr
	}
	initialized := markerErr == nil
	if initialized {
		if err := checkPath(marker, false); err != nil {
			return nil, err
		}
	}
	filename := filepath.Join(dir, "state.db")
	info, statErr := os.Lstat(filename)
	if initialized && (errors.Is(statErr, os.ErrNotExist) || (statErr == nil && info.Size() == 0)) {
		return nil, ErrMissingDatabase
	}
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := checkPath(filename+suffix, false); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	f, err := privateFile(filename, !initialized)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filename}
	query := url.Values{"mode": {"rw"}, "_txlock": {"immediate"}, "_pragma": {"foreign_keys(1)", "synchronous(FULL)", "busy_timeout(5000)", "fullfsync(1)"}}
	u.RawQuery = query.Encode()
	s.db, err = sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)
	var integrity string
	if err := s.db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil {
		return nil, fmt.Errorf("check state database: %w", err)
	}
	if integrity != "ok" {
		return nil, errors.New("state database integrity check failed")
	}
	if initialized {
		var version int
		if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return nil, err
		}
		if version == 0 {
			return nil, ErrSchema
		}
	}
	if err := migrate(ctx, s.db, migrations()); err != nil {
		return nil, err
	}
	var journal string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		return nil, err
	}
	if journal != "wal" {
		return nil, errors.New("state database requires WAL mode")
	}
	for pragma, expected := range map[string]int{"foreign_keys": 1, "synchronous": 2} {
		var actual int
		if err := s.db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&actual); err != nil {
			return nil, err
		}
		if actual != expected {
			return nil, errors.New("required SQLite durability settings are unavailable")
		}
	}
	if !initialized {
		// The marker prevents silently creating a fresh DB if a later deployment
		// loses state.db. SQLite commits its schema before the marker is synced.
		f, err := privateFile(marker, true)
		if err != nil {
			return nil, err
		}
		_, writeErr := f.WriteString("union-state-v1\n")
		syncErr := f.Sync()
		closeErr := f.Close()
		if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
			return nil, err
		}
	}
	if err := syncDir(dir); err != nil {
		return nil, err
	}
	return s, nil
}

// Close drains database calls before releasing the ownership lock. File locks
// are also released by the kernel after abrupt process termination.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.db != nil {
			s.closeErr = s.db.Close()
		}
		if s.lock != nil {
			s.closeErr = errors.Join(s.closeErr, s.lock.Close())
		}
	})
	return s.closeErr
}

type Stats struct {
	SchemaVersion int `json:"schemaVersion"`
	Resources     int `json:"resources"`
	Queued        int `json:"queued"`
	Running       int `json:"running"`
	Schedules     int `json:"schedules"`
	WaitingDriver int `json:"waitingDriver"`
	Blocked       int `json:"blocked"`
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var result Stats
	result.SchemaVersion = SchemaVersion
	err := s.db.QueryRowContext(ctx, `SELECT
        (SELECT count(*) FROM resources),
        (SELECT count(*) FROM operations WHERE status='queued'),
        (SELECT count(*) FROM operations WHERE status='running'),
        (SELECT count(*) FROM schedules),
        (SELECT count(*) FROM operation_execution e JOIN operations o ON o.id=e.operation_id WHERE o.status='queued' AND e.phase='waiting_driver'),
        (SELECT count(*) FROM operation_execution e JOIN operations o ON o.id=e.operation_id WHERE o.status='running' AND e.phase='blocked')`).Scan(&result.Resources, &result.Queued, &result.Running, &result.Schedules, &result.WaitingDriver, &result.Blocked)
	return result, err
}
