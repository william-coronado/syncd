package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"syncd/internal/app"
	"syncd/internal/fs"
	"syncd/internal/reconcile"
	"syncd/internal/runtime"
)

// LoopConfig configures the always-on watch loop's three sync triggers.
type LoopConfig struct {
	RemotePoll time.Duration // full remote HashIfChanged cycle cadence (default 30s)
	DeepScan   time.Duration // full-tree HashIfChanged safety net (default 1h)
	Debounce   time.Duration // watcher batch window (default 500ms)
	// HealthPath, if set, is where Run records its health for `syncd
	// status` (runtime.Health); Health is the part the caller knows (roots,
	// db and log paths).
	HealthPath string
	Health     runtime.Health
	// RequestPath, if set, is where `syncd sync-now` leaves a request for a
	// whole-tree cycle (runtime.WriteSyncRequest).
	RequestPath string
}

// Defaults substituted for a non-positive RemotePoll/DeepScan (see Run):
// these match the --remote-poll/--deep-scan flag defaults documented in
// internal/cli/watch_cmd.go.
const (
	defaultRemotePoll = 30 * time.Second
	defaultDeepScan   = time.Hour
)

// FirstFullCycleMessage is logged once per Run, after its first
// whole-tree cycle that returned no error and had no failed operation. ~/deploy-syncd.sh waits for this exact text after
// restarting a daemon; keep it stable.
const FirstFullCycleMessage = "watch: first full cycle complete"

// newTicker is time.NewTicker, indirected through a package-level variable
// purely so tests can observe which durations Run actually passes to it -
// e.g. confirming a non-positive RemotePoll/DeepScan really gets clamped to
// the documented 30s/1h defaults - without a full fake clock. Same pattern
// as watcher.go's fsAdd.
var newTicker = time.NewTicker

// newWatcher is NewWatcher, indirected so tests can reach the Watcher Run
// creates (e.g. to inject an fsnotify error). Same pattern as newTicker.
var newWatcher = NewWatcher

// Run blocks until ctx is cancelled. It starts an fsnotify Watcher on
// p.LocalRoot and drives three triggers, each running one reconcile cycle:
//
//   - a batch from the Watcher -> a SCOPED ReconcilePaths over just the
//     changed paths (Task 11) - fast, but never walks the tree, so it can't
//     see new empty directories or the children of a recursively-deleted
//     local directory (fsnotify only surfaces the top-level path for those).
//     Until the pair has a baseline (empty manifest, no whole-tree cycle
//     yet), a batch runs a whole-tree cycle instead, so --first-sync is
//     judged over the entire tree (WIL-13).
//   - cfg.RemotePoll ticks -> a full RunRobustOnce (whole tree, HashIfChanged)
//   - this is what catches writes made directly on the remote by another
//     machine, since a network mount can't be watched by fsnotify.
//   - cfg.DeepScan ticks -> the same full RunRobustOnce, run as a periodic
//     safety net; it is the ONLY trigger that reconciles new empty
//     directories and recursively-deleted local directories (see above), so
//     it must not be disabled in production.
//   - a request from `syncd sync-now` (cfg.RequestPath) -> the same full
//     cycle as a remote poll.
//
// All triggers are serialized through a single mutex so cycles never
// overlap - concurrent scans/writes against the same manifest and files
// would corrupt state. Each cycle re-checks the remote canary
// (runtime.CheckRemoteCanary) before touching anything; if the canary check
// fails (e.g. the network mount vanished), the cycle is logged and skipped
// - Run itself never exits because of it, and the next tick/batch retries.
//
// Run returns nil on clean ctx cancellation (after closing the Watcher) or
// a non-nil error if the Watcher itself failed to start.
func Run(ctx context.Context, p app.RobustParams, matcher *fs.IgnoreMatcher, cfg LoopConfig) error {
	w, err := newWatcher(p.LocalRoot, matcher, cfg.Debounce)
	if err != nil {
		return err
	}
	// w is replaced when .syncdignore changes (see reloadIgnore), so close
	// whichever watcher is current at exit.
	defer func() { w.Close() }()

	// NewWatcher degrades to partial coverage rather than failing outright
	// when some directories couldn't be added (e.g. Linux's
	// max_user_watches exhausted partway through the walk) - log that once
	// here so it's observable, even though the Watcher itself has no
	// logger (see CLAUDE.md's known follow-up). The periodic deep scan
	// backstops whatever coverage was lost.
	if addErrs := w.AddErrors(); len(addErrs) > 0 {
		p.Logger.Error("watch: some directories could not be watched; coverage is degraded (deep scan will backstop)", map[string]any{
			"count":       len(addErrs),
			"first_error": addErrs[0].Error(),
		})
	}

	// time.NewTicker panics on a non-positive duration. The CLI validates
	// --remote-poll/--deep-scan before they ever get here, but Run defends
	// on its own too - a library must not be able to be made to panic by a
	// caller passing 0 or a negative duration - falling back to the
	// documented flag defaults.
	remotePoll := cfg.RemotePoll
	if remotePoll <= 0 {
		remotePoll = defaultRemotePoll
	}
	deepScan := cfg.DeepScan
	if deepScan <= 0 {
		deepScan = defaultDeepScan
	}

	pollTicker := newTicker(remotePoll)
	defer pollTicker.Stop()
	deepTicker := newTicker(deepScan)
	defer deepTicker.Stop()

	// batches is a local copy of w.Batches() that gets nil'd out once the
	// channel closes, so the select case blocks forever afterward instead of
	// spinning on a closed channel.
	batches := w.Batches()
	watchErrs := w.Errors()

	var mu sync.Mutex

	healthBase := cfg.Health
	healthBase.RemotePollSeconds = remotePoll.Seconds()
	if cfg.RequestPath != "" {
		healthBase.RequestProtocol = runtime.SyncRequestProtocol
	}
	health := newHealthRecorder(cfg.HealthPath, healthBase, p.Logger)
	defer health.stop()

	// guardedCycle serializes cycles through mu, re-checks the remote canary
	// first, and logs+skips fn on either a vanished canary or a cycle error
	// - it never returns an error to the caller, since a single bad cycle
	// must not stop the always-on loop. It reports whether fn ran and
	// succeeded. kind ("full" or "scoped") and fn's outcome are recorded
	// for `syncd status`.
	guardedCycle := func(kind string, fn func() (cycleOutcome, error)) bool {
		mu.Lock()
		defer mu.Unlock()
		health.begin(kind)
		if err := runtime.CheckRemoteCanary(p.RemoteRoot); err != nil {
			p.Logger.Error("watch: remote canary check failed, skipping cycle", map[string]any{"error": err.Error()})
			health.end(runtime.CycleRemoteUnavailable, err, cycleOutcome{})
			return false
		}
		out, err := fn()
		switch {
		case ctx.Err() != nil:
			// Cut short by shutdown: not an outcome to report.
			health.abandon()
		case errors.Is(err, reconcile.ErrDeleteLimit):
			health.end(runtime.CycleRefusedDeletes, err, out)
		case err != nil || out.failures > 0:
			health.end(runtime.CycleFailed, err, out)
		case out.unreadable > 0:
			health.end(runtime.CycleIncomplete, nil, out)
		default:
			health.end(runtime.CycleOK, nil, out)
		}
		if err != nil {
			if errors.Is(err, reconcile.ErrDeleteLimit) {
				// Not a failure to retry blindly: every cycle will be
				// refused the same way until someone looks, so say how.
				p.Logger.Error("watch: cycle skipped, it would delete more than --max-delete allows; check both trees, then run 'syncd approve-deletes' with this --local/--remote to see the refused deletions and let exactly those through once", map[string]any{
					"error": err.Error(), "local": p.LocalRoot, "remote": p.RemoteRoot,
				})
				return false
			}
			p.Logger.Error("watch: reconcile cycle failed", map[string]any{"error": err.Error()})
			return false
		}
		return true
	}

	// fullCycle is guardedCycle for a whole-tree cycle (poll, deep scan,
	// rescan). The first one to succeed - no error AND no failed operation
	// (WIL-14) - logs FirstFullCycleMessage once, so whoever (re)started
	// the daemon can tell it is working end to end: a scoped fsnotify batch
	// touches too little to show that, and a cycle whose uploads or
	// directory creations failed has not shown it either.
	firstFullDone := false
	// initialized: this pair has a baseline, from an earlier run or from a
	// whole-tree cycle of this one (WIL-13). Until then a local batch runs
	// a whole-tree cycle instead of a scoped one: a scoped cycle would
	// record a partial baseline, and every later cycle would then see a
	// non-empty manifest and skip --first-sync for the rest of the tree.
	initialized := manifestInitialized(ctx, p)
	fullCycle := func(policy fs.HashPolicy) {
		failures := 0
		ok := guardedCycle("full", func() (cycleOutcome, error) {
			cycleParams, out := observedCycle(p, policy)
			_, n, err := app.RunRobustOnce(ctx, cycleParams)
			failures, out.failures = n, n
			return *out, err
		})
		if !ok {
			return
		}
		initialized = true
		if firstFullDone {
			return
		}
		if failures > 0 {
			p.Logger.Error("watch: whole-tree cycle had failed operations; startup is confirmed only after one without failures", map[string]any{"failures": failures})
			return
		}
		firstFullDone = true
		p.Logger.Printf("%s", FirstFullCycleMessage)
	}

	// Scans reload .syncdignore every cycle, but the watcher's matcher
	// (which decides what is watched at all) was fixed at startup: a
	// directory un-ignored mid-run was never watched, so its changes only
	// arrived via polls (docs/follow-ups.md #28). reloadIgnore rebuilds the
	// watcher with the new rules when the file's content changes - checked
	// when the file itself shows up in a batch, and on every remote poll in
	// case that event was missed (or the file ignores itself). With rescan,
	// it then reconciles the whole tree, since newly un-ignored paths may
	// already hold unsynced files and the old watcher's pending events are
	// gone.
	ignorePath := filepath.Join(p.LocalRoot, fs.IgnoreFileName)
	lastIgnore := ignoreFileSignature(ignorePath)
	reloadIgnore := func(rescan bool) {
		sig := ignoreFileSignature(ignorePath)
		if sig == lastIgnore {
			return
		}
		newMatcher, err := p.LoadIgnoreMatcher()
		if err != nil {
			// Keep the old rules; scans will fail on the same error until
			// the file is fixed, which is the louder signal.
			p.Logger.Error("watch: .syncdignore changed but could not be loaded; keeping previous rules", map[string]any{"error": err.Error()})
			lastIgnore = sig
			return
		}
		nw, err := newWatcher(p.LocalRoot, newMatcher, cfg.Debounce)
		if err != nil {
			p.Logger.Error("watch: could not rebuild watcher for new .syncdignore; keeping the old one", map[string]any{"error": err.Error()})
			return // lastIgnore unchanged: retried at the next check
		}
		_ = w.Close()
		w = nw
		batches, watchErrs = w.Batches(), w.Errors()
		lastIgnore = sig
		p.Logger.Printf("watch: .syncdignore changed; watcher rebuilt with the new rules")
		if rescan {
			fullCycle(fs.HashIfChanged)
		}
	}

	requests := watchRequests(ctx, cfg.RequestPath)

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-requests:
			// Taken here, not by the goroutine that saw it, so a request
			// made during a cycle still counts as waiting until its own
			// cycle starts.
			if id := runtime.TakeSyncRequest(cfg.RequestPath); id != "" {
				p.Logger.Printf("watch: sync requested; running a full cycle")
				reloadIgnore(false)
				health.serve(id)
				fullCycle(fs.HashIfChanged)
			}

		case batch, ok := <-batches:
			if !ok {
				// Watcher shut itself down (fsnotify Events/Errors closed).
				// Keep serving ticks; nothing more will ever arrive on this
				// channel, so nil it out (a nil channel blocks forever in
				// select) rather than spin on the closed channel.
				batches = nil
				continue
			}
			if !initialized {
				// The whole tree covers this batch's paths too.
				fullCycle(fs.HashIfChanged)
			} else {
				guardedCycle("scoped", func() (cycleOutcome, error) {
					sp, out := observedCycle(p, fs.HashIfChanged)
					_, n, err := app.RunRobustScoped(ctx, sp, batch)
					out.failures = n
					return *out, err
				})
			}
			if _, ok := batch[fs.IgnoreFileName]; ok {
				reloadIgnore(true)
			}

		case werr, ok := <-watchErrs:
			if !ok {
				watchErrs = nil
				continue
			}
			if !errors.Is(werr, fsnotify.ErrEventOverflow) {
				p.Logger.Error("watch: filesystem watcher error", map[string]any{"error": werr.Error()})
				continue
			}
			// The kernel dropped events: some local changes may never
			// arrive as a batch. Reconcile the whole tree now rather than
			// leaving them until the next remote poll / deep scan.
			p.Logger.Error("watch: filesystem event queue overflowed; running a full rescan", map[string]any{"error": werr.Error()})
			fullCycle(fs.HashIfChanged)
			drainQueuedErrors(watchErrs, p.Logger)

		case <-pollTicker.C:
			reloadIgnore(false) // this poll is itself the full rescan
			fullCycle(fs.HashIfChanged)

		case <-deepTicker.C:
			fullCycle(fs.HashAlways)
		}
	}
}

// requestInterval is how often the loop looks for a sync request; a
// variable for tests.
var requestInterval = time.Second

// watchRequests signals while a sync request is waiting at path, until ctx
// is done. Looking for one local file costs next to nothing, and needs no
// watch on a state directory that syncd itself writes to all the time.
func watchRequests(ctx context.Context, path string) <-chan struct{} {
	if path == "" {
		return nil // a nil channel blocks forever in select
	}
	found := make(chan struct{})
	go func() {
		ticker := time.NewTicker(requestInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if !runtime.SyncRequestWaiting(path) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case found <- struct{}{}:
			}
		}
	}()
	return found
}

// manifestInitialized reports whether the pair already has a baseline (a
// non-empty manifest). If that cannot be read, it reports false: a
// whole-tree cycle in place of a scoped one costs time, never correctness.
func manifestInitialized(ctx context.Context, p app.RobustParams) bool {
	n, err := p.Repo.Count(ctx)
	if err != nil {
		p.Logger.Error("watch: could not read the manifest size; local changes will run whole-tree cycles until one succeeds", map[string]any{"error": err.Error()})
		return false
	}
	return n > 0
}

// drainQueuedErrors empties errs without blocking - called right after an
// overflow-triggered full rescan, which has just covered whatever further
// queued overflows (typically more of the same burst) could have meant, so
// those are dropped instead of each triggering another full rescan. Any
// other error is still logged.
func drainQueuedErrors(errs <-chan error, logger *runtime.Logger) {
	for {
		select {
		case err, ok := <-errs:
			if !ok {
				return
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				logger.Error("watch: filesystem watcher error", map[string]any{"error": err.Error()})
			}
		default:
			return
		}
	}
}

// ignoreFileSignature identifies the current content of the ignore file
// (its bytes, or a marker for "absent/unreadable") so reloadIgnore can tell
// a real change from an event that left it the same.
func ignoreFileSignature(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "\x00absent"
	}
	return string(b)
}

// cycleOutcome is what guardedCycle records about a cycle that ran.
type cycleOutcome struct {
	// failures: failed operations; conflicts: conflicts resolved (both
	// versions kept) by actions that completed; unreadable: paths the scan
	// could not read, so the cycle could not vouch for them.
	failures, conflicts, unreadable int
}

// observedCycle is p with policy and the callbacks that fill the
// returned outcome. They run on the cycle's own goroutine.
func observedCycle(p app.RobustParams, policy fs.HashPolicy) (app.RobustParams, *cycleOutcome) {
	out := &cycleOutcome{}
	p.Policy = policy
	p.OnActionDone = func(a reconcile.Action) {
		if a.Type == reconcile.ActionConflict {
			out.conflicts++
		}
	}
	p.OnScanIssues = func(_ string, issues []fs.ScanIssue) {
		for _, is := range issues {
			if app.UnreadableScanIssue(is.Reason) {
				out.unreadable++
			}
		}
	}
	return p, out
}
