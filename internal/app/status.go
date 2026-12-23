package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"syncd/internal/db"
	"syncd/internal/runtime"
)

// StatusOptions selects the root pair (and, like watch, any state-location
// overrides its daemon was given).
type StatusOptions struct {
	LocalRoot, RemoteRoot               string
	StateDir, DBPath, LogPath, LockPath string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// PairState is a pair's overall health, worst first in Status's checks.
type PairState string

const (
	StateHealthy           PairState = "healthy"
	StateNeverSynced       PairState = "never_synced"
	StateNotRunning        PairState = "not_running"
	StateRemoteUnavailable PairState = "remote_unavailable"
	StateRefusedDeletes    PairState = "refused_deletes"
	StateFailing           PairState = "failing"
	StateStale             PairState = "stale"
	StateUnknown           PairState = "unknown"
)

// StatusReport is what `syncd status` shows (WIL-15). A pointer field that
// is nil is unknown, not zero.
type StatusReport struct {
	Local  string    `json:"local"`
	Remote string    `json:"remote"`
	State  PairState `json:"state"`
	// Summary explains State in one sentence.
	Summary string `json:"summary"`

	Daemon DaemonStatus `json:"daemon"`
	// RemoteAvailable is whether the remote root and its .synclock canary
	// can be read right now; RemoteError says why not.
	RemoteAvailable bool   `json:"remote_available"`
	RemoteError     string `json:"remote_error,omitempty"`

	// LastFullSuccess is when a whole-tree cycle last finished cleanly.
	LastFullSuccess *time.Time         `json:"last_full_success,omitempty"`
	LastCycle       *runtime.CycleInfo `json:"last_cycle,omitempty"`
	CycleRunning    *runtime.CycleInfo `json:"cycle_running,omitempty"`
	// ManifestExists: the pair has a manifest (a baseline, even if it
	// tracks no files yet).
	ManifestExists bool                   `json:"manifest_exists"`
	TrackedFiles   *int                   `json:"tracked_files,omitempty"`
	TrackedError   string                 `json:"tracked_error,omitempty"`
	RefusedDeletes *runtime.DeleteRefusal `json:"refused_deletes,omitempty"`
	// RefusalError: a refusal record exists but could not be read.
	RefusalError string `json:"refusal_error,omitempty"`
	// FailedOperations is the last cycle's failed file and directory
	// operations (transfers, deletes, directory changes).
	FailedOperations    int `json:"failed_operations"`
	ConsecutiveFailures int `json:"consecutive_failures"`
	// ConflictsResolved is how many conflicts the running daemon has
	// resolved by keeping both versions. UnresolvedConflicts is always 0
	// when known: the watch engine resolves every conflict that way, as a
	// "_conflict_" copy on both sides (nil when no status is recorded).
	ConflictsResolved   int  `json:"conflicts_resolved"`
	UnresolvedConflicts *int `json:"unresolved_conflicts,omitempty"`
	// DaemonDBPath is the manifest the daemon recorded using, when it is
	// not the one status read (pass it as --db-path to read that one).
	DaemonDBPath string `json:"daemon_db_path,omitempty"`

	HealthPath string `json:"health_path"`
	DBPath     string `json:"db_path"`
	LogPath    string `json:"log_path"`
}

// DaemonStatus is what is known of the pair's watch daemon.
type DaemonStatus struct {
	// Recorded: a daemon for this pair has written a health file (a daemon
	// older than this feature never has).
	Recorded bool `json:"recorded"`
	// Running: its process exists and it has not recorded a clean stop.
	// nil when nothing is recorded.
	Running   *bool      `json:"running,omitempty"`
	PID       int        `json:"pid,omitempty"`
	Started   *time.Time `json:"started,omitempty"`
	Heartbeat *time.Time `json:"heartbeat,omitempty"`
	Stopped   *time.Time `json:"stopped,omitempty"`
	// Stale: running, not in a cycle, and silent for longer than its
	// --remote-poll allows (StaleAfter).
	Stale bool `json:"stale"`
}

// staleAfter is how long an idle daemon may go without a heartbeat: it
// runs a whole-tree cycle every remote poll, so three missed polls (and a
// minute of slack) means it is stuck or its clock is not running.
func staleAfter(poll time.Duration) time.Duration {
	if poll <= 0 {
		poll = 30 * time.Second
	}
	return 3*poll + time.Minute
}

// Status reports a root pair's sync health, read-only: it takes no lock
// (it works while watch holds one), creates nothing, and changes neither
// tree nor any sync history. The roots are resolved as watch resolves them
// when they exist; an unmounted remote is used as given, so its status can
// still be read.
func Status(ctx context.Context, opts StatusOptions) (StatusReport, error) {
	if opts.LocalRoot == "" || opts.RemoteRoot == "" {
		return StatusReport{}, errors.New("--local and --remote are required")
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	local, remote := statusRoot(opts.LocalRoot), statusRoot(opts.RemoteRoot)
	paths, err := runtime.LocatePaths(runtime.Config{
		LocalRoot: local, RemoteRoot: remote,
		StateDir: opts.StateDir, DBPath: opts.DBPath, LogPath: opts.LogPath, LockPath: opts.LockPath,
	})
	if err != nil {
		return StatusReport{}, err
	}
	rep := StatusReport{Local: local, Remote: remote, HealthPath: paths.HealthPath, DBPath: paths.DBPath, LogPath: paths.LogPath}

	health, herr := runtime.ReadHealth(paths.HealthPath)
	switch {
	case herr == nil:
		rep.Daemon.Recorded = true
		rep.Daemon.PID = health.PID
		rep.Daemon.Started, rep.Daemon.Heartbeat, rep.Daemon.Stopped = timePtr(health.Started), timePtr(health.Heartbeat), health.Stopped
		running := health.Stopped == nil && runtime.DaemonAlive(health)
		rep.Daemon.Running = &running
		poll := time.Duration(health.RemotePollSeconds * float64(time.Second))
		rep.Daemon.Stale = running && health.CycleRunning == nil && now().Sub(health.Heartbeat) > staleAfter(poll)
		rep.LastFullSuccess, rep.LastCycle, rep.CycleRunning = health.LastFullSuccess, health.LastCycle, health.CycleRunning
		if health.LastCycle != nil {
			rep.FailedOperations = health.LastCycle.FailedOperations
		}
		rep.ConsecutiveFailures, rep.ConflictsResolved = health.ConsecutiveFailures, health.ConflictsResolved
		zero := 0
		rep.UnresolvedConflicts = &zero
		// The paths status reads come from its own flags, never from the
		// health file: it only notes a mismatch.
		if health.DBPath != "" && filepath.Clean(health.DBPath) != filepath.Clean(rep.DBPath) {
			rep.DaemonDBPath = health.DBPath
		}
	case !errors.Is(herr, os.ErrNotExist):
		return StatusReport{}, herr
	}

	if n, err := db.CountManifestReadOnly(ctx, rep.DBPath); err == nil {
		rep.TrackedFiles, rep.ManifestExists = &n, true
	} else if !errors.Is(err, os.ErrNotExist) {
		rep.TrackedError, rep.ManifestExists = err.Error(), true
	}

	// A refusal stands until a whole-tree cycle succeeds after it: a
	// scoped cycle does not replan the refused deletions.
	r, err := runtime.ReadDeleteRefusal(paths.RefusalPath)
	switch {
	case err == nil:
		if rep.LastFullSuccess == nil || !rep.LastFullSuccess.After(r.Time) {
			rep.RefusedDeletes = &r
		}
	case !errors.Is(err, runtime.ErrNoDeleteRefusal):
		rep.RefusalError = err.Error()
	}

	if err := checkCanaryReadable(remote); err != nil {
		rep.RemoteError = err.Error()
	} else {
		rep.RemoteAvailable = true
	}

	rep.State, rep.Summary = judgeStatus(rep, now())
	return rep, nil
}

// HealthPath is where the daemon for opts records its health, which also
// identifies the pair: two spellings of one pair share it.
func HealthPath(opts StatusOptions) (string, error) {
	paths, err := runtime.LocatePaths(runtime.Config{
		LocalRoot: statusRoot(opts.LocalRoot), RemoteRoot: statusRoot(opts.RemoteRoot),
		StateDir: opts.StateDir, DBPath: opts.DBPath, LogPath: opts.LogPath, LockPath: opts.LockPath,
	})
	return paths.HealthPath, err
}

// judgeStatus picks the pair's state: the first that applies, in order of
// what most needs attention.
func judgeStatus(r StatusReport, now time.Time) (PairState, string) {
	switch {
	case !r.Daemon.Recorded && !r.ManifestExists:
		return StateNeverSynced, "no watch daemon has synced this pair yet (no manifest, no recorded status)"
	case !r.Daemon.Recorded:
		return StateUnknown, "the pair has a manifest but no recorded daemon status (no daemon has run since status recording was added, or it runs with other --state-dir/--lock-path)"
	case r.Daemon.Running != nil && !*r.Daemon.Running:
		if r.Daemon.Stopped != nil {
			return StateNotRunning, "the watch daemon stopped at " + r.Daemon.Stopped.Local().Format(time.RFC3339)
		}
		return StateNotRunning, fmt.Sprintf("the watch daemon (pid %d) is not running and did not stop cleanly", r.Daemon.PID)
	case !r.RemoteAvailable:
		return StateRemoteUnavailable, "the remote is not available now: " + r.RemoteError
	case r.LastCycle != nil && r.LastCycle.Result == runtime.CycleRemoteUnavailable:
		return StateRemoteUnavailable, "the remote was not available at the last cycle: " + r.LastCycle.Error
	case r.RefusalError != "":
		return StateUnknown, "the refused-deletes record could not be read: " + r.RefusalError
	case r.RefusedDeletes != nil:
		return StateRefusedDeletes, fmt.Sprintf("cycles are refused: they would delete %d local and %d remote file(s), over --max-delete; run 'syncd approve-deletes' to review", r.RefusedDeletes.Local, r.RefusedDeletes.Remote)
	case r.LastCycle != nil && r.LastCycle.Result == runtime.CycleIncomplete:
		return StateFailing, fmt.Sprintf("the last cycle could not read %d path(s), so it could not confirm them in sync; see the log", r.LastCycle.Unreadable)
	case r.LastCycle != nil && r.LastCycle.Result != runtime.CycleOK:
		msg := "the last cycle failed"
		if r.LastCycle.Error != "" {
			msg += ": " + r.LastCycle.Error
		}
		if r.LastCycle.FailedOperations > 0 {
			msg += fmt.Sprintf(" (%d failed operation(s); see the log)", r.LastCycle.FailedOperations)
		}
		return StateFailing, msg
	case r.Daemon.Stale:
		return StateStale, "the daemon is running but has not recorded a cycle since " + r.Daemon.Heartbeat.Local().Format(time.RFC3339)
	case r.LastFullSuccess == nil:
		if r.CycleRunning != nil {
			return StateUnknown, "the daemon is running, but no whole-tree cycle has succeeded yet (one is in progress)"
		}
		return StateUnknown, "the daemon is running but has not completed a whole-tree cycle yet"
	}
	return StateHealthy, "in sync as of " + r.LastFullSuccess.Local().Format(time.RFC3339) + fmt.Sprintf(" (%s ago)", now.Sub(*r.LastFullSuccess).Round(time.Second))
}

// statusRoot resolves root as watch does (symlinks evaluated) when it
// exists, else uses it made absolute: an unmounted share's status must
// still be readable.
func statusRoot(root string) string {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	}
	if abs, err := filepath.Abs(root); err == nil {
		return abs
	}
	return filepath.Clean(root)
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// checkCanaryReadable is runtime.CheckRemoteCanary, also reading the
// canary: a share that lists it but cannot be read is not available.
func checkCanaryReadable(remote string) error {
	if err := runtime.CheckRemoteCanary(remote); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(remote, ".synclock"))
	if err != nil {
		return fmt.Errorf("remote canary not readable: %w", err)
	}
	defer f.Close()
	if _, err := f.Read(make([]byte, 1)); err != nil && err != io.EOF {
		return fmt.Errorf("remote canary not readable: %w", err)
	}
	return nil
}
