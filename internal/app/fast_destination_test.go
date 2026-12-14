package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/reconcile"
)

// WIL-6: the fast executor wrote whatever it was told to without checking
// that the destination was still what the scan saw. An edit made between
// the scan and the copy (while the confirm prompt waited, or behind a slow
// transfer queue) was overwritten, deleted or moved, and the run reported
// success. These tests make the edit from the Confirm callback - after the
// scan and plan, before execution - as the issue's review did.

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// editLater rewrites path with content and moves its mtime forward, so the
// edit is visible to a size+mtime check whatever the content length.
func editLater(t *testing.T, path, content string) {
	t.Helper()
	write(t, path, content)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

// twoWayPair returns a two-way job over fresh roots that has synced "doc"
// once, so both sides and the baseline agree on it.
func twoWayPair(t *testing.T) (opts SyncOptions, left, right string) {
	t.Helper()
	left, right = t.TempDir(), t.TempDir()
	write(t, filepath.Join(left, "doc"), "base")
	opts = SyncOptions{
		Name: "tw", Left: left, Right: right, Mode: reconcile.FastTwoWay,
		Assume: true, Workers: 1, DBPath: filepath.Join(t.TempDir(), "s.db"),
	}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	if got := read(t, filepath.Join(right, "doc")); got != "base" {
		t.Fatalf("baseline sync did not copy doc: %q", got)
	}
	return opts, left, right
}

// confirmAfter makes opts interactive and runs edit at the confirm prompt.
func confirmAfter(opts SyncOptions, edit func()) SyncOptions {
	opts.Assume = false
	opts.Confirm = func(string) bool { edit(); return true }
	return opts
}

func requireDeferred(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "deferred") {
		t.Fatalf("SyncOnce error = %v, want a deferred-action report", err)
	}
}

// findConflictCopy returns the content of dir's single "doc_conflict_*"
// copy, or "" if there is none.
func findConflictCopy(t *testing.T, dir string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "doc_conflict_*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		return ""
	}
	return read(t, matches[0])
}

// The issue's reproduction (CopyL2R): left/doc changed, then right/doc was
// edited while the copy awaited confirmation. The edit must survive, and the
// next run must see both edits as the conflict they are and keep both.
func TestSyncOnceTwoWay_EditToDestinationAfterScanIsNotOverwritten(t *testing.T) {
	opts, left, right := twoWayPair(t)
	write(t, filepath.Join(left, "doc"), "left revision")

	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		editLater(t, filepath.Join(right, "doc"), "right edit")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(right, "doc")); got != "right edit" {
		t.Fatalf("right edit was overwritten: right/doc = %q", got)
	}

	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("follow-up sync: %v", err)
	}
	got := map[string]bool{read(t, filepath.Join(left, "doc")): true, findConflictCopy(t, left): true}
	if !got["left revision"] || !got["right edit"] {
		t.Fatalf("follow-up run must keep both edits on left (doc + conflict copy), got %v", got)
	}
}

// The other direction (CopyR2L).
func TestSyncOnceTwoWay_EditToLeftDestinationAfterScanIsNotOverwritten(t *testing.T) {
	opts, left, right := twoWayPair(t)
	write(t, filepath.Join(right, "doc"), "right revision")

	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		editLater(t, filepath.Join(left, "doc"), "left edit")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(left, "doc")); got != "left edit" {
		t.Fatalf("left edit was overwritten: left/doc = %q", got)
	}
}

// A destination that did not exist at scan time but was created before the
// copy must not be replaced: the copy publishes only into an absent name.
func TestSyncOnceMirror_DestinationCreatedAfterScanIsNotOverwritten(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	write(t, filepath.Join(left, "new"), "from left")
	opts := SyncOptions{
		Name: "m", Left: left, Right: right, Mode: reconcile.FastMirror,
		Workers: 1, DBPath: filepath.Join(t.TempDir(), "s.db"),
	}
	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		write(t, filepath.Join(right, "new"), "created on right")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(right, "new")); got != "created on right" {
		t.Fatalf("file created after the scan was overwritten: right/new = %q", got)
	}
}

// A delete planned for an unchanged file must not delete it once it has
// been edited; the next run then copies the edit back.
func TestSyncOnceTwoWay_EditBeforeDeleteKeepsFile(t *testing.T) {
	opts, left, right := twoWayPair(t)
	if err := os.Remove(filepath.Join(left, "doc")); err != nil {
		t.Fatal(err)
	}

	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		editLater(t, filepath.Join(right, "doc"), "right edit")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(right, "doc")); got != "right edit" {
		t.Fatalf("edited file was deleted or changed: right/doc = %q", got)
	}

	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("follow-up sync: %v", err)
	}
	if got := read(t, filepath.Join(left, "doc")); got != "right edit" {
		t.Fatalf("follow-up run should restore the edit to left, left/doc = %q", got)
	}
}

// A move planned for a file must not move it once it has been edited: the
// rename is deferred, the edited file stays where it was.
func TestSyncOnceTwoWay_EditBeforeMoveDefersMove(t *testing.T) {
	opts, left, right := twoWayPair(t)
	if err := os.Rename(filepath.Join(left, "doc"), filepath.Join(left, "moved")); err != nil {
		t.Fatal(err)
	}

	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		editLater(t, filepath.Join(right, "doc"), "right edit")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(right, "doc")); got != "right edit" {
		t.Fatalf("edited file was moved or changed: right/doc = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(right, "moved")); !os.IsNotExist(err) {
		t.Fatalf("deferred move still created right/moved (lstat err = %v)", err)
	}
}

// Tasks whose destination did not change still run, and their baseline
// advances, alongside a deferred one.
func TestSyncOnceTwoWay_DeferralDoesNotBlockOtherTasks(t *testing.T) {
	opts, left, right := twoWayPair(t)
	write(t, filepath.Join(left, "doc"), "left revision")
	write(t, filepath.Join(left, "other"), "independent")

	err := SyncOnce(context.Background(), confirmAfter(opts, func() {
		editLater(t, filepath.Join(right, "doc"), "right edit")
	}))
	requireDeferred(t, err)
	if got := read(t, filepath.Join(right, "other")); got != "independent" {
		t.Fatalf("unrelated copy did not run: right/other = %q", got)
	}

	confirmed := ""
	opts.Assume = false
	opts.Confirm = func(s string) bool { confirmed = s; return false }
	if err := SyncOnce(context.Background(), opts); err != ErrAborted {
		t.Fatalf("follow-up preview: %v", err)
	}
	if strings.Contains(confirmed, "other") {
		t.Fatalf("completed task's baseline did not advance; follow-up plan still lists it:\n%s", confirmed)
	}
}
