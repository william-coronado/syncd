package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"syncd/internal/db"
	"syncd/internal/execute"
	"syncd/internal/fs"
	"syncd/internal/reconcile"
	"syncd/internal/runtime"
)

// ErrAborted is returned by SyncOnce when the caller's Confirm callback
// declines the run. It is not a failure - the caller (the `syncd sync` CLI
// command) treats it as a clean, user-initiated cancellation rather than an
// error to report as such.
var ErrAborted = errors.New("sync: aborted by user")

// SyncOptions configures a single ad-hoc/fast (or --hash/robust) sync job
// run by SyncOnce.
type SyncOptions struct {
	Name, Left, Right string
	// StateKey identifies this job's persisted state (job_state rows for
	// fast two-way, via stateKey below) independently of its display Name -
	// cli.runSyncJob derives it from Name plus a hash of the canonicalized
	// root pair, so two jobs sharing a Name (or one job repointed at a new
	// pair) never reuse each other's state. Falls back to Name when unset,
	// so callers that don't need the distinction (tests, direct API use)
	// can leave it empty.
	StateKey string
	Mode     reconcile.FastMode
	UseHash  bool
	Assume   bool // --yes: skip interactive confirm
	DryRun   bool // --dry-run: print the summary and exit without mutating anything or persisting job state. Still acquires the per-job lock (cli.runSyncJob) and opens/creates the state db (SyncOnce below) - deliberate, since this is a read of shared job state, not a mutation; see docs/follow-ups.md #3.
	Workers  int
	// DBPath is the state database. For --hash it must be this job's own:
	// file_manifest and dir_manifest are not keyed by job, so the whole
	// database is this job's baseline - another job's rows would make a
	// first sync refuse its missing destination, and worse, be planned
	// against. cli.runSyncJob gives each root pair its own hash-<id>.db.
	DBPath   string
	Confirm  func(summary string) bool // nil => auto-yes; cli passes a pterm confirm
	Progress execute.ProgressSink      // nil => no progress bar
	// HighlightPath, if set, styles the left/right root paths in the
	// confirm/dry-run summary (the CLI passes a terminal color when stdout
	// is a TTY). nil => plain text.
	HighlightPath func(string) string
	// MaxDelete caps how many files an unattended (Assume) run may delete
	// from either side; over it, the run fails with reconcile.ErrDeleteLimit
	// before changing anything. An interactive run is not limited - its
	// confirm prompt, which lists the deletes first, is the gate. The zero
	// value imposes no limit.
	MaxDelete reconcile.DeleteLimit
	// Trash receives deleted files that live on a local disk; nil removes
	// them outright.
	Trash *fs.Trash
	// StateDir is syncd's state directory (jobs.db, the --hash databases,
	// locks, trash). If a root contains it, or DBPath, they are excluded
	// from the sync on both sides (see ReservedStatePaths). "" checks
	// DBPath only.
	StateDir string
	// reserved is what SyncOnce derived from StateDir and DBPath.
	reserved []fs.ReservedPath
	// Report, if set, is filled with a machine-readable account of the
	// job (see JobReport): `sync --json`.
	Report *JobReport
	// Out receives the human-readable summaries SyncOnce prints (dry-run
	// previews, "no changes", unresolved conflicts). nil means os.Stdout;
	// `sync --json` points it at stderr to keep stdout for the JSON.
	Out io.Writer
	// Quiet stops the --hash engine's progress lines ("scan local: ...")
	// from going to stdout. Warnings and errors still reach stderr.
	Quiet bool
}

func (opts SyncOptions) out() io.Writer {
	if opts.Out != nil {
		return opts.Out
	}
	return os.Stdout
}

// SyncOnce runs a single fast job (mirror/update/two-way). If opts.UseHash
// is true it instead runs the robust three-way (hash-based) engine for this
// one job, reusing the same scan/plan/execute/manifest-update shape as
// app.Run's always-on loop.
func SyncOnce(ctx context.Context, opts SyncOptions) (err error) {
	opts.Report.start(opts)
	defer func() { opts.Report.finish(err) }()
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if err := checkHashMode(opts); err != nil {
		return err
	}

	// Opened before prepareRoots (rather than after, as before) so
	// validateRoots can check for prior two-way job_state - see its own doc
	// comment and hasPriorSyncState for why that ordering matters.
	sqlDB, err := db.Open(opts.DBPath)
	if err != nil {
		return fmt.Errorf("open state db: %w", err)
	}
	defer sqlDB.Close()

	hasPriorState, err := hasPriorSyncState(ctx, sqlDB, opts)
	if err != nil {
		return fmt.Errorf("check prior job state: %w", err)
	}

	if err := prepareRoots(opts, hasPriorState); err != nil {
		return err
	}

	opts.reserved, err = ReservedStatePaths([]string{opts.Left, opts.Right}, []string{opts.StateDir}, SQLiteFiles(opts.DBPath))
	if err != nil {
		return err
	}

	if opts.UseHash {
		return runRobustOnce(ctx, sqlDB, opts)
	}
	return runFastOnce(ctx, sqlDB, opts)
}

// hasPriorSyncState reports whether this job already has a baseline from a
// previous successful run: job_state rows for fast two-way, or file/dir
// manifest rows for --hash. validateRoots uses it to decide whether an
// auto-created empty root is safe - with a baseline, an empty side reads as
// "everything tracked was deleted here" and plans deletes on the other side.
// mirror/update have no baseline to consult (their source must exist
// regardless, and an empty destination only produces copies).
func hasPriorSyncState(ctx context.Context, sqlDB *sql.DB, opts SyncOptions) (bool, error) {
	if opts.UseHash {
		n, err := db.NewManifestRepo(sqlDB).Count(ctx)
		if err != nil || n > 0 {
			return n > 0, err
		}
		dirs, err := db.NewDirRepo(sqlDB).LoadAll(ctx)
		if err != nil {
			return false, err
		}
		return len(dirs) > 0, nil
	}
	if opts.Mode != reconcile.FastTwoWay {
		return false, nil
	}
	prev, err := db.NewJobStateRepo(sqlDB).Load(ctx, stateKey(opts))
	if err != nil {
		return false, err
	}
	return len(prev) > 0, nil
}

// stateKey returns opts.StateKey if the caller set one, else opts.Name -
// SyncOnce itself doesn't require a canonical StateKey (existing tests and
// any direct caller can keep using bare Name), but cli.runSyncJob always
// sets it, deriving it from the job's canonicalized root pair so two jobs
// sharing a Name never collide on persisted job_state (review finding P1
// #1, Codex).
func stateKey(opts SyncOptions) string {
	if opts.StateKey != "" {
		return opts.StateKey
	}
	return opts.Name
}

// prepareRoots ensures both sync roots exist before scanning (ad-hoc jobs
// are commonly pointed at a destination that doesn't exist yet - that's the
// point of `mirror` - unlike the always-on daemon, which requires --init
// first and so can assume both roots are already there) - except for
// --dry-run, which must not create anything on disk at all (see
// validateRoots/createRoots below for why the two are split).
func prepareRoots(opts SyncOptions, hasPriorState bool) error {
	if err := validateRoots(opts, hasPriorState); err != nil {
		return err
	}
	if opts.DryRun {
		return nil
	}
	return createRoots(opts, hasPriorState)
}

// validateRoots is prepareRoots' data-loss guard, and runs unconditionally
// - even for --dry-run, which must report the exact same error as a real
// run against a genuinely missing source, not silently treat it as empty.
//
// It is deliberately mode-aware: mirror/update (fast) and the --hash/robust
// path are directional, with opts.Left as the source of truth, so
// fabricating an empty source there would be a footgun - FastCompare's
// mirror branch (or BuildPlan) would see "everything on the destination is
// gone from the source" and emit deletes for the destination's entire
// contents, silently wiping it under --yes. For those modes the source
// (opts.Left) must already exist.
//
// two-way (fast) is symmetric and safe to auto-create ONLY when
// hasPriorState is false - "a missing side with no prior persisted state
// produces copies, not deletes" is true precisely because there is nothing
// in job_state for FastCompare to read as "this path used to exist here".
// Once job_state DOES have rows for this job (a prior successful sync), that
// reasoning breaks: a left root that has vanished entirely (wrong mount
// point, accidental deletion, replaced disk - not just one file removed
// from within it) would otherwise be silently recreated empty, and
// FastCompare's lDeleted branch would read every previously-tracked path as
// "deleted locally", emitting a DeleteR for each and wiping right under
// --yes (review finding, GLM-5.2). So once hasPriorState is true, two-way
// gets the exact same must-already-exist guard as mirror/update, for BOTH
// sides.
//
// --hash gets the same treatment (WIL-5). Its source (left) must always
// exist, but its destination is auto-created only while the job has no
// baseline. Once file_manifest/dir_manifest have rows, a vanished right root
// (an unmounted share, a renamed destination) recreated empty makes
// BuildPlan read every tracked file as "deleted remotely" and emit
// DELETE_LOCAL for it - deleting the only remaining copy, within the default
// delete limit for a small tree. So with a baseline, right must exist too.
func validateRoots(opts SyncOptions, hasPriorState bool) error {
	overlap, err := rootsOverlap(opts.Left, opts.Right)
	if err != nil {
		return fmt.Errorf("resolve sync roots: %w", err)
	}
	if overlap {
		return fmt.Errorf("left and right sync roots must not be the same directory or nested inside one another: %s, %s", opts.Left, opts.Right)
	}
	if err := requireMounted(opts.Left, "left"); err != nil {
		return err
	}
	if err := requireMounted(opts.Right, "right"); err != nil {
		return err
	}
	if !opts.UseHash && opts.Mode == reconcile.FastTwoWay {
		if !hasPriorState {
			return nil
		}
		if err := requireExistingDir(opts.Left, "left"); err != nil {
			return err
		}
		return requireExistingDir(opts.Right, "right")
	}
	if opts.UseHash && hasPriorState {
		if err := requireExistingDir(opts.Left, "left"); err != nil {
			return err
		}
		return requireExistingDir(opts.Right, "right")
	}
	return requireExistingDir(opts.Left, "source")
}

// requireMounted refuses a root under a mount point that has nothing
// mounted on it right now (runtime.UnmountedMountPoint: an fstab entry on
// Linux, /Volumes/<name> on macOS). Such a mount point is often still there
// as an empty directory, which passes requireExistingDir and then scans as
// an empty tree: as mirror's source it deletes the whole destination, and
// with a baseline (two-way, --hash) it reads as "everything tracked was
// deleted here". Checked for both roots in every mode, dry runs included,
// and before requireExistingDir so a vanished /Volumes/<name> is reported
// as unmounted rather than missing.
func requireMounted(path, label string) error {
	mountPoint, err := unmountedMountPoint(path)
	if err != nil {
		return fmt.Errorf("check %s mount: %w", label, err)
	}
	if mountPoint != "" {
		return fmt.Errorf("%s %s is on %s, a mount point that is not mounted right now; mount the share and sync again", label, path, mountPoint)
	}
	return nil
}

// requireExistingDir errors unless path exists and is a real directory.
// os.Lstat, not os.Stat: filepath.WalkDir (fs.ScanTree) Lstats the root
// itself, so a symlink there is never followed and never recurses into -
// its callback fires once at path==root and returns immediately, producing
// a silently EMPTY scan rather than an error. Using Stat here (which
// follows symlinks) would let a symlink-to-a-real-directory root pass
// validation while still scanning as empty, so mirror/two-way would delete
// every file already on the other side.
func requireExistingDir(path, label string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s directory does not exist: %s", label, path)
		}
		return fmt.Errorf("stat %s directory %s: %w", label, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory: %s", label, path)
	}
	return nil
}

// createRoots creates whichever roots don't exist yet, and is skipped
// entirely for --dry-run (which must not create anything on disk - not
// even an empty destination directory, since that's still a real mutation
// on whatever filesystem opts.Right lives on, including a mounted SMB
// share in production).
//
// mirror/update/--hash only create the destination (opts.Right) - the
// source (opts.Left) was already validated to exist by validateRoots and
// must never be auto-created, per the data-loss guard. two-way creates
// both roots (see validateRoots' doc comment for why that's safe there).
//
// With a baseline (hasPriorState) it creates nothing: validateRoots has
// just required both roots to exist, so a root missing now vanished in
// between, and recreating it empty would bring back exactly the "everything
// deleted here" plan validateRoots refused. Left missing, the scan fails on
// it instead.
func createRoots(opts SyncOptions, hasPriorState bool) error {
	if hasPriorState {
		return nil
	}
	if !opts.UseHash && opts.Mode == reconcile.FastTwoWay {
		if err := os.MkdirAll(opts.Left, 0o755); err != nil {
			return fmt.Errorf("create left root: %w", err)
		}
	}
	if err := os.MkdirAll(opts.Right, 0o755); err != nil {
		return fmt.Errorf("create right root: %w", err)
	}
	return nil
}

// confirmOrDefault returns opts.Confirm, defaulting to an always-yes
// function when nil (per the SyncOptions.Confirm doc: nil => auto-yes).
func confirmOrDefault(confirm func(string) bool) func(string) bool {
	if confirm != nil {
		return confirm
	}
	return func(string) bool { return true }
}

// runFastOnce executes the size+mtime fast reconciler (mirror/update/two-way).
func runFastOnce(ctx context.Context, sqlDB *sql.DB, opts SyncOptions) (err error) {
	var scans fs.ScanPairResult
	// Reported once everything else is done - after the run's other tasks
	// and its baseline - unless the run failed or was aborted first.
	var unresolved []string
	defer func() {
		if err == nil && len(unresolved) > 0 {
			err = unresolvedConflictsError(unresolved)
		}
	}()
	var local, remote *fs.Tree
	if opts.DryRun {
		scans, err = scanPairForOpts(ctx, opts, nil, fs.HashNever)
	} else {
		local, remote, err = openTrees(opts.Left, opts.Right)
		if err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		defer local.Close()
		defer remote.Close()
		var matcher *fs.IgnoreMatcher
		matcher, err = local.LoadIgnoreMatcher()
		if err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		matcher.Reserve(opts.reserved...)
		scans, err = fs.ScanTreesWithMatcher(ctx, local, remote, nil, fs.HashNever, nil, matcher)
	}

	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}

	// Surface scan issues the same way the robust path does (RunRobustOnce):
	// per-path detail at Info (log file only), one aggregated Warn summary
	// per run - see logScanIssues' doc comment. The fast path has no
	// standing logger of its own (SyncOptions carries no log path), so build
	// a throwaway one scoped to this call, same pattern runRobustOnce below
	// already uses for its own --hash bridge.
	issueLogger, err := runtime.NewLogger(false, "")
	if err != nil {
		return fmt.Errorf("create logger: %w", err)
	}
	defer issueLogger.Close()
	logScanIssues(issueLogger, "local", scans.Local.Issues)
	logScanIssues(issueLogger, "remote", scans.Remote.Issues)

	left := toJobFileStates(scans.Local.Files)
	right := toJobFileStates(scans.Remote.Files)
	skipped := mergeSkipSet(scans.Local, scans.Remote)

	repo := db.NewJobStateRepo(sqlDB)
	var prev map[string]db.JobFileState
	if opts.Mode == reconcile.FastTwoWay {
		prev, err = repo.Load(ctx, stateKey(opts))
		if err != nil {
			return fmt.Errorf("load job state: %w", err)
		}
	}

	// Case aliases were already refused by the scan (fs.ScanTrees, or
	// scanPairForOpts for --dry-run). The two-way baseline cannot change
	// that verdict: CheckCaseAliases consults a baseline only for a hashed
	// case-only rename, and fast state carries no hashes.
	res := reconcile.FastCompare(opts.Mode, left, right, prev, skipped)
	unresolved = res.Unresolved
	opts.Report.scanned(len(left), len(right))
	opts.Report.planFast(res.Tasks, res.Unresolved)

	// --dry-run prints the same summary the interactive confirm would show
	// and exits before anything is mutated - it must not require --yes (no
	// Confirm callback is ever invoked), and it must not execute the tasks
	// or persist two-way's job state, or the next real run would compute
	// its diff against a baseline that never actually happened.
	if opts.DryRun {
		fmt.Fprintln(opts.out(), fastSummary(opts, res.Tasks, res.Unresolved...))
		return nil
	}

	var deferred []reconcile.FastTask

	// Nothing to do: report it, but don't ask "continue with the file
	// transfers?" about zero transfers, or start an empty progress bar.
	// Two-way state is still persisted below - a first run over two
	// already-identical trees must still establish its baseline.
	if len(res.Tasks) == 0 {
		fmt.Fprintln(opts.out(), fastSummary(opts, res.Tasks, res.Unresolved...))
	} else {
		if !opts.Assume {
			if !confirmOrDefault(opts.Confirm)(fastSummary(opts, res.Tasks, res.Unresolved...)) {
				return ErrAborted
			}
		} else {
			if err := checkFastDeleteLimit(opts.MaxDelete, res.Tasks, len(left), len(right)); err != nil {
				return unattendedDeleteLimitError(err)
			}
			// No confirm prompt showed the summary: still list what
			// needs the user.
			if len(res.Unresolved) > 0 {
				fmt.Fprintln(opts.out(), unresolvedSummary(opts, res.Unresolved))
			}
		}
		scan := &execute.FastScan{Left: scans.Local.Files, Right: scans.Remote.Files}
		var onFailure func(reconcile.FastTask, error)
		if opts.Report != nil {
			var mu sync.Mutex // called from the executor's workers
			onFailure = func(t reconcile.FastTask, err error) {
				mu.Lock()
				defer mu.Unlock()
				opts.Report.fail(fastReportAction(t), err)
			}
		}
		if ctx.Err() == nil {
			opts.Report.setExecuted()
		}
		deferred, err = execute.RunFastTasksObserved(ctx, opts.Workers, local, remote, res.Tasks, scan, opts.Progress, opts.Trash, onFailure)
		opts.Report.deferFast(deferred)
		if err != nil {
			return fmt.Errorf("run fast tasks: %w", err)
		}
	}

	if opts.Mode == reconcile.FastTwoWay {
		keepPreviousBaseline(res.NewState, prev, deferred)
		if err := repo.Replace(ctx, stateKey(opts), res.NewState); err != nil {
			return fmt.Errorf("persist job state: %w", err)
		}
	}
	if len(deferred) > 0 {
		return deferredTasksError(deferred)
	}
	return nil
}

// keepPreviousBaseline puts back, for every path a deferred task touched,
// the baseline the run started from (or none, if it had none): the task
// did not happen, so recording its planned outcome would make the next run
// read the untouched side as already in sync and the changed side as the
// only edit - overwriting what the deferral protected. With the old
// baseline, the next run sees what really changed (e.g. both sides: a
// conflict, keeping both).
func keepPreviousBaseline(newState, prev map[string]db.JobFileState, deferred []reconcile.FastTask) {
	for _, task := range deferred {
		for _, p := range []string{task.RelPath, task.OldRelPath} {
			if p == "" {
				continue
			}
			if old, ok := prev[p]; ok {
				newState[p] = old
			} else {
				delete(newState, p)
			}
		}
	}
}

// deferredTasksError reports tasks skipped because their destination
// changed after the scan (WIL-6). The run's other tasks completed; running
// sync again plans against what is there now.
func deferredTasksError(deferred []reconcile.FastTask) error {
	const show = 10
	paths := make([]string, 0, show)
	for i, task := range deferred {
		if i == show {
			paths = append(paths, fmt.Sprintf("and %d more", len(deferred)-show))
			break
		}
		paths = append(paths, task.RelPath)
	}
	return fmt.Errorf("%d action(s) deferred because the destination changed after the scan (%s); run sync again to pick up those changes", len(deferred), strings.Join(paths, ", "))
}

// unattendedDeleteLimitError adds what to do about a --yes run refused by
// its delete limit.
func unattendedDeleteLimitError(err error) error {
	return fmt.Errorf("%w; rerun without --yes to review the deletions, or raise --max-delete", err)
}

// checkFastDeleteLimit enforces limit against the deletes in tasks, each
// side measured against the number of files scanned on it.
func checkFastDeleteLimit(limit reconcile.DeleteLimit, tasks []reconcile.FastTask, leftFiles, rightFiles int) error {
	var delL, delR int
	for _, t := range tasks {
		switch t.Type {
		case reconcile.DeleteL:
			delL++
		case reconcile.DeleteR:
			delR++
		}
	}
	if err := limit.Check("left", delL, leftFiles); err != nil {
		return err
	}
	return limit.Check("right", delR, rightFiles)
}

// scanPairForOpts scans opts.Left/opts.Right as fs.ScanPair does, plus
// opts.reserved, UNLESS opts.DryRun is set - --dry-run skips createRoots, so a root that
// doesn't exist yet is a real possibility here (never true for a
// non-dry-run call, since createRoots already ran by the time this is
// called), and fs.ScanPair/ScanTree deliberately abort the whole scan if
// the ROOT itself is missing (load-bearing: that's how a vanished SMB mount
// is distinguished from an empty tree, and internal/fs is owned by another
// task - that behavior must not be weakened). So for --dry-run only, this
// treats a missing root as an empty tree for the PREVIEW rather than
// creating it or failing the scan.
func scanPairForOpts(ctx context.Context, opts SyncOptions, manifest map[string]db.ManifestRow, policy fs.HashPolicy) (fs.ScanPairResult, error) {
	matcher, err := fs.LoadIgnoreMatcher(opts.Left)
	if err != nil {
		return fs.ScanPairResult{}, err
	}
	matcher.Reserve(opts.reserved...)
	if !opts.DryRun {
		local, err := fs.OpenTree(opts.Left)
		if err != nil {
			return fs.ScanPairResult{}, err
		}
		defer local.Close()
		remote, err := fs.OpenTree(opts.Right)
		if err != nil {
			return fs.ScanPairResult{}, err
		}
		defer remote.Close()
		return fs.ScanTreesWithMatcher(ctx, local, remote, manifest, policy, nil, matcher)
	}

	// Mirrors fs.ScanTrees's validateSMBName (true for local/left, false
	// for remote/right), just scanning each side in turn instead of
	// concurrently - dry-run preview is not the hot path.
	local, err := scanRootOrEmpty(ctx, opts.Left, manifest, true, matcher, policy)
	if err != nil {
		return fs.ScanPairResult{}, err
	}
	remote, err := scanRootOrEmpty(ctx, opts.Right, db.RemoteStatView(manifest), false, matcher, policy)
	if err != nil {
		return fs.ScanPairResult{}, err
	}
	if err := fs.CheckCaseAliases(manifest, local, remote); err != nil {
		return fs.ScanPairResult{}, err
	}
	return fs.ScanPairResult{Local: local, Remote: remote}, nil
}

// scanRootOrEmpty is fs.ScanTree, except a root that doesn't exist yet
// yields an empty ScanResult instead of an error. Used only by
// scanPairForOpts's --dry-run path - see its doc comment for why.
func scanRootOrEmpty(ctx context.Context, root string, manifest map[string]db.ManifestRow, validateSMBName bool, matcher *fs.IgnoreMatcher, policy fs.HashPolicy) (fs.ScanResult, error) {
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return fs.ScanResult{
				Files:       make(map[string]fs.FileEntry),
				Skipped:     make(map[string]struct{}),
				SkippedDirs: make(map[string]struct{}),
				Dirs:        make(map[string]struct{}),
			}, nil
		}
		return fs.ScanResult{}, fmt.Errorf("stat %s: %w", root, err)
	}
	return fs.ScanTree(ctx, root, manifest, validateSMBName, matcher, policy, nil)
}

func toJobFileStates(files map[string]fs.FileEntry) map[string]db.JobFileState {
	out := make(map[string]db.JobFileState, len(files))
	for path, f := range files {
		st := db.JobFileState{Path: path, Size: f.Size, Mtime: f.Mtime}
		if !f.ModTime.IsZero() {
			st.Nsec, st.HasNsec = int64(f.ModTime.Nanosecond()), true
		}
		out[path] = st
	}
	return out
}

// summaryPathCap is the maximum number of paths listed per task/action type
// in fastSummary/robustSummary before the rest are collapsed into a single
// "... and N more" line - so a huge job's confirm prompt doesn't flood the
// terminal.
const summaryPathCap = 20

// fastSummary builds the human-readable text shown to opts.Confirm (or
// printed directly for --dry-run) before a fast-mode run mutates anything.
// It lists the affected paths grouped by task type - not just counts - since
// for a destructive mirror run this prompt is the only safety gate, and the
// user needs to see WHICH files, not just how many. Destructive types
// (DeleteL/DeleteR) are listed first, before the copies/moves.
func fastSummary(opts SyncOptions, tasks []reconcile.FastTask, unresolved ...string) string {
	var b strings.Builder
	switch {
	case len(tasks) == 0 && len(unresolved) == 0:
		fmt.Fprintf(&b, "sync %q (%s): no changes", opts.Name, opts.Mode)
	case len(unresolved) == 0:
		fmt.Fprintf(&b, "sync %q (%s): %d task(s)", opts.Name, opts.Mode, len(tasks))
	default:
		fmt.Fprintf(&b, "sync %q (%s): %d task(s), %d unresolved conflict(s)", opts.Name, opts.Mode, len(tasks), len(unresolved))
	}
	leftRole, rightRole := fastRootRoles(opts.Mode)
	appendRoots(&b, opts, leftRole, rightRole)
	// Listed first: they need the user, and stay until resolved by hand.
	appendUnresolvedGroup(&b, unresolved)
	if len(tasks) == 0 {
		return b.String()
	}
	byType := make(map[reconcile.FastTaskType][]string)
	for _, t := range tasks {
		entry := t.RelPath
		if t.OldRelPath != "" { // moves: show where from
			entry = t.OldRelPath + " -> " + t.RelPath
		}
		byType[t.Type] = append(byType[t.Type], entry)
	}
	order := []reconcile.FastTaskType{
		reconcile.DeleteL, reconcile.DeleteR, // destructive first
		reconcile.ConflictL2R, reconcile.ConflictR2L,
		reconcile.CopyL2R, reconcile.CopyR2L,
		reconcile.MoveL, reconcile.MoveR,
	}
	for _, tt := range withUnlisted(order, byType) {
		appendSummaryGroup(&b, fastTaskLabel(tt), byType[tt])
	}
	return b.String()
}

// fastTaskLabel is the summary heading for a fast task type; conflict
// types spell out that the losing side is kept.
func fastTaskLabel(tt reconcile.FastTaskType) string {
	desc := map[reconcile.FastTaskType]string{
		reconcile.CopyL2R:     "copy left -> right",
		reconcile.CopyR2L:     "copy right -> left",
		reconcile.DeleteL:     "delete from left",
		reconcile.DeleteR:     "delete from right",
		reconcile.MoveL:       "move within left",
		reconcile.MoveR:       "move within right",
		reconcile.ConflictL2R: "both changed, left newer: copy left -> right, right's version kept as a conflict copy",
		reconcile.ConflictR2L: "both changed, right newer: copy right -> left, left's version kept as a conflict copy",
	}[tt]
	if desc == "" {
		return string(tt)
	}
	return string(tt) + " (" + desc + ")"
}

// fastRootRoles names what each root is for in mode, for the summary's
// root lines: mirror/update are one-way (left is the source of truth), and
// two-way has no direction.
func fastRootRoles(mode reconcile.FastMode) (left, right string) {
	switch mode {
	case reconcile.FastMirror:
		return "source", "destination"
	case reconcile.FastUpdate:
		return "source", "destination"
	}
	return "", ""
}

// appendRoots writes the summary's root lines - both roots as absolute
// paths, each with its role - so a summary read in a script's output (or a
// confirm prompt) says unambiguously which directory "left" and "right"
// are. The paths go through opts.HighlightPath when set.
func appendRoots(b *strings.Builder, opts SyncOptions, leftRole, rightRole string) {
	label := func(side, role string) string {
		if role == "" {
			return side
		}
		return side + " (" + role + ")"
	}
	leftLabel, rightLabel := label("left", leftRole), label("right", rightRole)
	width := max(len(leftLabel), len(rightLabel)) + 1 // +1 for the colon
	highlight := opts.HighlightPath
	if highlight == nil {
		highlight = func(s string) string { return s }
	}
	fmt.Fprintf(b, "\n  %-*s %s", width, leftLabel+":", highlight(absOrRaw(opts.Left)))
	fmt.Fprintf(b, "\n  %-*s %s", width, rightLabel+":", highlight(absOrRaw(opts.Right)))
}

// absOrRaw returns p made absolute, or p unchanged if that fails - a
// relative root in a script is exactly what makes "which one is left?"
// hard to answer from its output.
func absOrRaw(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// withUnlisted returns order followed by every other key of present, sorted,
// so a task/action type missing from a summary's fixed display order is
// still shown rather than executing without ever appearing in the summary
// the user approves (docs/follow-ups.md #22).
func withUnlisted[K ~string, V any](order []K, present map[K]V) []K {
	listed := make(map[K]bool, len(order))
	for _, k := range order {
		listed[k] = true
	}
	var extra []K
	for k := range present {
		if !listed[k] {
			extra = append(extra, k)
		}
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i] < extra[j] })
	return append(append([]K(nil), order...), extra...)
}

// appendSummaryGroup writes one task/action-type section to b: a "Label: N"
// header, then up to summaryPathCap of paths (sorted for deterministic
// output), then a "... and N more" tail if there were more than that.
// Writes nothing if paths is empty.
func appendSummaryGroup(b *strings.Builder, label string, paths []string) {
	if len(paths) == 0 {
		return
	}
	sort.Strings(paths)
	fmt.Fprintf(b, "\n  %s: %d", label, len(paths))
	shown := paths
	var more int
	if len(paths) > summaryPathCap {
		shown = paths[:summaryPathCap]
		more = len(paths) - summaryPathCap
	}
	for _, p := range shown {
		fmt.Fprintf(b, "\n    %s", p)
	}
	if more > 0 {
		fmt.Fprintf(b, "\n    ... and %d more", more)
	}
}

// runRobustOnce runs the robust, hash-based three-way engine for a single
// ad-hoc job (the --hash bridge) by delegating the scan -> plan -> execute
// -> manifest-update (+ empty-dir) cycle to the shared app.RunRobustOnce
// (see sync_loop.go), so the --hash path benefits from the same empty-dir
// create/cleanup and scan-progress logging as the always-on watch loop.
//
// The interactive confirm-before-mutate step (!opts.Assume) runs INSIDE that
// one cycle, via RobustParams.ConfirmPlan, between planning and executing:
// the user approves exactly the actions that then execute. (It used to
// build a separate preview plan from a second full HashAlways scan - twice
// the hashing of both trees, and the plan that actually ran came from the
// later scan, so it could include actions the user never saw.) A plan with
// no file actions runs without prompting.
//
// --dry-run still builds its own preview (scanPairForOpts), since it must
// tolerate a destination that doesn't exist yet and must never reach
// RunRobustOnce at all.
//
// RunRobustOnce takes a *runtime.Logger, which SyncOptions has no
// equivalent of; a non-silent logger (no log file) is constructed here,
// which is fine for this ad-hoc case - non-silent Loggers route Printf to
// stdout, and Warn/Error always reach stderr regardless of --silent (Task 2)
// and regardless of whether a log file is open at all; only Info-level
// detail has nowhere to go when there's no log file, since Info is
// deliberately never printed to stdout/stderr (see logScanIssues, which
// relies on exactly that split: per-path detail at Info, one aggregated
// summary at Warn).
func runRobustOnce(ctx context.Context, sqlDB *sql.DB, opts SyncOptions) error {
	repo := db.NewManifestRepo(sqlDB)

	if opts.DryRun {
		manifest, err := repo.LoadAll(ctx)
		if err != nil {
			return fmt.Errorf("load manifest: %w", err)
		}
		scans, err := scanPairForOpts(ctx, opts, manifest, fs.HashAlways)
		if err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		dirBaseline, err := db.NewDirRepo(sqlDB).LoadAll(ctx)
		if err != nil {
			return fmt.Errorf("load dir manifest: %w", err)
		}
		skipped := mergeSkipSet(scans.Local, scans.Remote)
		plan := reconcile.BuildPlan(scans.Local.Files, scans.Remote.Files, manifest, skipped)
		dirOps := visibleDirOps(planDirectories(scans.Local.Dirs, scans.Remote.Dirs, dirBaseline, skipped))
		opts.Report.scanned(len(scans.Local.Files), len(scans.Remote.Files))
		opts.Report.planRobust(nonNoOpActions(plan), dirOps)
		fmt.Fprintln(opts.out(), robustSummary(opts, nonNoOpActions(plan), dirOps...))
		return nil
	}

	var confirmPlan func([]reconcile.Action, []DirOp) bool
	if !opts.Assume {
		confirm := confirmOrDefault(opts.Confirm)
		confirmPlan = func(actions []reconcile.Action, dirOps []DirOp) bool {
			summary := robustSummary(opts, actions, dirOps...)
			if len(actions) == 0 && len(dirOps) == 0 {
				fmt.Fprintln(opts.out(), summary)
				return true
			}
			return confirm(summary)
		}
	}

	logger, err := runtime.NewLogger(opts.Quiet, "")
	if err != nil {
		return fmt.Errorf("create logger: %w", err)
	}
	defer logger.Close()

	planned := false
	var onPlan func([]reconcile.Action, []DirOp)
	var onFailed func(reconcile.Action, error)
	var onDirFailed func(DirOp, error)
	if opts.Report != nil {
		onPlan = opts.Report.planRobust
		onFailed = func(a reconcile.Action, err error) { opts.Report.fail(robustReportAction(a), err) }
		onDirFailed = func(op DirOp, err error) { opts.Report.fail(dirReportAction(op), err) }
	}
	// RunRobustOnce asks ConfirmPlan only once the plan passed the delete
	// limit; reaching it (or no prompt at all) means the plan runs.
	if confirmPlan != nil && opts.Report != nil {
		ask := confirmPlan
		confirmPlan = func(actions []reconcile.Action, dirOps []DirOp) bool {
			ok := ask(actions, dirOps)
			if ok {
				opts.Report.setExecuted()
			}
			return ok
		}
	}

	// As in the fast path, the limit applies to unattended runs only.
	var maxDelete reconcile.DeleteLimit
	if opts.Assume {
		maxDelete = opts.MaxDelete
	}

	_, failures, runErr := RunRobustOnce(ctx, RobustParams{
		MaxDelete:   maxDelete,
		Trash:       opts.Trash,
		LocalRoot:   opts.Left,
		RemoteRoot:  opts.Right,
		Workers:     opts.Workers,
		Repo:        repo,
		DB:          sqlDB,
		Logger:      logger,
		Policy:      fs.HashAlways,
		ConfirmPlan: confirmPlan,
		Reserved:    opts.reserved,
		OnPlan: func(actions []reconcile.Action, dirOps []DirOp) {
			planned = true
			if onPlan != nil {
				onPlan(actions, dirOps)
			}
		},
		OnScanned:      opts.Report.scanned,
		OnActionFailed: onFailed,
		OnDirOpFailed:  onDirFailed,
	})
	if opts.Report != nil {
		opts.Report.FailedOperations = failures
		// Unattended: a plan that passed the delete limit ran, even if
		// the cycle then failed.
		if confirmPlan == nil && planned && !errors.Is(runErr, reconcile.ErrDeleteLimit) {
			opts.Report.setExecuted()
		}
	}
	if errors.Is(runErr, ErrAborted) {
		return ErrAborted
	}
	if errors.Is(runErr, reconcile.ErrDeleteLimit) {
		return unattendedDeleteLimitError(runErr)
	}
	// A hard failure (manifest LoadAll, ScanPair, or ApplyUpdates) is
	// reported with this call site's own original per-stage wrapping,
	// matching this function's pre-RunRobustOnce error text exactly.
	if hard, ok := runErr.(*robustHardError); ok {
		return fmt.Errorf("%s: %w", hard.stage, hard.err)
	}
	if runErr != nil {
		return fmt.Errorf("sync run did not complete: %w", runErr)
	}
	if failures > 0 {
		return fmt.Errorf("sync completed with %d failed action(s)", failures)
	}
	return nil
}

// nonNoOpActions returns plan's actions minus the NoOps - the ones that
// would actually execute.
func nonNoOpActions(plan reconcile.Plan) []reconcile.Action {
	out := make([]reconcile.Action, 0, len(plan.Actions))
	for _, action := range plan.Actions {
		if action.Type != reconcile.ActionNoOp {
			out = append(out, action)
		}
	}
	return out
}

// robustSummary is the --hash-path counterpart to fastSummary: see its doc
// comment for the path-listing/cap/destructive-first rationale.
//
// dirOps (the tree-changing directory operations the same cycle will make -
// only ever empty directories, since removal is non-recursive) are listed
// as RMDIR_*/MKDIR_* groups, so the summary is a complete list of what
// will change (docs/follow-ups.md #29).
func robustSummary(opts SyncOptions, actions []reconcile.Action, dirOps ...DirOp) string {
	var b strings.Builder
	if len(actions) == 0 && len(dirOps) == 0 {
		fmt.Fprintf(&b, "sync %q (hash): no changes", opts.Name)
		appendRoots(&b, opts, "local", "remote")
		return b.String()
	}
	byType := make(map[reconcile.ActionType][]string)
	for _, a := range actions {
		byType[a.Type] = append(byType[a.Type], a.Path)
	}
	for _, op := range dirOps {
		byType[reconcile.ActionType(op.Kind)] = append(byType[reconcile.ActionType(op.Kind)], op.Path+"/")
	}
	fmt.Fprintf(&b, "sync %q (hash): %d action(s)", opts.Name, len(actions))
	if len(dirOps) > 0 {
		fmt.Fprintf(&b, ", %d empty-directory operation(s)", len(dirOps))
	}
	appendRoots(&b, opts, "local", "remote")
	order := []reconcile.ActionType{
		reconcile.ActionDeleteLocal, reconcile.ActionDeleteRemote, // destructive first
		reconcile.ActionType(DirRemoveLocal), reconcile.ActionType(DirRemoveRemote),
		reconcile.ActionUpload, reconcile.ActionDownload,
		reconcile.ActionConflict,
		reconcile.ActionType(DirCreateLocal), reconcile.ActionType(DirCreateRemote),
	}
	for _, at := range withUnlisted(order, byType) {
		appendSummaryGroup(&b, robustActionLabel(at), byType[at])
	}
	return b.String()
}

// robustActionLabel is fastTaskLabel for the --hash engine, whose left root
// is "local" and right root "remote".
func robustActionLabel(at reconcile.ActionType) string {
	desc := map[reconcile.ActionType]string{
		reconcile.ActionUpload:                "copy left -> right",
		reconcile.ActionDownload:              "copy right -> left",
		reconcile.ActionDeleteLocal:           "delete from left",
		reconcile.ActionDeleteRemote:          "delete from right",
		reconcile.ActionConflict:              "changed on both sides: right's version kept, left's saved as a conflict copy on both",
		reconcile.ActionType(DirCreateLocal):  "create empty directory in left",
		reconcile.ActionType(DirCreateRemote): "create empty directory in right",
		reconcile.ActionType(DirRemoveLocal):  "remove empty directory from left",
		reconcile.ActionType(DirRemoveRemote): "remove empty directory from right",
	}[at]
	if desc == "" {
		return string(at)
	}
	return string(at) + " (" + desc + ")"
}

// checkHashMode refuses --hash with a one-way mode (WIL-10). The hash
// engine is a three-way, two-way reconciler: it would download a
// right-only file under `update` and delete from the right what the left
// lost under `mirror`, whatever mode was asked for. Refused before anything
// is opened, read or changed. Mode "" (library callers) means two-way.
func checkHashMode(opts SyncOptions) error {
	if opts.UseHash && (opts.Mode == reconcile.FastMirror || opts.Mode == reconcile.FastUpdate) {
		return fmt.Errorf("--hash runs a two-way reconciliation and cannot honor mode %q; use --mode two-way, or drop --hash for a one-way sync", opts.Mode)
	}
	return nil
}
