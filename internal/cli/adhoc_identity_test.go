package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"syncd/internal/app"
	"syncd/internal/db"
	"syncd/internal/reconcile"
)

// WIL-12: the ad-hoc job identity was hashed from the roots as typed, so
// `--left left` and `--left $PWD/left` were different jobs: the second run
// had no baseline, read a file deleted on the left as new on the right, and
// copied it back.

// adHocWorkspace makes left/ and right/ under a temp dir and chdirs there.
func adHocWorkspace(t *testing.T) (cwd string) {
	t.Helper()
	withTempHome(t)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"left", "right"} {
		if err := os.Mkdir(filepath.Join(cwd, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(cwd)
	return cwd
}

// runAdHoc runs `syncd sync --left left --right right --mode two-way [--hash]
// [--dry-run] --yes` through the same job resolution the command uses.
func runAdHoc(t *testing.T, left, right string, useHash, dryRun bool) error {
	t.Helper()
	oldL, oldR, oldM := syncLeft, syncRight, syncMode
	t.Cleanup(func() { syncLeft, syncRight, syncMode = oldL, oldR, oldM })
	syncLeft, syncRight, syncMode = left, right, string(reconcile.FastTwoWay)
	jobs, err := resolveSyncJobs()
	if err != nil {
		t.Fatal(err)
	}
	ropts := syncRunOptions{UseHash: useHash, Assume: true, DryRun: dryRun}
	if !useHash {
		if ropts.JobsDBPath, err = defaultJobsDBPath(); err != nil {
			t.Fatal(err)
		}
	}
	return runSyncJobs(context.Background(), jobs, ropts)
}

func TestAdHocJobName_SameForEquivalentSpellings(t *testing.T) {
	cwd := adHocWorkspace(t)
	want := adHocJobName("left", "right")
	for _, pair := range [][2]string{
		{filepath.Join(cwd, "left"), filepath.Join(cwd, "right")},
		{"left/", "right/"},
		{"./left", "./right//"},
		{filepath.Join(cwd, "left") + "/", "right"},
	} {
		if got := adHocJobName(pair[0], pair[1]); got != want {
			t.Errorf("adHocJobName(%q, %q) = %q, want %q", pair[0], pair[1], got, want)
		}
	}
	if adHocJobName("right", "left") == want || adHocJobName("left", "other") == want {
		t.Error("distinct pairs must keep distinct names")
	}
}

// The issue's scenario, for fast two-way and --hash.
func TestAdHocSync_RelativeThenAbsoluteKeepsHistory(t *testing.T) {
	for _, useHash := range []bool{false, true} {
		t.Run(map[bool]string{false: "fast", true: "hash"}[useHash], func(t *testing.T) {
			cwd := adHocWorkspace(t)
			if err := os.WriteFile(filepath.Join(cwd, "left", "doc"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := runAdHoc(t, "left", "right/", useHash, false); err != nil {
				t.Fatalf("first run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(cwd, "right", "doc")); err != nil {
				t.Fatalf("first run did not sync: %v", err)
			}
			if err := os.Remove(filepath.Join(cwd, "left", "doc")); err != nil {
				t.Fatal(err)
			}
			if err := runAdHoc(t, filepath.Join(cwd, "left"), filepath.Join(cwd, "right"), useHash, false); err != nil {
				t.Fatalf("second run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(cwd, "left", "doc")); !os.IsNotExist(err) {
				t.Fatal("the deletion was reversed: doc was copied back to the left")
			}
			if _, err := os.Stat(filepath.Join(cwd, "right", "doc")); !os.IsNotExist(err) {
				t.Fatal("the deletion was not propagated to the right")
			}
		})
	}
}

// legacyAdHocKey is the state key a pre-WIL-12 binary used: the job name
// hashed from the roots as typed.
func legacyAdHocKey(t *testing.T, left, right string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(left + "\x00" + right))
	key, err := jobStateKey("cli-"+hex.EncodeToString(sum[:6]), left, right)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// State an older binary saved under a relative spelling is adopted by the
// first real run, whatever spelling that run uses; a dry run reads it
// without moving it.
func TestAdHocSync_AdoptsStateFromAnOlderSpelling(t *testing.T) {
	for _, useHash := range []bool{false, true} {
		t.Run(map[bool]string{false: "fast", true: "hash"}[useHash], func(t *testing.T) {
			cwd := adHocWorkspace(t)
			left, right := filepath.Join(cwd, "left"), filepath.Join(cwd, "right")
			for _, name := range []string{"doc", "keep"} { // keep: so the moved state is not empty
				if err := os.WriteFile(filepath.Join(left, name), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			legacy := legacyAdHocKey(t, "left", "right/")
			newKey, err := jobStateKey(adHocJobName(left, right), left, right)
			if err != nil {
				t.Fatal(err)
			}
			if legacy == newKey {
				t.Fatal("test setup: legacy key should differ")
			}
			// What the older binary did for `--left left --right right/`.
			opts := app.SyncOptions{Name: legacy, StateKey: legacy, Left: "left", Right: "right/",
				Mode: reconcile.FastTwoWay, UseHash: useHash, Assume: true, Workers: 1}
			if useHash {
				opts.DBPath, err = hashJobDBPath(legacy)
			} else {
				opts.DBPath, err = defaultJobsDBPath()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := app.SyncOnce(context.Background(), opts); err != nil {
				t.Fatalf("legacy run: %v", err)
			}
			if err := os.Remove(filepath.Join(left, "doc")); err != nil {
				t.Fatal(err)
			}

			var dryErr error
			out := captureOutput(t, func() { dryErr = runAdHoc(t, left, right, useHash, true) })
			if dryErr != nil {
				t.Fatalf("dry run: %v", dryErr)
			}
			if !strings.Contains(out, "doc") || !strings.Contains(strings.ToLower(out), "delete") {
				t.Fatalf("dry run did not plan the deletion from the older state:\n%s", out)
			}
			if !hasState(t, useHash, legacy) || hasState(t, useHash, newKey) {
				t.Fatal("a dry run must not move state")
			}

			if err := runAdHoc(t, left, right, useHash, false); err != nil {
				t.Fatalf("run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(right, "doc")); !os.IsNotExist(err) {
				t.Fatal("the older baseline was not used: the deletion did not propagate")
			}
			if hasState(t, useHash, legacy) || !hasState(t, useHash, newKey) {
				t.Fatal("state was not moved to the canonical key")
			}
		})
	}
}

// Two older spellings: no way to tell which baseline is current, so
// neither is adopted (a fresh baseline never deletes), and both are left.
func TestAdHocSync_AmbiguousOlderStateIsNotAdopted(t *testing.T) {
	cwd := adHocWorkspace(t)
	left, right := filepath.Join(cwd, "left"), filepath.Join(cwd, "right")
	dbPath, err := defaultJobsDBPath()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	repo := db.NewJobStateRepo(sqlDB)
	keys := []string{legacyAdHocKey(t, "left", "right"), legacyAdHocKey(t, "./left", "right")}
	for _, k := range keys {
		if err := repo.Replace(context.Background(), k, map[string]db.JobFileState{"doc": {Path: "doc", Size: 1, Mtime: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	sqlDB.Close()
	if err := os.WriteFile(filepath.Join(right, "doc"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAdHoc(t, left, right, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(right, "doc")); err != nil {
		t.Fatalf("an ambiguous baseline drove a deletion: %v", err)
	}
	for _, k := range keys {
		if !hasState(t, false, k) {
			t.Fatalf("ambiguous state %s was touched", k)
		}
	}
}

// A named job on the same roots keeps its own state.
func TestNamedJobDoesNotAdoptAdHocState(t *testing.T) {
	cwd := adHocWorkspace(t)
	left, right := filepath.Join(cwd, "left"), filepath.Join(cwd, "right")
	if err := os.WriteFile(filepath.Join(left, "doc"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runAdHoc(t, "left", "right", false, false); err != nil {
		t.Fatal(err)
	}
	jobsDB, err := defaultJobsDBPath()
	if err != nil {
		t.Fatal(err)
	}
	named := SyncJob{Name: "docs", Left: left, Right: right, Mode: string(reconcile.FastTwoWay)}
	if err := runSyncJobs(context.Background(), []SyncJob{named}, syncRunOptions{Assume: true, JobsDBPath: jobsDB}); err != nil {
		t.Fatal(err)
	}
	namedKey, _ := jobStateKey("docs", left, right)
	adHocKey, _ := jobStateKey(adHocJobName(left, right), left, right)
	if !hasState(t, false, namedKey) || !hasState(t, false, adHocKey) {
		t.Fatal("named and ad-hoc jobs should each keep their own state")
	}
}

func hasState(t *testing.T, useHash bool, key string) bool {
	t.Helper()
	if useHash {
		p, err := hashJobDBPath(key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(p)
		return err == nil
	}
	p, err := defaultJobsDBPath()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	states, err := db.NewJobStateRepo(sqlDB).Load(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return len(states) > 0
}

// captureOutput returns what fn printed to stdout.
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() {
		var b []byte
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b = append(b, buf[:n]...)
			if err != nil {
				break
			}
		}
		done <- b
	}()
	fn()
	os.Stdout = orig
	w.Close()
	return string(<-done)
}
