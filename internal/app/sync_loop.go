package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"syncd/internal/db"
	"syncd/internal/execute"
	"syncd/internal/fs"
	"syncd/internal/reconcile"
	"syncd/internal/runtime"
)

// RobustParams configures a single robust, hash-based three-way sync cycle
// run by RunRobustOnce. It is the shared engine behind the `syncd watch`
// daemon (internal/watch) and the `syncd sync --hash` bridge (see
// sync_once.go).
type RobustParams struct {
	LocalRoot, RemoteRoot string
	Workers               int
	Repo                  *db.ManifestRepo
	DB                    *sql.DB
	Logger                *runtime.Logger
	Policy                fs.HashPolicy // HashIfChanged for polls, HashAlways for deep verify
	// ConfirmPlan, if set, is shown the non-NoOp actions RunRobustOnce is
	// about to execute, plus the directory creates/removes it will make
	// (dirOps lists only those that change a tree), and may decline them
	// (return false), in which case
	// RunRobustOnce returns ErrAborted having changed nothing - no file
	// action, no directory create/remove, no manifest write. It is how
	// `syncd sync --hash`'s interactive confirm approves exactly the plan
	// that then runs, rather than a separate preview scan's plan. nil
	// (watch, --yes) means "always proceed".
	ConfirmPlan func(actions []reconcile.Action, dirOps []DirOp) bool
	// MaxDelete caps how many tracked files one cycle may delete from
	// either side; a cycle over it returns reconcile.ErrDeleteLimit having
	// changed nothing. The zero value imposes no limit.
	MaxDelete reconcile.DeleteLimit
	// DeleteWindow, if set, makes MaxDelete a rolling limit: deletions the
	// window's recent cycles already made count toward this one's. nil
	// judges each cycle alone.
	DeleteWindow *DeleteWindow
	// ApproveDeletes, if set, is asked when a cycle exceeds MaxDelete, with
	// a fingerprint of the deletions it plans, and may let that cycle run
	// anyway (`syncd approve-deletes`).
	ApproveDeletes func(fingerprint string) bool
	// OnDeleteRefused, if set, is told about a cycle refused for exceeding
	// MaxDelete, so the refusal can be shown to whoever approves it.
	OnDeleteRefused func(runtime.DeleteRefusal)
	// Trash receives deleted files that live on a local disk; nil removes
	// them outright.
	Trash *fs.Trash
	// FirstSync decides what a pair's first cycle does with files that
	// differ between the two sides (see FirstSyncPolicy). The zero value
	// keeps both.
	FirstSync FirstSyncPolicy
	// Rehash, if set, makes the next cycle that scans a path whose verified
	// copy failed hash it afresh (see RehashSet). nil trusts the cache.
	Rehash *RehashSet
	// OnScanned, if set, is told how many files a full cycle's scan found on
	// each side, before OnPlan.
	OnScanned func(local, remote int)
	// OnPlan, if set, is shown the same plan ConfirmPlan would be, before
	// the delete limit is checked, so a refused plan is seen too. Full
	// cycles only (RunRobustOnce).
	OnPlan func(actions []reconcile.Action, dirOps []DirOp)
	// OnActionFailed, if set, is told about each file action that failed
	// (it is also logged). It is called from the cycle's goroutine.
	OnActionFailed func(reconcile.Action, error)
	// OnDirOpFailed, likewise, is told about each directory operation
	// that failed.
	OnDirOpFailed func(DirOp, error)
	// OnActionDone, if set, is told about each file action that succeeded.
	OnActionDone func(reconcile.Action)
	// OnScanIssues, if set, is told each side's scan issues (paths the
	// cycle skipped; they are also logged).
	OnScanIssues func(side string, issues []fs.ScanIssue)
	// Reserved are root-relative paths of syncd's own state that lie inside
	// a root (see ReservedStatePaths): excluded from every scan, on both
	// sides, whatever .syncdignore says.
	Reserved []fs.ReservedPath
}

// ignoreMatcher loads local's ignore rules with p.Reserved added.
func (p RobustParams) ignoreMatcher(local *fs.Tree) (*fs.IgnoreMatcher, error) {
	m, err := local.LoadIgnoreMatcher()
	if err != nil {
		return nil, err
	}
	m.Reserve(p.Reserved...)
	return m, nil
}

// LoadIgnoreMatcher is the matcher every cycle of p scans with: the local
// root's .syncdignore plus p.Reserved. The watch loop builds its watcher
// from it, so reserved paths raise no events either.
func (p RobustParams) LoadIgnoreMatcher() (*fs.IgnoreMatcher, error) {
	m, err := fs.LoadIgnoreMatcher(p.LocalRoot)
	if err != nil {
		return nil, err
	}
	m.Reserve(p.Reserved...)
	return m, nil
}

// refusalSampleSize caps the paths listed in a DeleteRefusal.
const refusalSampleSize = 20

// deleteFingerprint identifies a set of planned deletions.
func deleteFingerprint(local, remote []string) string {
	h := sha256.New()
	for _, p := range local {
		fmt.Fprintf(h, "L\x00%s\n", p)
	}
	for _, p := range remote {
		fmt.Fprintf(h, "R\x00%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// checkDeleteLimit enforces p.MaxDelete against the deletes in actions plus
// those p.DeleteWindow's recent cycles already made. tracked (the number of
// tracked files, the denominator for a percentage limit) is only fetched
// when there is something to check. approved reports that the plan was over
// the limit but let through by p.ApproveDeletes.
func (p RobustParams) checkDeleteLimit(actions []reconcile.Action, tracked func() (int, error)) (approved bool, err error) {
	if p.MaxDelete.Unlimited() {
		return false, nil
	}
	var local, remote []string
	for _, a := range actions {
		switch a.Type {
		case reconcile.ActionDeleteLocal:
			local = append(local, a.Path)
		case reconcile.ActionDeleteRemote:
			remote = append(remote, a.Path)
		}
	}
	if len(local) == 0 && len(remote) == 0 {
		return false, nil
	}
	n, err := tracked()
	if err != nil {
		return false, err
	}
	// The files recent cycles deleted are gone from the manifest too, so
	// they are added back to the denominator: the limit is judged against
	// the tree as it stood when the window opened.
	recentLocal, recentRemote := p.DeleteWindow.Recent()
	total := n + recentLocal + recentRemote
	if len(local) > 0 {
		err = p.MaxDelete.Check("local", len(local)+recentLocal, total)
	}
	if err == nil && len(remote) > 0 {
		err = p.MaxDelete.Check("remote", len(remote)+recentRemote, total)
	}
	if err == nil {
		return false, nil
	}
	if recentLocal+recentRemote > 0 {
		err = fmt.Errorf("%w (counting %d local and %d remote deletion(s) already made in the last %s)", err, recentLocal, recentRemote, p.DeleteWindow.Span())
	}
	fingerprint := deleteFingerprint(local, remote)
	if p.ApproveDeletes != nil && p.ApproveDeletes(fingerprint) {
		p.Logger.Warn("delete limit exceeded, but this cycle was approved; proceeding", map[string]any{
			"delete_local": len(local), "delete_remote": len(remote), "tracked": total,
		})
		p.DeleteWindow.Reset()
		return true, nil
	}
	if p.OnDeleteRefused != nil {
		p.OnDeleteRefused(runtime.DeleteRefusal{
			Time: time.Now().UTC(), Fingerprint: fingerprint,
			Local: len(local), Remote: len(remote), Tracked: total,
			SampleLocal: firstN(local, refusalSampleSize), SampleRemote: firstN(remote, refusalSampleSize),
		})
	}
	return false, err
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// recordDeletes adds the deletions results carried out to p.DeleteWindow.
// An approved cycle is not recorded: it was let through as a whole.
func (p RobustParams) recordDeletes(results []execute.Result, approved bool) {
	if p.DeleteWindow == nil || approved {
		return
	}
	var local, remote int
	for _, res := range results {
		if res.Error != nil {
			continue
		}
		switch res.Action.Type {
		case reconcile.ActionDeleteLocal:
			local++
		case reconcile.ActionDeleteRemote:
			remote++
		}
	}
	p.DeleteWindow.Add(local, remote)
}

// robustHardError marks an error from RunRobustOnce that happened before -
// or in the course of committing - a run's results: Repo.LoadAll,
// fs.ScanPair, or Repo.ApplyUpdates. It is distinct from the
// execute.RunActions runErr (e.g. context cancellation), which RunRobustOnce
// returns bare after the manifest commit has already been attempted.
//
// Callers use this distinction to reproduce the pre-RunRobustOnce
// error-reporting shape of their own call site: a hard failure is reported
// immediately (no run-summary logging), using that call site's own
// (possibly stage-specific) wrapping of the plain underlying error; a runErr
// or failures>0 result is reported only after a run summary is emitted,
// wrapped as "sync run did not complete" / "sync completed with N failed
// action(s)" respectively. See sync_once.go's runRobustOnce for the call
// site that branches on this.
type robustHardError struct {
	stage string // "load manifest", "scan", or "apply manifest updates"
	err   error
}

func (e *robustHardError) Error() string { return e.err.Error() }
func (e *robustHardError) Unwrap() error { return e.err }

// RunRobustOnce performs one scan -> plan -> execute -> manifest-update
// (plus empty-dir create/cleanup) cycle of the robust, hash-based three-way
// engine and returns the executed plan and the number of failed actions.
//
// The returned error is either nil, a *robustHardError (LoadAll/ScanPair/
// ApplyUpdates failed - see its doc comment), or the bare execute.RunActions
// runErr (e.g. context cancellation) after a manifest commit was attempted.
func RunRobustOnce(ctx context.Context, p RobustParams) (reconcile.Plan, int, error) {
	local, remote, err := openTrees(p.LocalRoot, p.RemoteRoot)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
	}
	defer local.Close()
	defer remote.Close()
	manifest, err := p.Repo.LoadAll(ctx)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "load manifest", err: err}
	}

	dirRepo := db.NewDirRepo(p.DB)
	dirBaseline, err := dirRepo.LoadAll(ctx)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "load dir manifest", err: err}
	}

	// Read once: the scan and directory removal must judge entries by the
	// same rules, even if .syncdignore is edited mid-cycle.
	matcher, err := p.ignoreMatcher(local)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
	}
	scanManifest, rehashed := p.Rehash.scanView(manifest)
	scans, err := fs.ScanTreesWithMatcher(ctx, local, remote, scanManifest, p.Policy, scanProgressLogger(p.Logger), matcher)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
	}
	p.Rehash.done(rehashed)
	logScanIssues(p.Logger, "local", scans.Local.Issues)
	logScanIssues(p.Logger, "remote", scans.Remote.Issues)
	p.reportScanIssues(scans.Local.Issues, scans.Remote.Issues)

	localFiles, remoteFiles := scans.Local.Files, scans.Remote.Files
	skipped := mergeSkipSet(scans.Local, scans.Remote)
	plan := reconcile.BuildPlan(localFiles, remoteFiles, manifest, skipped)
	if _, err := p.applyFirstSync(&plan, localFiles, remoteFiles, manifest, func() (bool, error) { return len(manifest) == 0, nil }); err != nil {
		return reconcile.Plan{}, 0, err
	}

	execActions := make([]reconcile.Action, 0, len(plan.Actions))
	for _, action := range plan.Actions {
		if action.Type != reconcile.ActionNoOp {
			execActions = append(execActions, action)
		}
	}

	// Planned from the scan now, applied after the file actions below (the
	// same scan-time view the apply step always used), so the confirm can
	// show directory operations too.
	dirOps := planDirectories(scans.Local.Dirs, scans.Remote.Dirs, dirBaseline, skipped)
	if p.OnScanned != nil {
		p.OnScanned(len(localFiles), len(remoteFiles))
	}
	if p.OnPlan != nil {
		p.OnPlan(execActions, visibleDirOps(dirOps))
	}
	approved, err := p.checkDeleteLimit(execActions, func() (int, error) { return len(manifest), nil })
	if err != nil {
		return plan, 0, err
	}
	if p.ConfirmPlan != nil && !p.ConfirmPlan(execActions, visibleDirOps(dirOps)) {
		return plan, 0, ErrAborted
	}

	state := execute.SyncState{
		LocalRoot:  p.LocalRoot,
		RemoteRoot: p.RemoteRoot,
		LocalTree:  local, RemoteTree: remote,
		LocalFiles:  localFiles,
		RemoteFiles: remoteFiles,
		Trash:       p.Trash,
	}
	// runErr (e.g. context cancellation) is deliberately not returned yet:
	// results may be partial, but whatever did complete should still be
	// committed to the manifest below before we report failure.
	results, runErr := execute.RunActions(ctx, p.Workers, state, execActions)
	p.recordDeletes(results, approved)
	p.Rehash.addFailed(results)

	upserts, deletes, failures := collectManifestUpdates(results, p.Logger, p.OnActionFailed, p.OnActionDone)

	dirsToAdd, dirsToRemove, dirFailures := applyDirOpsObserved(p.Logger, local, remote, dirOps, dirRemoval{matcher: matcher, trash: p.Trash}, p.OnDirOpFailed)
	failures += dirFailures
	cleanupEmptiedDirsInTrees(local, remote, deletes)

	noopUpserts, noopDeletes := noopManifestUpdates(plan, localFiles, remoteFiles, manifest)
	upserts = append(upserts, noopUpserts...)
	deletes = append(deletes, noopDeletes...)

	if err := commitManifestUpdates(ctx, p.Repo, upserts, deletes); err != nil {
		return plan, failures, &robustHardError{stage: "apply manifest updates", err: err}
	}
	// Detached context for the same reason as commitManifestUpdates: a run
	// cancelled mid-execute.RunActions must not lose directory baseline
	// updates that already-completed create/removes imply.
	if err := dirRepo.ApplyUpdates(context.WithoutCancel(ctx), dirsToAdd, dirsToRemove); err != nil {
		return plan, failures, &robustHardError{stage: "apply dir manifest updates", err: err}
	}

	return plan, failures, runErr
}

// commitManifestUpdates persists this cycle's manifest upserts/deletes,
// using a context detached from cancellation (context.WithoutCancel), not
// ctx itself. execute.RunActions' runErr (e.g. ctx cancelled mid-batch by
// SIGINT) is deliberately not checked before this is called - whatever
// actions DID complete should still be recorded - but ctx may already be
// Done by the time we get here, and ApplyUpdates' BeginTx fails immediately
// against a cancelled context, which would silently drop real,
// already-applied filesystem changes from the manifest (review finding
// "Medium 7"). It is a no-op (no transaction opened) when there is nothing
// to commit.
func commitManifestUpdates(ctx context.Context, repo *db.ManifestRepo, upserts []db.ManifestRow, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	return repo.ApplyUpdates(context.WithoutCancel(ctx), upserts, deletes)
}

// noopManifestUpdates derives the manifest upserts/deletes that
// ActionNoOp plan entries require on their own, since they are excluded from
// execActions and never reach execute.RunActions (there is nothing to copy -
// the point of NoOp is that both sides already agree), and so would
// otherwise never touch the manifest at all:
//
//   - a live matching pair (present, hash-equal, on both sides) that isn't
//     already correctly baselined gets a manifest upsert. Without this, a
//     pair that has been identical since its very first scan - never having
//     gone through an Upload/Download/Conflict action - stays untracked
//     forever, so a later one-sided delete falls into BuildPlan's
//     `!inManifest` branch and gets re-uploaded ("resurrected") instead of
//     propagated as a delete (review finding "High 4").
//   - a stale manifest row for a path now absent from both sides (BuildPlan's
//     "already deleted on both sides" NoOp) is removed, so it doesn't linger
//     in the manifest indefinitely.
func noopManifestUpdates(plan reconcile.Plan, localFiles, remoteFiles map[string]fs.FileEntry, manifest map[string]db.ManifestRow) (upserts []db.ManifestRow, deletes []string) {
	now := time.Now().Unix()
	for _, action := range plan.Actions {
		if action.Type != reconcile.ActionNoOp {
			continue
		}
		path := action.Path
		l, inLocal := localFiles[path]
		r, inRemote := remoteFiles[path]
		if inLocal && inRemote {
			row, ok := manifest[path]
			remoteSize, remoteMtime := row.RemoteStat()
			if !ok || row.Hash != l.Hash || row.Size != l.Size || row.Mtime != l.Mtime || remoteSize != r.Size || remoteMtime != r.Mtime {
				// Record each side's own stat: an identical pair can still
				// differ in mtime (copied without preserving it), and the
				// remote HashIfChanged cache needs the REMOTE stat to hit.
				upserts = append(upserts, db.ManifestRow{
					Path: path, Size: l.Size, Mtime: l.Mtime, Hash: l.Hash, LastSynced: now,
					RemoteSize: r.Size, RemoteMtime: r.Mtime,
				})
			}
			continue
		}
		if !inLocal && !inRemote {
			if _, ok := manifest[path]; ok {
				deletes = append(deletes, path)
			}
		}
	}
	return upserts, deletes
}

// collectManifestUpdates dedups a batch of execute.Result into the final set
// of manifest upserts and deletes to commit, and counts failed actions. When
// the same path appears more than once across results (e.g. a delete
// followed by a recreate within one run), the later update wins and any
// earlier one for that path is discarded - hence the seen-maps rather than
// appending directly. Extracted from RunRobustOnce so RunRobustScoped can
// reuse the exact same dedup logic; behavior is unchanged from its inline
// original.
func collectManifestUpdates(results []execute.Result, logger *runtime.Logger, onFailed func(reconcile.Action, error), onDone func(reconcile.Action)) (upserts []db.ManifestRow, deletes []string, failures int) {
	seenUpserts := make(map[string]db.ManifestRow)
	seenDeletes := make(map[string]struct{})
	for _, res := range results {
		if res.Error != nil {
			failures++
			if onFailed != nil {
				onFailed(res.Action, res.Error)
			}
			logger.Error("action failed", map[string]any{
				"action": res.Action.Type,
				"path":   res.Action.Path,
				"error":  res.Error.Error(),
			})
			continue
		}
		if onDone != nil {
			onDone(res.Action)
		}
		for _, update := range res.Updates {
			if update.Delete {
				seenDeletes[update.Path] = struct{}{}
				delete(seenUpserts, update.Path)
				continue
			}
			seenUpserts[update.Path] = update.Row
			delete(seenDeletes, update.Path)
		}
	}

	for _, row := range seenUpserts {
		upserts = append(upserts, row)
	}
	for path := range seenDeletes {
		deletes = append(deletes, path)
	}
	sort.Slice(upserts, func(i, j int) bool { return upserts[i].Path < upserts[j].Path })
	sort.Strings(deletes)
	return upserts, deletes, failures
}

// RunRobustScoped reconciles ONLY relPaths (an fsnotify batch) rather than
// the whole tree. A file path is stat/hashed on both sides via fs.ScanPaths
// - no tree walk. A path that is a DIRECTORY on either side (fsnotify
// reports only the top-level path of a recursive delete, a directory
// renamed in or out, or a directory created with contents) is expanded:
// that subtree alone is walked on whichever side(s) it exists
// (fs.ScanSubtree), its manifest rows are loaded by prefix, and its
// directories are reconciled against the directory baseline - so a
// recursive delete or a directory rename propagates in this cycle instead
// of waiting for the next remote poll. The same prefix load is done for a
// path that is now absent locally, since it may have been a directory.
//
// It otherwise mirrors RunRobustOnce's scan -> plan -> execute ->
// manifest-commit flow. Directories outside the batch's subtrees (e.g. new
// empty directories elsewhere) are left to the periodic full cycles.
func RunRobustScoped(ctx context.Context, p RobustParams, relPaths map[string]struct{}) (reconcile.Plan, int, error) {
	local, remote, err := openTrees(p.LocalRoot, p.RemoteRoot)
	if err != nil {
		return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
	}
	defer local.Close()
	defer remote.Close()
	matcher, err := p.ignoreMatcher(local)
	if err != nil {
		return reconcile.Plan{}, 0, err
	}
	subtrees, prefixes, unknown := scopedSubtrees(local, remote, relPaths, matcher)

	// Only this batch's rows (plus everything beneath its directory
	// paths): loading the whole manifest per fsnotify batch made the
	// scoped (hot) path's cost scale with the tree, not the batch.
	scopedManifest, err := p.Repo.LoadPaths(ctx, relPaths)
	if err != nil {
		return reconcile.Plan{}, 0, err
	}
	for _, prefix := range prefixes {
		rows, err := p.Repo.LoadPrefix(ctx, prefix)
		if err != nil {
			return reconcile.Plan{}, 0, err
		}
		for k, v := range rows {
			scopedManifest[k] = v
		}
	}
	scanManifest, rehashed := p.Rehash.scanView(scopedManifest)
	remoteManifest := db.RemoteStatView(scanManifest)

	localScan, err := local.ScanPaths(relPaths, scanManifest, p.Policy, true, matcher)
	if err != nil {
		return reconcile.Plan{}, 0, err
	}
	remoteScan, err := remote.ScanPaths(relPaths, remoteManifest, p.Policy, false, matcher)
	if err != nil {
		return reconcile.Plan{}, 0, err
	}
	for _, st := range subtrees {
		if st.local {
			sub, err := local.Scan(ctx, st.rel, scanManifest, true, matcher, p.Policy, nil)
			if err != nil {
				return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
			}
			mergeScanResult(&localScan, sub)
		}
		if st.remote {
			sub, err := remote.Scan(ctx, st.rel, remoteManifest, false, matcher, p.Policy, nil)
			if err != nil {
				return reconcile.Plan{}, 0, &robustHardError{stage: "scan", err: err}
			}
			mergeScanResult(&remoteScan, sub)
		}
	}
	p.Rehash.done(rehashed)
	// A batch path that couldn't be stat'd on one side (e.g. an ancestor
	// lost search permission) is unknown on that side - and so is
	// everything beneath it. Mark it as a skipped DIRECTORY, not just an
	// exact skip (all ScanPaths records for it), so SkipSet suppresses
	// every descendant too: otherwise the other side's expanded subtree
	// plus the manifest prefix would read the unreadable side's tracked
	// children as deleted, and delete the intact copies on the readable
	// side.
	for _, u := range unknown {
		localScan.Skipped[u.rel] = struct{}{}
		localScan.SkippedDirs[u.rel] = struct{}{}
		issue := fs.ScanIssue{Path: u.rel, Reason: fmt.Sprintf("lstat: %s; treating its whole subtree as unknown this cycle", u.err)}
		if u.side == "remote" {
			remoteScan.Issues = append(remoteScan.Issues, issue)
		} else {
			localScan.Issues = append(localScan.Issues, issue)
		}
	}
	logScanIssues(p.Logger, "local", localScan.Issues)
	logScanIssues(p.Logger, "remote", remoteScan.Issues)
	p.reportScanIssues(localScan.Issues, remoteScan.Issues)
	if err := fs.CheckCaseAliases(scopedManifest, localScan, remoteScan); err != nil {
		return escalateCaseAlias(ctx, p, err)
	}
	activePaths := make(map[string]struct{})
	for rel := range relPaths {
		if !matcher.MatchPathOrAncestor(rel, true) || !matcher.MatchPathOrAncestor(rel, false) {
			activePaths[rel] = struct{}{}
		}
	}
	if err := fs.CheckScopedCaseAliases(local, remote, activePaths, localScan, remoteScan); err != nil {
		return escalateCaseAlias(ctx, p, err)
	}
	// Loaded BEFORE executing anything: once file actions have run, nothing
	// that can fail on a cancelled ctx may stand between them and
	// commitManifestUpdates. Only a batch with a directory path needs it.
	dirRepo := db.NewDirRepo(p.DB)
	var dirBaseline map[string]struct{}
	if len(subtrees) > 0 {
		if dirBaseline, err = dirRepo.LoadAll(ctx); err != nil {
			return reconcile.Plan{}, 0, &robustHardError{stage: "load dir manifest", err: err}
		}
	}

	skipped := mergeSkipSet(localScan, remoteScan)
	plan := reconcile.BuildPlan(localScan.Files, remoteScan.Files, scopedManifest, skipped)
	if _, err := p.applyFirstSync(&plan, localScan.Files, remoteScan.Files, scopedManifest, func() (bool, error) {
		n, err := p.Repo.Count(ctx)
		return n == 0, err
	}); err != nil {
		return reconcile.Plan{}, 0, err
	}
	execActions := nonNoOpActions(plan)
	// The scoped manifest holds only this batch's rows, so a percentage
	// limit is measured against the whole manifest's size.
	approved, err := p.checkDeleteLimit(execActions, func() (int, error) { return p.Repo.Count(ctx) })
	if err != nil {
		return plan, 0, err
	}

	state := execute.SyncState{LocalRoot: p.LocalRoot, RemoteRoot: p.RemoteRoot, LocalTree: local, RemoteTree: remote, LocalFiles: localScan.Files, RemoteFiles: remoteScan.Files, Trash: p.Trash}
	results, runErr := execute.RunActions(ctx, p.Workers, state, execActions)
	p.recordDeletes(results, approved)
	p.Rehash.addFailed(results)
	scopedActionsDone()
	upserts, deletes, failures := collectManifestUpdates(results, p.Logger, p.OnActionFailed, p.OnActionDone)

	var dirsToAdd, dirsToRemove []string
	if len(subtrees) > 0 {
		var dirFailures int
		dirsToAdd, dirsToRemove, dirFailures = applyDirOpsObserved(p.Logger, local, remote, planDirectories(localScan.Dirs, remoteScan.Dirs, baselineWithin(dirBaseline, subtrees), skipped), dirRemoval{matcher: matcher, trash: p.Trash}, p.OnDirOpFailed)
		failures += dirFailures
	}
	cleanupEmptiedDirsInTrees(local, remote, deletes)

	noopUpserts, noopDeletes := noopManifestUpdates(plan, localScan.Files, remoteScan.Files, scopedManifest)
	upserts = append(upserts, noopUpserts...)
	deletes = append(deletes, noopDeletes...)

	if err := commitManifestUpdates(ctx, p.Repo, upserts, deletes); err != nil {
		return plan, failures, err
	}
	// Detached context, as in RunRobustOnce: completed directory
	// creates/removes must be recorded even if ctx was cancelled.
	if err := dirRepo.ApplyUpdates(context.WithoutCancel(ctx), dirsToAdd, dirsToRemove); err != nil {
		return plan, failures, &robustHardError{stage: "apply dir manifest updates", err: err}
	}
	return plan, failures, runErr
}

// scopedSubtree is a batch path that is a directory on at least one side.
type scopedSubtree struct {
	rel           string
	local, remote bool // which side(s) it is a real directory on
}

// scopedUnknown is a batch path whose Lstat failed on side ("local" or
// "remote") for a reason other than not-existing.
type scopedUnknown struct {
	rel, side string
	err       error
}

// scopedLstat is Tree.Lstat, indirected so tests can simulate a permission
// error on one side deterministically (chmod can't, when tests run as
// root). Same pattern as watch's newTicker/newWatcher.
var scopedLstat = (*fs.Tree).Lstat

// scopedActionsDone runs right after RunRobustScoped's file actions finish;
// a no-op in production. Tests use it to cancel ctx at exactly that point.
var scopedActionsDone = func() {}

// scopedSubtrees classifies a batch for RunRobustScoped: the directory
// paths to walk (outermost only - a path beneath another one in the batch
// is already covered by its walk), and the prefixes whose manifest rows
// must be loaded: every walked directory, plus every path now absent
// locally (it may have been a directory whose tracked contents need
// reconciling). Ignored paths are dropped.
//
// A path whose Lstat fails on either side for any reason other than
// not-existing is returned in unknown instead, and neither expanded nor
// prefix-loaded: its state on that side is not known, so nothing beneath
// it may be planned from this cycle (see RunRobustScoped).
func scopedSubtrees(localRoot, remoteRoot *fs.Tree, relPaths map[string]struct{}, matcher *fs.IgnoreMatcher) ([]scopedSubtree, []string, []scopedUnknown) {
	stat := func(root *fs.Tree, rel string) (dir, missing bool, err error) {
		info, err := scopedLstat(root, filepath.FromSlash(rel))
		if err != nil {
			if os.IsNotExist(err) {
				return false, true, nil
			}
			return false, false, err
		}
		return info.IsDir(), false, nil // Lstat: a symlink is never a directory here
	}
	var subtrees []scopedSubtree
	var prefixes []string
	var unknown []scopedUnknown
	for rel := range relPaths {
		if matcher.MatchPathOrAncestor(rel, true) && matcher.MatchPathOrAncestor(rel, false) {
			continue // ignored whether file or directory: nothing to do
		}
		localDir, localMissing, localErr := stat(localRoot, rel)
		remoteDir, _, remoteErr := stat(remoteRoot, rel)
		if localErr != nil || remoteErr != nil {
			if localErr != nil {
				unknown = append(unknown, scopedUnknown{rel: rel, side: "local", err: localErr})
			}
			if remoteErr != nil {
				unknown = append(unknown, scopedUnknown{rel: rel, side: "remote", err: remoteErr})
			}
			continue
		}
		if (localDir || remoteDir) && !matcher.MatchPathOrAncestor(rel, true) {
			subtrees = append(subtrees, scopedSubtree{rel: rel, local: localDir, remote: remoteDir})
		} else if localMissing && !matcher.MatchPathOrAncestor(rel, true) {
			prefixes = append(prefixes, rel)
		}
	}
	// Keep only outermost subtrees.
	sort.Slice(subtrees, func(i, j int) bool { return subtrees[i].rel < subtrees[j].rel })
	outer := subtrees[:0]
	for _, st := range subtrees {
		if len(outer) > 0 && isWithin(st.rel, outer[len(outer)-1].rel) {
			continue
		}
		outer = append(outer, st)
	}
	for _, st := range outer {
		prefixes = append(prefixes, st.rel)
	}
	sort.Strings(prefixes)
	sort.Slice(unknown, func(i, j int) bool { return unknown[i].rel < unknown[j].rel })
	return outer, prefixes, unknown
}

// isWithin reports whether rel is dir itself or beneath it, by whole
// path segments.
func isWithin(rel, dir string) bool {
	return rel == dir || strings.HasPrefix(rel, dir+"/")
}

// baselineWithin restricts the directory baseline to the walked subtrees,
// so reconcileDirectories never mistakes a directory outside them (which
// this cycle didn't scan) for one deleted on both sides.
func baselineWithin(baseline map[string]struct{}, subtrees []scopedSubtree) map[string]struct{} {
	out := make(map[string]struct{})
	for d := range baseline {
		for _, st := range subtrees {
			if isWithin(d, st.rel) {
				out[d] = struct{}{}
				break
			}
		}
	}
	return out
}

// mergeScanResult folds src (a subtree scan of the same root) into dst.
func mergeScanResult(dst *fs.ScanResult, src fs.ScanResult) {
	for k, v := range src.Files {
		dst.Files[k] = v
	}
	for k := range src.Skipped {
		dst.Skipped[k] = struct{}{}
		delete(dst.Files, k)
	}
	for k := range src.SkippedDirs {
		dst.SkippedDirs[k] = struct{}{}
	}
	for k := range src.Dirs {
		dst.Dirs[k] = struct{}{}
	}
	dst.Issues = append(dst.Issues, src.Issues...)
}

// unmountedMountPoint is runtime.UnmountedMountPoint, indirected so tests
// can simulate an unmounted share.
var unmountedMountPoint = runtime.UnmountedMountPoint

// checkRemoteMounted refuses a remote root whose mount point has nothing
// mounted on it (see runtime.UnmountedMountPoint).
func checkRemoteMounted(remoteRoot string) error {
	mountPoint, err := unmountedMountPoint(remoteRoot)
	if err != nil {
		return fmt.Errorf("check remote mount: %w", err)
	}
	if mountPoint != "" {
		return fmt.Errorf("remote %s is on %s, a mount point that is not mounted right now; mount the share and run init again", remoteRoot, mountPoint)
	}
	return nil
}

// RunInit bootstraps first-time setup: creates the local and remote root
// directories if missing, and writes the remote canary file (.synclock) if
// it isn't already there. It performs no reconciliation.
func RunInit(localRoot, remoteRoot string, logger *runtime.Logger) error {
	// Same guard watch and sync apply: a remote nested in the local root
	// (or vice versa) would put the canary inside the tree being synced,
	// and every later `watch` against this pair refuses to start anyway.
	overlap, err := rootsOverlap(localRoot, remoteRoot)
	if err != nil {
		return fmt.Errorf("resolve init roots: %w", err)
	}
	if overlap {
		return fmt.Errorf("local and remote roots must not be the same directory or nested inside one another: %s, %s", localRoot, remoteRoot)
	}
	// Before creating anything: on an unmounted share, the remote root and
	// its canary would land on the local disk under the mount point, and
	// the canary would then vouch for the local disk.
	if err := checkRemoteMounted(remoteRoot); err != nil {
		return err
	}
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return fmt.Errorf("create local root: %w", err)
	}
	if err := os.MkdirAll(remoteRoot, 0o755); err != nil {
		return fmt.Errorf("create remote root: %w", err)
	}
	// Again, right before the one write that matters: the share may have
	// gone away since the first check. The directories created meanwhile
	// are harmless without a canary - watch refuses a remote that lacks one.
	if err := checkRemoteMounted(remoteRoot); err != nil {
		return err
	}
	created, err := runtime.EnsureRemoteCanary(remoteRoot)
	if err != nil {
		return err
	}
	if created {
		logger.Printf("created remote canary file in %s", remoteRoot)
	} else {
		logger.Printf("remote canary file already present in %s", remoteRoot)
	}
	logger.Printf("syncd initialized: local=%s remote=%s", localRoot, remoteRoot)
	return nil
}

// scanProgressLogger turns scan progress into log lines so a long-running
// scan (e.g. a large tree over a slow SMB mount) is visibly still working
// instead of looking identical to a hang until it finishes.
func scanProgressLogger(logger *runtime.Logger) fs.ScanPairProgressFunc {
	return func(side string, scanned int, done bool) {
		if done {
			logger.Printf("scan %s: done, %d file(s)", side, scanned)
			return
		}
		logger.Printf("scan %s: %d file(s) so far...", side, scanned)
	}
}

// mergeSkipSet builds the reconcile.SkipSet both reconcilers use to suppress
// action generation for paths this scan couldn't read, from one or more
// fs.ScanResults (typically a local+remote pair) - merging both their exact
// Skipped paths and their SkippedDirs, so a directory unreadable on either
// side covers its whole subtree via reconcile.SkipSet.Contains regardless of
// which side hit the problem.
func mergeSkipSet(scans ...fs.ScanResult) reconcile.SkipSet {
	exact := make(map[string]struct{})
	dirs := make(map[string]struct{})
	for _, s := range scans {
		for k := range s.Skipped {
			exact[k] = struct{}{}
		}
		for k := range s.SkippedDirs {
			dirs[k] = struct{}{}
		}
	}
	return reconcile.NewSkipSet(exact, dirs)
}

// logScanIssues records each scan issue from one side (side is "local" or
// "remote") at Info level - log file only, never stderr - and, if there were
// any, a single aggregated Warn line (which per Logger's contract always
// reaches stderr, regardless of --silent) so the condition stays visible to
// the operator without flooding stderr/the log file.
//
// This is the fix for the review's Important 4 finding: RunRobustOnce runs
// on every --remote-poll tick (30s by default), and the previous code logged
// one Logger.Error per issue - since Task 2 made Error unconditionally reach
// both stderr and the log file, a tree with 50 permanently-unreadable
// symlinks produced ~100 stderr lines/minute forever, growing the log by
// ~17MB/day. Per-path detail is still fully available (in the log file, at
// Info), just not re-blasted to stderr every cycle for a condition the
// operator often cannot immediately fix. This also fixes the asymmetry the
// same finding called out: the old code only ever logged Local.Issues, so a
// remote-side (over SMB) read/hash failure was reported to nobody; callers
// must invoke this for both sides.
func (p RobustParams) reportScanIssues(local, remote []fs.ScanIssue) {
	if p.OnScanIssues != nil {
		p.OnScanIssues("local", local)
		p.OnScanIssues("remote", remote)
	}
}

func logScanIssues(logger *runtime.Logger, side string, issues []fs.ScanIssue) {
	for _, issue := range issues {
		logger.Info("skipping file", map[string]any{
			"side":   side,
			"path":   issue.Path,
			"reason": issue.Reason,
		})
	}
	if len(issues) > 0 {
		logger.Warn(fmt.Sprintf("skipped %d %s file(s) during scan; see log for per-path detail", len(issues), side), map[string]any{
			"side":  side,
			"count": len(issues),
		})
	}
}

// escalateCaseAlias answers a scoped cycle's case-alias refusal with a full
// cycle. The scoped view (batch spellings looked up on possibly
// case-insensitive trees) cannot tell a case-only rename from a genuine
// collision; the full scan sees every side's actual names, and either
// propagates the rename or refuses with the same error. Nothing has been
// executed or committed by the scoped cycle at this point.
func escalateCaseAlias(ctx context.Context, p RobustParams, err error) (reconcile.Plan, int, error) {
	if !errors.Is(err, fs.ErrCaseAlias) {
		return reconcile.Plan{}, 0, err
	}
	if p.Logger != nil {
		p.Logger.Info("case-only name difference in batch; running a full cycle", map[string]any{"detail": err.Error()})
	}
	return RunRobustOnce(ctx, p)
}

func openTrees(left, right string) (*fs.Tree, *fs.Tree, error) {
	local, err := fs.OpenTree(left)
	if err != nil {
		return nil, nil, err
	}
	remote, err := fs.OpenTree(right)
	if err != nil {
		local.Close()
		return nil, nil, err
	}
	return local, remote, nil
}
