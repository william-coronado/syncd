package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/db"
	"syncd/internal/fs"
	"syncd/internal/runtime"
)

// WIL-13: a local event that arrived before the pair's first whole-tree
// cycle ran a scoped cycle, which recorded a manifest row; the full cycle
// then saw a non-empty manifest and skipped --first-sync for every other
// file, keeping both versions of a file the policy should have settled.
// Every policy must give the same result with or without an early event.
func TestRun_FirstSyncAppliesDespiteEarlyLocalEvents(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		policy   app.FirstSyncPolicy
		want     string // content of doc on both sides afterwards
		conflict bool   // a _conflict_ copy holding the local version is expected (keep-both)
	}{
		{app.FirstSyncLocal, "local version", false},
		{app.FirstSyncRemote, "remote version!", false},
		{app.FirstSyncNewer, "local version", false}, // local is the newer one
		{app.FirstSyncKeepBoth, "remote version!", true},
	} {
		for _, early := range []bool{false, true} {
			name := string(tc.policy) + map[bool]string{false: "/no-early-event", true: "/early-event"}[early]
			t.Run(name, func(t *testing.T) {
				local, remote := t.TempDir(), t.TempDir()
				os.WriteFile(filepath.Join(remote, ".synclock"), []byte("x"), 0o644)
				writeAt(t, filepath.Join(local, "doc"), "local version", newer)
				writeAt(t, filepath.Join(remote, "doc"), "remote version!", old)
				p, stop := firstSyncParams(t, local, remote, tc.policy)
				defer stop()

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					Run(ctx, p, mustMatcher(t, local), LoopConfig{RemotePoll: 700 * time.Millisecond, DeepScan: time.Hour, Debounce: 40 * time.Millisecond})
				}()
				defer func() { cancel(); <-done }()

				if early {
					time.Sleep(150 * time.Millisecond) // watcher armed, well before the first poll
					os.WriteFile(filepath.Join(local, "early"), []byte("e"), 0o644)
				}
				waitFor(t, 4*time.Second, func() bool {
					return readOr(filepath.Join(local, "doc")) == tc.want &&
						readOr(filepath.Join(remote, "doc")) == tc.want &&
						(!tc.conflict || conflictCopyHolds(local, "local version") && conflictCopyHolds(remote, "local version"))
				}, func() string {
					return "local doc=" + readOr(filepath.Join(local, "doc")) + " remote doc=" + readOr(filepath.Join(remote, "doc"))
				})
				// Give a wrongly applied keep-both time to show up.
				time.Sleep(900 * time.Millisecond)
				if !tc.conflict && (hasConflictCopy(local) || hasConflictCopy(remote)) {
					t.Fatalf("--first-sync %s kept both versions", tc.policy)
				}
				if early && readOr(filepath.Join(remote, "early")) != "e" {
					t.Fatal("the early event's file was not synced")
				}
			})
		}
	}
}

// Once the pair is initialized, a file then changed on both sides is a
// normal conflict (keep both), whatever --first-sync says.
func TestRun_FirstSyncDoesNotApplyAfterInitialization(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(remote, ".synclock"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(local, "doc"), []byte("v1"), 0o644)
	p, stop := firstSyncParams(t, local, remote, app.FirstSyncLocal)
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, p, mustMatcher(t, local), LoopConfig{RemotePoll: 300 * time.Millisecond, DeepScan: time.Hour, Debounce: 40 * time.Millisecond})
	}()
	defer func() { cancel(); <-done }()

	waitFor(t, 3*time.Second, func() bool { return readOr(filepath.Join(remote, "doc")) == "v1" }, func() string { return "initial sync" })
	time.Sleep(400 * time.Millisecond) // let a full cycle record the baseline
	// Both sides edit the file between cycles: the remote write first (no
	// event), then the local one.
	writeAt(t, filepath.Join(remote, "doc"), "remote edit", time.Now().Add(-time.Minute))
	writeAt(t, filepath.Join(local, "doc"), "local edit!", time.Now())
	// Keep both: the remote edit is canonical, the local edit is kept as a
	// conflict copy on both sides.
	waitFor(t, 4*time.Second, func() bool {
		return conflictCopyHolds(local, "local edit!") && conflictCopyHolds(remote, "local edit!") &&
			readOr(filepath.Join(local, "doc")) == "remote edit" && readOr(filepath.Join(remote, "doc")) == "remote edit"
	}, func() string {
		return "local doc=" + readOr(filepath.Join(local, "doc")) + " remote doc=" + readOr(filepath.Join(remote, "doc"))
	})
}

func firstSyncParams(t *testing.T, local, remote string, policy app.FirstSyncPolicy) (app.RobustParams, func()) {
	t.Helper()
	dbh, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	logger, err := runtime.NewLogger(true, filepath.Join(t.TempDir(), "l.log"))
	if err != nil {
		t.Fatal(err)
	}
	p := app.RobustParams{
		LocalRoot: local, RemoteRoot: remote, Workers: 1,
		Repo: db.NewManifestRepo(dbh), DB: dbh, Logger: logger,
		FirstSync: policy, Trash: fs.NewTrash(t.TempDir()),
	}
	return p, func() { logger.Close(); dbh.Close() }
}

func mustMatcher(t *testing.T, root string) *fs.IgnoreMatcher {
	t.Helper()
	m, err := fs.LoadIgnoreMatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func writeAt(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func readOr(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func hasConflictCopy(dir string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "_conflict_") {
			return true
		}
	}
	return false
}

// conflictCopyHolds reports whether dir has a _conflict_ copy whose
// content is want - a copy that lost the version it was meant to keep does
// not count.
func conflictCopyHolds(dir, want string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "_conflict_") && readOr(filepath.Join(dir, e.Name())) == want {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, limit time.Duration, ok func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", state())
		}
		time.Sleep(25 * time.Millisecond)
	}
}
