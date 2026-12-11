package backup

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"path/filepath"
	"reflect"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
	"uniondeploy/internal/spec"
)

var ErrManifest = errors.New("invalid backup manifest")
var ErrIntegrity = errors.New("backup integrity mismatch")
var ErrDatabase = errors.New("invalid vault database")

const MaxManifestBytes = 64 << 20

// ReadManifest never follows a symlink. Entries are metadata for comparison,
// never paths to be opened or created. Walk enumerates the actual source tree.
func ReadManifest(path string) (Manifest, error) {
	var m Manifest
	f, st, err := openAt(unix.AT_FDCWD, path)
	if err != nil {
		return m, ErrManifest
	}
	defer f.Close()
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > MaxManifestBytes {
		return m, ErrManifest
	}
	d := json.NewDecoder(io.LimitReader(f, MaxManifestBytes+1))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil {
		return m, ErrManifest
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return m, ErrManifest
	}
	if (m.Version != "union-backup/v1" && m.Version != "union-backup/v2" && m.Version != VolumeManifest) || m.Method != "stop-and-copy" || spec.ValidateID(m.OperationID) != nil || spec.ValidateID(m.NepodID) != nil || m.Generation == 0 || m.CapturedAt.IsZero() || len(m.Entries) == 0 || len(m.Entries) > MaxEntries {
		return m, ErrManifest
	}
	doc, err := spec.DecodeJSON(m.Document)
	if err != nil {
		return m, ErrManifest
	}
	n, ok := doc.(*spec.Nepod)
	if !ok || n.Metadata.ID != m.NepodID || n.Spec.Container.Image != m.Image {
		return m, ErrManifest
	}
	if m.Version == VolumeManifest {
		if !n.Spec.UsesVolumeBackup() || m.DataID != "" {
			return m, ErrManifest
		}
	} else if n.Spec.Profile == spec.DockerProfile || len(n.Spec.Data) != 1 || n.Spec.Data[0].ID != m.DataID {
		return m, ErrManifest
	}
	if m.Version == "union-backup/v1" {
		if m.ImageID != "" || len(m.RecoveryEntries) != 0 {
			return m, ErrManifest
		}
	} else {
		if len(m.ImageID) != 71 || m.ImageID[:7] != "sha256:" || !spec.ValidSHA256(m.ImageID[7:]) || len(m.RecoveryEntries) != 3 {
			return m, ErrManifest
		}
		found := map[string]bool{}
		for _, e := range m.RecoveryEntries {
			if found[e.Path] || e.ModifiedAt.IsZero() {
				return m, ErrManifest
			}
			found[e.Path] = true
			switch e.Path {
			case ".":
				if !e.Directory || e.Size != 0 || e.SHA256 != "" || e.Mode != 0700 {
					return m, ErrManifest
				}
			case "image.tar", "secrets.json":
				limit := int64(MaxImageBytes)
				if e.Path == "secrets.json" {
					limit = MaxSecretBundleBytes
				}
				if e.Directory || e.Size <= 0 || e.Size > limit || e.Mode != 0600 || !spec.ValidSHA256(e.SHA256) {
					return m, ErrManifest
				}
			default:
				return m, ErrManifest
			}
		}
	}
	seen := map[string]Entry{}
	for _, e := range m.Entries {
		if !filepath.IsLocal(e.Path) || filepath.Clean(e.Path) != e.Path || e.Mode > 0777 || e.Size < 0 || e.ModifiedAt.IsZero() {
			return m, ErrManifest
		}
		if _, ok := seen[e.Path]; ok {
			return m, ErrManifest
		}
		if e.Directory {
			if e.Size != 0 || e.SHA256 != "" {
				return m, ErrManifest
			}
		} else {
			b, err := hex.DecodeString(e.SHA256)
			if err != nil || len(b) != 32 {
				return m, ErrManifest
			}
		}
		seen[e.Path] = e
	}
	if e, ok := seen["."]; !ok || !e.Directory {
		return m, ErrManifest
	}
	if m.Version == VolumeManifest {
		if !MatchesVolumes(m.Entries, n.Spec.Data) {
			return m, ErrManifest
		}
	} else if e, ok := seen["db.sqlite3"]; !ok || e.Directory || e.Size < 16 {
		return m, ErrManifest
	}
	for _, e := range m.Entries {
		if e.Path != "." {
			parent, ok := seen[filepath.Dir(e.Path)]
			if !ok || !parent.Directory {
				return m, ErrManifest
			}
		}
	}
	return m, nil
}

// MatchesVolumes rejects extra or missing top-level paths before publication and restore.
func MatchesVolumes(entries []Entry, volumes []spec.Data) bool {
	expected := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		expected[v.ID] = true
	}
	for _, e := range entries {
		if e.Path == "." || filepath.Dir(e.Path) != "." {
			continue
		}
		if !e.Directory || !expected[e.Path] {
			return false
		}
		delete(expected, e.Path)
	}
	return len(expected) == 0
}

// CopyVerified hashes the bytes being copied, then compares the entire inventory
// (including unlisted extras and metadata). No partially copied tree is certified.
func CopyVerified(ctx context.Context, source, destination string, m Manifest, maxBytes int64) error {
	actual, _, err := walk(ctx, source, destination, maxBytes, destination == "")
	if err != nil {
		return err
	}
	if len(actual) != len(m.Entries) {
		return ErrIntegrity
	}
	expected := map[string]Entry{}
	for _, e := range m.Entries {
		expected[e.Path] = e
	}
	for _, e := range actual {
		if !reflect.DeepEqual(e, expected[e.Path]) {
			return ErrIntegrity
		}
	}
	return nil
}

// CheckSQLite runs only on the fresh, private candidate, with WAL processing
// enabled. immutable=1 would incorrectly ignore a surviving WAL. Never open the
// source snapshot or the active database through SQLite here.
func CheckSQLite(ctx context.Context, path string) error {
	f, st, err := openAt(unix.AT_FDCWD, path)
	if err != nil {
		return ErrDatabase
	}
	header := make([]byte, 16)
	_, err = io.ReadFull(f, header)
	f.Close()
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || string(header) != "SQLite format 3\x00" {
		return ErrDatabase
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "rw")
	q.Add("_pragma", "trusted_schema(0)")
	q.Add("_pragma", "query_only(1)")
	q.Add("_pragma", "busy_timeout(1000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return ErrDatabase
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return ErrDatabase
	}
	count := 0
	valid := true
	for rows.Next() {
		var result string
		if rows.Scan(&result) != nil || result != "ok" {
			valid = false
		}
		count++
	}
	err = rows.Err()
	rows.Close()
	if err != nil || !valid || count != 1 {
		return ErrDatabase
	}
	var tables int
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('users','ciphers','attachments')").Scan(&tables); err != nil || tables != 3 {
		return ErrDatabase
	}
	return ctx.Err()
}

const MaxImageBytes int64 = 2 << 30
const MaxSecretBundleBytes int64 = 1 << 20

func HashTree(ctx context.Context, source string, maxBytes int64) ([]Entry, error) {
	entries, _, err := walk(ctx, source, "", maxBytes, true)
	return entries, err
}
func VerifyRecovery(ctx context.Context, root string, m Manifest) error {
	if m.Version == "union-backup/v1" {
		return nil
	}
	return CopyVerified(ctx, filepath.Join(root, "recovery"), "", Manifest{Entries: m.RecoveryEntries}, MaxImageBytes+MaxSecretBundleBytes)
}
