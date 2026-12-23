package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"syncd/internal/runtime"
)

// ErrDaemonNotRunning reports that no watch daemon is running for a pair.
var ErrDaemonNotRunning = errors.New("no running watch daemon is recorded for this pair")

// SyncNowOptions selects the pair whose daemon to ask.
type SyncNowOptions struct {
	LocalRoot, RemoteRoot string
	// StateDir and LockPath are the daemon's, if it was given them.
	StateDir, LockPath string
	// Wait waits for the requested cycle to end, until ctx is done.
	Wait bool
}

// SyncNowResult is what came of a request.
type SyncNowResult struct {
	Local     string `json:"local"`
	Remote    string `json:"remote"`
	RequestID string `json:"request_id"`
	// Cycle is the requested cycle once it ended; nil without Wait.
	Cycle *runtime.CycleInfo `json:"cycle,omitempty"`
}

// syncNowPollInterval is how often SyncNow re-reads the daemon's status; a
// variable for tests.
var syncNowPollInterval = 250 * time.Millisecond

// syncNowReactTime is how long an idle daemon, which looks for requests every
// second, may take to report that it started one; a variable for tests.
var syncNowReactTime = time.Minute

// SyncNow asks the watch daemon for a pair to run a whole-tree cycle now
// instead of at its next remote poll. The daemon runs it like any other:
// the canary check and the delete limit apply. Giving up the wait does not
// take the request back: others may be waiting for the same one, and an extra
// cycle is harmless.
func SyncNow(ctx context.Context, opts SyncNowOptions) (SyncNowResult, error) {
	res := SyncNowResult{Local: statusRoot(opts.LocalRoot), Remote: statusRoot(opts.RemoteRoot)}
	paths, err := runtime.LocatePaths(runtime.Config{
		LocalRoot: res.Local, RemoteRoot: res.Remote, StateDir: opts.StateDir, LockPath: opts.LockPath,
	})
	if err != nil {
		return res, err
	}
	health, err := runningDaemon(paths.HealthPath)
	if err != nil {
		return res, err
	}
	// Only a --lock-path can name another pair's daemon.
	if filepath.Clean(health.LocalRoot) != res.Local || filepath.Clean(health.RemoteRoot) != res.Remote {
		return res, fmt.Errorf("the daemon using that --lock-path watches another pair: %s and %s", health.LocalRoot, health.RemoteRoot)
	}
	if err := servesRequests(health); err != nil {
		return res, err
	}

	if res.RequestID, err = runtime.WriteSyncRequest(paths.RequestPath); err != nil {
		return res, err
	}
	if !opts.Wait {
		return res, nil
	}
	daemon, asked := health.Started, time.Now()
	ticker := time.NewTicker(syncNowPollInterval)
	defer ticker.Stop()
	for {
		// Look for the outcome before judging whether the daemon runs: it
		// may finish the cycle and then stop.
		health, err := runtime.ReadHealth(paths.HealthPath)
		if err == nil {
			if res.Cycle = health.Request(res.RequestID); res.Cycle != nil {
				return res, nil
			}
		}
		health, err = runningDaemon(paths.HealthPath)
		if err != nil {
			return res, fmt.Errorf("the watch daemon stopped before the requested sync finished: %w", err)
		}
		if !health.Started.Equal(daemon) {
			// Restarted: the request may have been taken by the daemon that
			// ended, so ask the new one (joining the request if it still
			// waits).
			daemon, asked = health.Started, time.Now()
			if err := servesRequests(health); err != nil {
				return res, err
			}
			if res.RequestID, err = runtime.WriteSyncRequest(paths.RequestPath); err != nil {
				return res, err
			}
		}
		if health.CycleRunning == nil && health.Heartbeat.Before(asked) && time.Since(asked) > syncNowReactTime {
			if runtime.SyncRequestWaiting(paths.RequestPath) {
				return res, fmt.Errorf("the watch daemon (pid %d) has not reacted to the request; it may be stuck", health.PID)
			}
			// It took the request, so it may well be syncing, but cannot say
			// so. It tries again when the cycle ends: worth waiting for, if
			// the caller set a limit.
			if _, limited := ctx.Deadline(); !limited {
				return res, fmt.Errorf("the watch daemon (pid %d) took the request, but does not report on it: it may be unable to write %s", health.PID, paths.HealthPath)
			}
		}
		select {
		case <-ctx.Done():
			return res, fmt.Errorf("stopped waiting; the watch daemon still carries out the requested sync: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// servesRequests returns an error if h's daemon cannot be asked to sync in
// the way this syncd asks.
func servesRequests(h runtime.Health) error {
	switch {
	case h.RequestProtocol < runtime.SyncRequestProtocol:
		return errors.New("the running watch daemon is older than this syncd and cannot be asked to sync; restart it")
	case h.RequestProtocol > runtime.SyncRequestProtocol:
		return errors.New("the running watch daemon is newer than this syncd; update syncd to ask it to sync")
	}
	return nil
}

// runningDaemon reads the health file at path and returns it only if the
// daemon that wrote it is still running.
func runningDaemon(path string) (runtime.Health, error) {
	h, err := runtime.ReadHealth(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, fmt.Errorf("%w (it may still be waiting for the share, or use another --state-dir)", ErrDaemonNotRunning)
	}
	if err != nil {
		return h, err
	}
	if h.Stopped != nil || !runtime.DaemonAlive(h) {
		return h, fmt.Errorf("%w (it may still be waiting for the share)", ErrDaemonNotRunning)
	}
	return h, nil
}
