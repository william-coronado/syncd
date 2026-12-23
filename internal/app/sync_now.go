package app

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// SyncNow asks the watch daemon for a pair to run a whole-tree cycle now
// instead of at its next remote poll. The daemon runs it like any other:
// the canary check and the delete limit apply. A request this call made is
// withdrawn if it stops waiting before the daemon took it.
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
	if !health.AcceptsRequests {
		return res, errors.New("the running watch daemon is older than this syncd and cannot be asked to sync; restart it")
	}

	id, created, err := runtime.WriteSyncRequest(paths.RequestPath)
	if err != nil {
		return res, err
	}
	res.RequestID = id
	if !opts.Wait {
		return res, nil
	}
	withdraw := func() {
		if created {
			runtime.WithdrawSyncRequest(paths.RequestPath, id)
		}
	}
	ticker := time.NewTicker(syncNowPollInterval)
	defer ticker.Stop()
	for {
		// Read before judging whether it runs: a daemon may finish the
		// cycle and then stop.
		health, err := runtime.ReadHealth(paths.HealthPath)
		if err == nil && health.LastRequest != nil && health.LastRequest.ID == id {
			cycle := health.LastRequest.Cycle
			res.Cycle = &cycle
			return res, nil
		}
		if _, err := runningDaemon(paths.HealthPath); err != nil {
			withdraw()
			return res, fmt.Errorf("the watch daemon stopped before the requested sync finished: %w", err)
		}
		select {
		case <-ctx.Done():
			withdraw()
			return res, fmt.Errorf("stopped waiting for the requested sync: %w", ctx.Err())
		case <-ticker.C:
		}
	}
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
