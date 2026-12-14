package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCountManifestReadOnly(t *testing.T) {
	ctx := context.Background()
	if _, err := CountManifestReadOnly(ctx, filepath.Join(t.TempDir(), "none.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing db: err = %v", err)
	}
	path := filepath.Join(t.TempDir(), "m.db")
	live, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	repo := NewManifestRepo(live)
	if err := repo.ApplyUpdates(ctx, []ManifestRow{{Path: "a", Size: 1, Hash: "h"}, {Path: "b", Size: 1, Hash: "h"}}, nil); err != nil {
		t.Fatal(err)
	}
	// While the writer is open, as a running daemon would have it.
	if n, err := CountManifestReadOnly(ctx, path); err != nil || n != 2 {
		t.Fatalf("count with writer open = %d, %v", n, err)
	}
	live.Close()
	for _, side := range []string{"-wal", "-shm"} {
		_ = os.Remove(path + side)
	}
	before, _ := os.ReadDir(filepath.Dir(path))
	if n, err := CountManifestReadOnly(ctx, path); err != nil || n != 2 {
		t.Fatalf("count after close = %d, %v", n, err)
	}
	after, _ := os.ReadDir(filepath.Dir(path))
	if len(before) != len(after) {
		t.Errorf("read created files: %d -> %d entries", len(before), len(after))
	}
}

// A rollback-journal database (a filesystem without WAL) is read with
// mode=ro and still creates nothing beside it.
func TestCountManifestReadOnly_RollbackJournal(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "j.db")
	h, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`PRAGMA journal_mode=DELETE; CREATE TABLE file_manifest(path TEXT PRIMARY KEY); INSERT INTO file_manifest VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if walDatabase(path) {
		t.Fatal("a rollback-journal database read as WAL")
	}
	before, _ := os.ReadDir(filepath.Dir(path))
	if n, err := CountManifestReadOnly(ctx, path); err != nil || n != 1 {
		t.Fatalf("count = %d, %v", n, err)
	}
	after, _ := os.ReadDir(filepath.Dir(path))
	if len(before) != len(after) {
		t.Errorf("read created files: %d -> %d entries", len(before), len(after))
	}
}
