package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sfs "syncd/internal/fs"
)

// trashFile writes content at root/rel and has a real Trash move it away.
func trashFile(t *testing.T, trash *sfs.Trash, root, rel, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, filepath.FromSlash(rel)), content)
	if err := trash.Remove(root, rel); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, filepath.Join(root, filepath.FromSlash(rel)))
}

func restoreFixture(t *testing.T) (root, trashDir string, trash *sfs.Trash) {
	t.Helper()
	root, _ = filepath.EvalSymlinks(t.TempDir())
	trashDir = filepath.Join(t.TempDir(), "state", sfs.TrashDirName)
	return root, trashDir, sfs.NewTrash(trashDir)
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListTrash_SameDayVersions(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	for _, c := range []string{"v1", "v2", "v3"} {
		trashFile(t, trash, root, "docs/a.txt", c)
	}
	trashFile(t, trash, root, "other.txt", "o")
	vs, err := ListTrash(trashDir, TrashRootFolders(root), "docs")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 {
		t.Fatalf("versions = %+v", vs)
	}
	for i, want := range []string{"v1", "v2", "v3"} {
		v := vs[i]
		if v.Path != "docs/a.txt" || v.RootFolder != sfs.RootFolder(root) {
			t.Errorf("version %d = %+v", i, v)
		}
		if got := readFile(t, filepath.Join(trashDir, filepath.FromSlash(v.ID))); got != want {
			t.Errorf("version %d (%s) holds %q, want %q", i, v.ID, got, want)
		}
	}
	if vs[0].Time != "" || vs[1].Time == "" || vs[2].Time == "" {
		t.Errorf("times = %q %q %q", vs[0].Time, vs[1].Time, vs[2].Time)
	}
	all, _ := ListTrash(trashDir, nil, "")
	if len(all) != 4 {
		t.Errorf("unfiltered = %d versions", len(all))
	}
}

// A file whose own name looks like a same-day suffix is not folded into
// another path.
func TestListTrash_SuffixLikeNameKeepsItsPath(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "build.123456", "x")
	vs, err := ListTrash(trashDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 1 || vs[0].Path != "build.123456" || vs[0].Time != "" {
		t.Errorf("versions = %+v", vs)
	}
}

func TestListTrash_Absent(t *testing.T) {
	if _, err := ListTrash(filepath.Join(t.TempDir(), "none"), nil, ""); !errors.Is(err, ErrNoTrash) {
		t.Errorf("err = %v", err)
	}
	if _, err := Restore(RestoreOptions{TrashDir: filepath.Join(t.TempDir(), "none"), Root: t.TempDir(), Path: "a"}); !errors.Is(err, ErrNoTrash) {
		t.Errorf("restore err = %v", err)
	}
}

func TestRestore_AmbiguousThenPicked(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "a.txt", "old")
	trashFile(t, trash, root, "a.txt", "new")
	_, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt"})
	if !errors.Is(err, ErrAmbiguousVersion) {
		t.Fatalf("err = %v", err)
	}
	vs, _ := ListTrash(trashDir, nil, "a.txt")
	// A day holding both is just as ambiguous.
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt", Version: vs[0].Day}); !errors.Is(err, ErrAmbiguousVersion) {
		t.Fatalf("by day: err = %v", err)
	}
	res, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt", Version: vs[1].ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "a.txt")); got != "new" || res.Replaced {
		t.Errorf("restored %q, result %+v", got, res)
	}
	// The trash keeps its copy.
	if got := readFile(t, filepath.Join(trashDir, filepath.FromSlash(vs[1].ID))); got != "new" {
		t.Errorf("trash copy = %q", got)
	}
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt", Version: "1999-01-01"}); err == nil || !strings.Contains(err.Error(), vs[0].ID) {
		t.Errorf("unknown version: err = %v", err)
	}
}

func TestRestore_CreatesMissingParents(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "deep/er/c.txt", "c")
	if err := os.RemoveAll(filepath.Join(root, "deep")); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "deep/er/c.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "deep", "er", "c.txt")); got != "c" {
		t.Errorf("restored %q", got)
	}
}

func TestRestore_ProtectsExistingDestination(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "a.txt", "trashed")
	writeTestFile(t, filepath.Join(root, "a.txt"), "edited since")
	_, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt"})
	if !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, filepath.Join(root, "a.txt")); got != "edited since" {
		t.Fatalf("destination changed to %q", got)
	}

	// --to restores beside it instead, creating parents.
	to := filepath.Join(t.TempDir(), "x", "a.restored.txt")
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt", To: to}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, to); got != "trashed" {
		t.Errorf("--to restored %q", got)
	}

	// --force replaces it, keeping the edit in the trash.
	res, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a.txt", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "a.txt")); got != "trashed" || !res.Replaced {
		t.Errorf("forced restore: %q, %+v", got, res)
	}
	vs, _ := ListTrash(trashDir, nil, "a.txt")
	found := false
	for _, v := range vs {
		if readFile(t, filepath.Join(trashDir, filepath.FromSlash(v.ID))) == "edited since" {
			found = true
		}
	}
	if len(vs) != 2 || !found {
		t.Errorf("the replaced edit is not in the trash: %+v", vs)
	}
}

func TestRestore_DirectoryAtDestinationRefusedEvenWithForce(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "a", "file")
	if err := os.MkdirAll(filepath.Join(root, "a", "kid"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "a", Force: true}); !errors.Is(err, ErrDestinationExists) {
		t.Errorf("err = %v", err)
	}
	assertExists(t, filepath.Join(root, "a", "kid"))
}

func TestRestore_NotInTrashAndBadPath(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "a.txt", "a")
	_, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "b.txt"})
	if !errors.Is(err, ErrNotInTrash) || !strings.Contains(err.Error(), "--no-trash") {
		t.Errorf("err = %v", err)
	}
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "../a.txt"}); err == nil {
		t.Error("a path outside the root was accepted")
	}
	// Another root's trash is not searched.
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: t.TempDir(), Path: "a.txt"}); !errors.Is(err, ErrNotInTrash) {
		t.Errorf("other root: err = %v", err)
	}
}

func TestRestore_RejectsAbsolutePath(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "notes/a.txt", "a")
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "/notes/a.txt"}); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("err = %v", err)
	}
	assertAbsent(t, filepath.Join(root, "notes", "a.txt"))
}

// A directory at the bare name is not an earlier version of a suffixed
// file, and a suffixed file folded into a version can still be named by
// what it is stored as.
func TestListTrash_SuffixFolding(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "build/out.txt", "o")
	trashFile(t, trash, root, "build.123456", "b")
	vs, err := ListTrash(trashDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, v := range vs {
		paths[v.Path] = true
	}
	if !paths["build.123456"] || !paths["build/out.txt"] || len(vs) != 2 {
		t.Fatalf("versions = %+v", vs)
	}

	trashFile(t, trash, root, "x", "bare")
	trashFile(t, trash, root, "x.101010", "distinct")
	res, err := Restore(RestoreOptions{TrashDir: trashDir, Root: root, Path: "x.101010"})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "x.101010")); got != "distinct" || res.Version.StoredAs != "x.101010" {
		t.Errorf("restored %q, version %+v", got, res.Version)
	}
}

func TestListTrash_CleansPrefix(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "notes/a.md", "a")
	for _, prefix := range []string{"./notes/a.md", "notes/./", "notes/sub/.."} {
		if vs, err := ListTrash(trashDir, nil, prefix); err != nil || len(vs) != 1 {
			t.Errorf("prefix %q: %d versions, %v", prefix, len(vs), err)
		}
	}
	if _, err := ListTrash(trashDir, nil, "../x"); err == nil {
		t.Error("a prefix outside the root was accepted")
	}
}

func TestVersionTimeKey_OrdersCollisionNumbers(t *testing.T) {
	keys := []string{"", "10:15:30", "10:15:30 #2", "10:15:30 #9", "10:15:30 #10", "10:15:31"}
	for i := 1; i < len(keys); i++ {
		if !(versionTimeKey(keys[i-1]) < versionTimeKey(keys[i])) {
			t.Errorf("%q sorts after %q", keys[i-1], keys[i])
		}
	}
}

func TestRestore_ThroughSymlinkedRoot(t *testing.T) {
	root, trashDir, trash := restoreFixture(t)
	trashFile(t, trash, root, "a.txt", "a")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(RestoreOptions{TrashDir: trashDir, Root: link, Path: "a.txt"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "a.txt")); got != "a" {
		t.Errorf("restored %q", got)
	}
}
