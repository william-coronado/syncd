package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/db"
	"syncd/internal/fs"
)

// WIL-9: a --hash copy streamed whatever the source held when the copy ran,
// but the manifest recorded the size and hash the scan saw. A source edited
// while the plan awaited confirmation was published, the baseline described
// a different version, and the next run read a deliberate revert as
// "unchanged" and overwrote it with the other side.

func writeText(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

type hashPair struct {
	opts        SyncOptions
	left, right string
}

// newHashPair syncs left/doc = "base" into right with --hash.
func newHashPair(t *testing.T) hashPair {
	t.Helper()
	p := hashPair{left: t.TempDir(), right: t.TempDir()}
	writeText(t, filepath.Join(p.left, "doc"), "base")
	p.opts = SyncOptions{
		Name: "h", Left: p.left, Right: p.right, UseHash: true,
		Assume: true, Workers: 1, DBPath: filepath.Join(t.TempDir(), "h.db"),
	}
	if err := SyncOnce(context.Background(), p.opts); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	return p
}

// run syncs once, running edit at the confirm prompt (nil: unattended).
func (p hashPair) run(edit func()) error {
	opts := p.opts
	if edit != nil {
		opts.Assume = false
		opts.Confirm = func(string) bool { edit(); return true }
	}
	return SyncOnce(context.Background(), opts)
}

// requireBaselineMatches checks that the manifest row for doc describes the
// bytes on both sides - the invariant a manifest update must keep.
func (p hashPair) requireBaselineMatches(t *testing.T) {
	t.Helper()
	sqlDB, err := db.Open(p.opts.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	rows, err := db.NewManifestRepo(sqlDB).LoadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	row, ok := rows["doc"]
	if !ok {
		t.Fatal("no manifest row for doc")
	}
	for _, side := range []string{p.left, p.right} {
		path := filepath.Join(side, "doc")
		hash, err := fs.FileBLAKE3(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if row.Hash != hash || row.Size != info.Size() {
			t.Fatalf("manifest (size %d, hash %.8s) does not describe %s (size %d, hash %.8s, content %q)",
				row.Size, row.Hash, path, info.Size(), hash, readText(t, path))
		}
	}
}

func requireFailedAction(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "failed action") {
		t.Fatalf("SyncOnce error = %v, want the changed-source copy reported as a failed action", err)
	}
}

// The issue's reproduction, then its follow-up: the revert to "left
// revision" must be uploaded, not overwritten.
func TestSyncOnceHash_SourceEditedBeforeUploadIsNotRecordedAsScanned(t *testing.T) {
	p := newHashPair(t)
	writeText(t, filepath.Join(p.left, "doc"), "left revision")

	requireFailedAction(t, p.run(func() {
		writeText(t, filepath.Join(p.left, "doc"), "updated while waiting")
	}))
	if got := readText(t, filepath.Join(p.right, "doc")); got != "base" {
		t.Fatalf("a copy that did not match the approved scan was published: right/doc = %q", got)
	}

	if err := p.run(nil); err != nil {
		t.Fatalf("rescan run: %v", err)
	}
	if got := readText(t, filepath.Join(p.right, "doc")); got != "updated while waiting" {
		t.Fatalf("rescan run did not upload the current source: right/doc = %q", got)
	}
	p.requireBaselineMatches(t)

	writeText(t, filepath.Join(p.left, "doc"), "left revision")
	if err := p.run(nil); err != nil {
		t.Fatalf("revert run: %v", err)
	}
	if got := readText(t, filepath.Join(p.left, "doc")); got != "left revision" {
		t.Fatalf("deliberate local revert was overwritten: left/doc = %q", got)
	}
	if got := readText(t, filepath.Join(p.right, "doc")); got != "left revision" {
		t.Fatalf("revert was not uploaded: right/doc = %q", got)
	}
	p.requireBaselineMatches(t)
}

// A same-size edit that also keeps the mtime passes every stat check; only
// hashing the bytes as they are copied catches it.
func TestSyncOnceHash_SameSizeSameMtimeSourceEditIsCaught(t *testing.T) {
	p := newHashPair(t)
	doc := filepath.Join(p.left, "doc")
	writeText(t, doc, "AAAA revision")
	mtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(doc, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	requireFailedAction(t, p.run(func() {
		f, err := os.OpenFile(doc, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("BBBB"), 0); err != nil {
			t.Fatal(err)
		}
		f.Close()
		if err := os.Chtimes(doc, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}))
	if got := readText(t, filepath.Join(p.right, "doc")); got != "base" {
		t.Fatalf("same-size edit was published under the scanned hash: right/doc = %q", got)
	}
}

// Downloads verify the remote source the same way.
func TestSyncOnceHash_SourceEditedBeforeDownloadIsNotRecordedAsScanned(t *testing.T) {
	p := newHashPair(t)
	writeText(t, filepath.Join(p.right, "doc"), "right revision")

	requireFailedAction(t, p.run(func() {
		writeText(t, filepath.Join(p.right, "doc"), "updated while waiting")
	}))
	if got := readText(t, filepath.Join(p.left, "doc")); got != "base" {
		t.Fatalf("a download that did not match the approved scan was published: left/doc = %q", got)
	}

	if err := p.run(nil); err != nil {
		t.Fatalf("rescan run: %v", err)
	}
	p.requireBaselineMatches(t)
}

// A conflict downloads the remote version over the local name and uploads
// the local version as a conflict copy; the remote source changing before
// that download must not be recorded as the scanned version.
func TestSyncOnceHash_ConflictWithRemoteEditedBeforeCopyIsNotRecorded(t *testing.T) {
	p := newHashPair(t)
	writeText(t, filepath.Join(p.left, "doc"), "left revision")
	writeText(t, filepath.Join(p.right, "doc"), "right revision")

	requireFailedAction(t, p.run(func() {
		writeText(t, filepath.Join(p.right, "doc"), "right updated while waiting")
	}))
	if got := readText(t, filepath.Join(p.left, "doc")); got != "left revision" {
		t.Fatalf("local version was replaced by an unverified download: left/doc = %q", got)
	}

	if err := p.run(nil); err != nil {
		t.Fatalf("rescan run: %v", err)
	}
	p.requireBaselineMatches(t)
	matches, _ := filepath.Glob(filepath.Join(p.left, "doc_conflict_*"))
	if len(matches) != 1 || readText(t, matches[0]) != "left revision" {
		t.Fatalf("rescan run should keep the local revision as a conflict copy, found %v", matches)
	}
}
