package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func verifyPair(t *testing.T) (left, right string) {
	t.Helper()
	left, right = t.TempDir(), t.TempDir()
	for _, root := range []string{left, right} {
		writeTestFile(t, filepath.Join(root, "same.txt"), "same")
		writeTestFile(t, filepath.Join(root, "dir", "nested.txt"), "nested")
	}
	return left, right
}

func TestVerify_IdenticalTrees(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	// Different mtimes, same content: identical.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(right, "same.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Compared != 2 || rep.Identical != 2 || rep.Differences() || rep.Err() != nil {
		t.Fatalf("report = %+v", rep)
	}
}

func TestVerify_SameSizeEditWithPreservedMtime(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	p := filepath.Join(right, "same.txt")
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, p, "SAME")
	if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(left, "same.txt"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rep.Mismatched, []string{"same.txt"}) || rep.Identical != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if !errors.Is(rep.Err(), ErrVerifyDifferences) {
		t.Errorf("Err() = %v", rep.Err())
	}
}

func TestVerify_OneSidedFilesAndIgnoreRules(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	writeTestFile(t, filepath.Join(left, "dir", "left-only.txt"), "l")
	writeTestFile(t, filepath.Join(right, "right only.txt"), "r")
	// Only the left root has the rule: it must apply to the right tree too.
	// (.syncdignore is an ordinary file, so it is itself only on the left.)
	writeTestFile(t, filepath.Join(left, ".syncdignore"), "*.log\n")
	writeTestFile(t, filepath.Join(right, "noise.log"), "ignored")
	writeTestFile(t, filepath.Join(left, ".DS_Store"), "ignored by default")
	if err := os.Symlink("same.txt", filepath.Join(left, "link")); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rep.OnlyLeft, []string{".syncdignore", "dir/left-only.txt"}) || !reflect.DeepEqual(rep.OnlyRight, []string{"right only.txt"}) {
		t.Fatalf("one-sided = %v / %v", rep.OnlyLeft, rep.OnlyRight)
	}
	if len(rep.Skipped) != 1 || rep.Skipped[0].Path != "link" || rep.Skipped[0].Side != "left" {
		t.Errorf("skipped = %+v", rep.Skipped)
	}
	if len(rep.Unreadable) != 0 {
		t.Errorf("unreadable = %+v", rep.Unreadable)
	}
}

func TestVerify_UnreadablePathsAreReportedNotMissing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of permissions")
	}
	isolatedHome(t)
	left, right := verifyPair(t)
	secret := filepath.Join(right, "same.txt")
	if err := os.Chmod(secret, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o644) })
	locked := filepath.Join(right, "dir")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Differences() {
		t.Fatalf("unreadable paths reported as differences: %+v", rep)
	}
	got := map[string]bool{}
	for _, is := range rep.Unreadable {
		if is.Side != "right" {
			t.Errorf("unexpected side in %+v", is)
		}
		got[is.Path] = true
	}
	if !got["same.txt"] || !got["dir"] || len(got) != 2 {
		t.Errorf("unreadable = %+v", rep.Unreadable)
	}
	if !errors.Is(rep.Err(), ErrVerifyUnreadable) {
		t.Errorf("Err() = %v", rep.Err())
	}
}

func TestVerify_ChangesNothing(t *testing.T) {
	home := isolatedHome(t)
	left, right := verifyPair(t)
	writeTestFile(t, filepath.Join(left, "only.txt"), "x")
	writeTestFile(t, filepath.Join(right, "dir", "nested.txt"), "edited")
	before := []map[string]string{treeSnapshot(t, left), treeSnapshot(t, right), treeSnapshot(t, home)}
	if _, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right, StateDir: DefaultStateDir()}); err != nil {
		t.Fatal(err)
	}
	after := []map[string]string{treeSnapshot(t, left), treeSnapshot(t, right), treeSnapshot(t, home)}
	for i := range before {
		if !reflect.DeepEqual(before[i], after[i]) {
			t.Errorf("tree %d changed:\nbefore %v\nafter  %v", i, before[i], after[i])
		}
	}
	// No state directory, database, lock or trash was created.
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Errorf("verify created state under HOME (err=%v)", err)
	}
}

func TestVerify_LeavesStateDirOut(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	state := filepath.Join(left, "state")
	writeTestFile(t, filepath.Join(state, "sync.log"), "live")
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Differences() {
		t.Errorf("state dir reported: %+v", rep)
	}
}

func TestVerify_RefusesMissingAndOverlappingRoots(t *testing.T) {
	isolatedHome(t)
	left := t.TempDir()
	for _, tc := range []struct{ l, r, want string }{
		{left, filepath.Join(t.TempDir(), "nope"), "does not exist"},
		{left, left, "nested"},
		{left, "", "required"},
	} {
		_, err := Verify(context.Background(), VerifyOptions{Left: tc.l, Right: tc.r})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Verify(%q, %q) err = %v, want %q", tc.l, tc.r, err, tc.want)
		}
	}
}

func TestVerify_HeldEntryIsUnreadable(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	writeTestFile(t, filepath.Join(right, ".syncd-hold-123-same.txt"), "held")
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Differences() || len(rep.Unreadable) != 1 || len(rep.Skipped) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if !errors.Is(rep.Err(), ErrVerifyUnreadable) {
		t.Errorf("Err() = %v", rep.Err())
	}
}

func TestVerify_ExtraStateDirLeftOut(t *testing.T) {
	isolatedHome(t)
	left, right := verifyPair(t)
	custom := filepath.Join(right, "daemon-state")
	writeTestFile(t, filepath.Join(custom, "manifest.db"), "live")
	rep, err := Verify(context.Background(), VerifyOptions{Left: left, Right: right, StateDir: DefaultStateDir(), ExtraStateDirs: []string{custom}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Differences() {
		t.Errorf("custom state dir reported: %+v", rep)
	}
}
