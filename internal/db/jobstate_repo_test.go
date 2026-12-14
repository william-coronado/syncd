package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestJobStateReplaceAndLoad(t *testing.T) {
	dbh, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbh.Close()
	repo := NewJobStateRepo(dbh)
	ctx := context.Background()

	in := map[string]JobFileState{"a.txt": {Path: "a.txt", Size: 5, Mtime: 100}}
	if err := repo.Replace(ctx, "docs", in); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Load(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if got["a.txt"].Size != 5 || got["a.txt"].Mtime != 100 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	// Replace is total: removing a key drops it.
	if err := repo.Replace(ctx, "docs", map[string]JobFileState{}); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.Load(ctx, "docs")
	if len(got) != 0 {
		t.Fatalf("expected empty after replace, got %d", len(got))
	}
}

func TestJobStateNamespacesAreIsolated(t *testing.T) {
	dbh, _ := Open(filepath.Join(t.TempDir(), "m.db"))
	defer dbh.Close()
	repo := NewJobStateRepo(dbh)
	ctx := context.Background()
	_ = repo.Replace(ctx, "job1", map[string]JobFileState{"x": {Path: "x", Size: 1, Mtime: 1}})
	_ = repo.Replace(ctx, "job2", map[string]JobFileState{"y": {Path: "y", Size: 2, Mtime: 2}})
	g1, _ := repo.Load(ctx, "job1")
	if _, ok := g1["y"]; ok {
		t.Error("job2 data leaked into job1")
	}
}

// WIL-8: job_state keeps each file's full-resolution mtime (mtime_ns)
// alongside the whole-second mtime older syncd versions wrote.
func TestJobStateRoundTripsNanosecondMtime(t *testing.T) {
	dbh, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbh.Close()
	repo := NewJobStateRepo(dbh)
	ctx := context.Background()
	in := map[string]JobFileState{"a": {Path: "a", Size: 5, Mtime: 1_700_000_000, MtimeNs: 1_700_000_000_123_456_789}}
	if err := repo.Replace(ctx, "j", in); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Load(ctx, "j")
	if err != nil {
		t.Fatal(err)
	}
	if got["a"] != in["a"] {
		t.Fatalf("got %+v, want %+v", got["a"], in["a"])
	}
}

// A state database written before mtime_ns existed opens, gains the column,
// and loads its rows with MtimeNs 0 (seconds only).
func TestJobStateMigratesSecondsOnlyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE job_state (job TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL, mtime INTEGER NOT NULL, PRIMARY KEY (job, path));
		INSERT INTO job_state VALUES ('j', 'a', 5, 1700000000);`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	dbh, err := Open(path)
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}
	defer dbh.Close()
	got, err := NewJobStateRepo(dbh).Load(context.Background(), "j")
	if err != nil {
		t.Fatal(err)
	}
	want := JobFileState{Path: "a", Size: 5, Mtime: 1_700_000_000}
	if got["a"] != want {
		t.Fatalf("got %+v, want %+v", got["a"], want)
	}
}
