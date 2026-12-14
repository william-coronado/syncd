package db

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func TestJobStateRepo_JobsAndRenameJob(t *testing.T) {
	sqlDB, err := Open(filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	ctx := context.Background()
	repo := NewJobStateRepo(sqlDB)
	row := func(p string) map[string]JobFileState {
		return map[string]JobFileState{p: {Path: p, Size: 1, Mtime: 2}}
	}
	// Several rows, so a move that stops after the first one shows.
	if err := repo.Replace(ctx, "old", map[string]JobFileState{
		"a": {Path: "a", Size: 1, Mtime: 2}, "b": {Path: "b", Size: 1, Mtime: 2}, "c": {Path: "c", Size: 1, Mtime: 2},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Replace(ctx, "taken", row("b")); err != nil {
		t.Fatal(err)
	}
	jobs, err := repo.Jobs(ctx)
	sort.Strings(jobs)
	if err != nil || !reflect.DeepEqual(jobs, []string{"old", "taken"}) {
		t.Fatalf("Jobs = %v, %v", jobs, err)
	}

	// Never merges into a job that already has state.
	if moved, err := repo.RenameJob(ctx, "old", "taken"); err != nil || moved {
		t.Fatalf("RenameJob onto existing state: moved=%v err=%v", moved, err)
	}
	if got, _ := repo.Load(ctx, "taken"); !reflect.DeepEqual(keys(got), []string{"b"}) {
		t.Fatalf("taken = %v", got)
	}

	if moved, err := repo.RenameJob(ctx, "old", "new"); err != nil || !moved {
		t.Fatalf("RenameJob: moved=%v err=%v", moved, err)
	}
	if got, _ := repo.Load(ctx, "old"); len(got) != 0 {
		t.Fatalf("old still has %v", got)
	}
	if got, _ := repo.Load(ctx, "new"); !reflect.DeepEqual(keys(got), []string{"a", "b", "c"}) {
		t.Fatalf("new = %v", got)
	}
}

func keys(m map[string]JobFileState) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
