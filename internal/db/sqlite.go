package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// dsn builds the modernc.org/sqlite connection string for path. The driver
// treats each "_pragma" query parameter as a verbatim PRAGMA statement to run
// on every new physical connection (see modernc.org/sqlite's
// applyQueryParams), so this is how busy_timeout and journal_mode get set
// before any of our own SQL runs.
//
// The path goes in as a file: URI with "%", "?" and "#" percent-encoded:
// the driver splits its options off at the first "?", so a raw path holding
// one would be cut short and open another file (WIL-22). SQLite decodes the
// URI back to the exact path.
func dsn(path string, wal bool) string {
	q := "?_pragma=busy_timeout(5000)"
	if wal {
		q += "&_pragma=journal_mode(WAL)"
	}
	return fileURI(path) + q
}

var uriEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

// fileURI is path as an SQLite file: URI. An absolute path gets an empty
// authority ("file:///abs"), so a path that itself starts with "//" is not
// read as a host name.
func fileURI(path string) string {
	if filepath.IsAbs(path) {
		return "file://" + uriEscaper.Replace(path)
	}
	return "file:" + uriEscaper.Replace(path)
}

// Open opens (creating if needed) the SQLite database at path.
//
// path is a filesystem path, never an SQLite URI: every character is taken
// literally, so a name that starts with "file:" or holds "?" or "#" opens
// the file of exactly that name (see dsn). The one exception is ":memory:".
//
// It sets a 5s busy_timeout so a contended writer waits instead of failing
// instantly with SQLITE_BUSY, and tries to enable WAL journaling for better
// concurrent read/write behavior. WAL isn't available on every filesystem
// (e.g. a read-only mount, or certain network mounts) — if it can't be
// enabled, Open degrades to the default journal mode rather than failing;
// busy_timeout still applies either way.
//
// The pool is capped at one connection (SetMaxOpenConns(1)): the manifest is
// a single-writer store, so there is never a legitimate reason for a second
// concurrent connection. Capping it means a future leaked transaction (one
// that checks out the only connection and never returns it) surfaces as an
// obvious blocked/timed-out caller on the very next call, rather than
// quietly growing the pool and masking the leak.
func Open(path string) (*sql.DB, error) {
	restrictToOwner(path)
	db, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if pingErr := db.Ping(); pingErr != nil {
		_ = db.Close()
		db, err = sql.Open("sqlite", dsn(path, false))
		if err != nil {
			return nil, fmt.Errorf("open sqlite (WAL fallback): %w", err)
		}
		if pingErr := db.Ping(); pingErr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("open sqlite: %w", pingErr)
		}
	}
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS file_manifest (
			path TEXT PRIMARY KEY,
			size INTEGER NOT NULL,
			mtime INTEGER NOT NULL,
			hash TEXT NOT NULL,
			last_synced INTEGER NOT NULL
		);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate manifest schema: %w", err)
	}
	// SQLite has no ADD COLUMN IF NOT EXISTS, and a manifest created by an
	// older syncd must keep working in place, so each column is added only
	// when hasColumn says it is missing. Each ALTER TABLE is a literal at its
	// own Exec call: identifiers can't be bound as parameters, and no SQL
	// text here is ever built from or passed in as a variable.
	hasRemoteSize, err := hasColumn(db, "file_manifest", "remote_size")
	if err == nil && !hasRemoteSize {
		_, err = db.Exec(`ALTER TABLE file_manifest ADD COLUMN remote_size INTEGER`)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate manifest schema (remote_size): %w", err)
	}
	hasRemoteMtime, err := hasColumn(db, "file_manifest", "remote_mtime")
	if err == nil && !hasRemoteMtime {
		_, err = db.Exec(`ALTER TABLE file_manifest ADD COLUMN remote_mtime INTEGER`)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate manifest schema (remote_mtime): %w", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS job_state (
			job   TEXT NOT NULL,
			path  TEXT NOT NULL,
			size  INTEGER NOT NULL,
			mtime INTEGER NOT NULL,
			PRIMARY KEY (job, path)
		);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate job_state schema: %w", err)
	}
	// Sub-second mtime (WIL-8); NULL in rows an older syncd wrote.
	if err := addColumn(db, "job_state", "mtime_nsec", addMtimeNsecColumn); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate job_state schema (mtime_nsec): %w", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS dir_manifest (
			path TEXT PRIMARY KEY
		);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate dir_manifest schema: %w", err)
	}
	return db, nil
}

// restrictToOwner makes the database at path readable by its owner only:
// the manifest lists every synced path and its hash. It creates a missing
// database file as 0600 before SQLite opens it (SQLite gives its -wal and
// -shm files the database file's mode, and an empty file is an empty
// database), and tightens a database, and its side files, that an older
// syncd created world-readable. Best-effort: Open reports any real problem
// with path itself.
func restrictToOwner(path string) {
	// Open takes paths, not URIs: a name that starts with "file:" is a file
	// like any other and is restricted too.
	if path == "" || path == ":memory:" {
		return
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600); err == nil {
		_ = f.Close()
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		_ = os.Chmod(p, 0o600)
	}
}

// hasColumn reports whether table has a column named column. Both names
// are bound as parameters to the pragma_table_info table-valued function.
// addMtimeNsecColumn adds job_state's sub-second mtime (WIL-8).
const addMtimeNsecColumn = `ALTER TABLE job_state ADD COLUMN mtime_nsec INTEGER`

// addColumn runs alter - a fixed ALTER TABLE statement adding column to
// table - unless the column is there. The statement is a constant, never
// built from strings: identifiers cannot be bound as parameters. Two
// processes can open the same pre-migration database at once and both see
// the column missing; the one whose ALTER loses the race then finds it
// present and carries on.
func addColumn(db *sql.DB, table, column, alter string) error {
	has, err := columnExists(db, table, column)
	if err != nil || has {
		return err
	}
	_, alterErr := db.Exec(alter)
	if alterErr == nil {
		return nil
	}
	if has, err := hasColumn(db, table, column); err == nil && has {
		return nil
	}
	return alterErr
}

// columnExists is hasColumn, a seam so a test can make addColumn see the
// stale "missing" answer the losing process in a migration race sees.
var columnExists = hasColumn

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	return n > 0, nil
}
