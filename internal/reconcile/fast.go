package reconcile

import (
	"cmp"
	"sort"

	"syncd/internal/db"
)

// FastMode selects the reconciliation strategy for the fast (size+mtime)
// reconciler used by the ad-hoc `sync` command.
type FastMode string

const (
	FastMirror FastMode = "mirror"
	FastUpdate FastMode = "update"
	FastTwoWay FastMode = "two-way"
)

// FastTaskType enumerates the actions the fast reconciler can request.
type FastTaskType string

const (
	CopyL2R FastTaskType = "CopyL2R"
	CopyR2L FastTaskType = "CopyR2L"
	DeleteL FastTaskType = "DeleteL"
	DeleteR FastTaskType = "DeleteR"
	MoveL   FastTaskType = "MoveL"
	MoveR   FastTaskType = "MoveR"
	// ConflictL2R / ConflictR2L resolve a two-way conflict (both sides
	// changed since the last run) in favor of the newer side, like
	// CopyL2R / CopyR2L - but first rename the losing side's version aside
	// to a "_conflict_<ts>" copy next to it, so that edit is kept rather
	// than overwritten. The next two-way run sees the conflict copy as a
	// new file on one side and copies it across.
	ConflictL2R FastTaskType = "ConflictL2R"
	ConflictR2L FastTaskType = "ConflictR2L"
)

// FastTask is a single unit of work produced by FastCompare.
type FastTask struct {
	Type       FastTaskType
	RelPath    string
	OldRelPath string
	Size       int64
}

// FastResult is the output of FastCompare: the tasks required to reconcile
// left and right, plus the state to persist for the next two-way run.
type FastResult struct {
	Tasks    []FastTask
	NewState map[string]db.JobFileState
}

type fastSignature struct {
	Size  int64
	Mtime int64
}

// fastGetSig keys move detection: size plus whole seconds, as it always
// has. A coarser key only makes signature collisions (which fall back to
// copy+delete) likelier, never a wrong move.
func fastGetSig(s db.JobFileState) fastSignature {
	return fastSignature{Size: s.Size, Mtime: s.Mtime}
}

// sameFastState reports whether a and b have the same size and the same
// modification time at the precision both carry (compareMtime).
func sameFastState(a, b db.JobFileState) bool {
	return a.Size == b.Size && compareMtime(a, b) == 0
}

// compareMtime orders two modification times (-1, 0, +1) at the precision
// both can actually carry (WIL-8). Whole seconds lost sub-second edits: an
// older source and a destination edited 800 ms later looked equally old.
// Full nanoseconds would see every copy as changed, since a copy keeps the
// source's mtime only to the destination filesystem's precision (100 ns on
// SMB/NTFS, 10 ms on exFAT, whole seconds on HFS+). So each time's
// precision is read from its trailing decimal zeros - a time stored at
// 100 ns ends in at least two - and both are compared at the coarser of
// the two. A time that happens to be exactly round is then compared more
// coarsely than it needed to be, never more finely than it can be trusted;
// at worst that is the whole-second comparison syncd always made.
//
// Whole seconds are compared first, and the sub-second parts only to break
// a tie: MtimeNs is time.UnixNano(), which wraps for times outside roughly
// 1678-2262, so ordering absolute nanoseconds would put a file dated 1601
// after one dated 2026. The sub-second part survives the wrap (it is
// MtimeNs minus Mtime seconds, both wrapped alike). A state with MtimeNs 0
// (a job_state row from before mtime_ns existed) is compared at whole
// seconds.
func compareMtime(a, b db.JobFileState) int {
	if c := cmp.Compare(a.Mtime, b.Mtime); c != 0 {
		return c
	}
	subA, okA := subsecond(a)
	subB, okB := subsecond(b)
	if !okA || !okB {
		return 0
	}
	g := max(mtimeGranularity(subA), mtimeGranularity(subB))
	return cmp.Compare(subA/g, subB/g)
}

// subsecond returns s's nanoseconds past its whole second, if s carries
// them.
func subsecond(s db.JobFileState) (int64, bool) {
	if s.MtimeNs == 0 {
		return 0, false
	}
	sub := s.MtimeNs - s.Mtime*1_000_000_000
	if sub < 0 || sub >= 1_000_000_000 {
		return 0, false
	}
	return sub, true
}

// mtimeGranularity returns the largest power of ten, up to one second,
// that divides ns (one second for 0).
func mtimeGranularity(ns int64) int64 {
	g := int64(1)
	for g < 1_000_000_000 && ns%(g*10) == 0 {
		g *= 10
	}
	return g
}

// FastCompare analyzes the state of both folders and returns a list of
// required sync tasks. This is a direct port of file_sync_util's
// internal/sync.Compare, with FileState{Size,ModTime} swapped for
// db.JobFileState{Size,Mtime,MtimeNs} (times compared by compareMtime). prev is the previous
// two-way state and is only consulted in FastTwoWay mode.
//
// skipped identifies paths this run's scan could not read (a symlink, an
// unreadable file, or anything beneath an unreadable subdirectory - see
// SkipSet). Such a path is excluded from every branch below, in both
// directions: a path we know nothing about must never drive a copy, a
// delete, or a move, since "not in left/right" is ambiguous between "really
// absent" and "couldn't be read this scan" (see the Critical 1/2 findings
// this parameter exists to close - a skipped counterpart used to look
// "deleted" and drive a real delete on the other side).
func FastCompare(mode FastMode, left, right, prev map[string]db.JobFileState, skipped SkipSet) FastResult {
	var tasks []FastTask
	newState := make(map[string]db.JobFileState)

	if mode == FastMirror {
		for relPath, lState := range left {
			if skipped.Contains(relPath) {
				continue
			}
			newState[relPath] = lState
			rState, rExists := right[relPath]
			if !rExists {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: relPath, Size: lState.Size})
			} else if !sameFastState(lState, rState) {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: relPath, Size: lState.Size})
			}
		}
		for relPath := range right {
			if skipped.Contains(relPath) {
				continue
			}
			if _, lExists := left[relPath]; !lExists {
				tasks = append(tasks, FastTask{Type: DeleteR, RelPath: relPath})
			}
		}
	} else if mode == FastUpdate {
		for relPath, lState := range left {
			if skipped.Contains(relPath) {
				continue
			}
			newState[relPath] = lState
			// rsync --update semantics: copy when the destination is
			// missing or older, never when it is NEWER - even if the sizes
			// differ, since a newer destination is most likely an edit made
			// there that copying would silently destroy. Equal mtimes with
			// different sizes still copy (the source is not older, and the
			// two plainly differ).
			rState, rExists := right[relPath]
			if !rExists {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: relPath, Size: lState.Size})
			} else if c := compareMtime(lState, rState); c > 0 || (c == 0 && lState.Size != rState.Size) {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: relPath, Size: lState.Size})
			}
		}
		for relPath, rState := range right {
			if skipped.Contains(relPath) {
				continue
			}
			if _, exists := newState[relPath]; !exists {
				newState[relPath] = rState
			}
		}
	} else if mode == FastTwoWay {
		// Build signature -> path lookups for files that vanished from each
		// side since prev, so a "new" path elsewhere can be matched back to
		// where it came from (a rename/move). Signatures are {Size,Mtime}
		// only, so two vanished files can collide on the same signature; a
		// collision must not let either be picked arbitrarily (that risks
		// emitting a move to the wrong destination, which is data loss). If
		// a signature collides, drop it from the map entirely so the later
		// lookup simply misses and both paths safely fall through to the
		// slower-but-always-correct copy/delete path.
		leftMissingSigs := make(map[fastSignature]string)
		leftMissingCollided := make(map[fastSignature]bool)
		rightMissingSigs := make(map[fastSignature]string)
		rightMissingCollided := make(map[fastSignature]bool)

		// Iterate prev via a sorted slice, not a bare map. This loop has no
		// order-dependent side effect today - collision handling is symmetric
		// (see leftMissingCollided/rightMissingCollided below), so any visit
		// order converges on the same leftMissingSigs/rightMissingSigs - but
		// sorting costs nothing at these sizes and matches the determinism
		// this whole function is documented to guarantee (see the allPaths
		// sort a few lines below), rather than leaving that reasoning
		// unstated (docs/follow-ups.md #2).
		prevPaths := make([]string, 0, len(prev))
		for p := range prev {
			prevPaths = append(prevPaths, p)
		}
		sort.Strings(prevPaths)

		for _, path := range prevPaths {
			state := prev[path]
			if skipped.Contains(path) {
				// Ambiguous: we don't know this scan whether path is really
				// gone from left/right or just unreadable, so it must not
				// seed a move-detection candidate (that could pair it with
				// an unrelated new path and emit a wrong move) or a delete
				// (handled by the same check in pass 2 below).
				continue
			}
			sig := fastGetSig(state)
			if _, ok := left[path]; !ok {
				if leftMissingCollided[sig] {
					// already known to collide; nothing to do
				} else if _, exists := leftMissingSigs[sig]; exists {
					delete(leftMissingSigs, sig)
					leftMissingCollided[sig] = true
				} else {
					leftMissingSigs[sig] = path
				}
			}
			if _, ok := right[path]; !ok {
				if rightMissingCollided[sig] {
					// already known to collide; nothing to do
				} else if _, exists := rightMissingSigs[sig]; exists {
					delete(rightMissingSigs, sig)
					rightMissingCollided[sig] = true
				} else {
					rightMissingSigs[sig] = path
				}
			}
		}

		allPathsSet := make(map[string]bool, len(left)+len(right)+len(prev))
		for p := range left {
			allPathsSet[p] = true
		}
		for p := range right {
			allPathsSet[p] = true
		}
		for p := range prev {
			allPathsSet[p] = true
		}

		// Iterate a sorted slice, never a bare map, anywhere the classification
		// below has an order-dependent side effect. This is what makes
		// FastCompare's output deterministic: identical inputs always produce
		// an identical task list and NewState.
		allPaths := make([]string, 0, len(allPathsSet))
		for p := range allPathsSet {
			allPaths = append(allPaths, p)
		}
		sort.Strings(allPaths)

		// Pass 1: resolve every move before classifying anything else, so
		// `processedMoves` is fully populated before a delete for either side
		// of a move can be considered. This is the fix for the historical bug:
		// previously moves and deletes were decided in the same single pass
		// over a Go map, so whichever of {old path, new path} the (randomized)
		// map order visited first determined whether a spurious extra DeleteR
		// was also emitted alongside the correct MoveR/MoveL.
		processedMoves := make(map[string]bool)
		for _, p := range allPaths {
			_, prevOk := prev[p]
			if prevOk {
				continue // a move is only ever a genuinely new path (not in prev)
			}
			if skipped.Contains(p) {
				continue // unknown this scan; never a move source or destination
			}

			lState, lOk := left[p]
			rState, rOk := right[p]

			if lOk && !rOk {
				if oldPath, ok := leftMissingSigs[fastGetSig(lState)]; ok {
					// MoveR renames right's oldPath to p, so oldPath must
					// still actually be there to rename. If right has
					// independently deleted or renamed it elsewhere since
					// prev, oldPath is gone and the rename can only fail -
					// don't mark this as a move at all; let p fall through
					// to pass 2 and copy in as a new file instead (review
					// finding: a guaranteed-failing MoveR aborted the whole
					// RunFastTasks batch, including unrelated tasks).
					if _, oldExistsOnRight := right[oldPath]; oldExistsOnRight {
						tasks = append(tasks, FastTask{Type: MoveR, RelPath: p, OldRelPath: oldPath})
						newState[p] = lState
						delete(leftMissingSigs, fastGetSig(lState))
						processedMoves[oldPath] = true
						processedMoves[p] = true
					}
				}
			} else if rOk && !lOk {
				if oldPath, ok := rightMissingSigs[fastGetSig(rState)]; ok {
					// Symmetric guard for MoveL: oldPath must still exist on
					// left to rename from.
					if _, oldExistsOnLeft := left[oldPath]; oldExistsOnLeft {
						tasks = append(tasks, FastTask{Type: MoveL, RelPath: p, OldRelPath: oldPath})
						newState[p] = rState
						delete(rightMissingSigs, fastGetSig(rState))
						processedMoves[oldPath] = true
						processedMoves[p] = true
					}
				}
			}
		}

		// Pass 2: classify every remaining path (moves already fully handled
		// and skipped via processedMoves).
		for _, p := range allPaths {
			if processedMoves[p] {
				continue
			}
			if skipped.Contains(p) {
				// Unknown this scan: take no action, but preserve whatever
				// baseline prev already had (if any) so the next
				// successful scan can still compute a correct diff instead
				// of this path looking brand new.
				if prevState, ok := prev[p]; ok {
					newState[p] = prevState
				}
				continue
			}

			lState, lOk := left[p]
			rState, rOk := right[p]
			prevState, prevOk := prev[p]

			lChanged := lOk && (!prevOk || !sameFastState(lState, prevState))
			rChanged := rOk && (!prevOk || !sameFastState(rState, prevState))
			lDeleted := !lOk && prevOk
			rDeleted := !rOk && prevOk

			if lChanged && rChanged {
				// Conflict: newer wins, and the older side's edit is kept
				// as a conflict copy instead of being overwritten.
				if c := compareMtime(lState, rState); c > 0 {
					tasks = append(tasks, FastTask{Type: ConflictL2R, RelPath: p, Size: lState.Size})
					newState[p] = lState
				} else if c < 0 {
					tasks = append(tasks, FastTask{Type: ConflictR2L, RelPath: p, Size: rState.Size})
					newState[p] = rState
				} else if lState.Size == rState.Size {
					// Equal mtime AND equal size: the fast reconciler never
					// reads content, so this is the closest it can get to
					// "actually identical" - safe to baseline.
					newState[p] = lState
				}
				// Equal mtime, different size: both sides genuinely changed
				// and there is no size+mtime-only signal to break the tie -
				// this reconciler never hashes content (that's --hash's
				// job). Deliberately queue no task AND do not assign
				// newState[p]: fabricating either side as the new baseline
				// would let a later run diff the OTHER (truly unchanged
				// since now) side against that fabricated state, read it as
				// "changed", and silently overwrite the real edit it's
				// missing from (review finding "Medium 8"). Leaving p out of
				// newState means next run's prev has no entry for it either,
				// so this same ambiguous conflict re-surfaces (still as no
				// task) every run until the user resolves it manually,
				// rather than ever being silently resolved wrong.
			} else if lChanged {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: p, Size: lState.Size})
				newState[p] = lState
			} else if rChanged {
				tasks = append(tasks, FastTask{Type: CopyR2L, RelPath: p, Size: rState.Size})
				newState[p] = rState
			} else if lDeleted && !rDeleted {
				tasks = append(tasks, FastTask{Type: DeleteR, RelPath: p})
			} else if rDeleted && !lDeleted {
				tasks = append(tasks, FastTask{Type: DeleteL, RelPath: p})
			} else if !lDeleted && !rDeleted {
				newState[p] = lState
			}
		}
	}

	return FastResult{Tasks: tasks, NewState: newState}
}
