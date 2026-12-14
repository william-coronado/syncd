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
	// Unresolved lists, sorted, the two-way paths changed on both sides
	// with the same modification time and different sizes (WIL-11). They
	// get no task and no baseline - size+mtime cannot pick a winner - and
	// the caller must report them rather than call the run clean.
	Unresolved []string
}

type fastSignature struct {
	Size  int64
	Mtime int64
}

// fastGetSig buckets move-detection candidates by size plus whole seconds.
// It is only the coarse key: matchMove then requires the same time at the
// trees' shared precision, so files in the same second are told apart.
func fastGetSig(s db.JobFileState) fastSignature {
	return fastSignature{Size: s.Size, Mtime: s.Mtime}
}

// matchMove returns the one vanished path (from missing, keyed by
// fastGetSig, states in prev) that state can be a rename of: the same size
// and the same time at precision g (compareMtime; a rename keeps the
// mtime). None or several matching - ambiguous - is no match, and both
// sides fall through to copy+delete, which is always correct; picking one
// arbitrarily could move the wrong file (review of #17: the whole-second
// key alone took a new file for a vanished one that merely shared its size
// and second).
func matchMove(missing map[fastSignature][]string, prev map[string]db.JobFileState, state db.JobFileState, g int64) (string, bool) {
	found := ""
	for _, cand := range missing[fastGetSig(state)] {
		if sameFastState(prev[cand], state, g) {
			if found != "" {
				return "", false
			}
			found = cand
		}
	}
	return found, found != ""
}

// dropCandidate removes path from missing once a move has claimed it.
func dropCandidate(missing map[fastSignature][]string, sig fastSignature, path string) {
	list := missing[sig]
	for i, p := range list {
		if p == path {
			missing[sig] = append(list[:i:i], list[i+1:]...)
			return
		}
	}
}

// sameFastState reports whether a and b have the same size and the same
// modification time to within precision g (compareMtime).
func sameFastState(a, b db.JobFileState, g int64) bool {
	return a.Size == b.Size && compareMtime(a, b, g) == 0
}

// compareMtime orders two modification times (-1, 0, +1), treating times
// less than g nanoseconds apart as equal (WIL-8). Whole seconds lost
// sub-second edits: an older source and a destination edited 800 ms later
// looked equally old. Full nanoseconds would see every copy as changed,
// since a copy keeps the source's mtime only to the destination
// filesystem's precision - 100 ns on SMB/NTFS, 10 ms on exFAT, whole
// seconds on HFS+, two seconds on FAT, rounded down or up. g is that
// precision for the pair of trees being compared (comparePrecision), and a
// tolerance rather than a floor, so a time rounded up still matches.
//
// Whole seconds decide first when they are further apart than any
// precision; Nsec is the sub-second part on its own, so this never depends
// on time.UnixNano(), which cannot represent times outside roughly
// 1678-2262. A state without a sub-second part (a job_state row an older
// syncd wrote) is compared at whole seconds, as syncd always did.
func compareMtime(a, b db.JobFileState, g int64) int {
	if !a.HasNsec || !b.HasNsec {
		return cmp.Compare(a.Mtime, b.Mtime)
	}
	if ds := a.Mtime - b.Mtime; ds > 2 || ds < -2 {
		return cmp.Compare(a.Mtime, b.Mtime)
	}
	d := (a.Mtime-b.Mtime)*1_000_000_000 + (a.Nsec - b.Nsec)
	if d > -g && d < g {
		return 0
	}
	return cmp.Compare(d, 0)
}

// fatPrecision is the coarsest timestamp precision considered: FAT's two
// seconds.
const fatPrecision = 2_000_000_000

// treePrecision is the timestamp precision files shows: the finest one any
// of its times carries, from 1 ns up to FAT's 2 s. A single time cannot
// tell a precise filesystem from a coarse one - on a nanosecond filesystem
// a time may still happen to end in zeros, or have been set to a round
// value by an extractor - but one tree read as a whole can: a nanosecond
// filesystem shows nanoseconds on practically every file it wrote, while a
// coarse one never does. A tree with no sub-second information reads as
// 1 ns; its times are compared at whole seconds anyway.
func treePrecision(files map[string]db.JobFileState) int64 {
	p, seen := int64(fatPrecision), false
	for _, s := range files {
		if !s.HasNsec {
			continue
		}
		seen = true
		if p = min(p, timePrecision(s)); p == 1 {
			break
		}
	}
	if !seen {
		return 1
	}
	return p
}

// timePrecision is the coarsest precision s's time is consistent with:
// the largest power of ten up to a second that divides its nanoseconds, or
// two seconds for an even whole second.
func timePrecision(s db.JobFileState) int64 {
	if s.Nsec == 0 {
		if s.Mtime%2 == 0 {
			return fatPrecision
		}
		return 1_000_000_000
	}
	g := int64(1)
	for g < 1_000_000_000 && s.Nsec%(g*10) == 0 {
		g *= 10
	}
	return g
}

// comparePrecision is the precision two trees can be compared at: the
// coarser of the two. A time copied from one to the other keeps only that.
func comparePrecision(left, right map[string]db.JobFileState) int64 {
	return max(treePrecision(left), treePrecision(right))
}

// FastCompare analyzes the state of both folders and returns a list of
// required sync tasks. This is a direct port of file_sync_util's
// internal/sync.Compare, with FileState{Size,ModTime} swapped for
// db.JobFileState{Size,Mtime,Nsec} (times compared by compareMtime). prev is the previous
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
	var unresolved []string
	var tasks []FastTask
	newState := make(map[string]db.JobFileState)
	// One precision for every comparison in this run, cross-side or
	// against prev (whose states came from these same two trees).
	g := comparePrecision(left, right)

	if mode == FastMirror {
		for relPath, lState := range left {
			if skipped.Contains(relPath) {
				continue
			}
			newState[relPath] = lState
			rState, rExists := right[relPath]
			if !rExists {
				tasks = append(tasks, FastTask{Type: CopyL2R, RelPath: relPath, Size: lState.Size})
			} else if !sameFastState(lState, rState, g) {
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
			} else if c := compareMtime(lState, rState, g); c > 0 || (c == 0 && lState.Size != rState.Size) {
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
		// Collect, per side, the files that vanished since prev, bucketed by
		// size + whole seconds, so a "new" path elsewhere can be matched back
		// to where it came from (a rename/move). matchMove picks a candidate
		// only if exactly one in the bucket has the same time at the trees'
		// shared precision; an ambiguous match must never be resolved
		// arbitrarily (a move to the wrong destination is data loss), so
		// both paths then fall through to the slower-but-always-correct
		// copy/delete path.
		leftMissing := make(map[fastSignature][]string)
		rightMissing := make(map[fastSignature][]string)

		// Iterate prev via a sorted slice, not a bare map, so each bucket's
		// order - and so FastCompare's output - is deterministic
		// (docs/follow-ups.md #2).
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
				leftMissing[sig] = append(leftMissing[sig], path)
			}
			if _, ok := right[path]; !ok {
				rightMissing[sig] = append(rightMissing[sig], path)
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
				if oldPath, ok := matchMove(leftMissing, prev, lState, g); ok {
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
						dropCandidate(leftMissing, fastGetSig(lState), oldPath)
						processedMoves[oldPath] = true
						processedMoves[p] = true
					}
				}
			} else if rOk && !lOk {
				if oldPath, ok := matchMove(rightMissing, prev, rState, g); ok {
					// Symmetric guard for MoveL: oldPath must still exist on
					// left to rename from.
					if _, oldExistsOnLeft := left[oldPath]; oldExistsOnLeft {
						tasks = append(tasks, FastTask{Type: MoveL, RelPath: p, OldRelPath: oldPath})
						newState[p] = rState
						dropCandidate(rightMissing, fastGetSig(rState), oldPath)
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

			lChanged := lOk && (!prevOk || !sameFastState(lState, prevState, g))
			rChanged := rOk && (!prevOk || !sameFastState(rState, prevState, g))
			lDeleted := !lOk && prevOk
			rDeleted := !rOk && prevOk

			if lChanged && rChanged {
				// Conflict: newer wins, and the older side's edit is kept
				// as a conflict copy instead of being overwritten.
				if c := compareMtime(lState, rState, g); c > 0 {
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
				} else {
					unresolved = append(unresolved, p)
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
				// rather than ever being silently resolved wrong. It is
				// listed in Unresolved so the run reports it (WIL-11).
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

	return FastResult{Tasks: tasks, NewState: newState, Unresolved: unresolved}
}
