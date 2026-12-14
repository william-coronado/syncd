package db

import (
	"os"
	"path/filepath"
	"testing"
)

// WIL-22: the DSN was the raw path plus "?_pragma=...", so a "?" in the
// path started the query early and SQLite opened the file named by
// everything before it - every database under such a directory was the
// same file. Each name below must open its own file at its exact path, and
// two databases side by side must stay separate.
func TestOpen_PathsWithURISpecialCharacters(t *testing.T) {
	for _, name := range []string{"h?x", "h#x", "h%x", "h%3Fx", "h x", "h&_pragma=x", "file:h"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, name)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, db := range []string{"one.db", "two.db"} {
				sqlDB, err := Open(filepath.Join(dir, db))
				if err != nil {
					t.Fatalf("Open %s: %v", db, err)
				}
				if _, err := sqlDB.Exec(`CREATE TABLE t (v TEXT)`); err != nil {
					t.Fatalf("%s: create table: %v (another database already has it?)", db, err)
				}
				if _, err := sqlDB.Exec(`INSERT INTO t VALUES (?)`, db); err != nil {
					t.Fatal(err)
				}
				var journal string
				if err := sqlDB.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil || journal != "wal" {
					t.Errorf("%s: journal_mode = %q, %v; want wal (options not applied)", db, journal, err)
				}
				if err := sqlDB.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for _, db := range []string{"one.db", "two.db"} {
				if _, err := os.Stat(filepath.Join(dir, db)); err != nil {
					t.Errorf("%s was not created at its exact path: %v", db, err)
				}
				sqlDB, err := Open(filepath.Join(dir, db))
				if err != nil {
					t.Fatal(err)
				}
				var v string
				if err := sqlDB.QueryRow(`SELECT group_concat(v) FROM t`).Scan(&v); err != nil || v != db {
					t.Errorf("%s holds %q (%v), want only its own row", db, v, err)
				}
				_ = sqlDB.Close()
			}
			// Nothing may land beside the directory (a truncated name).
			entries, _ := os.ReadDir(parent)
			if len(entries) != 1 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("files created outside %q: %q", name, names)
			}
		})
	}
}

// A relative path, and an absolute one written with a leading "//", must
// open the same file as its plain absolute spelling.
func TestOpen_RelativeAndDoubleSlashPaths(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir("r?x", 0o700); err != nil {
		t.Fatal(err)
	}
	rel, err := Open(filepath.Join("r?x", "a.db"))
	if err != nil {
		t.Fatalf("Open relative: %v", err)
	}
	if _, err := rel.Exec(`CREATE TABLE t (v TEXT)`); err != nil {
		t.Fatal(err)
	}
	_ = rel.Close()

	abs := filepath.Join(dir, "r?x", "a.db")
	for _, spelling := range []string{abs, "/" + abs} {
		sqlDB, err := Open(spelling)
		if err != nil {
			t.Fatalf("Open %q: %v", spelling, err)
		}
		var n int
		if err := sqlDB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 't'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("%q did not open the relative path's database (tables = %d, %v)", spelling, n, err)
		}
		_ = sqlDB.Close()
	}
}
