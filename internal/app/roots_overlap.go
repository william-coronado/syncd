package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// rootsOverlap reports whether a and b denote the same directory, or one is
// nested inside the other. sync (validateRoots), watch (RunWatch) and init
// (RunInit) all refuse such a pair before creating anything: scanning a
// destination that lives inside its own source scans the same files twice
// under different relative-path keys (e.g. --left /data --right
// /data/backup: a file under backup/ is keyed "backup/foo" from the left
// scan but "foo" from the right scan), so a reconciler sees no
// correspondence between them and treats one side's real files as
// extraneous on the other - mirror would then delete them, and every run
// would nest another copy of the source inside itself.
//
// Containment is decided by directory identity (os.SameFile), not by
// comparing path strings (WIL-7). On a case-insensitive volume - the macOS
// default, and SMB shares - "testcase/backup" is inside "TestCase", which
// no string comparison sees; identity also catches two spellings of one
// directory through symlinks or bind mounts. It does not see a root that
// sits under a bind mount of a directory inside the other root: the walk up
// from it follows the mount's own path, never the other root's (see
// docs/follow-ups.md). A root that does not exist yet
// (an auto-created destination, two-way's roots on a first run) is located
// by its deepest existing ancestor plus the names still to be created; see
// rootContains.
//
// It only reads the filesystem: it runs for --dry-run too.
func rootsOverlap(a, b string) (bool, error) {
	locA, err := locateRoot(a)
	if err != nil {
		return false, err
	}
	locB, err := locateRoot(b)
	if err != nil {
		return false, err
	}
	if inside, err := rootContains(locA, locB); err != nil || inside {
		return inside, err
	}
	return rootContains(locB, locA)
}

// rootLocation is a root path split into its deepest existing ancestor (the
// path itself when it exists), absolute and with symlinks resolved, and the
// names below that ancestor that do not exist yet, outermost first.
type rootLocation struct {
	existing string
	missing  []string
}

func locateRoot(p string) (rootLocation, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return rootLocation{}, fmt.Errorf("resolve %s: %w", p, err)
	}
	var missing []string
	for cur := abs; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return rootLocation{existing: resolved, missing: missing}, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return rootLocation{existing: cur, missing: missing}, nil
		}
		missing = append([]string{filepath.Base(cur)}, missing...)
		cur = parent
	}
}

// rootContains reports whether child is parent itself or lies inside it.
//
// It walks up from child's deepest existing directory looking for parent's
// deepest existing directory by identity. If parent exists, finding it is
// the answer. If parent does not exist yet, child is inside it only if child
// continues from that same directory with the same not-yet-existing names:
// an existing directory there cannot be parent's first missing name, which
// by definition does not exist. Those names are compared the way the
// directory's volume would look them up (sameEntryName).
func rootContains(parent, child rootLocation) (bool, error) {
	parentInfo, err := os.Stat(parent.existing)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", parent.existing, err)
	}
	var below []string // existing names between the match and child.existing
	for cur := child.existing; ; {
		info, err := os.Stat(cur)
		if err != nil {
			return false, fmt.Errorf("stat %s: %w", cur, err)
		}
		if os.SameFile(info, parentInfo) {
			break
		}
		up := filepath.Dir(cur)
		if up == cur {
			return false, nil
		}
		below = append([]string{filepath.Base(cur)}, below...)
		cur = up
	}
	if len(parent.missing) == 0 {
		return true, nil
	}
	if len(below) > 0 || len(child.missing) < len(parent.missing) {
		return false, nil
	}
	insensitive := caseInsensitiveDir(parent.existing)
	for i, name := range parent.missing {
		if !sameEntryName(name, child.missing[i], insensitive) {
			return false, nil
		}
	}
	return true, nil
}

// sameEntryName reports whether two names not yet created in one directory
// would name the same entry. Names are compared after NFC normalization -
// APFS and SMB ignore the NFC/NFD difference - and, when the directory's
// volume ignores case, under both simple and full Unicode case folding (so
// "ß" matches "ss"). Where the volume draws a finer line than this, two
// names are treated as one, which can only refuse a pair, never let a
// nested one through.
func sameEntryName(a, b string, caseInsensitive bool) bool {
	a, b = norm.NFC.String(a), norm.NFC.String(b)
	if a == b {
		return true
	}
	if !caseInsensitive {
		return false
	}
	return strings.EqualFold(a, b) || cases.Fold().String(a) == cases.Fold().String(b)
}

// caseInsensitiveDir reports whether dir's volume looks names up without
// regard to case. It only reads: it must not create a probe entry, since
// this runs for --dry-run and on remote shares.
//
// It looks up an existing name under its case-flipped spelling: finding
// nothing, or a different entry, means the volume tells case apart; finding
// the same entry means it does not - unless that entry is a file with more
// than one link, since "Foo" and "foo" may be two hard links to one file on
// a case-sensitive volume (directories cannot be hard-linked). Names are
// taken first from dir's own entries, which live on dir's volume, then from
// dir and its ancestors while they are on the same device (a name belongs
// to its parent directory's volume). Only when nothing answers does it
// return true, the answer that can only refuse a pair.
func caseInsensitiveDir(dir string) bool {
	if answer, ok := probeEntries(dir); ok {
		return answer
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return true
	}
	dev, ok := deviceOf(dirInfo)
	for cur := dir; ok; {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		parentInfo, err := os.Stat(parent)
		if err != nil {
			break
		}
		if pdev, pok := deviceOf(parentInfo); !pok || pdev != dev {
			break
		}
		if answer, ok := probeName(parent, filepath.Base(cur)); ok {
			return answer
		}
		cur = parent
	}
	return true
}

// probeEntries runs probeName over dir's own entries until one answers.
func probeEntries(dir string) (insensitive, ok bool) {
	f, err := os.Open(dir)
	if err != nil {
		return false, false
	}
	defer f.Close()
	for {
		entries, readErr := f.ReadDir(64)
		for _, e := range entries {
			if answer, ok := probeName(dir, e.Name()); ok {
				return answer, true
			}
		}
		if readErr != nil {
			return false, false
		}
	}
}

// probeName looks up dir/name under its case-flipped spelling. ok is false
// when that says nothing about the volume: the name has no letter to flip,
// a lookup failed for another reason than "not there", or both spellings
// reach one file with several hard links.
func probeName(dir, name string) (insensitive, ok bool) {
	flipped := flipCase(name)
	if flipped == name {
		return false, false
	}
	orig, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return false, false
	}
	other, err := os.Lstat(filepath.Join(dir, flipped))
	if errors.Is(err, os.ErrNotExist) {
		return false, true
	}
	if err != nil {
		return false, false
	}
	if !os.SameFile(orig, other) {
		return false, true
	}
	if orig.IsDir() {
		return true, true
	}
	if links, known := linkCount(orig); known && links == 1 {
		return true, true
	}
	return false, false
}

func deviceOf(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

func linkCount(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Nlink), true
}

// flipCase swaps upper- and lower-case letters in s.
func flipCase(s string) string {
	return strings.Map(func(r rune) rune {
		if u := unicode.ToUpper(r); u != r {
			return u
		}
		return unicode.ToLower(r)
	}, s)
}
