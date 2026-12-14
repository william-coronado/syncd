package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"syncd/internal/fs"
)

// ErrVerifyDifferences is returned (wrapped) by a verify that found a path
// on only one side or with different content on each side.
var ErrVerifyDifferences = errors.New("trees differ")

// ErrVerifyUnreadable is returned (wrapped) by a verify that found no
// difference but could not read every path, so it cannot vouch for them.
var ErrVerifyUnreadable = errors.New("some paths could not be read")

// VerifyOptions configures Verify.
type VerifyOptions struct {
	Left, Right string
	// StateDir is syncd's state directory: reserved inside either root
	// (see ReservedStatePaths), so a verify of a tree that holds it does
	// not report the live database and logs. "" reserves nothing.
	StateDir string
	// ExtraStateDirs are further state directories to leave out, such as
	// a watch daemon's --state-dir.
	ExtraStateDirs []string
	// Progress, if set, is told how many files each side has hashed so far.
	Progress VerifyProgressFunc
}

// VerifyProgressFunc receives Verify's progress: side is "left" or
// "right", scanned the files hashed there so far, done true once.
type VerifyProgressFunc func(side string, scanned int, done bool)

// VerifyIssue is a path verify could not compare.
type VerifyIssue struct {
	Side   string `json:"side"` // "left" or "right"
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// VerifyReport is what Verify found. Paths are root-relative, "/"-separated
// and sorted.
type VerifyReport struct {
	Left  string `json:"left"`
	Right string `json:"right"`
	// Compared counts files present on both sides; Identical those with the
	// same BLAKE3 hash.
	Compared  int `json:"compared"`
	Identical int `json:"identical"`
	// OnlyLeft and OnlyRight are files missing from the other side.
	OnlyLeft  []string `json:"only_left"`
	OnlyRight []string `json:"only_right"`
	// Mismatched are files on both sides whose content differs.
	Mismatched []string `json:"mismatched"`
	// Unreadable are entries that could not be stat'ed, listed or hashed:
	// verify cannot vouch for them (or, for a directory, for anything
	// beneath it).
	Unreadable []VerifyIssue `json:"unreadable"`
	// Skipped are entries syncd never syncs (symlinks, devices, sockets,
	// FIFOs, syncd's held entries): reported, but not a difference.
	Skipped []VerifyIssue `json:"skipped"`
}

// Differences reports whether r found a missing or mismatched file.
func (r VerifyReport) Differences() bool {
	return len(r.OnlyLeft)+len(r.OnlyRight)+len(r.Mismatched) > 0
}

// Err is the error matching r's outcome: nil when the trees are identical,
// ErrVerifyDifferences when they differ (even if some paths were also
// unreadable), else ErrVerifyUnreadable when something could not be read.
func (r VerifyReport) Err() error {
	switch {
	case r.Differences():
		return fmt.Errorf("verify: %w: %d only on left, %d only on right, %d with different content", ErrVerifyDifferences, len(r.OnlyLeft), len(r.OnlyRight), len(r.Mismatched))
	case len(r.Unreadable) > 0:
		return fmt.Errorf("verify: %w: %d path(s)", ErrVerifyUnreadable, len(r.Unreadable))
	}
	return nil
}

// Verify compares the content of two trees, read-only (WIL-17): every file
// on both sides is hashed with BLAKE3 (fs.HashAlways), so an edit that kept
// its size and modification time is still found. It follows the same rules
// as a sync - the left root's .syncdignore and built-in ignores, applied to
// both sides, plus reserved state paths - and keys paths the same way (NFC).
//
// It changes nothing: no file is written, moved or deleted, it opens no
// sync database (so no baseline changes), takes no lock, and never touches
// the trash. Running it alongside a watch daemon is safe, but a file the
// daemon is copying at that moment can show up as a difference.
//
// The result is not a point-in-time snapshot: each file is read once,
// while the trees may be changing. A file edited on both sides during the
// run can be reported identical, having been read before the edit on one
// side and after it on the other. Verify trees that are at rest.
//
// A missing or unmounted root, overlapping roots, or a scan that fails as a
// whole return an error and no report.
func Verify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	for _, side := range []struct{ path, label string }{{opts.Left, "left"}, {opts.Right, "right"}} {
		if side.path == "" {
			return VerifyReport{}, fmt.Errorf("--%s is required", side.label)
		}
		if err := requireMounted(side.path, side.label); err != nil {
			return VerifyReport{}, err
		}
		if err := requireExistingDir(side.path, side.label); err != nil {
			return VerifyReport{}, err
		}
	}
	overlap, err := rootsOverlap(opts.Left, opts.Right)
	if err != nil {
		return VerifyReport{}, fmt.Errorf("resolve roots: %w", err)
	}
	if overlap {
		return VerifyReport{}, fmt.Errorf("left and right must not be the same directory or nested inside one another: %s, %s", opts.Left, opts.Right)
	}
	var stateDirs []string
	for _, d := range append([]string{opts.StateDir}, opts.ExtraStateDirs...) {
		if d != "" {
			stateDirs = append(stateDirs, d)
		}
	}
	reserved, err := ReservedStatePaths([]string{opts.Left, opts.Right}, stateDirs, nil)
	if err != nil {
		return VerifyReport{}, err
	}

	left, err := fs.OpenTree(opts.Left)
	if err != nil {
		return VerifyReport{}, err
	}
	defer left.Close()
	right, err := fs.OpenTree(opts.Right)
	if err != nil {
		return VerifyReport{}, err
	}
	defer right.Close()
	matcher, err := left.LoadIgnoreMatcher()
	if err != nil {
		return VerifyReport{}, err
	}
	matcher.Reserve(reserved...)

	type scanned struct {
		res fs.ScanResult
		err error
	}
	scan := func(tree *fs.Tree, side string) <-chan scanned {
		ch := make(chan scanned, 1)
		var progress fs.ScanProgressFunc
		if opts.Progress != nil {
			progress = func(n int, done bool) { opts.Progress(side, n, done) }
		}
		go func() {
			// No manifest: nothing is cached, every file is hashed. Names
			// are not checked against SMB's rules - a name the share
			// cannot hold is simply missing there.
			res, err := tree.Scan(ctx, ".", nil, false, matcher, fs.HashAlways, progress)
			ch <- scanned{res, err}
		}()
		return ch
	}
	lc, rc := scan(left, "left"), scan(right, "right")
	ls, rs := <-lc, <-rc
	if ls.err != nil {
		return VerifyReport{}, fmt.Errorf("scan left: %w", ls.err)
	}
	if rs.err != nil {
		return VerifyReport{}, fmt.Errorf("scan right: %w", rs.err)
	}
	// A share unmounted after the check above leaves its empty mount
	// point behind, which scans as an empty tree: refuse rather than
	// report every file as missing.
	for _, side := range []struct{ path, label string }{{opts.Left, "left"}, {opts.Right, "right"}} {
		if err := requireMounted(side.path, side.label); err != nil {
			return VerifyReport{}, err
		}
	}
	return compareVerified(opts.Left, opts.Right, ls.res, rs.res), nil
}

// compareVerified builds a VerifyReport from two HashAlways scans.
func compareVerified(leftRoot, rightRoot string, l, r fs.ScanResult) VerifyReport {
	rep := VerifyReport{
		Left: leftRoot, Right: rightRoot,
		OnlyLeft: []string{}, OnlyRight: []string{}, Mismatched: []string{},
		Unreadable: []VerifyIssue{}, Skipped: []VerifyIssue{},
	}
	unknownL := issueSet(l)
	unknownR := issueSet(r)
	for p, lf := range l.Files {
		rf, ok := r.Files[p]
		switch {
		case ok:
			rep.Compared++
			if lf.Size == rf.Size && lf.Hash == rf.Hash {
				rep.Identical++
			} else {
				rep.Mismatched = append(rep.Mismatched, p)
			}
		case !unknownR.covers(p):
			rep.OnlyLeft = append(rep.OnlyLeft, p)
		}
	}
	for p := range r.Files {
		if _, ok := l.Files[p]; !ok && !unknownL.covers(p) {
			rep.OnlyRight = append(rep.OnlyRight, p)
		}
	}
	for _, side := range []struct {
		name string
		res  fs.ScanResult
	}{{"left", l}, {"right", r}} {
		for _, is := range side.res.Issues {
			vi := VerifyIssue{Side: side.name, Path: is.Path, Reason: is.Reason}
			if unreadableIssue(is.Reason) {
				rep.Unreadable = append(rep.Unreadable, vi)
			} else {
				rep.Skipped = append(rep.Skipped, vi)
			}
		}
	}
	sort.Strings(rep.OnlyLeft)
	sort.Strings(rep.OnlyRight)
	sort.Strings(rep.Mismatched)
	for _, list := range [][]VerifyIssue{rep.Unreadable, rep.Skipped} {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Path != list[j].Path {
				return list[i].Path < list[j].Path
			}
			return list[i].Side < list[j].Side
		})
	}
	return rep
}

// unreadableIssue tells a scan issue that hides content verify should have
// checked from an entry syncd never syncs (a symlink or special file),
// whose absence on the other side is expected. A syncd held entry counts
// as unreadable: it is an operation in flight, or an original retained
// after one failed, so verify cannot vouch for the path it belongs to.
func unreadableIssue(reason string) bool {
	switch reason {
	case "symlink not supported", "not a regular file":
		return false
	}
	return true
}

// verifyUnknown is the set of paths one side's scan could not see into.
type verifyUnknown struct {
	exact map[string]struct{}
	dirs  []string
}

func issueSet(res fs.ScanResult) verifyUnknown {
	u := verifyUnknown{exact: res.Skipped}
	for d := range res.SkippedDirs {
		u.dirs = append(u.dirs, d)
	}
	return u
}

// covers reports whether p is a path the scan skipped, or lies beneath a
// directory it could not read: its absence there is unknown, not missing.
func (u verifyUnknown) covers(p string) bool {
	if _, ok := u.exact[p]; ok {
		return true
	}
	for _, d := range u.dirs {
		if strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// UnreadableScanIssue reports whether a scan issue's reason hides content
// (a stat, list or hash failure, or a held entry) rather than naming an
// entry syncd never syncs (a symlink or special file).
func UnreadableScanIssue(reason string) bool { return unreadableIssue(reason) }
