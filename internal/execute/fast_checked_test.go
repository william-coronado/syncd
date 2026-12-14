package execute

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"syncd/internal/fs"
	"syncd/internal/reconcile"
)

// Review findings on #18 (WIL-6): paths of the checked fast executor that
// still bypassed the scan, aborted the batch instead of deferring, or
// reported the wrong kind of failure.

func scanOf(t *testing.T, root string) map[string]fs.FileEntry {
	t.Helper()
	matcher, err := fs.LoadIgnoreMatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	res, err := fs.ScanTree(context.Background(), root, nil, false, matcher, fs.HashNever, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Files
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// edit replaces path's content and moves its mtime, so a stat check sees it.
func edit(t *testing.T, path, content string) {
	t.Helper()
	put(t, path, content)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

func contentOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func runChecked(t *testing.T, left, right string, scan *FastScan, tasks ...reconcile.FastTask) ([]reconcile.FastTask, error) {
	t.Helper()
	l, err := fs.OpenTree(left)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r, err := fs.OpenTree(right)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	return RunFastTasksChecked(context.Background(), 1, l, r, tasks, scan, nil, nil)
}

func requireOneDeferral(t *testing.T, deferred []reconcile.FastTask, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("run failed instead of deferring: %v", err)
	}
	if len(deferred) != 1 {
		t.Fatalf("deferred = %+v, want exactly one task", deferred)
	}
}

func requireNoConflictCopies(t *testing.T, dir string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(dir, "*_conflict_*"))
	if len(matches) != 0 {
		t.Fatalf("conflict copies left behind: %v", matches)
	}
}

// Finding: conflict tasks bypassed the scan and moved an edited
// destination aside, then reported success.
func TestFastChecked_ConflictDestinationEditedAfterScanIsDeferred(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(left, "doc"), "left")
	put(t, filepath.Join(right, "doc"), "right")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}
	edit(t, filepath.Join(right, "doc"), "right edited after scan")

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.ConflictL2R, RelPath: "doc"})
	requireOneDeferral(t, deferred, err)
	if got := contentOf(t, filepath.Join(right, "doc")); got != "right edited after scan" {
		t.Fatalf("right/doc = %q", got)
	}
	requireNoConflictCopies(t, right)
}

func TestFastChecked_ConflictDestinationDeletedAfterScanIsDeferred(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(left, "doc"), "left")
	put(t, filepath.Join(right, "doc"), "right")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}
	if err := os.Remove(filepath.Join(right, "doc")); err != nil {
		t.Fatal(err)
	}

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.ConflictL2R, RelPath: "doc"})
	requireOneDeferral(t, deferred, err)
	if _, err := os.Lstat(filepath.Join(right, "doc")); !os.IsNotExist(err) {
		t.Fatalf("deletion after the scan was overwritten (lstat err = %v)", err)
	}
}

func TestFastChecked_ConflictDestinationCreatedAfterScanIsDeferred(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(left, "doc"), "left")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}
	put(t, filepath.Join(right, "doc"), "created after scan")

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.ConflictL2R, RelPath: "doc"})
	requireOneDeferral(t, deferred, err)
	if got := contentOf(t, filepath.Join(right, "doc")); got != "created after scan" {
		t.Fatalf("right/doc = %q", got)
	}
}

// Finding: the EXDEV copy fallback hit a target created after the scan and
// aborted the whole batch.
func TestFastChecked_MoveFallbackDefersWhenTargetAppears(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(right, "old"), "content")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}

	orig := renameFunc
	t.Cleanup(func() { renameFunc = orig })
	renameFunc = func(*fs.Tree, string, *fs.Tree, string, bool) error {
		put(t, filepath.Join(right, "new"), "raced")
		return unix.EXDEV
	}

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.MoveR, OldRelPath: "old", RelPath: "new"})
	requireOneDeferral(t, deferred, err)
	if got := contentOf(t, filepath.Join(right, "new")); got != "raced" {
		t.Fatalf("raced target was replaced: right/new = %q", got)
	}
	if got := contentOf(t, filepath.Join(right, "old")); got != "content" {
		t.Fatalf("move source was removed: right/old = %q", got)
	}
}

// Finding: a source replaced between the check and the rename was moved
// as if it were the scanned file.
func TestFastChecked_MoveDoesNotMoveReplacedSource(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(right, "old"), "scanned")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}

	orig := renameFunc
	t.Cleanup(func() { renameFunc = orig })
	first := true
	renameFunc = func(s *fs.Tree, src string, d *fs.Tree, dst string, excl bool) error {
		if first {
			first = false
			// Swap in a different file, after the pre-check has passed.
			if err := os.Remove(filepath.Join(right, "old")); err != nil {
				t.Fatal(err)
			}
			edit(t, filepath.Join(right, "old"), "replacement")
		}
		return orig(s, src, d, dst, excl)
	}

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.MoveR, OldRelPath: "old", RelPath: "new"})
	requireOneDeferral(t, deferred, err)
	if got := contentOf(t, filepath.Join(right, "old")); got != "replacement" {
		t.Fatalf("replacement was not put back: right/old = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(right, "new")); !os.IsNotExist(err) {
		t.Fatalf("replacement was moved to the target (lstat err = %v)", err)
	}
}

// Finding: a delete target replaced by a directory aborted the batch.
func TestFastChecked_DeleteTargetReplacedByDirectoryIsDeferred(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(right, "doc"), "x")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}
	if err := os.Remove(filepath.Join(right, "doc")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(right, "doc", "keep"), "inside")

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.DeleteR, RelPath: "doc"})
	requireOneDeferral(t, deferred, err)
	if got := contentOf(t, filepath.Join(right, "doc", "keep")); got != "inside" {
		t.Fatalf("directory content changed: %q", got)
	}
}

// Finding: a copy source that vanished was reported as a destination
// change.
func TestFastChecked_MissingSourceIsNotADeferral(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	put(t, filepath.Join(left, "doc"), "left")
	scan := &FastScan{Left: scanOf(t, left), Right: scanOf(t, right)}
	if err := os.Remove(filepath.Join(left, "doc")); err != nil {
		t.Fatal(err)
	}

	deferred, err := runChecked(t, left, right, scan, reconcile.FastTask{Type: reconcile.CopyL2R, RelPath: "doc"})
	if err == nil || errors.Is(err, ErrDestinationChanged) || len(deferred) != 0 {
		t.Fatalf("err = %v, deferred = %+v; want an ordinary source error and no deferral", err, deferred)
	}
}

// Finding: CopyChecked can report a destination change after it published
// the replacement (the edited original kept aside); that is not a no-op.
func TestIsDeferral_PublishedReplacementIsNotADeferral(t *testing.T) {
	if !isDeferral(fmt.Errorf("x: %w", ErrDestinationChanged)) {
		t.Fatal("plain destination change should defer")
	}
	published := fmt.Errorf("replacement published, %w at /p: %w", fs.ErrOriginalRetained, ErrDestinationChanged)
	if isDeferral(published) {
		t.Fatal("a published replacement must not be reported as a deferral")
	}
}
