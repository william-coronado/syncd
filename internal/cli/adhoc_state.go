package cli

import (
	"context"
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

// adoptAdHocState returns the state key an ad-hoc job should run with
// (WIL-12). If key has no state yet but exactly one key saved under
// another spelling of the same roots does, a real run moves that state to
// key, and a dry run reads it in place (it changes nothing). Several such
// keys cannot be told apart, so none is adopted: a fresh baseline never
// deletes.
func adoptAdHocState(ctx context.Context, key string, ropts syncRunOptions) (string, error) {
	if !legacyAdHocKeyRE.MatchString(key) {
		return key, nil
	}
	pairHash := key[strings.LastIndexByte(key, '-')+1:]
	isOlder := func(k string) bool {
		return k != key && legacyAdHocKeyRE.MatchString(k) && strings.HasSuffix(k, "-"+pairHash)
	}
	if ropts.UseHash {
		return adoptHashState(key, pairHash, isOlder, ropts.DryRun)
	}
	return adoptFastState(ctx, key, isOlder, ropts)
}

func adoptFastState(ctx context.Context, key string, isOlder func(string) bool, ropts syncRunOptions) (string, error) {
	sqlDB, err := db.Open(ropts.JobsDBPath)
	if err != nil {
		return "", err
	}
	defer sqlDB.Close()
	repo := db.NewJobStateRepo(sqlDB)
	jobs, err := repo.Jobs(ctx)
	if err != nil {
		return "", err
	}
	var older []string
	for _, j := range jobs {
		if j == key {
			return key, nil
		}
		if isOlder(j) {
			older = append(older, j)
		}
	}
	from, ok := pickOlderState(older)
	if !ok || ropts.DryRun {
		return orKey(from, ok, key), nil
	}
	if _, err := repo.RenameJob(ctx, from, key); err != nil {
		return "", err
	}
	return key, nil
}

func adoptHashState(key, pairHash string, isOlder func(string) bool, dryRun bool) (string, error) {
	path, err := hashJobDBPath(key)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return key, nil
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return "", err
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hash-cli-*-"+pairHash+".db"))
	if err != nil {
		return "", err
	}
	var older []string
	for _, m := range matches {
		// Ad-hoc keys need no escaping, so the file name is the key.
		if k := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "hash-"), ".db"); isOlder(k) {
			older = append(older, k)
		}
	}
	from, ok := pickOlderState(older)
	if !ok || dryRun {
		return orKey(from, ok, key), nil
	}
	fromPath, err := hashJobDBPath(from)
	if err != nil {
		return "", err
	}
	if err := moveSQLiteDB(fromPath, path); err != nil {
		return "", err
	}
	return key, nil
}

// pickOlderState returns the one older key to adopt, warning when there
// are several.
func pickOlderState(older []string) (string, bool) {
	switch len(older) {
	case 0:
		return "", false
	case 1:
		return older[0], true
	}
	pterm.Warning.Printf("found state for these roots saved under %d different spellings of them (%s); adopting none, so this run starts a fresh baseline\n",
		len(older), strings.Join(older, ", "))
	return "", false
}

func orKey(from string, ok bool, key string) string {
	if ok {
		return from
	}
	return key
}

// moveSQLiteDB renames a closed SQLite database. Opening and closing it
// first checkpoints any write-ahead log into the main file, so only that
// file normally remains to move; any sidecar that is left moves with it.
func moveSQLiteDB(from, to string) error {
	sqlDB, err := db.Open(from)
	if err != nil {
		return err
	}
	if err := sqlDB.Close(); err != nil {
		return fmt.Errorf("close %s: %w", from, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Rename(from+suffix, to+suffix); err != nil && !(suffix != "" && errors.Is(err, iofs.ErrNotExist)) {
			return fmt.Errorf("move %s: %w", from+suffix, err)
		}
	}
	return nil
}
