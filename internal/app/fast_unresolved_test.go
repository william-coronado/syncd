package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"syncd/internal/reconcile"
)

// WIL-11: a two-way conflict with tied mtimes and different sizes was left
// untouched - correctly - but the run said "no changes" and succeeded.

func tiedConflictPair(t *testing.T) (opts SyncOptions, left, right string) {
	t.Helper()
	left, right = t.TempDir(), t.TempDir()
	mtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, f := range []struct{ dir, content string }{{left, "left"}, {right, "right side"}} {
		p := filepath.Join(f.dir, "doc")
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	opts = SyncOptions{
		Name: "tw", Left: left, Right: right, Mode: reconcile.FastTwoWay,
		Assume: true, Workers: 1, DBPath: filepath.Join(t.TempDir(), "s.db"),
	}
	return opts, left, right
}

func contentAt(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSyncOnceTwoWay_TiedConflictIsReportedEveryRun(t *testing.T) {
	opts, left, right := tiedConflictPair(t)
	for run := 1; run <= 2; run++ {
		var err error
		out := captureStdout(t, func() { err = SyncOnce(context.Background(), opts) })
		if !errors.Is(err, ErrUnresolvedConflicts) || !strings.Contains(err.Error(), "doc") {
			t.Fatalf("run %d: err = %v, want ErrUnresolvedConflicts naming doc", run, err)
		}
		if strings.Contains(out, "no changes") || !strings.Contains(out, "doc") {
			t.Fatalf("run %d: summary hides the conflict:\n%s", run, out)
		}
		if contentAt(t, filepath.Join(left, "doc")) != "left" || contentAt(t, filepath.Join(right, "doc")) != "right side" {
			t.Fatalf("run %d: an unresolved conflict was changed", run)
		}
	}
}

func TestSyncOnceTwoWay_TiedConflictInDryRunAndConfirm(t *testing.T) {
	opts, left, _ := tiedConflictPair(t)

	dry := opts
	dry.Assume, dry.DryRun = false, true
	var err error
	out := captureStdout(t, func() { err = SyncOnce(context.Background(), dry) })
	if !errors.Is(err, ErrUnresolvedConflicts) || !strings.Contains(out, "unresolved") || !strings.Contains(out, "doc") {
		t.Fatalf("dry-run: err = %v, summary:\n%s", err, out)
	}

	// With other work to confirm, the prompt lists the conflict too.
	if err := os.WriteFile(filepath.Join(left, "other"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := ""
	interactive := opts
	interactive.Assume = false
	interactive.Confirm = func(s string) bool { prompt = s; return true }
	err = SyncOnce(context.Background(), interactive)
	if !errors.Is(err, ErrUnresolvedConflicts) {
		t.Fatalf("interactive: err = %v", err)
	}
	if !strings.Contains(prompt, "unresolved") || !strings.Contains(prompt, "doc") || !strings.Contains(prompt, "other") {
		t.Fatalf("confirm prompt does not list the unresolved conflict:\n%s", prompt)
	}
}

// Once the user resolves it by hand (here: the same version on both
// sides), the next run succeeds and baselines it.
func TestSyncOnceTwoWay_TiedConflictClearsAfterManualResolution(t *testing.T) {
	opts, left, right := tiedConflictPair(t)
	if err := SyncOnce(context.Background(), opts); !errors.Is(err, ErrUnresolvedConflicts) {
		t.Fatalf("first run: %v", err)
	}
	info, err := os.Stat(filepath.Join(left, "doc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(right, "doc"), []byte("left"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(right, "doc"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("after manual resolution: %v", err)
	}
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatalf("run after that: %v", err)
	}
}

// Review follow-up: an unattended run that also has tasks printed no
// summary, and the error named only the first ten paths. Every unresolved
// path must be listed, under UNRESOLVED, and carried by the error.
func TestSyncOnceTwoWay_UnattendedRunListsEveryUnresolvedPath(t *testing.T) {
	opts, left, right := tiedConflictPair(t)
	mtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	var want []string
	for i := 0; i < 25; i++ { // more than both the error's and the summary's cap
		name := fmt.Sprintf("tie%02d", i)
		want = append(want, name)
		for dir, content := range map[string]string{left: "l", right: "rr"} {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
	}
	want = append([]string{"doc"}, want...)
	if err := os.WriteFile(filepath.Join(left, "other"), []byte("x"), 0o644); err != nil { // a task too
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = SyncOnce(context.Background(), opts) })
	var unresolved *UnresolvedConflictsError
	if !errors.As(err, &unresolved) || !errors.Is(err, ErrUnresolvedConflicts) {
		t.Fatalf("err = %v, want *UnresolvedConflictsError", err)
	}
	sort.Strings(want)
	if !reflect.DeepEqual(unresolved.Paths, want) {
		t.Fatalf("error carries %d paths, want all %d", len(unresolved.Paths), len(want))
	}
	if !strings.Contains(out, "UNRESOLVED") {
		t.Fatalf("unattended run printed no UNRESOLVED list:\n%s", out)
	}
	for _, p := range want {
		if !strings.Contains(out, "\n    "+p+"\n") && !strings.HasSuffix(out, "\n    "+p+"\n") {
			t.Fatalf("%s is not listed:\n%s", p, out)
		}
	}
	if _, err := os.Stat(filepath.Join(right, "other")); err != nil {
		t.Fatalf("the run's task did not run: %v", err)
	}
}
