package execute

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"golang.org/x/sys/unix"

	"syncd/internal/fs"
	"syncd/internal/reconcile"
)

// ProgressSink receives progress updates from RunFastTasks. It is satisfied
// by a pterm-backed sink in the cli layer and by a nop in tests. progress
// may be nil, in which case no progress is reported.
type ProgressSink interface {
	// Start is called once before any task runs, with the total number of
	// tasks about to be processed. This gives the progress bar a real
	// denominator instead of a placeholder.
	Start(totalTasks int)
	// Advance reports that one task completed, transferring bytes bytes
	// (0 for deletes and moves). It is called once per task, so the bar
	// ticks per file rather than by raw byte count.
	Advance(bytes int64)
	Done()
}

// RunFastTasks executes fast tasks against the two roots using atomic writes.
// progress may be nil (non-interactive). Returns the first error encountered.
func RunFastTasks(ctx context.Context, workers int, left, right string, tasks []reconcile.FastTask, progress ProgressSink) error {
	return RunFastTasksWithTrash(ctx, workers, left, right, tasks, progress, nil)
}

// RunFastTasksWithTrash is RunFastTasks, with deleted files that live on a
// local disk moved to trash instead of removed outright (see fs.Trash). A
// nil trash removes them, exactly as RunFastTasks does.
func RunFastTasksWithTrash(ctx context.Context, workers int, left, right string, tasks []reconcile.FastTask, progress ProgressSink, trash *fs.Trash) error {
	l, err := fs.OpenTree(left)
	if err != nil {
		return err
	}
	defer l.Close()
	r, err := fs.OpenTree(right)
	if err != nil {
		return err
	}
	defer r.Close()
	return RunFastTasksInTrees(ctx, workers, l, r, tasks, progress, trash)
}

// RunFastTasksInTrees runs tasks without re-checking destinations against
// a scan. Sync runs use RunFastTasksChecked.
func RunFastTasksInTrees(ctx context.Context, workers int, left, right *fs.Tree, tasks []reconcile.FastTask, progress ProgressSink, trash *fs.Trash) error {
	_, err := RunFastTasksChecked(ctx, workers, left, right, tasks, nil, progress, trash)
	return err
}

// FastScan is what the scan behind a fast plan saw on each side (WIL-6).
// With it, every task re-checks its destination before changing it: a copy
// over a file requires that file to be exactly the scanned one (identity,
// size, full mtime), a copy to a path the scan saw empty publishes only if
// it is still empty, and a delete or move requires the scanned file. An
// edit made after the scan - while the confirm prompt waited, or behind a
// slow transfer queue - then defers that task instead of being overwritten,
// deleted or moved.
type FastScan struct {
	Left, Right map[string]fs.FileEntry
}

// RunFastTasksChecked is RunFastTasksInTrees, re-checking each task's
// destination against scan (nil: no checks). A task whose destination
// changed is not an error: it is skipped and returned in deferred, sorted
// by path, for the caller to leave out of any baseline it records. Other
// tasks still run.
func RunFastTasksChecked(ctx context.Context, workers int, left, right *fs.Tree, tasks []reconcile.FastTask, scan *FastScan, progress ProgressSink, trash *fs.Trash) (deferred []reconcile.FastTask, err error) {
	return RunFastTasksObserved(ctx, workers, left, right, tasks, scan, progress, trash, nil)
}

// RunFastTasksObserved is RunFastTasksChecked, also telling onFailure (if
// set) about every task that failed, not just the first: the returned
// error is still only the first. onFailure may be called concurrently from
// the workers. A task not started because ctx was cancelled is reported
// with ctx's error.
func RunFastTasksObserved(ctx context.Context, workers int, left, right *fs.Tree, tasks []reconcile.FastTask, scan *FastScan, progress ProgressSink, trash *fs.Trash, onFailure func(reconcile.FastTask, error)) (deferred []reconcile.FastTask, err error) {
	if workers < 1 {
		workers = 1
	}

	jobs := make(chan reconcile.FastTask)
	errs := make(chan error, len(tasks))

	if progress != nil {
		progress.Start(len(tasks))
	}

	var deferredMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range jobs {
				if err := ctx.Err(); err != nil {
					if onFailure != nil {
						onFailure(task, err)
					}
					errs <- err
					continue
				}
				err := applyFastTaskChecked(left, right, task, trash, scan)
				if err != nil && !isDeferral(err) && onFailure != nil {
					onFailure(task, err)
				}
				bytes := task.Size
				if isDeferral(err) {
					deferredMu.Lock()
					deferred = append(deferred, task)
					deferredMu.Unlock()
					err, bytes = nil, 0
				}
				if err == nil && progress != nil {
					progress.Advance(bytes)
				}
				errs <- err
			}
		}()
	}

	// Feeding and draining run as independent goroutines so that an early
	// return here (on cancellation) still always closes jobs, and workers
	// finishing still always closes errs - neither side can leave the other
	// blocked forever.
	// Tasks the feeder never handed out (cancelled first) are reported to
	// onFailure here, as the workers report the ones they skip; the
	// returned error is ctx's either way.
	feederDone := make(chan struct{})
	go func() {
		defer close(feederDone)
		defer close(jobs)
		for i, task := range tasks {
			select {
			case <-ctx.Done():
				if onFailure != nil {
					for _, t := range tasks[i:] {
						onFailure(t, ctx.Err())
					}
				}
				return
			case jobs <- task:
			}
		}
	}()

	go func() {
		wg.Wait()
		close(errs)
	}()

	var firstErr error
	for err := range errs {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	<-feederDone

	if progress != nil {
		progress.Done()
	}

	sort.Slice(deferred, func(i, j int) bool { return deferred[i].RelPath < deferred[j].RelPath })
	if firstErr != nil {
		return deferred, firstErr
	}
	return deferred, ctx.Err()
}

func applyFastTask(left, right *fs.Tree, task reconcile.FastTask, trash *fs.Trash) error {
	return applyFastTaskChecked(left, right, task, trash, nil)
}

func applyFastTaskChecked(left, right *fs.Tree, task reconcile.FastTask, trash *fs.Trash, scan *FastScan) error {
	var leftFiles, rightFiles map[string]fs.FileEntry
	if scan != nil {
		leftFiles, rightFiles = scan.Left, scan.Right
		if leftFiles == nil {
			leftFiles = map[string]fs.FileEntry{}
		}
		if rightFiles == nil {
			rightFiles = map[string]fs.FileEntry{}
		}
	}
	switch task.Type {
	case reconcile.CopyL2R:
		return copyFast(left, right, task.RelPath, rightFiles)
	case reconcile.CopyR2L:
		return copyFast(right, left, task.RelPath, leftFiles)
	case reconcile.ConflictL2R:
		return copyPreservingDestination(left, right, task.RelPath, rightFiles)
	case reconcile.ConflictR2L:
		return copyPreservingDestination(right, left, task.RelPath, leftFiles)
	case reconcile.DeleteL:
		return deleteFast(trash, left, task.RelPath, leftFiles)
	case reconcile.DeleteR:
		return deleteFast(trash, right, task.RelPath, rightFiles)
	case reconcile.MoveL:
		return moveFastFile(left, task, leftFiles)
	case reconcile.MoveR:
		return moveFastFile(right, task, rightFiles)
	default:
		return fmt.Errorf("unknown action type %s", task.Type)
	}
}

// copyFast copies src/rel over dst/rel. With dstFiles (the destination
// side's scan; nil: unchecked) the copy publishes into a path the scan saw
// empty only while it is still empty, and replaces a scanned file only if
// the entry it displaces is still that file; otherwise it reports
// ErrDestinationChanged and changes nothing.
func copyFast(src, dst *fs.Tree, rel string, dstFiles map[string]fs.FileEntry) error {
	r := filepath.FromSlash(rel)
	if dstFiles == nil {
		return fs.CopyBetween(src, r, dst, r)
	}
	scanned, present := dstFiles[rel]
	var check fs.EntryCheck
	if present {
		check = checkObserved(scanned)
	}
	return asDeferral(fs.CopyChecked(src, r, dst, r, present, check, nil))
}

// deleteFast removes tree/rel, with files (that side's scan; nil:
// unchecked) only if it is still the scanned file.
func deleteFast(trash *fs.Trash, tree *fs.Tree, rel string, files map[string]fs.FileEntry) error {
	if files == nil {
		return trash.RemoveFrom(tree, rel, nil)
	}
	scanned, ok := files[rel]
	if !ok {
		return ErrDestinationChanged
	}
	return asDeferral(trash.RemoveFrom(tree, rel, checkObserved(scanned)))
}

// asDeferral reports a destination entry that appeared or vanished since
// the scan as ErrDestinationChanged: the next run plans against what is
// there now. A source that could not be opened stays an ordinary error.
func asDeferral(err error) error {
	if err != nil && !errors.Is(err, ErrDestinationChanged) && !errors.Is(err, fs.ErrSourceUnavailable) &&
		(errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrNotExist)) {
		return fmt.Errorf("%w: %v", ErrDestinationChanged, err)
	}
	return err
}

// isDeferral reports whether err means the task changed nothing because
// its destination changed since the scan. An error that also says the
// destination was changed (a replacement published, the original kept
// aside) is a real failure, never a deferral.
func isDeferral(err error) bool {
	return errors.Is(err, ErrDestinationChanged) && !errors.Is(err, fs.ErrOriginalRetained)
}

// moveFastFile moves a file within root from task.OldRelPath to
// task.RelPath. It tries a confined rename first, falling back to an atomic
// copy+remove when rename fails (e.g. across devices). With files (root's
// side of the scan; nil: unchecked) the file moved must still be the
// scanned one, and the rename never replaces an entry created at
// task.RelPath since; either change defers the move.
func moveFastFile(root *fs.Tree, task reconcile.FastTask, files map[string]fs.FileEntry) error {
	src := filepath.FromSlash(task.OldRelPath)
	dst := filepath.FromSlash(task.RelPath)

	if err := root.MkdirAll(filepath.Dir(dst)); err != nil {
		return err
	}

	info, err := root.Lstat(src)
	if err != nil {
		if files != nil {
			return asDeferral(err)
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("move source is not a regular file: %s", src)
	}
	var check fs.EntryCheck
	if files != nil {
		scanned, ok := files[task.OldRelPath]
		if !ok {
			return ErrDestinationChanged
		}
		check = checkObserved(scanned)
		if err := check(root, src); err != nil {
			return err
		}
	}
	if err := renameFunc(root, src, root, dst, true); err != nil {
		if !errors.Is(err, unix.EXDEV) {
			if files != nil {
				return asDeferral(err)
			}
			return err
		}
		if err := copyFunc(root, src, root, dst); err != nil {
			if files != nil {
				return asDeferral(err)
			}
			return err
		}
		// os.Remove, not os.RemoveAll: FastCompare only queues a move for
		// paths it saw as FILES during scanning. If src was replaced by a
		// non-empty directory between scan and now (a TOCTOU race), os.Remove
		// fails safely with ENOTEMPTY rather than silently wiping the whole
		// subtree - the same safety convention used by DeleteL/DeleteR tasks
		// (see TestApplyFastTask_DeleteFailsSafelyWhenPathIsActuallyANonEmptyDirectory).
		return (*fs.Trash)(nil).RemoveFrom(root, src, func(tree *fs.Tree, name string) error {
			current, err := tree.Lstat(name)
			if err != nil {
				return err
			}
			if !fs.SameEntry(info, current) || info.Size() != current.Size() || !info.ModTime().Equal(current.ModTime()) {
				return fmt.Errorf("move source changed: %s", src)
			}
			return nil
		})
	}
	if check != nil {
		// The rename moved whatever was at src then, which may not be the
		// file checked above. Check what was actually moved (the rename keeps
		// its identity) and put it back if it is not the scanned file.
		if err := check(root, dst); err != nil {
			if rerr := renameFunc(root, dst, root, src, true); rerr != nil {
				return fmt.Errorf("moved %s to %s, but it changed since the scan and could not be moved back (%v): %w", src, dst, rerr, fs.ErrOriginalRetained)
			}
			return err
		}
	}
	return nil
}

// renameFunc is fs.RenameInRoots, indirected through a package-level variable so
// tests can force the copy+remove fallback path in moveFastFile
// deterministically (simulating a cross-device rename failure) without
// needing an actual cross-device filesystem setup. Same pattern as
// conflict.go's timeNow and atomic_copy.go's tempSiblingPathFunc.
var renameFunc = fs.RenameBetween

// copyFunc publishes a new entry, with a seam
// so tests can simulate the copy succeeding and then src being replaced by a
// non-empty directory before the subsequent os.Remove(src) call - the TOCTOU
// race that call guards against - without needing real concurrent
// filesystem mutation.
var copyFunc = func(src *fs.Tree, srcRel string, dst *fs.Tree, dstRel string) error {
	return fs.CopyChecked(src, srcRel, dst, dstRel, false, nil, nil)
}

// copyPreservingDestination copies srcRoot/rel over dstRoot/rel, first
// renaming any existing destination aside to a conflict copy (the same
// "_conflict_<ts>" naming the robust engine uses) so the losing side of a
// two-way conflict is kept rather than overwritten. If the copy fails, the
// destination is put back.
//
// With dstFiles (the destination side's scan; nil: unchecked) the
// destination must still be what the scan saw: absent stays absent (the
// copy publishes exclusively), and a scanned file is checked after it is
// renamed aside - the rename keeps its identity, so the check sees exactly
// what was moved - and put back if it changed. Either change defers the
// task with nothing altered.
func copyPreservingDestination(srcRoot, dstRoot *fs.Tree, rel string, dstFiles map[string]fs.FileEntry) error {
	src := filepath.FromSlash(rel)
	dst := filepath.FromSlash(rel)
	checked := dstFiles != nil
	scanned, present := dstFiles[rel]
	if checked && !present {
		return asDeferral(copyFunc(srcRoot, src, dstRoot, dst))
	}
	if !checked {
		if _, err := dstRoot.Lstat(dst); err != nil {
			if os.IsNotExist(err) {
				return copyFunc(srcRoot, src, dstRoot, dst) // nothing to preserve
			}
			return fmt.Errorf("stat conflict destination %s: %w", rel, err)
		}
	}
	conflictRel, err := findAvailableConflictInTrees(srcRoot, dstRoot, rel, timeNow().UTC())
	if err != nil {
		return err
	}
	preserved := filepath.FromSlash(conflictRel)
	if err := renameFunc(dstRoot, dst, dstRoot, preserved, true); err != nil {
		err = fmt.Errorf("preserve conflicting %s: %w", rel, err)
		if checked {
			return asDeferral(err)
		}
		return err
	}
	restore := func(cause error) error {
		if rerr := renameFunc(dstRoot, preserved, dstRoot, dst, true); rerr != nil {
			return fmt.Errorf("%v (restore also failed, original kept at %s: %v): %w", cause, conflictRel, rerr, fs.ErrOriginalRetained)
		}
		return cause
	}
	if checked {
		if err := checkObserved(scanned)(dstRoot, preserved); err != nil {
			return restore(err)
		}
	}
	if err := copyFunc(srcRoot, src, dstRoot, dst); err != nil {
		err = fmt.Errorf("copy %s after preserving conflict copy: %w", rel, err)
		if checked {
			err = asDeferral(err)
		}
		return restore(err)
	}
	return nil
}
