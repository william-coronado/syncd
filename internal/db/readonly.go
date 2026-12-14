package db

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
)

// CountManifestReadOnly counts the tracked files in the manifest database
// at path without changing it: no file is created, no schema migrated, no
// journal mode set. It works while a watch daemon has the database open
// (SQLite readers do not block its writer for long). A missing database is
// reported as an error matching os.ErrNotExist.
func CountManifestReadOnly(ctx context.Context, path string) (int, error) {
	if _, err := os.Stat(path); err != nil {
		return 0, err
	}
	// Normally a plain read-only open (mode=ro), which takes SQLite's
	// usual locks and so sees a writer's committed data. The one case it
	// cannot serve is a WAL-mode database no connection has open: no -shm
	// index exists, and a read-only connection would create the -wal and
	// -shm files beside it. Nothing writes such a database, so it is read
	// as immutable. A rollback-journal database (a filesystem without WAL)
	// is always read with mode=ro.
	modes := []string{"?mode=ro&_pragma=busy_timeout(5000)"}
	if walDatabase(path) {
		if _, err := os.Stat(path + "-shm"); err != nil {
			modes = []string{"?mode=ro&immutable=1"}
		}
	}
	var lastErr error
	for _, q := range modes {
		n, err := countRows(ctx, fileURI(path)+q)
		if err == nil {
			return n, nil
		}
		lastErr = err
	}
	return 0, lastErr
}

func countRows(ctx context.Context, dsn string) (int, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, fmt.Errorf("open sqlite: %w", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_manifest`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count manifest rows: %w", err)
	}
	return n, nil
}

// walDatabase reports whether the database file's header says WAL mode
// (file format version bytes 18 and 19 are 2).
func walDatabase(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	return hdr[18] == 2 && hdr[19] == 2
}
