package app

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/text/unicode/norm"

	"syncd/internal/fs"
)

// DefaultStateDir is the state directory every syncd command uses unless
// watch is given --state-dir: ~/.local/state/syncd. "" if the home
// directory cannot be resolved.
func DefaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "syncd")
}

// SQLiteFiles returns db plus the sidecar files SQLite may create beside it
// (rollback journal, WAL and shared-memory index).
func SQLiteFiles(db string) []string {
	if db == "" {
		return nil
	}
	return []string{db, db + "-journal", db + "-wal", db + "-shm"}
}

// ReservedStatePaths keeps syncd's own state out of a sync (WIL-19). When a
// root contains a state location - the whole home directory as a root holds
// ~/.local/state/syncd - its live database, logs, locks and trash would
// otherwise be scanned and copied to the peer, and on the next cycle the
// peer's copies would come back.
//
// stateDirs are directories that belong to syncd entirely; stateFiles are
// individual files (an explicit --db-path, --log-path or --lock-path may
// sit anywhere). For each location inside either root it returns that
// location relative to the root, for fs.IgnoreMatcher.Reserve. The same
// list is applied to both scans, as every ignore rule is: a path reserved
// because it is under the local root is excluded on the remote side too,
// so an old copy there is left alone rather than downloaded into the live
// state directory or deleted. A path that is reserved but was tracked
// before reads as gone from both sides, which the engines plan as a no-op,
// never a delete.
//
// Containment is decided by directory identity (as rootsOverlap does), so
// a different spelling of the same directory - case on a case-insensitive
// volume, a symlinked ancestor - is still found, and a path that does not
// exist yet (a database not created so far) is located by its deepest
// existing ancestor. A state path that is a symlink reserves both the
// entry and its target (see stateLocations). Only the location itself is
// reserved: a sibling with a similar name (".local/state/syncd-old") still
// syncs. If either root's volume ignores case, every reservation does too,
// since the list is shared by both scans.
//
// Reserving a path on both sides also excludes whatever the peer holds at
// that relative path, even if it is not a copy of syncd's state. That is
// deliberate: excluded on one side only, the peer's file would look new and
// be copied over the live state file.
//
// It refuses a configuration it cannot make safe: a root that is a state
// directory or lies inside one, since excluding the state would exclude
// the whole tree.
func ReservedStatePaths(roots, stateDirs, stateFiles []string) ([]fs.ReservedPath, error) {
	var rootLocs []rootLocation
	// One list serves both scans, so a reservation must match on either
	// side: if either root's volume ignores case, a differently cased copy
	// there is the same path, and every reservation matches without case.
	insensitive := false
	for _, root := range roots {
		if root == "" {
			continue
		}
		loc, err := locateRoot(root)
		if err != nil {
			return nil, err
		}
		rootLocs = append(rootLocs, loc)
		if caseInsensitiveDir(loc.existing) {
			insensitive = true
		}
	}

	var out []fs.ReservedPath
	seen := map[string]bool{}
	for i, p := range append(append([]string(nil), stateDirs...), stateFiles...) {
		if p == "" {
			continue
		}
		isDir := i < len(stateDirs)
		locs, err := stateLocations(p)
		if err != nil {
			return nil, err
		}
		for ri, rootLoc := range rootLocs {
			for _, loc := range locs {
				if isDir {
					inside, err := rootContains(loc, rootLoc)
					if err != nil {
						return nil, err
					}
					if inside {
						return nil, fmt.Errorf("sync root %s is syncd's state directory %s or lies inside it; choose another root or a different --state-dir", roots[ri], p)
					}
				}
				rel, inside, err := relativeWithin(rootLoc, loc)
				if err != nil {
					return nil, err
				}
				if !inside {
					continue
				}
				if len(rel) == 0 {
					// Only a directory can be a root, and rootContains
					// caught that above.
					return nil, fmt.Errorf("sync root %s is a syncd state location", roots[ri])
				}
				rp := norm.NFC.String(path.Join(rel...))
				if !seen[rp] {
					seen[rp] = true
					out = append(out, fs.ReservedPath{Path: rp, CaseInsensitive: insensitive})
				}
			}
		}
	}
	return withoutNested(out), nil
}

// stateLocations locates state path p twice when it is (or ends in) a
// symlink: as the entry itself, with only its parent directories resolved,
// and as the file it points to. Both are syncd's: log rotation renames the
// entry to ".old" and creates a regular file under its name, so reserving
// only the target would leave the live log unreserved after the first
// rotation.
func stateLocations(p string) ([]rootLocation, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", p, err)
	}
	target, err := locateRoot(abs)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(abs); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return []rootLocation{target}, nil
	}
	parent, err := locateRoot(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	entry := rootLocation{existing: parent.existing, missing: append(append([]string(nil), parent.missing...), filepath.Base(abs))}
	return []rootLocation{entry, target}, nil
}

// withoutNested drops each reserved path that lies beneath another one
// (the state files inside a reserved state directory): reserving the
// directory already covers them.
func withoutNested(rs []fs.ReservedPath) []fs.ReservedPath {
	var out []fs.ReservedPath
	for _, r := range rs {
		nested := false
		for _, o := range rs {
			if o.Path != r.Path && strings.HasPrefix(r.Path, o.Path+"/") {
				nested = true
				break
			}
		}
		if !nested {
			out = append(out, r)
		}
	}
	return out
}

// relativeWithin reports whether child is parent or lies inside it and, if
// so, the names that lead from parent to child (none when they are the
// same). It is rootContains with the path kept: see there for how a
// location that does not exist yet is handled.
func relativeWithin(parent, child rootLocation) (rel []string, inside bool, err error) {
	parentInfo, err := os.Stat(parent.existing)
	if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", parent.existing, err)
	}
	var below []string // existing names between the match and child.existing
	for cur := child.existing; ; {
		info, err := os.Stat(cur)
		if err != nil {
			return nil, false, fmt.Errorf("stat %s: %w", cur, err)
		}
		if os.SameFile(info, parentInfo) {
			break
		}
		up := filepath.Dir(cur)
		if up == cur {
			return nil, false, nil
		}
		below = append([]string{filepath.Base(cur)}, below...)
		cur = up
	}
	if len(parent.missing) == 0 {
		return append(below, child.missing...), true, nil
	}
	if len(below) > 0 || len(child.missing) < len(parent.missing) {
		return nil, false, nil
	}
	insensitive := caseInsensitiveDir(parent.existing)
	for i, name := range parent.missing {
		if !sameEntryName(name, child.missing[i], insensitive) {
			return nil, false, nil
		}
	}
	return append([]string(nil), child.missing[len(parent.missing):]...), true, nil
}

// reservedList formats reserved paths for a log line.
func reservedList(reserved []fs.ReservedPath) string {
	names := make([]string, len(reserved))
	for i, r := range reserved {
		names[i] = r.Path
	}
	return strings.Join(names, ", ")
}
