package db

import (
	"context"
	"database/sql"
	"fmt"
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
	// mode=ro while a writer may be attached. A WAL database with no -shm
	// file has none, so reading it as immutable is accurate and creates no
	// -wal/-shm beside it.
	modes := []string{"?mode=ro&_pragma=busy_timeout(5000)", "?mode=ro&immutable=1"}
	if _, err := os.Stat(path + "-shm"); err != nil {
		// No shared-memory index: no connection has the database open in
		// WAL mode, and a read-only one would create the sidecar files.
		modes = modes[1:]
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
