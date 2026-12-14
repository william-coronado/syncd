package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/db"
	"syncd/internal/fs"
	"syncd/internal/runtime"
)

func TestRunRecordsHealth(t *testing.T) {
	for _, withCanary := range []bool{true, false} {
		name := "available"
		if !withCanary {
			name = "unavailable"
		}
		t.Run(name, func(t *testing.T) {
			local, remote := t.TempDir(), t.TempDir()
			if withCanary {
				os.WriteFile(filepath.Join(remote, ".synclock"), []byte("x"), 0o644)
			}
			os.WriteFile(filepath.Join(local, "f"), []byte("data"), 0o644)
			dbh, _ := db.Open(filepath.Join(t.TempDir(), "m.db"))
			defer dbh.Close()
			logger, _ := runtime.NewLogger(true, filepath.Join(t.TempDir(), "l.log"))
			defer logger.Close()
			m, _ := fs.LoadIgnoreMatcher(local)
			p := app.RobustParams{LocalRoot: local, RemoteRoot: remote, Workers: 1, Repo: db.NewManifestRepo(dbh), DB: dbh, Logger: logger}
			healthPath := filepath.Join(t.TempDir(), "pair.status.json")

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			err := Run(ctx, p, m, LoopConfig{
				RemotePoll: 40 * time.Millisecond, DeepScan: time.Hour, Debounce: 10 * time.Millisecond,
				HealthPath: healthPath, Health: runtime.Health{LocalRoot: local, RemoteRoot: remote, DBPath: "m.db"},
			})
			if err != nil {
				t.Fatal(err)
			}
			h, err := runtime.ReadHealth(healthPath)
			if err != nil {
				t.Fatal(err)
			}
			if h.PID != os.Getpid() || h.LocalRoot != local || h.DBPath != "m.db" || h.RemotePollSeconds != 0.04 {
				t.Errorf("identity fields = %+v", h)
			}
			if h.Stopped == nil || h.CycleRunning != nil || h.LastCycle == nil {
				t.Fatalf("after a clean stop: %+v", h)
			}
			if withCanary {
				if h.LastFullSuccess == nil || h.LastCycle.Result != runtime.CycleOK || !h.RemoteAvailable || h.ConsecutiveFailures != 0 {
					t.Errorf("healthy run recorded %+v (last cycle %+v)", h, h.LastCycle)
				}
			} else {
				if h.LastFullSuccess != nil || h.LastCycle.Result != runtime.CycleRemoteUnavailable || h.RemoteAvailable || h.RemoteError == "" || h.ConsecutiveFailures < 1 {
					t.Errorf("unavailable run recorded %+v (last cycle %+v)", h, h.LastCycle)
				}
			}
		})
	}
}

func TestHealthRecorderOutcomes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.json")
	logger, _ := runtime.NewLogger(true, filepath.Join(t.TempDir(), "l.log"))
	defer logger.Close()
	r := newHealthRecorder(path, runtime.Health{}, logger)
	read := func() runtime.Health {
		t.Helper()
		h, err := runtime.ReadHealth(path)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	r.begin("scoped")
	if h := read(); h.CycleRunning == nil || h.CycleRunning.Kind != "scoped" {
		t.Fatalf("running cycle not recorded: %+v", h)
	}
	r.end(runtime.CycleOK, nil, cycleOutcome{conflicts: 2})
	h := read()
	if h.LastFullSuccess != nil {
		t.Error("a scoped cycle must not count as the trees being in sync")
	}
	if h.ConflictsResolved != 2 || h.LastCycle.Kind != "scoped" || h.CycleRunning != nil {
		t.Errorf("after scoped ok: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleFailed, nil, cycleOutcome{failures: 3})
	if h := read(); h.LastFullSuccess != nil || h.ConsecutiveFailures != 1 || h.LastCycle.FailedOperations != 3 {
		t.Errorf("a cycle with failed operations is not a success: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleRefusedDeletes, errors.New("refused"), cycleOutcome{})
	if h := read(); h.ConsecutiveFailures != 2 || h.LastCycle.Result != runtime.CycleRefusedDeletes || !h.RemoteAvailable {
		t.Errorf("after refusal: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleOK, nil, cycleOutcome{conflicts: 1})
	if h := read(); h.LastFullSuccess == nil || h.ConsecutiveFailures != 0 || h.ConflictsResolved != 3 {
		t.Errorf("after full ok: %+v", h)
	}

	var nilRecorder *healthRecorder
	nilRecorder.begin("full") // must not panic
	nilRecorder.end(runtime.CycleOK, nil, cycleOutcome{})
	nilRecorder.stop()
	if newHealthRecorder("", runtime.Health{}, logger) != nil {
		t.Error("no path should give a nil recorder")
	}
}

func TestHealthRecorderIncompleteAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.json")
	logger, _ := runtime.NewLogger(true, filepath.Join(t.TempDir(), "l.log"))
	defer logger.Close()
	base := runtime.Health{LocalRoot: "/l", RemoteRoot: "/r"}
	r := newHealthRecorder(path, base, logger)
	r.begin("full")
	r.end(runtime.CycleOK, nil, cycleOutcome{})
	first, _ := runtime.ReadHealth(path)
	r.begin("full")
	r.end(runtime.CycleIncomplete, nil, cycleOutcome{unreadable: 2})
	h, _ := runtime.ReadHealth(path)
	if h.LastCycle.Unreadable != 2 || h.ConsecutiveFailures != 1 || !h.LastFullSuccess.Equal(*first.LastFullSuccess) {
		t.Errorf("an incomplete cycle is not a success: %+v", h)
	}
	r.stop()

	// A restart keeps when the pair was last in sync; other roots do not.
	again := newHealthRecorder(path, base, logger)
	if h, _ := runtime.ReadHealth(path); h.LastFullSuccess == nil || h.Stopped != nil || h.LastCycle != nil {
		t.Errorf("after restart: %+v", h)
	}
	again.stop()
	newHealthRecorder(path, runtime.Health{LocalRoot: "/other", RemoteRoot: "/r"}, logger)
	if h, _ := runtime.ReadHealth(path); h.LastFullSuccess != nil {
		t.Errorf("another pair inherited the last success: %+v", h)
	}
}

// Conflicts are counted only for conflict actions that completed, and an
// unreadable path makes the whole-tree cycle incomplete.
func TestRunCountsCompletedConflictsAndUnreadablePaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	local, remote := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(remote, ".synclock"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(local, "c.txt"), []byte("local"), 0o644)
	os.WriteFile(filepath.Join(remote, "c.txt"), []byte("remote!"), 0o644)
	secret := filepath.Join(local, "secret.txt")
	os.WriteFile(secret, []byte("s"), 0o644)
	os.Chmod(secret, 0)
	t.Cleanup(func() { os.Chmod(secret, 0o644) })
	dbh, _ := db.Open(filepath.Join(t.TempDir(), "m.db"))
	defer dbh.Close()
	logger, _ := runtime.NewLogger(true, filepath.Join(t.TempDir(), "l.log"))
	defer logger.Close()
	m, _ := fs.LoadIgnoreMatcher(local)
	// keep-both, so the differing file is a conflict on the first cycle.
	p := app.RobustParams{LocalRoot: local, RemoteRoot: remote, Workers: 1, Repo: db.NewManifestRepo(dbh), DB: dbh, Logger: logger}
	healthPath := filepath.Join(t.TempDir(), "h.json")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := Run(ctx, p, m, LoopConfig{RemotePoll: 50 * time.Millisecond, DeepScan: time.Hour, Debounce: 10 * time.Millisecond, HealthPath: healthPath, Health: runtime.Health{LocalRoot: local, RemoteRoot: remote}}); err != nil {
		t.Fatal(err)
	}
	h, err := runtime.ReadHealth(healthPath)
	if err != nil {
		t.Fatal(err)
	}
	if h.ConflictsResolved != 1 {
		t.Errorf("conflicts resolved = %d, want 1 (the first cycle's; later cycles have none)", h.ConflictsResolved)
	}
	if h.LastCycle == nil || h.LastCycle.Result != runtime.CycleIncomplete || h.LastCycle.Unreadable != 1 || h.LastFullSuccess != nil {
		t.Errorf("health = %+v, last cycle %+v", h, h.LastCycle)
	}
}
