package cli

import (
	"strings"
	"testing"
)

// WIL-10: --hash runs the three-way engine, so it is only valid for two-way
// jobs. A standalone `--hash` (no --mode) means two-way; an explicit
// one-way mode, or any one-way job in a batch, is refused before any job
// runs.
func TestApplyHashMode(t *testing.T) {
	adHoc := func(mode string) []SyncJob { return []SyncJob{{Name: "cli-x", Mode: mode}} }

	t.Run("standalone --hash defaults to two-way", func(t *testing.T) {
		jobs := adHoc("mirror") // the flag's default value
		if err := applyHashMode(jobs, true, false); err != nil {
			t.Fatal(err)
		}
		if jobs[0].Mode != "two-way" {
			t.Fatalf("mode = %q, want two-way", jobs[0].Mode)
		}
	})
	for _, mode := range []string{"mirror", "update"} {
		t.Run("explicit --mode "+mode+" is refused", func(t *testing.T) {
			err := applyHashMode(adHoc(mode), true, true)
			if err == nil || !strings.Contains(err.Error(), mode) || !strings.Contains(err.Error(), "two-way") {
				t.Fatalf("err = %v, want a refusal naming %s and two-way", err, mode)
			}
		})
	}
	t.Run("explicit --mode two-way runs", func(t *testing.T) {
		if err := applyHashMode(adHoc("two-way"), true, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("batch with a one-way job is refused, naming it", func(t *testing.T) {
		jobs := []SyncJob{{Name: "docs", Mode: "two-way"}, {Name: "backup", Mode: "mirror"}}
		err := applyHashMode(jobs, false, false)
		if err == nil || !strings.Contains(err.Error(), "backup") || strings.Contains(err.Error(), "docs") {
			t.Fatalf("err = %v, want a refusal naming only backup", err)
		}
	})
	t.Run("batch of two-way jobs runs unchanged", func(t *testing.T) {
		jobs := []SyncJob{{Name: "docs", Mode: "two-way"}}
		if err := applyHashMode(jobs, false, false); err != nil || jobs[0].Mode != "two-way" {
			t.Fatalf("err = %v, mode = %q", err, jobs[0].Mode)
		}
	})
}
