package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"syncd/internal/reconcile"
)

func reportPaths(actions []ReportAction) []string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = a.Action + ":" + a.Path
	}
	return out
}

func quietOpts(t *testing.T, left, right string, mode reconcile.FastMode) (SyncOptions, *JobReport) {
	t.Helper()
	r := &JobReport{}
	return SyncOptions{
		Name: "j", Left: left, Right: right, Mode: mode, Workers: 2,
		DBPath: filepath.Join(t.TempDir(), "jobs.db"), Report: r, Out: io.Discard, Quiet: true,
	}, r
}

func TestReport_DryRunListsEveryPathWithUnusualNames(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	var want []string
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("f%02d 'q' & ü\ttab.txt", i)
		writeTestFile(t, filepath.Join(left, name), "x")
		want = append(want, "copy_left_to_right:"+name)
	}
	writeTestFile(t, filepath.Join(right, "extra.txt"), "y")
	want = append([]string{"delete_right:extra.txt"}, want...) // sorted by path
	opts, r := quietOpts(t, left, right, reconcile.FastMirror)
	opts.DryRun = true
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusDryRun || r.Executed || !r.DryRun {
		t.Fatalf("status = %s executed=%v", r.Status, r.Executed)
	}
	if !reflect.DeepEqual(reportPaths(r.Actions), want) {
		t.Errorf("actions = %v", reportPaths(r.Actions))
	}
	if r.Counts["copy_left_to_right"] != 25 || r.Counts["delete_right"] != 1 {
		t.Errorf("counts = %v", r.Counts)
	}
	// Round-trips through JSON with every name intact.
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var back JobReport
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reportPaths(back.Actions), want) {
		t.Error("JSON round trip changed the paths")
	}
	if _, err := os.Stat(filepath.Join(right, "f00 'q' & ü\ttab.txt")); !os.IsNotExist(err) {
		t.Error("dry run copied a file")
	}
}

func TestReport_NoChangesAndCompleted(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	opts, r := quietOpts(t, left, right, reconcile.FastTwoWay)
	opts.Assume = true
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusNoChanges || len(r.Actions) != 0 {
		t.Fatalf("report = %+v", r)
	}
	b, _ := json.Marshal(r)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	for _, k := range []string{"actions", "conflicts", "unresolved", "failures", "deferred"} {
		if _, ok := raw[k].([]any); !ok {
			t.Errorf("%s encodes as %v, want []", k, raw[k])
		}
	}

	writeTestFile(t, filepath.Join(left, "a.txt"), "a")
	opts, r = quietOpts(t, left, right, reconcile.FastTwoWay)
	opts.Assume = true
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusCompleted || !r.Executed || r.Counts["copy_left_to_right"] != 1 {
		t.Fatalf("report = %+v", r)
	}
}

func TestReport_DeclinedListsPlanAndRunsNothing(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(left, "a.txt"), "a")
	for _, hash := range []bool{false, true} {
		opts, r := quietOpts(t, left, right, reconcile.FastTwoWay)
		opts.UseHash = hash
		opts.Confirm = func(string) bool { return false }
		err := SyncOnce(context.Background(), opts)
		if err != ErrAborted {
			t.Fatalf("hash=%v: err = %v", hash, err)
		}
		if r.Status != StatusDeclined || r.Executed || len(r.Actions) != 1 {
			t.Errorf("hash=%v: report = %+v", hash, r)
		}
	}
	assertAbsent(t, filepath.Join(right, "a.txt"))
}

func TestReport_DeleteRefusal(t *testing.T) {
	for _, hash := range []bool{false, true} {
		left, right := t.TempDir(), t.TempDir()
		for i := 0; i < 3; i++ {
			writeTestFile(t, filepath.Join(left, fmt.Sprint(i)), "x")
		}
		opts, _ := quietOpts(t, left, right, reconcile.FastTwoWay)
		opts.UseHash, opts.Assume = hash, true
		if err := SyncOnce(context.Background(), opts); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if err := os.Remove(filepath.Join(left, fmt.Sprint(i))); err != nil {
				t.Fatal(err)
			}
		}
		r := &JobReport{}
		opts.Report = r
		opts.MaxDelete = mustDeleteLimit(t, "1")
		if err := SyncOnce(context.Background(), opts); err == nil {
			t.Fatalf("hash=%v: expected a refusal", hash)
		}
		if r.Status != StatusRefused || r.Executed || r.DeleteRefusal == nil {
			t.Fatalf("hash=%v: report = %+v", hash, r)
		}
		if r.DeleteRefusal.Deletes != 3 || r.DeleteRefusal.Limit != "1" || r.Counts["delete_right"] != 3 {
			t.Errorf("hash=%v: refusal = %+v counts = %v", hash, r.DeleteRefusal, r.Counts)
		}
		assertExists(t, filepath.Join(right, "0"))
	}
}

func TestReport_PartialFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of permissions")
	}
	for _, hash := range []bool{false, true} {
		left, right := t.TempDir(), t.TempDir()
		writeTestFile(t, filepath.Join(left, "ok.txt"), "ok")
		blocked := filepath.Join(left, "blocked.txt")
		writeTestFile(t, blocked, "content")
		if hash {
			// The hash engine reads the file while scanning: block the
			// upload's destination instead.
			if err := os.Mkdir(filepath.Join(right, "blocked.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		} else {
			// The fast engine never reads during the scan: an unreadable
			// source fails the copy itself.
			if err := os.Chmod(blocked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(blocked, 0o644) })
		}
		mode := reconcile.FastMirror
		if hash {
			mode = reconcile.FastTwoWay
		}
		opts, r := quietOpts(t, left, right, mode)
		opts.UseHash, opts.Assume = hash, true
		if err := SyncOnce(context.Background(), opts); err == nil {
			t.Fatalf("hash=%v: expected an error", hash)
		}
		if r.Status != StatusFailed || !r.Executed || r.Error == "" {
			t.Fatalf("hash=%v: report = %+v", hash, r)
		}
		if len(r.Failures) != 1 || r.Failures[0].Path != "blocked.txt" || r.Failures[0].Error == "" {
			t.Errorf("hash=%v: failures = %+v deferred = %+v err = %s", hash, r.Failures, r.Deferred, r.Error)
		}
		assertExists(t, filepath.Join(right, "ok.txt"))
	}
}

func TestReport_UnresolvedAndConflicts(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(left, "a.txt"), "a")
	opts, _ := quietOpts(t, left, right, reconcile.FastTwoWay)
	opts.Assume = true
	if err := SyncOnce(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	// Both sides change with the same mtime but different sizes.
	info, _ := os.Stat(filepath.Join(left, "a.txt"))
	writeTestFile(t, filepath.Join(left, "a.txt"), "left edit")
	writeTestFile(t, filepath.Join(right, "a.txt"), "right")
	for _, side := range []string{left, right} {
		if err := os.Chtimes(filepath.Join(side, "a.txt"), info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	r := &JobReport{}
	opts.Report = r
	if err := SyncOnce(context.Background(), opts); err == nil {
		t.Fatal("expected unresolved conflicts")
	}
	if r.Status != StatusUnresolved || !reflect.DeepEqual(r.Unresolved, []string{"a.txt"}) {
		t.Fatalf("report = %+v", r)
	}
}
