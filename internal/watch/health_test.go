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
	r.end(runtime.CycleOK, nil, 0, 2)
	h := read()
	if h.LastFullSuccess != nil {
		t.Error("a scoped cycle must not count as the trees being in sync")
	}
	if h.ConflictsResolved != 2 || h.LastCycle.Kind != "scoped" || h.CycleRunning != nil {
		t.Errorf("after scoped ok: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleOK, nil, 3, 0)
	if h := read(); h.LastFullSuccess != nil || h.ConsecutiveFailures != 1 || h.LastCycle.FailedOperations != 3 {
		t.Errorf("a cycle with failed operations is not a success: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleRefusedDeletes, errors.New("refused"), 0, 0)
	if h := read(); h.ConsecutiveFailures != 2 || h.LastCycle.Result != runtime.CycleRefusedDeletes || !h.RemoteAvailable {
		t.Errorf("after refusal: %+v", h)
	}

	r.begin("full")
	r.end(runtime.CycleOK, nil, 0, 1)
	if h := read(); h.LastFullSuccess == nil || h.ConsecutiveFailures != 0 || h.ConflictsResolved != 3 {
		t.Errorf("after full ok: %+v", h)
	}

	var nilRecorder *healthRecorder
	nilRecorder.begin("full") // must not panic
	nilRecorder.end(runtime.CycleOK, nil, 0, 0)
	nilRecorder.stop()
	if newHealthRecorder("", runtime.Health{}, logger) != nil {
		t.Error("no path should give a nil recorder")
	}
}
