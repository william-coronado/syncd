package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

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
// directory through symlinks or bind mounts. A root that does not exist yet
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
// APFS and SMB ignore the NFC/NFD difference; on a volume that does not, two
// such names are treated as one, which can only refuse a pair, never let a
// nested one through - and without regard to case when the directory's
// volume ignores case.
func sameEntryName(a, b string, caseInsensitive bool) bool {
	a, b = norm.NFC.String(a), norm.NFC.String(b)
	return a == b || (caseInsensitive && strings.EqualFold(a, b))
}

// caseInsensitiveDir reports whether dir's volume looks names up without
// regard to case, by looking up one of dir's own entries (which live on
// dir's volume, unlike dir's name, which belongs to its parent's) under its
// case-flipped spelling. It only reads: it must not create a probe entry,
// since this runs for --dry-run and on remote shares. When it cannot tell -
// no entry with a letter in its name - it answers true, the answer that can
// only refuse a pair.
func caseInsensitiveDir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return true
	}
	defer f.Close()
	for {
		entries, readErr := f.ReadDir(64)
		for _, e := range entries {
			name := e.Name()
			flipped := flipCase(name)
			if flipped == name {
				continue
			}
			orig, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			other, err := os.Lstat(filepath.Join(dir, flipped))
			if errors.Is(err, os.ErrNotExist) {
				return false
			}
			if err != nil {
				continue
			}
			return os.SameFile(orig, other)
		}
		if readErr != nil {
			return true
		}
	}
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
