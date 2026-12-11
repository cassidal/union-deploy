package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSQLiteDriverAndDurability(t *testing.T) {
	version, err := CheckDriver(context.Background())
	if err != nil || version == "" {
		t.Fatalf("driver check failed: %q %v", version, err)
	}
	filename := filepath.Join(t.TempDir(), "probe.db")
	db, err := sql.Open("sqlite", filename)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE resources (id TEXT PRIMARY KEY, generation INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO resources VALUES ('vault', 1)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := sql.Open("sqlite", filename)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var generation int
	if err := reopened.QueryRow("SELECT generation FROM resources WHERE id='vault'").Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if generation != 1 {
		t.Fatalf("committed value lost: %d", generation)
	}
}
