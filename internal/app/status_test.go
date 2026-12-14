package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"syncd/internal/db"
	"syncd/internal/runtime"
)

type statusFixture struct {
	local, remote, state string
	paths                runtime.RuntimePaths
	now                  time.Time
}

func newStatusFixture(t *testing.T) *statusFixture {
	t.Helper()
	isolatedHome(t)
	f := &statusFixture{local: t.TempDir(), remote: t.TempDir(), now: time.Now()}
	f.state = filepath.Join(t.TempDir(), "state")
	writeTestFile(t, filepath.Join(f.remote, ".synclock"), "")
	var err error
	f.local, _ = filepath.EvalSymlinks(f.local)
	f.remote, _ = filepath.EvalSymlinks(f.remote)
	f.paths, err = runtime.LocatePaths(runtime.Config{LocalRoot: f.local, RemoteRoot: f.remote, StateDir: f.state})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *statusFixture) status(t *testing.T) StatusReport {
	t.Helper()
	rep, err := Status(context.Background(), StatusOptions{LocalRoot: f.local, RemoteRoot: f.remote, StateDir: f.state, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func (f *statusFixture) writeHealth(t *testing.T, mod func(*runtime.Health)) {
	t.Helper()
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	ok := f.now.Add(-time.Minute)
	h := runtime.Health{
		PID: os.Getpid(), LocalRoot: f.local, RemoteRoot: f.remote, DBPath: f.paths.DBPath, LogPath: f.paths.LogPath,
		RemotePollSeconds: 30, Started: f.now, Heartbeat: f.now.Add(-10 * time.Second),
		LastFullSuccess: &ok, RemoteAvailable: true,
		LastCycle: &runtime.CycleInfo{Kind: "full", Started: ok.Add(-time.Second), Finished: ok, Result: runtime.CycleOK},
	}
	if mod != nil {
		mod(&h)
	}
	if err := runtime.WriteHealth(f.paths.HealthPath, h); err != nil {
		t.Fatal(err)
	}
}

func (f *statusFixture) writeManifest(t *testing.T, rows int) {
	t.Helper()
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := db.Open(f.paths.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var ups []db.ManifestRow
	for i := 0; i < rows; i++ {
		ups = append(ups, db.ManifestRow{Path: string(rune('a' + i)), Size: 1, Hash: "h"})
	}
	if err := db.NewManifestRepo(h).ApplyUpdates(context.Background(), ups, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStatus_NeverSyncedCreatesNothing(t *testing.T) {
	f := newStatusFixture(t)
	rep := f.status(t)
	if rep.State != StateNeverSynced || rep.TrackedFiles != nil || rep.Daemon.Recorded {
		t.Errorf("report = %+v", rep)
	}
	if _, err := os.Stat(f.state); !os.IsNotExist(err) {
		t.Errorf("status created the state dir: %v", err)
	}
}

func TestStatus_Healthy(t *testing.T) {
	f := newStatusFixture(t)
	f.writeManifest(t, 3)
	f.writeHealth(t, func(h *runtime.Health) { h.ConflictsResolved = 2 })
	// It must work while the daemon holds the pair's lock.
	lock, err := runtime.AcquireLock(f.paths.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	rep := f.status(t)
	if rep.State != StateHealthy || rep.TrackedFiles == nil || *rep.TrackedFiles != 3 || rep.ConflictsResolved != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Daemon.Running == nil || !*rep.Daemon.Running || rep.Daemon.Stale || !rep.RemoteAvailable {
		t.Errorf("daemon = %+v, remote %v", rep.Daemon, rep.RemoteAvailable)
	}
}

func TestStatus_States(t *testing.T) {
	deadPID := func(t *testing.T) int {
		cmd := exec.Command("true")
		if err := cmd.Run(); err != nil {
			t.Skip("no 'true' binary:", err)
		}
		return cmd.Process.Pid
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *statusFixture)
		want  PairState
	}{
		{"manifest without daemon status", func(t *testing.T, f *statusFixture) { f.writeManifest(t, 1) }, StateUnknown},
		{"clean stop", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) { s := f.now; h.Stopped = &s })
		}, StateNotRunning},
		{"crashed", func(t *testing.T, f *statusFixture) {
			pid := deadPID(t)
			f.writeHealth(t, func(h *runtime.Health) { h.PID = pid })
		}, StateNotRunning},
		{"refused deletes", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.LastCycle = &runtime.CycleInfo{Kind: "full", Finished: f.now, Result: runtime.CycleRefusedDeletes, Error: "refused"}
			})
			if err := runtime.WriteDeleteRefusal(f.paths.RefusalPath, runtime.DeleteRefusal{Time: f.now, Local: 7, Tracked: 10}); err != nil {
				t.Fatal(err)
			}
		}, StateRefusedDeletes},
		{"remote unavailable now", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, nil)
			os.Remove(filepath.Join(f.remote, ".synclock"))
		}, StateRemoteUnavailable},
		{"remote unavailable at last cycle", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.LastCycle = &runtime.CycleInfo{Kind: "full", Finished: f.now, Result: runtime.CycleRemoteUnavailable, Error: "gone"}
			})
		}, StateRemoteUnavailable},
		{"failed cycle", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.LastCycle = &runtime.CycleInfo{Kind: "scoped", Finished: f.now, Result: runtime.CycleFailed, FailedOperations: 2}
				h.ConsecutiveFailures = 1
			})
		}, StateFailing},
		{"stale heartbeat", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) { h.Heartbeat = f.now.Add(-10 * time.Minute) })
		}, StateStale},
		{"first cycle still running", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.LastFullSuccess, h.LastCycle = nil, nil
				h.CycleRunning = &runtime.CycleInfo{Kind: "full", Started: f.now}
			})
		}, StateUnknown},
		{"incomplete cycle", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.LastCycle = &runtime.CycleInfo{Kind: "full", Finished: f.now, Result: runtime.CycleIncomplete, Unreadable: 2}
			})
		}, StateFailing},
		{"empty manifest without daemon status", func(t *testing.T, f *statusFixture) { f.writeManifest(t, 0) }, StateUnknown},
		{"unreadable refusal record", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, nil)
			writeTestFile(t, f.paths.RefusalPath, "{not json")
		}, StateUnknown},
		{"pid reused by a later process", func(t *testing.T, f *statusFixture) {
			// The live pid (this test) started after the recorded daemon
			// did, so it is some later process, not the daemon.
			f.writeHealth(t, func(h *runtime.Health) { h.Started = f.now.Add(-24 * 365 * time.Hour) })
		}, StateNotRunning},
		{"long cycle is not stale", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) {
				h.Heartbeat = f.now.Add(-10 * time.Minute)
				h.CycleRunning = &runtime.CycleInfo{Kind: "full", Started: h.Heartbeat}
			})
		}, StateHealthy},
		{"no full cycle yet", func(t *testing.T, f *statusFixture) {
			f.writeHealth(t, func(h *runtime.Health) { h.LastFullSuccess, h.LastCycle = nil, nil })
		}, StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatusFixture(t)
			tc.setup(t, f)
			if rep := f.status(t); rep.State != tc.want {
				t.Errorf("state = %s (%s), want %s", rep.State, rep.Summary, tc.want)
			}
		})
	}
}

// A refusal followed by a successful cycle (the deletions were approved,
// or the trees changed back) no longer needs attention.
func TestStatus_RefusalSupersededBySuccess(t *testing.T) {
	f := newStatusFixture(t)
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runtime.WriteDeleteRefusal(f.paths.RefusalPath, runtime.DeleteRefusal{Time: f.now.Add(-time.Hour), Local: 7}); err != nil {
		t.Fatal(err)
	}
	f.writeHealth(t, nil)
	if rep := f.status(t); rep.State != StateHealthy || rep.RefusedDeletes != nil {
		t.Errorf("report = %+v", rep)
	}
}

// An unmounted share's mount point may be missing: status still reports.
func TestStatus_MissingRemoteRoot(t *testing.T) {
	f := newStatusFixture(t)
	f.writeHealth(t, nil)
	if err := os.RemoveAll(f.remote); err != nil {
		t.Fatal(err)
	}
	if rep := f.status(t); rep.State != StateRemoteUnavailable || rep.RemoteError == "" {
		t.Errorf("report = %+v", rep)
	}
}

// With the share gone, the refusal cannot be acted on: report the outage.
func TestStatus_RemoteUnavailableBeforeRefusal(t *testing.T) {
	f := newStatusFixture(t)
	f.writeHealth(t, func(h *runtime.Health) {
		h.LastCycle = &runtime.CycleInfo{Kind: "full", Finished: f.now, Result: runtime.CycleRefusedDeletes}
	})
	if err := runtime.WriteDeleteRefusal(f.paths.RefusalPath, runtime.DeleteRefusal{Time: f.now, Remote: 5}); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(f.remote, ".synclock"))
	if rep := f.status(t); rep.State != StateRemoteUnavailable || rep.RefusedDeletes == nil {
		t.Errorf("state = %s, refusal %v", rep.State, rep.RefusedDeletes)
	}
}

// A refusal stands until a whole-tree cycle succeeds after it: neither a
// later scoped success nor an earlier full success clears it.
func TestStatus_RefusalNeedsLaterFullSuccess(t *testing.T) {
	f := newStatusFixture(t)
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	refused := f.now.Add(-time.Minute)
	if err := runtime.WriteDeleteRefusal(f.paths.RefusalPath, runtime.DeleteRefusal{Time: refused, Local: 7}); err != nil {
		t.Fatal(err)
	}
	before := refused.Add(-time.Minute)
	f.writeHealth(t, func(h *runtime.Health) {
		h.LastFullSuccess = &before
		h.LastCycle = &runtime.CycleInfo{Kind: "scoped", Finished: f.now, Result: runtime.CycleOK}
	})
	if rep := f.status(t); rep.State != StateRefusedDeletes {
		t.Errorf("after a scoped success: %s", rep.State)
	}
	after := f.now
	f.writeHealth(t, func(h *runtime.Health) {
		h.LastFullSuccess = &after
		h.LastCycle = &runtime.CycleInfo{Kind: "scoped", Finished: f.now, Result: runtime.CycleFailed, Error: "x"}
	})
	if rep := f.status(t); rep.RefusedDeletes != nil {
		t.Errorf("a refusal superseded by a full success came back: %+v", rep.RefusedDeletes)
	}
}

// Status reads the manifest its own flags name, never one the health
// file points at; a mismatch is only noted.
func TestStatus_IgnoresRecordedDBPath(t *testing.T) {
	f := newStatusFixture(t)
	f.writeManifest(t, 2)
	f.writeHealth(t, func(h *runtime.Health) { h.DBPath = "/elsewhere/evil.db" })
	rep := f.status(t)
	if rep.DBPath != f.paths.DBPath || rep.TrackedFiles == nil || *rep.TrackedFiles != 2 || rep.DaemonDBPath != "/elsewhere/evil.db" {
		t.Errorf("report = %+v", rep)
	}
	if rep.UnresolvedConflicts == nil || *rep.UnresolvedConflicts != 0 {
		t.Errorf("unresolved conflicts = %v", rep.UnresolvedConflicts)
	}
}

func TestStatus_UnreadableCanary(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	f := newStatusFixture(t)
	f.writeHealth(t, nil)
	canary := filepath.Join(f.remote, ".synclock")
	if err := os.Chmod(canary, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(canary, 0o644) })
	if rep := f.status(t); rep.RemoteAvailable || rep.State != StateRemoteUnavailable {
		t.Errorf("report = %+v", rep)
	}
}
