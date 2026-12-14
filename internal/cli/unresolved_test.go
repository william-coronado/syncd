package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/reconcile"
)

// WIL-11: a batch whose two-way job leaves a tied conflict unresolved
// still runs its other jobs, and returns ErrUnresolvedConflicts (not a
// failure count) so the process exits with its own status.
func TestRunSyncJobs_UnresolvedConflictIsReportedNotFailed(t *testing.T) {
	withTempHome(t)
	mtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	tied := SyncJob{Name: "tied", Left: t.TempDir(), Right: t.TempDir(), Mode: string(reconcile.FastTwoWay)}
	for dir, content := range map[string]string{tied.Left: "left", tied.Right: "right side"} {
		p := filepath.Join(dir, "doc")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	clean := SyncJob{Name: "clean", Left: t.TempDir(), Right: t.TempDir(), Mode: string(reconcile.FastMirror)}
	if err := os.WriteFile(filepath.Join(clean.Left, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobsDB, err := defaultJobsDBPath()
	if err != nil {
		t.Fatal(err)
	}
	err = runSyncJobs(context.Background(), []SyncJob{tied, clean}, syncRunOptions{Assume: true, JobsDBPath: jobsDB})
	if !errors.Is(err, app.ErrUnresolvedConflicts) {
		t.Fatalf("err = %v, want ErrUnresolvedConflicts", err)
	}
	if _, err := os.Stat(filepath.Join(clean.Right, "a")); err != nil {
		t.Fatalf("the other job did not run: %v", err)
	}
	if got := exitCode(err); got != exitUnresolvedConflicts {
		t.Fatalf("exitCode = %d, want %d", got, exitUnresolvedConflicts)
	}
}

func TestExitCode(t *testing.T) {
	unresolved := fmt.Errorf("job x: %w", app.ErrUnresolvedConflicts)
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("1 of 2 sync job(s) failed"), 1},
		{unresolved, exitUnresolvedConflicts},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("exitCode(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}
