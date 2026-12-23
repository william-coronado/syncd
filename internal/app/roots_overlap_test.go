package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"syncd/internal/fs"
	"syncd/internal/reconcile"
)

// volumeIsCaseInsensitive reports whether dir's filesystem resolves a name
// spelled in a different case to the same entry, by creating a probe
// directory and looking it up under its other spelling.
func volumeIsCaseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "CaseProbe")
	if err := os.Mkdir(probe, 0o755); err != nil {
		t.Fatalf("mkdir case probe: %v", err)
	}
	defer os.Remove(probe)
	a, err := os.Lstat(probe)
	if err != nil {
		t.Fatalf("lstat case probe: %v", err)
	}
	b, err := os.Lstat(filepath.Join(dir, "caseprobe"))
	return err == nil && os.SameFile(a, b)
}

// caseInsensitiveBase returns a fresh temp dir on a case-insensitive volume
// (the macOS default), holding TestCase/source/f.txt, or skips the test.
func caseInsensitiveBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if !volumeIsCaseInsensitive(t, base) {
		t.Skip("temp dir is on a case-sensitive volume")
	}
	if err := os.MkdirAll(filepath.Join(base, "TestCase", "source"), 0o755); err != nil {
		t.Fatalf("mkdir TestCase/source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "TestCase", "source", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	return base
}

// TestRootsOverlap_CaseInsensitiveVolume is the WIL-7 regression test for
// the shared check behind sync, watch and init: on a case-insensitive
// volume, "testcase" and "TestCase" are the same directory, so a root
// reached through either spelling must be seen as nested in (or equal to)
// the other - in both directions, for existing and absent roots.
func TestRootsOverlap_CaseInsensitiveVolume(t *testing.T) {
	base := caseInsensitiveBase(t)
	if err := os.Mkdir(filepath.Join(base, "TestCase", "existing"), 0o755); err != nil {
		t.Fatalf("mkdir existing: %v", err)
	}
	if err := os.Mkdir(filepath.Join(base, "Other"), 0o755); err != nil {
		t.Fatalf("mkdir Other: %v", err)
	}
	if err := os.Mkdir(filepath.Join(base, "TestCase2"), 0o755); err != nil {
		t.Fatalf("mkdir TestCase2: %v", err)
	}

	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"absent destination nested via other case", "TestCase", "testcase/backup", true},
		{"absent destination nested via other case, reversed", "testcase/backup", "TestCase", true},
		{"existing destination nested via other case", "TestCase", "testcase/EXISTING", true},
		{"existing destination nested via other case, reversed", "TESTCASE/existing", "TestCase", true},
		{"same directory via other case", "TestCase", "TESTCASE", true},
		{"absent roots under an absent parent, differing case", "Missing", "missing/a", true},
		{"absent roots under an absent parent, differing case, reversed", "missing/a", "MISSING", true},
		{"absent roots whose names match only under full case folding", "Strasse", "STRASSE/a", true},
		{"absent roots, sharp s vs ss", "Straße", "strasse/a", true},
		{"distinct siblings", "TestCase", "other", false},
		{"name prefix is not nesting", "testcase2", "TestCase", false},
		{"distinct absent siblings", "Missing/a", "missing/b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RootsOverlap(filepath.Join(base, tc.a), filepath.Join(base, tc.b))
			if err != nil {
				t.Fatalf("RootsOverlap: %v", err)
			}
			if got != tc.want {
				t.Fatalf("RootsOverlap(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
	if _, err := os.Lstat(filepath.Join(base, "TestCase", "backup")); !os.IsNotExist(err) {
		t.Fatalf("RootsOverlap must not create anything: lstat err = %v", err)
	}
}

// TestRootsOverlap_CaseSensitiveVolumeAllowsDistinctDirs keeps genuinely
// distinct directories whose names differ only in case working where the
// volume tells them apart (Linux, case-sensitive APFS).
func TestRootsOverlap_CaseSensitiveVolumeAllowsDistinctDirs(t *testing.T) {
	base := t.TempDir()
	if volumeIsCaseInsensitive(t, base) {
		t.Skip("temp dir is on a case-insensitive volume")
	}
	for _, d := range []string{"Data", "data", "empty"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	cases := []struct{ a, b string }{
		{"Data", "data"},
		{"Data", "data/backup"},
		{"data/backup", "Data"},
		{"Missing", "missing/a"},
		{"empty/Missing", "empty/missing/a"},
	}
	for _, tc := range cases {
		got, err := RootsOverlap(filepath.Join(base, tc.a), filepath.Join(base, tc.b))
		if err != nil {
			t.Fatalf("RootsOverlap(%s, %s): %v", tc.a, tc.b, err)
		}
		if got {
			t.Errorf("RootsOverlap(%s, %s) = true on a case-sensitive volume, want false", tc.a, tc.b)
		}
	}
}

// TestSyncOnceMirror_NestedDestinationViaOtherCaseErrors is the issue's own
// reproduction: `sync --left TestCase --right testcase/backup --mode mirror
// --yes` used to pass the overlap check and create TestCase/backup/source,
// then TestCase/backup/backup/source on the next run.
func TestSyncOnceMirror_NestedDestinationViaOtherCaseErrors(t *testing.T) {
	base := caseInsensitiveBase(t)
	opts := SyncOptions{
		Name: "t", Left: filepath.Join(base, "TestCase"), Right: filepath.Join(base, "testcase", "backup"),
		Mode: reconcile.FastMirror, Assume: true, Workers: 2, DBPath: filepath.Join(t.TempDir(), "m.db"),
	}
	for run := 1; run <= 2; run++ {
		if err := SyncOnce(context.Background(), opts); err == nil {
			t.Fatalf("run %d: expected SyncOnce to reject a destination nested in the source via other case, got nil", run)
		}
	}
	if _, err := os.Lstat(filepath.Join(base, "TestCase", "backup")); !os.IsNotExist(err) {
		t.Fatalf("rejected sync still created the nested destination: lstat err = %v", err)
	}
}

// TestRunWatch_RejectsNestedRootsViaOtherCase covers watch's use of the
// shared check, with an existing nested remote.
func TestRunWatch_RejectsNestedRootsViaOtherCase(t *testing.T) {
	base := caseInsensitiveBase(t)
	if err := os.Mkdir(filepath.Join(base, "TestCase", "backup"), 0o755); err != nil {
		t.Fatalf("mkdir backup: %v", err)
	}
	// A real remote has its canary; without it RunWatch stops earlier, at
	// the canary check, and never reaches the overlap check.
	if err := os.WriteFile(filepath.Join(base, "TestCase", "backup", ".synclock"), nil, 0o644); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	loopCalled := false
	fakeLoop := func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
		loopCalled = true
		return nil
	}
	err := RunWatch(context.Background(), WatchConfig{
		LocalRoot:  filepath.Join(base, "TestCase"),
		RemoteRoot: filepath.Join(base, "testcase", "backup"),
		StateDir:   t.TempDir(),
	}, fakeLoop)
	if err == nil {
		t.Fatal("expected RunWatch to reject roots nested via other case, got nil")
	}
	if !strings.Contains(err.Error(), "nested") {
		t.Fatalf("expected the overlap error, got: %v", err)
	}
	if loopCalled {
		t.Fatal("runLoop was invoked despite overlapping roots")
	}
}

// TestRunInit_RejectsNestedRootsViaOtherCase covers init's use of the shared
// check, with an absent nested remote that must not be created.
func TestRunInit_RejectsNestedRootsViaOtherCase(t *testing.T) {
	base := caseInsensitiveBase(t)
	local := filepath.Join(base, "TestCase")
	p := newTestRobustParams(t, local, local)
	if err := RunInit(local, filepath.Join(base, "testcase", "nested"), p.Logger); err == nil {
		t.Fatal("RunInit accepted a remote nested in the local root via other case")
	}
	if _, err := os.Lstat(filepath.Join(local, "nested")); !os.IsNotExist(err) {
		t.Fatalf("rejected init still created the nested remote root: lstat err = %v", err)
	}
}

// TestCaseInsensitiveDir_AgreesWithVolume pins the probe behind
// sameEntryName to the volume's real behavior, on whichever kind of volume
// the temp dir is: an empty directory (nothing of its own to probe) must
// fall back to its ancestors on the same volume, not to a guess.
func TestCaseInsensitiveDir_AgreesWithVolume(t *testing.T) {
	base := t.TempDir()
	want := volumeIsCaseInsensitive(t, base)
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatalf("mkdir empty: %v", err)
	}
	if got := caseInsensitiveDir(empty); got != want {
		t.Fatalf("caseInsensitiveDir(empty dir) = %v, volume case-insensitive = %v", got, want)
	}
}

// TestCaseInsensitiveDir_HardLinksAreNotEvidence covers a case-sensitive
// directory whose only entries are two hard links to one file, named "Foo"
// and "fOO" (each the other's case-flipped spelling, which is what the probe
// looks up): finding the same file under both must not be read as "this
// volume ignores case".
func TestCaseInsensitiveDir_HardLinksAreNotEvidence(t *testing.T) {
	base := t.TempDir()
	if volumeIsCaseInsensitive(t, base) {
		t.Skip("temp dir is on a case-insensitive volume")
	}
	dir := filepath.Join(base, "links")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir links: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Foo"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write Foo: %v", err)
	}
	if err := os.Link(filepath.Join(dir, "Foo"), filepath.Join(dir, "fOO")); err != nil {
		t.Fatalf("link fOO: %v", err)
	}
	if caseInsensitiveDir(dir) {
		t.Fatal("caseInsensitiveDir took differently cased hard links as proof the volume ignores case")
	}
	got, err := RootsOverlap(filepath.Join(dir, "Missing"), filepath.Join(dir, "missing", "a"))
	if err != nil {
		t.Fatalf("RootsOverlap: %v", err)
	}
	if got {
		t.Fatal("distinct absent roots under a case-sensitive directory were reported as overlapping")
	}
}
