package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"syncd/internal/app"
	"syncd/internal/fs"
)

func runRestore(t *testing.T, args ...string) (string, error) {
	t.Helper()
	reset := func() {
		restoreList, restoreForce, restoreJSON = false, false, false
		restoreRoot, restorePath, restoreVersion, restoreTo, restoreStateDir = "", "", "", "", ""
		restoreCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
	}
	reset()
	t.Cleanup(reset)
	return executeRoot(t, append([]string{"restore"}, args...)...)
}

func TestRestoreCmd_ListAndRestore(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	root := t.TempDir()
	trash := fs.NewTrash(filepath.Join(state, fs.TrashDirName))
	for _, c := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(root, "n.txt"), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := trash.Remove(root, "n.txt"); err != nil {
			t.Fatal(err)
		}
	}

	out, err := runRestore(t, "--list", "--state-dir", state, "--root", root)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().Format("2006-01-02")
	folder := fs.RootFolder(root)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "TRASHED") || !strings.Contains(lines[0], "ID") {
		t.Fatalf("listing:\n%s", out)
	}
	for i, line := range lines[1:] {
		f := strings.Fields(line)
		// first: TRASHED ROOT PATH SIZE MODIFIED(date time) ID;
		// a same-day repeat has a time after the day.
		if i == 1 {
			f = append(f[:1], f[2:]...)
		}
		if len(f) != 7 || f[0] != day || f[1] != folder || f[2] != "n.txt" || f[3] != "3" || f[4] != day || !strings.HasPrefix(f[6], day+"/"+folder+"/n.txt") {
			t.Errorf("row %d = %q", i, line)
		}
	}

	_, err = runRestore(t, "--state-dir", state, "--root", root, "--path", "n.txt")
	if !errors.Is(err, app.ErrAmbiguousVersion) {
		t.Fatalf("err = %v", err)
	}

	out, err = runRestore(t, "--list", "--json", "--state-dir", state, "--root", root, "--path", "n.txt")
	if err != nil {
		t.Fatal(err)
	}
	var doc trashListing
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Versions) != 2 || doc.NetworkNote != "" {
		t.Fatalf("json listing %v:\n%s", err, out)
	}
	vs := doc.Versions
	out, err = runRestore(t, "--state-dir", state, "--root", root, "--path", "n.txt", "--version", vs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "n.txt")); string(b) != "one" || !strings.Contains(out, "restored") {
		t.Errorf("restored %q; output %s", b, out)
	}
}

func TestRestoreCmd_EmptyAndAbsentTrash(t *testing.T) {
	state := t.TempDir()
	if _, err := runRestore(t, "--list", "--state-dir", state); !errors.Is(err, app.ErrNoTrash) {
		t.Errorf("absent trash: err = %v", err)
	}
	if err := os.MkdirAll(filepath.Join(state, fs.TrashDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := runRestore(t, "--list", "--state-dir", state)
	if err != nil || !strings.Contains(out, "no trashed files match") {
		t.Errorf("empty trash: %v\n%s", err, out)
	}
	if _, err := runRestore(t, "--state-dir", state, "--root", t.TempDir()); err == nil {
		t.Error("restore without --path was accepted")
	}
}
