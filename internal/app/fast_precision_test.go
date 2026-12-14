package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"syncd/internal/db"
	"syncd/internal/reconcile"
)

// writeAt writes content to path and sets its mtime, skipping the test if
// the filesystem drops the sub-second part.
func writeAt(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if !info.ModTime().Equal(mtime) {
		t.Skipf("filesystem does not keep sub-second mtimes (%v stored as %v)", mtime, info.ModTime())
	}
}

// TestSyncOnceUpdate_PreservesDestinationNewerWithinSameSecond is WIL-8's
// reproduction: left "old" at .100 and right "newer edit" at .900 of the same
// second. The scanner kept whole seconds only, the two looked equally old,
// and the size difference made update mode copy the older source over the
// newer destination.
func TestSyncOnceUpdate_PreservesDestinationNewerWithinSameSecond(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeAt(t, filepath.Join(left, "doc"), "old", time.Unix(1_700_000_000, 100_000_000))
	writeAt(t, filepath.Join(right, "doc"), "newer edit", time.Unix(1_700_000_000, 900_000_000))

	err := SyncOnce(context.Background(), SyncOptions{
		Name: "u", Left: left, Right: right, Mode: reconcile.FastUpdate,
		Assume: true, Workers: 1, DBPath: filepath.Join(t.TempDir(), "s.db"),
	})
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(right, "doc")); err != nil || string(b) != "newer edit" {
		t.Fatalf("newer destination was overwritten: content=%q err=%v", b, err)
	}
}

// TestSyncOnceUpdate_CopiesSourceNewerWithinSameSecond is the other
// direction: a source 800 ms newer still replaces the destination.
func TestSyncOnceUpdate_CopiesSourceNewerWithinSameSecond(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeAt(t, filepath.Join(left, "doc"), "newer edit", time.Unix(1_700_000_000, 900_000_000))
	writeAt(t, filepath.Join(right, "doc"), "old", time.Unix(1_700_000_000, 100_000_000))

	err := SyncOnce(context.Background(), SyncOptions{
		Name: "u", Left: left, Right: right, Mode: reconcile.FastUpdate,
		Assume: true, Workers: 1, DBPath: filepath.Join(t.TempDir(), "s.db"),
	})
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(right, "doc")); err != nil || string(b) != "newer edit" {
		t.Fatalf("newer source was not copied: content=%q err=%v", b, err)
	}
}

// TestSyncOnceTwoWay_PersistsFullResolutionBaseline checks that two-way state
// now records the full mtime, and that a following run over unchanged trees
// is a no-op (the copied file's mtime matches at the precision it kept).
func TestSyncOnceTwoWay_PersistsFullResolutionBaseline(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	mtime := time.Unix(1_700_000_000, 123_456_789)
	writeAt(t, filepath.Join(left, "doc"), "x", mtime)
	dbPath := filepath.Join(t.TempDir(), "s.db")
	opts := SyncOptions{Name: "tw", Left: left, Right: right, Mode: reconcile.FastTwoWay, Assume: true, Workers: 1, DBPath: dbPath}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	sqlDB, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := db.NewJobStateRepo(sqlDB).Load(context.Background(), "tw")
	sqlDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := state["doc"]; !got.HasNsec || got.Nsec != int64(mtime.Nanosecond()) {
		t.Fatalf("baseline = %+v, want sub-second %d recorded", got, mtime.Nanosecond())
	}

	confirmCalled := false
	opts.Assume = false
	opts.Confirm = func(string) bool { confirmCalled = true; return false }
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if confirmCalled {
		t.Fatal("second run over unchanged trees planned work")
	}
}
