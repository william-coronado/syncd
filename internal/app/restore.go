package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	sfs "syncd/internal/fs"
)

// TrashVersion is one trashed version of a file (WIL-18).
type TrashVersion struct {
	// ID names the version: its path inside the trash, "/"-separated
	// (<day>/<root folder>/<path>[.<HHMMSS>[-N]]).
	ID string `json:"id"`
	// Day is the day it was trashed (YYYY-MM-DD); Time the time of day
	// when the same path was trashed more than once that day (the first
	// version of a day carries no time).
	Day  string `json:"day"`
	Time string `json:"time,omitempty"`
	// RootFolder is the root it came from: the root's base name and a
	// short hash of its full path (fs.RootFolder).
	RootFolder string `json:"root_folder"`
	Path       string `json:"path"`
	// StoredAs is the file's name inside the root folder when it differs
	// from Path (a same-day repeat's suffixed name). A file whose own name
	// merely looks suffixed can be named by this too.
	StoredAs string    `json:"stored_as,omitempty"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"modified"`
}

// ErrNoTrash reports that the trash directory does not exist.
var ErrNoTrash = errors.New("no trash directory")

// sameDaySuffix is what Trash appends to a name already taken that day.
var sameDaySuffix = regexp.MustCompile(`^(.+)\.(\d{6})(?:-(\d+))?$`)

// ListTrash lists the versions in trashDir, sorted by root folder, path,
// day and time. rootFolders, if any, keeps only those roots; prefix, if
// set, keeps only that path and what lies beneath it. A missing trash
// directory is ErrNoTrash.
func ListTrash(trashDir string, rootFolders []string, prefix string) ([]TrashVersion, error) {
	days, err := os.ReadDir(trashDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s", ErrNoTrash, trashDir)
	}
	if err != nil {
		return nil, err
	}
	keepRoot := map[string]bool{}
	for _, r := range rootFolders {
		keepRoot[r] = true
	}
	prefix, err = cleanRel(prefix, true)
	if err != nil {
		return nil, err
	}
	var out []TrashVersion
	for _, day := range days {
		if !day.IsDir() {
			continue
		}
		if _, err := time.Parse(sfs.TrashDayLayout, day.Name()); err != nil {
			continue
		}
		roots, err := os.ReadDir(filepath.Join(trashDir, day.Name()))
		if err != nil {
			return nil, err
		}
		for _, root := range roots {
			if !root.IsDir() || (len(keepRoot) > 0 && !keepRoot[root.Name()]) {
				continue
			}
			base := filepath.Join(trashDir, day.Name(), root.Name())
			err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return nil // pruned while listing
					}
					return err
				}
				if d.IsDir() {
					return nil
				}
				info, err := d.Info()
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return nil // symlinks, special files: never trashed files
				}
				rel, _ := filepath.Rel(base, p)
				v := TrashVersion{
					ID:  path.Join(day.Name(), root.Name(), filepath.ToSlash(rel)),
					Day: day.Name(), RootFolder: root.Name(), Path: filepath.ToSlash(rel),
					Size: info.Size(), ModTime: info.ModTime(),
				}
				// A suffixed name is a later version of the same path only
				// if that day's first version (the bare name) is beside it.
				if m := sameDaySuffix.FindStringSubmatch(d.Name()); m != nil {
					if bare, err := os.Lstat(filepath.Join(filepath.Dir(p), m[1])); err == nil && bare.Mode().IsRegular() {
						v.StoredAs = v.Path
						v.Path = path.Join(path.Dir(v.Path), m[1])
						v.Time = m[2][:2] + ":" + m[2][2:4] + ":" + m[2][4:]
						if m[3] != "" {
							v.Time += " #" + m[3]
						}
					}
				}
				if under(v.Path, prefix) || (v.StoredAs != "" && under(v.StoredAs, prefix)) {
					out = append(out, v)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.RootFolder != b.RootFolder {
			return a.RootFolder < b.RootFolder
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		return versionTimeKey(a.Time) < versionTimeKey(b.Time)
	})
	return out, nil
}

// versionTimeKey orders same-day versions: the bare first one, then by
// time, then by collision number.
func versionTimeKey(t string) string {
	if t == "" {
		return ""
	}
	hms, n, _ := strings.Cut(t, " #")
	num, _ := strconv.Atoi(n)
	return fmt.Sprintf("%s %09d", hms, num)
}

func under(p, prefix string) bool {
	return prefix == "" || p == prefix || strings.HasPrefix(p, prefix+"/")
}

// cleanRel validates a root-relative path given on the command line: it
// must not be absolute or leave the root. It is returned cleaned and
// "/"-separated ("" for the root itself, if allowEmpty).
func cleanRel(p string, allowEmpty bool) (string, error) {
	if p == "" && allowEmpty {
		return "", nil
	}
	if filepath.IsAbs(p) || strings.HasPrefix(filepath.ToSlash(p), "/") {
		return "", fmt.Errorf("--path must be relative to the root, not absolute: %s", p)
	}
	c := filepath.Clean(p)
	if c == "." && allowEmpty {
		return "", nil
	}
	if !filepath.IsLocal(c) {
		return "", fmt.Errorf("--path must name something inside the root: %s", p)
	}
	return filepath.ToSlash(c), nil
}

// TrashRootFolders are the trash folder names root may have been trashed
// under: syncd names it from the root as each command saw it (made
// absolute, or with symlinks resolved), so both are tried. A root given
// as a folder name itself (e.g. "dev-1a2b3c4d") is used as is.
func TrashRootFolders(root string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(r string) {
		if f := sfs.RootFolder(r); !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	if abs, err := filepath.Abs(root); err == nil {
		add(abs)
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			add(resolved)
		}
	}
	if !strings.ContainsRune(root, filepath.Separator) && !seen[root] {
		out = append(out, root)
	}
	return out
}

// RestoreOptions selects a trashed version and where to restore it.
type RestoreOptions struct {
	TrashDir string
	// Root and Path name the file as it was: Path relative to Root.
	Root, Path string
	// Version picks one of several versions: its ID, or a day
	// (YYYY-MM-DD) holding exactly one version of Path.
	Version string
	// To restores to this file instead of Root/Path.
	To string
	// Force replaces an existing destination file, after moving a copy of
	// it into the trash. Without it an existing destination is never
	// touched.
	Force bool
}

// RestoreResult reports a restore.
type RestoreResult struct {
	Version     TrashVersion `json:"version"`
	Destination string       `json:"destination"`
	// Replaced: an existing file was replaced (its copy is in the trash).
	Replaced bool `json:"replaced"`
}

// ErrAmbiguousVersion reports several versions matching a restore.
var ErrAmbiguousVersion = errors.New("several trashed versions match")

// ErrDestinationExists reports a restore refused to protect a file.
var ErrDestinationExists = errors.New("destination exists")

// ErrNotInTrash reports that no version of a path is in the trash.
var ErrNotInTrash = errors.New("not in the trash")

// Restore copies a trashed version back. The trash keeps its copy. The
// destination's missing parent directories are created. An existing
// destination is left alone unless opts.Force, in which case a copy of it
// goes into the trash first; a file that appears at the destination while
// restoring is never overwritten.
func Restore(opts RestoreOptions) (RestoreResult, error) {
	if opts.Root == "" || opts.Path == "" {
		return RestoreResult{}, errors.New("--root and --path are required")
	}
	rel, err := cleanRel(opts.Path, false)
	if err != nil {
		return RestoreResult{}, err
	}
	all, err := ListTrash(opts.TrashDir, TrashRootFolders(opts.Root), rel)
	if err != nil {
		if errors.Is(err, ErrNoTrash) {
			return RestoreResult{}, fmt.Errorf("%w; nothing has been trashed with this --state-dir%s", err, NetworkHint(opts.Root))
		}
		return RestoreResult{}, err
	}
	var versions []TrashVersion
	for _, v := range all {
		if v.Path == rel || v.StoredAs == rel {
			versions = append(versions, v)
		}
	}
	v, err := pickVersion(versions, opts.Version)
	if err != nil {
		if errors.Is(err, ErrNotInTrash) {
			err = fmt.Errorf("%s: %w (it was not deleted by syncd from a local disk, its day expired under --trash-days, or it was deleted with --no-trash)%s", rel, err, NetworkHint(opts.Root))
		}
		return RestoreResult{}, err
	}

	dest := opts.To
	var destRoot, destRel string
	if dest == "" {
		root, err := filepath.Abs(opts.Root)
		if err != nil {
			return RestoreResult{}, err
		}
		// A symlink to the root restores into the root it names.
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			return RestoreResult{}, fmt.Errorf("root %s is not a directory: restore with --to, or recreate the root first", root)
		}
		destRoot, destRel, dest = root, filepath.FromSlash(rel), filepath.Join(root, filepath.FromSlash(rel))
	} else {
		abs, err := filepath.Abs(dest)
		if err != nil {
			return RestoreResult{}, err
		}
		dest = abs
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return RestoreResult{}, err
		}
		destRoot, destRel = filepath.Dir(dest), filepath.Base(dest)
	}
	res := RestoreResult{Version: v, Destination: dest}

	source, err := sfs.OpenTree(opts.TrashDir)
	if err != nil {
		return res, err
	}
	defer source.Close()
	target, err := sfs.OpenTree(destRoot)
	if err != nil {
		return res, err
	}
	defer target.Close()

	existing, lerr := target.Lstat(destRel)
	present := lerr == nil
	switch {
	case present && !existing.Mode().IsRegular():
		return res, fmt.Errorf("%w: %s is not a regular file; restore with --to", ErrDestinationExists, dest)
	case present && !opts.Force:
		return res, fmt.Errorf("%w: %s (restore with --to elsewhere, or --force to replace it after keeping a copy of it in the trash)", ErrDestinationExists, dest)
	case lerr != nil && !errors.Is(lerr, os.ErrNotExist):
		return res, lerr
	}
	var check sfs.EntryCheck
	var preserve func(*sfs.Tree, string) error
	if present {
		trash := sfs.NewTrash(opts.TrashDir)
		check = func(tree *sfs.Tree, name string) error {
			info, err := tree.Lstat(name)
			if err != nil || !sfs.SameSnapshot(existing, info) {
				return fmt.Errorf("%w: %s changed while restoring; nothing was replaced", ErrDestinationExists, dest)
			}
			return nil
		}
		preserve = func(held *sfs.Tree, leaf string) error {
			return trash.PreserveFrom(held, leaf, destRoot, filepath.ToSlash(destRel))
		}
	}
	if err := sfs.CopyChecked(source, filepath.FromSlash(v.ID), target, destRel, present, check, preserve); err != nil {
		if errors.Is(err, os.ErrNotExist) && !lexists(filepath.Join(opts.TrashDir, filepath.FromSlash(v.ID))) {
			return res, fmt.Errorf("restore %s: version %s left the trash while restoring (its day expired under --trash-days?)", dest, v.ID)
		}
		if os.IsExist(err) {
			return res, fmt.Errorf("%w: %s appeared while restoring; it was left alone", ErrDestinationExists, dest)
		}
		return res, fmt.Errorf("restore %s: %w", dest, err)
	}
	res.Replaced = present
	return res, nil
}

// pickVersion selects from versions (all of one path) by want: an ID, a
// day, or "" for the only one.
func pickVersion(versions []TrashVersion, want string) (TrashVersion, error) {
	if len(versions) == 0 {
		return TrashVersion{}, ErrNotInTrash
	}
	var matches []TrashVersion
	for _, v := range versions {
		if want == "" || v.ID == want || v.Day == want {
			matches = append(matches, v)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return TrashVersion{}, fmt.Errorf("no trashed version of %s matches --version %s; versions: %s", versions[0].Path, want, versionIDs(versions))
	}
	return TrashVersion{}, fmt.Errorf("%w %s; pick one with --version: %s", ErrAmbiguousVersion, versions[0].Path, versionIDs(matches))
}

func versionIDs(vs []TrashVersion) string {
	ids := make([]string, len(vs))
	for i, v := range vs {
		ids[i] = v.ID
	}
	return strings.Join(ids, ", ")
}

func lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// NetworkHint explains, for a root on a network filesystem, why its
// deletions have no local copy.
func NetworkHint(root string) string {
	if root == "" || !sfs.OnNetworkFilesystem(root) {
		return ""
	}
	return "; " + root + " is on a network filesystem, where syncd deletes files outright without a local trash copy: look in the server's own recycle bin (on a Synology share, #recycle)"
}
