package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"time"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

const applicationID = 0x554e494f // UNIO
const SchemaVersion = 9

var ErrSchema = errors.New("unsupported, inconsistent or unrecognized state schema")

type migration struct {
	version int
	script  string
}

func migrations() []migration {
	files := []string{"migrations/001_state.sql", "migrations/002_schedules.sql", "migrations/003_execution.sql", "migrations/004_runtime.sql", "migrations/005_backups.sql", "migrations/006_restores.sql", "migrations/007_remote.sql", "migrations/008_automation.sql", "migrations/009_recovery_assets.sql"}
	result := make([]migration, 0, len(files))
	for i, file := range files {
		b, err := migrationFiles.ReadFile(file)
		if err != nil {
			panic(err)
		} // Embedded build artifact, not user input.
		result = append(result, migration{i + 1, string(b)})
	}
	return result
}

// All pending migrations and their ledger entries commit together. Neither a
// failed migration nor a newer database triggers deletion or fallback to empty DB.
func migrate(ctx context.Context, db *sql.DB, steps []migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer tx.Rollback()
	var version, appID int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return err
	}
	if version < 0 || version > len(steps) || (version > 0 && appID != applicationID) || (version == 0 && appID != 0) {
		return ErrSchema
	}
	if version == 0 {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return ErrSchema
		}
	} else {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
			return fmt.Errorf("read migration ledger: %w", ErrSchema)
		}
		if count != version {
			return ErrSchema
		}
		for _, m := range steps[:version] {
			var checksum string
			if err := tx.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=?", m.version).Scan(&checksum); err != nil {
				return ErrSchema
			}
			if checksum != fmt.Sprintf("%x", sha256.Sum256([]byte(m.script))) {
				return ErrSchema
			}
		}
	}
	for _, m := range steps[version:] {
		if _, err := tx.ExecContext(ctx, m.script); err != nil {
			return fmt.Errorf("migration %d failed: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations VALUES (?, ?, ?)", m.version, fmt.Sprintf("%x", sha256.Sum256([]byte(m.script))), time.Now().UTC().UnixNano()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", m.version)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d", applicationID)); err != nil {
		return err
	}
	return tx.Commit()
}
