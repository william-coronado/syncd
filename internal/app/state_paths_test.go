package app

import (
	"context"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/fs"
	"syncd/internal/reconcile"
	"syncd/internal/runtime"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s should exist: %v", path, err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s should not exist (err=%v)", path, err)
	}
}

// isolatedHome points HOME at a fresh directory, so DefaultStateDir never
// names the real ~/.local/state/syncd.
func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func reservedPaths(rs []fs.ReservedPath) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Path
	}
	return out
}

func TestReservedStatePaths_NestedUnderEitherRoot(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	leftState := filepath.Join(left, ".local", "state", "syncd")
	if err := os.MkdirAll(leftState, 0o700); err != nil {
		t.Fatal(err)
	}
	// A database that does not exist yet, under a directory that does not
	// exist yet either, inside the right root.
	rightDB := filepath.Join(right, "cfg", "syncd", "manifest.db")
	outside := filepath.Join(t.TempDir(), "elsewhere.db")

	got, err := ReservedStatePaths([]string{left, right}, []string{leftState}, append(SQLiteFiles(rightDB), outside))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".local/state/syncd", "cfg/syncd/manifest.db", "cfg/syncd/manifest.db-journal", "cfg/syncd/manifest.db-wal", "cfg/syncd/manifest.db-shm"}
	if strings.Join(reservedPaths(got), ",") != strings.Join(want, ",") {
		t.Fatalf("reserved = %v, want %v", reservedPaths(got), want)
	}
}

func TestReservedStatePaths_FollowsSymlinkedSpelling(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "home", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "home"), link); err != nil {
		t.Fatal(err)
	}
	got, err := ReservedStatePaths([]string{root}, []string{filepath.Join(link, "state")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "home/state" {
		t.Fatalf("reserved = %v, want [home/state]", reservedPaths(got))
	}
}

func TestReservedStatePaths_RefusesRootInsideStateDir(t *testing.T) {
	state := t.TempDir()
	for _, root := range []string{state, filepath.Join(state, "trash", "2026-01-01")} {
		if _, err := ReservedStatePaths([]string{root}, []string{state}, nil); err == nil {
			t.Errorf("root %s: expected a refusal, got nil", root)
		}
	}
}

func TestIgnoreMatcherReserve_LiteralAndNotNegatable(t *testing.T) {
	m, err := fs.LoadIgnoreMatcher(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Reserve(fs.ReservedPath{Path: "a/st*te"})
	for p, want := range map[string]bool{
		"a/st*te":       true,
		"a/st*te/x.db":  true,
		"a/state":       false, // "*" is literal
		"a/st*te-old":   false, // similar name
		"b/a/st*te":     false, // anchored
		"a/ST*TE/x.db":  false, // case-sensitive unless asked
		"a/st*te/x.tmp": true,
	} {
		if got := m.Match(p, false); got != want {
			t.Errorf("Match(%q) = %v, want %v", p, got, want)
		}
	}
	m.Reserve(fs.ReservedPath{Path: "c/syncd", CaseInsensitive: true})
	if !m.Match("C/SyncD/jobs.db", false) {
		t.Error("case-insensitive reserved path did not match another case")
	}
}

func TestIgnoreMatcherReserve_WinsOverNegation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, fs.IgnoreFileName), "!state\n!state/**\n")
	m, err := fs.LoadIgnoreMatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	m.Reserve(fs.ReservedPath{Path: "state"})
	if !m.Match("state/jobs.db", false) || !m.MatchPathOrAncestor("state/x/y", false) {
		t.Error("a .syncdignore negation re-included a reserved path")
	}
}

// stateTree lays out a state directory inside left with live-looking files,
// plus an unrelated user directory with a similar name.
func stateTree(t *testing.T, left string) string {
	t.Helper()
	state := filepath.Join(left, ".local", "state", "syncd")
	writeTestFile(t, filepath.Join(state, "manifest-x.db"), "db")
	writeTestFile(t, filepath.Join(state, "sync-x.log"), "log")
	writeTestFile(t, filepath.Join(state, "trash", "2026-01-01", "r-1", "gone.txt"), "trashed")
	writeTestFile(t, filepath.Join(left, ".local", "state", "syncd-notes", "keep.txt"), "user")
	writeTestFile(t, filepath.Join(left, "doc.txt"), "doc")
	return state
}

func TestSyncOnce_FastModesExcludeStateDir(t *testing.T) {
	for _, mode := range []reconcile.FastMode{reconcile.FastMirror, reconcile.FastUpdate, reconcile.FastTwoWay} {
		t.Run(string(mode), func(t *testing.T) {
			isolatedHome(t)
			left, right := t.TempDir(), t.TempDir()
			state := stateTree(t, left)
			err := SyncOnce(context.Background(), SyncOptions{
				Name: "t", Left: left, Right: right, Mode: mode, Assume: true, Workers: 2,
				DBPath: filepath.Join(state, "jobs.db"), StateDir: state,
			})
			if err != nil {
				t.Fatal(err)
			}
			assertExists(t, filepath.Join(right, "doc.txt"))
			assertExists(t, filepath.Join(right, ".local", "state", "syncd-notes", "keep.txt"))
			assertAbsent(t, filepath.Join(right, ".local", "state", "syncd"))
		})
	}
}

func TestSyncOnce_MirrorLeavesDestinationCopyOfStateAlone(t *testing.T) {
	isolatedHome(t)
	left, right := t.TempDir(), t.TempDir()
	state := stateTree(t, left)
	// A copy an older syncd made on the destination: mirror would delete
	// it as extraneous if the exclusion were one-sided.
	old := filepath.Join(right, ".local", "state", "syncd", "manifest-x.db")
	writeTestFile(t, old, "old copy")
	err := SyncOnce(context.Background(), SyncOptions{
		Name: "t", Left: left, Right: right, Mode: reconcile.FastMirror, Assume: true, Workers: 1,
		DBPath: filepath.Join(state, "jobs.db"), StateDir: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(old); string(b) != "old copy" {
		t.Errorf("destination copy of the state dir was changed: %q", b)
	}
}

// Introducing the exclusion must not turn state files an older syncd already
// synced (and baselined) into deletions on either side.
func TestSyncOnce_TwoWayPreviouslyTrackedStateIsNotDeleted(t *testing.T) {
	isolatedHome(t)
	left, right := t.TempDir(), t.TempDir()
	state := stateTree(t, left)
	db := filepath.Join(t.TempDir(), "jobs.db")
	opts := SyncOptions{Name: "t", Left: left, Right: right, Mode: reconcile.FastTwoWay, Assume: true, Workers: 1, DBPath: db}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(right, ".local", "state", "syncd", "manifest-x.db")) // the old behavior

	opts.StateDir = state
	for i := 0; i < 2; i++ {
		if err := SyncOnce(context.Background(), opts); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	for _, root := range []string{left, right} {
		assertExists(t, filepath.Join(root, ".local", "state", "syncd", "manifest-x.db"))
		assertExists(t, filepath.Join(root, ".local", "state", "syncd", "trash", "2026-01-01", "r-1", "gone.txt"))
	}
	// A state edit is no longer propagated.
	writeTestFile(t, filepath.Join(state, "sync-x.log"), "log, longer now")
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(right, ".local", "state", "syncd", "sync-x.log")); string(b) != "log" {
		t.Errorf("state edit propagated: %q", b)
	}
}

func TestSyncOnce_HashExcludesStateDirAndKeepsTrackedCopies(t *testing.T) {
	isolatedHome(t)
	left, right := t.TempDir(), t.TempDir()
	state := stateTree(t, left)
	db := filepath.Join(t.TempDir(), "hash.db")
	opts := SyncOptions{Name: "t", Left: left, Right: right, UseHash: true, Assume: true, Workers: 1, DBPath: db}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(right, ".local", "state", "syncd", "manifest-x.db")) // the old behavior

	opts.StateDir = state
	if err := os.Remove(filepath.Join(right, ".local", "state", "syncd", "sync-x.log")); err != nil {
		t.Fatal(err)
	}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	// The remote-side delete inside the reserved tree is not propagated.
	assertExists(t, filepath.Join(state, "sync-x.log"))
	assertExists(t, filepath.Join(right, ".local", "state", "syncd", "manifest-x.db"))
	assertExists(t, filepath.Join(right, ".local", "state", "syncd-notes", "keep.txt"))
}

func TestSyncOnce_DryRunPreviewOmitsStateDir(t *testing.T) {
	isolatedHome(t)
	left, right := t.TempDir(), t.TempDir()
	state := stateTree(t, left)
	out := captureStdout(t, func() {
		err := SyncOnce(context.Background(), SyncOptions{
			Name: "t", Left: left, Right: right, Mode: reconcile.FastMirror, DryRun: true, Workers: 1,
			DBPath: filepath.Join(t.TempDir(), "jobs.db"), StateDir: state,
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "state/syncd/") {
		t.Errorf("dry-run lists state files:\n%s", out)
	}
	if !strings.Contains(out, "doc.txt") || !strings.Contains(out, "syncd-notes/keep.txt") {
		t.Errorf("dry-run is missing ordinary files:\n%s", out)
	}
}

func TestRunWatch_ExcludesStateDirInsideLocalRoot(t *testing.T) {
	isolatedHome(t)
	local, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	writeTestFile(t, filepath.Join(local, "doc.txt"), "doc")
	state := filepath.Join(local, "st")

	var gotP RobustParams
	var gotMatcher *fs.IgnoreMatcher
	err := RunWatch(context.Background(), WatchConfig{LocalRoot: local, RemoteRoot: remote, StateDir: state, NoTrash: true},
		func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
			gotP, gotMatcher = p, matcher
			// One full cycle while the daemon's db, log and lock are live.
			_, _, err := RunRobustOnce(ctx, p)
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(remote, "doc.txt"))
	assertAbsent(t, filepath.Join(remote, "st"))
	if !gotMatcher.Match("st/anything.db", false) {
		t.Error("the watcher's matcher does not exclude the state dir")
	}
	if len(gotP.Reserved) == 0 {
		t.Error("RobustParams.Reserved is empty")
	}
	m, err := gotP.LoadIgnoreMatcher()
	if err != nil || !m.Match("st", true) {
		t.Errorf("a reloaded matcher drops the state dir (err=%v)", err)
	}
}

func TestRunWatch_ExcludesOverriddenStateFilesInsideRoot(t *testing.T) {
	isolatedHome(t)
	local, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	writeTestFile(t, filepath.Join(local, "doc.txt"), "doc")
	if err := os.MkdirAll(filepath.Join(remote, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := RunWatch(context.Background(), WatchConfig{
		LocalRoot: local, RemoteRoot: remote, StateDir: t.TempDir(), NoTrash: true,
		DBPath:  filepath.Join(local, "m.db"),
		LogPath: filepath.Join(remote, "logs", "w.log"),
	}, func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
		_, _, err := RunRobustOnce(ctx, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(remote, "doc.txt"))
	assertAbsent(t, filepath.Join(remote, "m.db"))
	assertAbsent(t, filepath.Join(local, "logs", "w.log"))
}

func TestRunWatch_RefusesRootInsideStateDir(t *testing.T) {
	isolatedHome(t)
	state := t.TempDir()
	local := filepath.Join(state, "data")
	remote := t.TempDir()
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	called := false
	err := RunWatch(context.Background(), WatchConfig{LocalRoot: local, RemoteRoot: remote, StateDir: state},
		func(context.Context, RobustParams, *fs.IgnoreMatcher, WatchConfig) error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("expected a refusal before the loop starts, got err=%v called=%v", err, called)
	}
}

func TestReservedStatePaths_CollapsesFilesInsideReservedDir(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "st")
	got, err := ReservedStatePaths([]string{root}, []string{state, filepath.Join(state, "trash")}, append(SQLiteFiles(filepath.Join(state, "m.db")), filepath.Join(root, "st-other.log")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(reservedPaths(got), ",") != "st,st-other.log" {
		t.Fatalf("reserved = %v, want [st st-other.log]", reservedPaths(got))
	}
}

func TestReservedStatePaths_SymlinkedLogReservesEntryAndTarget(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(root, "real", "w.log")
	writeTestFile(t, target, "")
	entry := filepath.Join(root, "logs", "w.log")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, entry); err != nil {
		t.Fatal(err)
	}
	outsideLog := filepath.Join(root, "logs", "o.log")
	writeTestFile(t, filepath.Join(outside, "o.log"), "")
	if err := os.Symlink(filepath.Join(outside, "o.log"), outsideLog); err != nil {
		t.Fatal(err)
	}
	got, err := ReservedStatePaths([]string{root}, nil, []string{entry, outsideLog})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(reservedPaths(got), ",") != "logs/w.log,real/w.log,logs/o.log" {
		t.Fatalf("reserved = %v", reservedPaths(got))
	}
}

func TestIgnoreMatcherReserve_NewlineInDescendant(t *testing.T) {
	m, err := fs.LoadIgnoreMatcher(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Reserve(fs.ReservedPath{Path: "st"})
	if !m.Match("st/a\nb.db", false) || !m.Match("st/dir\n/x", false) {
		t.Error("a descendant whose name holds a newline escaped the reservation")
	}
	if m.Match("st\n/x", false) {
		t.Error("matched a different top-level name")
	}
}

// rightStateTree lays out a state directory inside the RIGHT root, the
// destination of a one-way sync: mirror would delete it as extraneous.
func rightStateTree(t *testing.T, right string) string {
	t.Helper()
	state := filepath.Join(right, "cfg", "syncd")
	writeTestFile(t, filepath.Join(state, "manifest-x.db"), "db")
	writeTestFile(t, filepath.Join(state, "trash", "2026-01-01", "r-1", "gone.txt"), "trashed")
	return state
}

func TestSyncOnce_StateUnderRightRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode reconcile.FastMode
		hash bool
	}{{"mirror", reconcile.FastMirror, false}, {"update", reconcile.FastUpdate, false}, {"two-way", reconcile.FastTwoWay, false}, {"hash", "", true}} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			left, right := t.TempDir(), t.TempDir()
			writeTestFile(t, filepath.Join(left, "doc.txt"), "doc")
			writeTestFile(t, filepath.Join(left, "cfg", "keep.txt"), "user")
			state := rightStateTree(t, right)
			before := treeSnapshot(t, state)
			err := SyncOnce(context.Background(), SyncOptions{
				Name: "t", Left: left, Right: right, Mode: tc.mode, UseHash: tc.hash, Assume: true, Workers: 1,
				DBPath: filepath.Join(state, "jobs.db"), StateDir: state,
			})
			if err != nil {
				t.Fatal(err)
			}
			assertExists(t, filepath.Join(right, "doc.txt"))
			assertExists(t, filepath.Join(right, "cfg", "keep.txt"))
			assertAbsent(t, filepath.Join(left, "cfg", "syncd"))
			after := treeSnapshot(t, state)
			for p, v := range before {
				// The directory itself changes: this run's own jobs.db is
				// created in it.
				if p != state && after[p] != v {
					t.Errorf("state entry %s changed: %q -> %q", p, v, after[p])
				}
			}
		})
	}
}

func TestSyncOnce_DryRunStateUnderRightRoot(t *testing.T) {
	isolatedHome(t)
	left, right := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(left, "doc.txt"), "doc")
	state := rightStateTree(t, right)
	for _, hash := range []bool{false, true} {
		out := captureStdout(t, func() {
			err := SyncOnce(context.Background(), SyncOptions{
				Name: "t", Left: left, Right: right, Mode: reconcile.FastMirror, UseHash: hash, DryRun: true, Workers: 1,
				DBPath: filepath.Join(t.TempDir(), "jobs.db"), StateDir: state,
			})
			if err != nil && !hash {
				t.Fatal(err)
			}
		})
		if strings.Contains(out, "cfg/syncd") {
			t.Errorf("hash=%v: dry-run plans state files:\n%s", hash, out)
		}
	}
}

func TestRunWatch_StateUnderRemoteRoot(t *testing.T) {
	isolatedHome(t)
	local, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	writeTestFile(t, filepath.Join(local, "doc.txt"), "doc")
	state := filepath.Join(remote, "st")
	err := RunWatch(context.Background(), WatchConfig{LocalRoot: local, RemoteRoot: remote, StateDir: state, NoTrash: true},
		func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
			if !matcher.Match("st/x.log", false) {
				t.Error("the watcher's matcher does not exclude the remote-side state dir")
			}
			for i := 0; i < 2; i++ {
				if _, _, err := RunRobustOnce(ctx, p); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(remote, "doc.txt"))
	assertAbsent(t, filepath.Join(local, "st"))
	assertExists(t, filepath.Join(remote, "st"))
}

// treeSnapshot records every entry under root (path, mode, mtime and
// content), to prove a command changed nothing.
func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			snap[p] = "error: " + err.Error()
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String() + " " + info.ModTime().Format(time.RFC3339Nano)
		if info.Mode().IsRegular() {
			if b, err := os.ReadFile(p); err == nil {
				entry += " " + string(b)
			} else {
				entry += " unreadable"
			}
		}
		snap[p] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// A scoped (fsnotify-driven) cycle whose batch names a path reserved
// because it is the remote root's state: a local file there must not be
// uploaded over the live state, nor the remote state downloaded.
func TestRunRobustScoped_StateUnderRemoteRootIgnoresBatchPaths(t *testing.T) {
	isolatedHome(t)
	local, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	writeTestFile(t, filepath.Join(local, "doc.txt"), "doc")
	writeTestFile(t, filepath.Join(local, "st", "x.log"), "a local file at the remote state path")
	state := filepath.Join(remote, "st")
	writeTestFile(t, filepath.Join(state, "live.db"), "live")
	err := RunWatch(context.Background(), WatchConfig{LocalRoot: local, RemoteRoot: remote, StateDir: state, NoTrash: true},
		func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
			batch := map[string]struct{}{"doc.txt": {}, "st": {}, "st/x.log": {}, "st/live.db": {}}
			_, _, err := RunRobustScoped(ctx, p, batch)
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(remote, "doc.txt"))
	assertAbsent(t, filepath.Join(remote, "st", "x.log"))
	assertAbsent(t, filepath.Join(local, "st", "live.db"))
}

// The status file (and its temporary) live beside the lock, so a
// --lock-path inside a root puts them there: they must not sync either.
func TestRunWatch_ExcludesStatusFilesBesideLockInsideRoot(t *testing.T) {
	isolatedHome(t)
	local, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(remote, ".synclock"), "")
	writeTestFile(t, filepath.Join(local, "doc.txt"), "doc")
	err := RunWatch(context.Background(), WatchConfig{
		LocalRoot: local, RemoteRoot: remote, StateDir: t.TempDir(), NoTrash: true,
		LockPath: filepath.Join(local, "pair.lock"),
	}, func(ctx context.Context, p RobustParams, matcher *fs.IgnoreMatcher, cfg WatchConfig) error {
		if cfg.HealthPath != filepath.Join(local, "pair.status.json") {
			t.Errorf("HealthPath = %s", cfg.HealthPath)
		}
		writeTestFile(t, cfg.HealthPath, "{}")
		writeTestFile(t, runtime.HealthTempPath(cfg.HealthPath), "{}")
		if _, _, err := runtime.WriteSyncRequest(cfg.RequestPath); err != nil {
			t.Error(err)
		}
		_, _, err := RunRobustOnce(ctx, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertExists(t, filepath.Join(remote, "doc.txt"))
	assertAbsent(t, filepath.Join(remote, "pair.status.json"))
	assertAbsent(t, filepath.Join(remote, "pair.status.json.tmp"))
	assertExists(t, filepath.Join(local, "pair.sync-now"))
	assertAbsent(t, filepath.Join(remote, "pair.sync-now"))
}
