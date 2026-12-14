package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"syncd/internal/reconcile"
)

// WIL-10: --hash always ran the three-way engine, so `--mode update --hash`
// downloaded a right-only file to the left, and `--mode mirror --hash`
// deleted from the right a file the left had lost. A one-way mode with
// --hash is refused before anything is read or changed.
func TestSyncOnceHash_RejectsOneWayModes(t *testing.T) {
	for _, mode := range []reconcile.FastMode{reconcile.FastMirror, reconcile.FastUpdate} {
		for _, run := range []string{"dry-run", "unattended", "interactive"} {
			t.Run(string(mode)+"/"+run, func(t *testing.T) {
				left, right := t.TempDir(), t.TempDir()
				putFile(t, filepath.Join(left, "left-only"), "L")
				putFile(t, filepath.Join(right, "right-only"), "R")
				confirmed := false
				opts := SyncOptions{
					Name: "h", Left: left, Right: right, Mode: mode, UseHash: true, Workers: 1,
					DBPath:  filepath.Join(t.TempDir(), "h.db"),
					Confirm: func(string) bool { confirmed = true; return true },
				}
				switch run {
				case "dry-run":
					opts.DryRun = true
				case "unattended":
					opts.Assume = true
				}
				err := SyncOnce(context.Background(), opts)
				if err == nil || !strings.Contains(err.Error(), "two-way") {
					t.Fatalf("SyncOnce error = %v, want a refusal naming two-way", err)
				}
				if confirmed {
					t.Fatal("a refused combination must not reach the confirm prompt")
				}
				for _, p := range []string{filepath.Join(left, "right-only"), filepath.Join(right, "left-only")} {
					if _, err := os.Lstat(p); !os.IsNotExist(err) {
						t.Fatalf("%s was created (lstat err = %v)", p, err)
					}
				}
			})
		}
	}
}

// Two-way (explicit or the unset zero value library callers pass) is what
// the hash engine does, and still runs.
func TestSyncOnceHash_TwoWayModesRun(t *testing.T) {
	for _, mode := range []reconcile.FastMode{reconcile.FastTwoWay, ""} {
		left, right := t.TempDir(), t.TempDir()
		putFile(t, filepath.Join(left, "doc"), "x")
		err := SyncOnce(context.Background(), SyncOptions{
			Name: "h", Left: left, Right: right, Mode: mode, UseHash: true, Assume: true, Workers: 1,
			DBPath: filepath.Join(t.TempDir(), "h.db"),
		})
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if _, err := os.Stat(filepath.Join(right, "doc")); err != nil {
			t.Fatalf("mode %q: doc not synced: %v", mode, err)
		}
	}
}

func putFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
