// Package store owns the agent's private state directory and durable SQLite state.
package store

import (
	"context"
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// CheckDriver exercises the actual bundled SQLite engine in an isolated in-memory
// database. It never creates or opens the future production state.db.
func CheckDriver(ctx context.Context) (string, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var version string
	if err := db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return "", err
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE probe (id INTEGER PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		return "", err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO probe VALUES (1, 'must-roll-back')"); err != nil {
		return "", err
	}
	if err := tx.Rollback(); err != nil {
		return "", err
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM probe").Scan(&count); err != nil {
		return "", err
	}
	if count != 0 {
		return "", fmt.Errorf("SQLite rollback verification failed")
	}
	return version, nil
}
