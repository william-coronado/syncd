package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pterm/pterm"

	"syncd/internal/db"
)

// legacyAdHocKeyRE matches an ad-hoc job's state key: "cli-" plus the
// job-name hash plus the root-pair hash (jobStateKey). Before WIL-12 the
// name hash came from the roots as typed; now both hashes come from the
// canonical roots, so a key whose two hashes differ was saved under some
// other spelling of the same pair (same second hash).
var legacyAdHocKeyRE = regexp.MustCompile(`^cli-[0-9a-f]{12}-[0-9a-f]{12}$`)

// configuredJobNames returns the job names in the sync config file, whose
// state an ad-hoc run must never take over. A variable so tests can stub it.
var configuredJobNames = func() (map[string]bool, error) {
	cfg, err := loadSyncConfig(syncCfgFile)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(cfg.Jobs))
	for _, j := range cfg.Jobs {
		names[j.Name] = true
	}
	return names, nil
}

// adHocStore is where one kind of ad-hoc state lives: rows in the shared
// jobs.db (fast) or one hash-<key>.db file per key (--hash).
type adHocStore interface {
	// hasState reports whether key holds a baseline (at least one file).
	hasState(ctx context.Context, key string) (bool, error)
	// olderKeys lists the keys accepted by isOlder that hold a baseline.
	olderKeys(ctx context.Context, isOlder func(string) bool) ([]string, error)
	// move makes from's baseline key's (key holds none), removing from's.
	move(ctx context.Context, from, key string) error
	// retire removes keys' state.
	retire(ctx context.Context, keys []string) error
	close()
}

// adoptAdHocState returns the state key an ad-hoc job should run with
// (WIL-12), under the pair lock:
//
//   - key holds a baseline: use it. Any state still saved under older
//     spellings of the same roots is superseded, so a real run removes it
//   - otherwise, once key's baseline became empty (every file deleted),
//     a later run would mistake key for unused and adopt that stale state.
//   - otherwise, exactly one older spelling holds a baseline: a real run
//     moves it to key; a dry run reads it in place and changes nothing.
//   - several do: none can be told to be current, so none is adopted (a
//     fresh baseline never deletes) and all are left for the user.
//
// Keys of jobs named in the config file are never treated as older
// spellings, even when shaped like one; if the config cannot be read,
// nothing is adopted or removed.
func adoptAdHocState(ctx context.Context, key string, ropts syncRunOptions) (string, error) {
	if !legacyAdHocKeyRE.MatchString(key) {
		return key, nil
	}
	named, err := configuredJobNames()
	if err != nil {
		pterm.Warning.Printf("could not read the sync config to tell its jobs apart (%v); not adopting state saved under other spellings of these roots\n", err)
		return key, nil
	}
	pairHash := key[strings.LastIndexByte(key, '-')+1:]
	isOlder := func(k string) bool {
		return k != key && legacyAdHocKeyRE.MatchString(k) && strings.HasSuffix(k, "-"+pairHash) &&
			!named[strings.TrimSuffix(k, "-"+pairHash)]
	}

	var store adHocStore
	if ropts.UseHash {
		store, err = newHashAdHocStore(key)
	} else {
		store, err = newFastAdHocStore(ropts.JobsDBPath)
	}
	if err != nil {
		return "", err
	}
	defer store.close()

	has, err := store.hasState(ctx, key)
	if err != nil {
		return "", err
	}
	older, err := store.olderKeys(ctx, isOlder)
	if err != nil {
		return "", err
	}
	if has {
		if len(older) > 0 && !ropts.DryRun {
			if err := store.retire(ctx, older); err != nil {
				return "", fmt.Errorf("remove superseded state: %w", err)
			}
		}
		return key, nil
	}
	switch len(older) {
	case 0:
		return key, nil
	case 1:
	default:
		pterm.Warning.Printf("found state for these roots saved under %d different spellings of them (%s); adopting none, so this run starts a fresh baseline\n",
			len(older), strings.Join(older, ", "))
		return key, nil
	}
	if ropts.DryRun {
		return older[0], nil
	}
	if err := store.move(ctx, older[0], key); err != nil {
		return "", err
	}
	return key, nil
}

// fastAdHocStore: rows of the shared jobs.db job_state table.
type fastAdHocStore struct {
	sqlDB *sql.DB
	repo  *db.JobStateRepo
}

func newFastAdHocStore(path string) (adHocStore, error) {
	sqlDB, err := db.Open(path)
	if err != nil {
		return nil, err
	}
	return &fastAdHocStore{sqlDB: sqlDB, repo: db.NewJobStateRepo(sqlDB)}, nil
}

func (s *fastAdHocStore) hasState(ctx context.Context, key string) (bool, error) {
	states, err := s.repo.Load(ctx, key)
	return len(states) > 0, err
}

func (s *fastAdHocStore) olderKeys(ctx context.Context, isOlder func(string) bool) ([]string, error) {
	jobs, err := s.repo.Jobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, j := range jobs {
		if isOlder(j) {
			out = append(out, j)
		}
	}
	return out, nil
}

func (s *fastAdHocStore) move(ctx context.Context, from, key string) error {
	_, err := s.repo.RenameJob(ctx, from, key)
	return err
}

func (s *fastAdHocStore) retire(ctx context.Context, keys []string) error {
	for _, k := range keys {
		if err := s.repo.Replace(ctx, k, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *fastAdHocStore) close() { _ = s.sqlDB.Close() }

// hashAdHocStore: one hash-<key>.db per key, in the state directory.
type hashAdHocStore struct {
	dir string
}

func newHashAdHocStore(key string) (adHocStore, error) {
	path, err := hashJobDBPath(key)
	if err != nil {
		return nil, err
	}
	return &hashAdHocStore{dir: filepath.Dir(path)}, nil
}

// path is key's database. Ad-hoc keys need no escaping (sanitizeJobDBName
// leaves them as they are), so the file name is "hash-" + key + ".db".
func (s *hashAdHocStore) path(key string) string {
	return filepath.Join(s.dir, "hash-"+key+".db")
}

func (s *hashAdHocStore) hasState(ctx context.Context, key string) (bool, error) {
	path := s.path(key)
	if _, err := os.Lstat(path); errors.Is(err, iofs.ErrNotExist) {
		return false, nil // never open it: that would create it
	} else if err != nil {
		return false, err
	}
	sqlDB, err := db.Open(path)
	if err != nil {
		return false, err
	}
	defer sqlDB.Close()
	n, err := db.NewManifestRepo(sqlDB).Count(ctx)
	return n > 0, err
}

func (s *hashAdHocStore) olderKeys(ctx context.Context, isOlder func(string) bool) ([]string, error) {
	// Listed, not globbed: the state directory's own path may hold glob
	// metacharacters.
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "hash-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		k := strings.TrimSuffix(strings.TrimPrefix(name, "hash-"), ".db")
		if !isOlder(k) {
			continue
		}
		has, err := s.hasState(ctx, k)
		if err != nil {
			return nil, err
		}
		if has {
			out = append(out, k)
		}
	}
	return out, nil
}

// move copies from's database to key's in one step: VACUUM INTO writes a
// complete, self-contained copy (write-ahead log included) to a temporary
// file, which one rename puts in place. Interrupted before the rename,
// nothing has changed (the temporary file is redone next time); after it,
// key holds the baseline and the next run retires from as superseded.
func (s *hashAdHocStore) move(ctx context.Context, from, key string) error {
	dst := s.path(key)
	tmp := dst + ".adopt-tmp"
	if err := removeDBFiles(tmp); err != nil {
		return err
	}
	src, err := db.Open(s.path(from))
	if err != nil {
		return err
	}
	_, err = src.ExecContext(ctx, `VACUUM INTO ?`, tmp)
	if cerr := src.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		_ = removeDBFiles(tmp)
		return fmt.Errorf("copy %s: %w", s.path(from), err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	// key's own database, if any, holds no baseline (hasState said so);
	// its sidecars must not be paired with the copied file.
	if err := removeDBFiles(dst); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("put %s in place: %w", dst, err)
	}
	return removeDBFiles(s.path(from))
}

func (s *hashAdHocStore) retire(_ context.Context, keys []string) error {
	for _, k := range keys {
		if err := removeDBFiles(s.path(k)); err != nil {
			return err
		}
	}
	return nil
}

func (s *hashAdHocStore) close() {}

// removeDBFiles removes a SQLite database and its sidecar files; missing
// ones are fine.
func removeDBFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, iofs.ErrNotExist) {
			return err
		}
	}
	return nil
}
