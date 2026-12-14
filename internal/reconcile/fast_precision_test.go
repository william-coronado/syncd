package reconcile

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"syncd/internal/db"
)

// WIL-8: the fast reconciler compared modification times as whole Unix
// seconds, so an older source and a destination edited 800 ms later in the
// same second looked equally old - and update mode, seeing different sizes,
// copied the older source over the newer edit.

const sec = int64(1_700_000_000)

// at is a scanned state: size plus a time ns nanoseconds past sec, as
// toJobFileStates records it.
func at(size, ns int64) db.JobFileState {
	return atSec(size, sec, ns)
}

func atSec(size, s, ns int64) db.JobFileState {
	return db.JobFileState{Size: size, Mtime: s, Nsec: ns, HasNsec: true}
}

// legacy is a job_state row written before sub-second times were stored.
func legacy(size int64) db.JobFileState {
	return db.JobFileState{Size: size, Mtime: sec}
}

// fine is a file on a nanosecond filesystem; adding it to a tree shows the
// tree's real precision, as practically every file there would.
var fine = at(1, 123_456_789)

// tree builds a file set: doc plus any extra files given as name, state.
func tree(doc db.JobFileState, extra ...any) map[string]db.JobFileState {
	m := map[string]db.JobFileState{"doc": doc}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1].(db.JobFileState)
	}
	return m
}

// requireTasks asserts the exact task set (type and path), nothing extra.
func requireTasks(t *testing.T, res FastResult, want ...string) {
	t.Helper()
	var got []string
	for _, task := range res.Tasks {
		got = append(got, fmt.Sprintf("%s %s", task.Type, task.RelPath))
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tasks = %v, want exactly %v", got, want)
	}
}

func TestFastUpdate_SubSecondOrdering(t *testing.T) {
	cases := []struct {
		name     string
		l, r     db.JobFileState
		wantCopy bool
	}{
		// The issue's reproduction: left "old" at .100, right "newer edit" at .900.
		{"destination newer within the second, sizes differ", at(3, 100_000_000), at(10, 900_000_000), false},
		{"source newer within the second, sizes differ", at(10, 900_000_000), at(3, 100_000_000), true},
		{"source newer within the second, same size", at(5, 900_000_000), at(5, 100_000_000), true},
		{"destination newer within the second, same size", at(5, 100_000_000), at(5, 900_000_000), false},
		{"truly equal, sizes differ", at(9, 123_456_789), at(5, 123_456_789), true},
		{"truly equal, same size", at(5, 123_456_789), at(5, 123_456_789), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := FastCompare(FastUpdate, tree(tc.l), tree(tc.r), nil, SkipSet{})
			if tc.wantCopy {
				requireTasks(t, res, "CopyL2R doc")
			} else {
				requireTasks(t, res)
			}
		})
	}
}

func TestCompareMtime(t *testing.T) {
	cases := []struct {
		name string
		a, b db.JobFileState
		g    int64
		want int
	}{
		{"exact, 1 ns", at(1, 5), at(1, 4), 1, 1},
		{"within 100 ns (SMB)", at(1, 123_456_789), at(1, 123_456_700), 100, 0},
		{"different 100 ns ticks", at(1, 123_456_800), at(1, 123_456_700), 100, 1},
		{"within 10 ms (exFAT)", at(1, 123_456_789), at(1, 120_000_000), 10_000_000, 0},
		{"rounded up to 2 s (FAT)", atSec(1, sec+1, 500_000_000), atSec(1, sec+2, 0), fatPrecision, 0},
		{"rounded down to 2 s (FAT)", atSec(1, sec+1, 500_000_000), atSec(1, sec, 0), fatPrecision, 0},
		{"2 s apart on FAT", atSec(1, sec, 0), atSec(1, sec+2, 0), fatPrecision, -1},
		{"seconds apart beyond any precision", atSec(1, sec, 999_999_999), atSec(1, sec+3, 0), fatPrecision, -1},
		{"legacy row equals any time in its second", legacy(1), at(1, 999_999_999), 1, 0},
		{"legacy row, later second", legacy(1), atSec(1, sec+1, 5), 1, -1},
		{"epoch with a known zero sub-second is not legacy", atSec(1, 0, 0), atSec(1, 0, 500_000_000), 1, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareMtime(tc.a, tc.b, tc.g); got != tc.want {
				t.Fatalf("compareMtime = %d, want %d", got, tc.want)
			}
			if got := compareMtime(tc.b, tc.a, tc.g); got != -tc.want {
				t.Fatalf("compareMtime reversed = %d, want %d", got, -tc.want)
			}
		})
	}
}

func TestTreePrecision(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]db.JobFileState
		want  int64
	}{
		{"nanosecond filesystem", tree(fine), 1},
		{"a round time does not coarsen a fine tree", tree(at(1, 100_000_000), "x", fine), 1},
		{"100 ns (SMB)", tree(at(1, 123_456_700), "x", at(1, 5_000)), 100},
		{"whole seconds (HFS+)", tree(atSec(1, sec+1, 0), "x", atSec(1, sec, 0)), 1_000_000_000},
		{"two seconds (FAT)", tree(atSec(1, sec, 0), "x", atSec(1, sec+2, 0)), fatPrecision},
		{"legacy rows only", tree(legacy(1)), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := treePrecision(tc.files); got != tc.want {
				t.Fatalf("treePrecision = %d, want %d", got, tc.want)
			}
		})
	}
}

// Review of #17: precision inferred from one time's trailing zeros made a
// newer edit at .150 compare equal to a source at .100 (read as 100 ms
// precise), and update mode copied the older source over it. The tree's
// other files show nanoseconds, so the two are 50 ms apart.
func TestFastUpdate_RoundTimeOnFineTreeKeepsNewerDestination(t *testing.T) {
	res := FastCompare(FastUpdate,
		tree(at(3, 100_000_000), "x", fine),
		tree(at(9, 150_000_000), "x", fine), nil, SkipSet{})
	requireTasks(t, res)
}

// Review of #17: a FAT destination stores two-second times, rounded either
// way. A copy must not read as changed (recopied every run), while a real
// two-second difference still must.
func TestFastMirror_FATDestination(t *testing.T) {
	src := tree(atSec(5, sec+1, 500_000_000), "x", fine)
	for _, dst := range []db.JobFileState{atSec(5, sec+2, 0), atSec(5, sec, 0)} {
		res := FastCompare(FastMirror, src, tree(dst, "x", atSec(1, sec, 0)), nil, SkipSet{})
		requireTasks(t, res)
	}
	res := FastCompare(FastMirror, src, tree(atSec(5, sec+4, 0), "x", atSec(1, sec, 0)), nil, SkipSet{})
	requireTasks(t, res, "CopyL2R doc")

	// Two-way: the copy's baseline (the source state) still matches the
	// FAT destination next run.
	prev := map[string]db.JobFileState{"doc": src["doc"], "x": fine}
	res = FastCompare(FastTwoWay, src, tree(atSec(5, sec+2, 0), "x", atSec(1, sec, 0)), prev, SkipSet{})
	requireTasks(t, res)
}

// Review of #17: a known zero sub-second part (a time exactly on a second,
// here the epoch) was stored as NULL and read back as a legacy row.
func TestFastUpdate_EpochTimeIsNotLegacy(t *testing.T) {
	res := FastCompare(FastUpdate,
		tree(atSec(3, 0, 0), "x", fine),
		tree(atSec(9, 0, 500_000_000), "x", fine), nil, SkipSet{})
	requireTasks(t, res)
}

func TestFastMirror_SubSecondDifferenceCopies(t *testing.T) {
	res := FastCompare(FastMirror, tree(at(5, 900_000_000)), tree(at(5, 100_000_000)), nil, SkipSet{})
	requireTasks(t, res, "CopyL2R doc")
	// The destination keeps 100 ns: a copy that lost only that is the same.
	res = FastCompare(FastMirror, tree(at(5, 123_456_789)), tree(at(5, 123_456_700)), nil, SkipSet{})
	requireTasks(t, res)
}

func TestFastTwoWay_SubSecondConflictNewerWins(t *testing.T) {
	prev := map[string]db.JobFileState{"doc": at(1, 0)}
	res := FastCompare(FastTwoWay, tree(at(2, 100_000_000)), tree(at(3, 900_000_000)), prev, SkipSet{})
	requireTasks(t, res, "ConflictR2L doc")
}

// Rows written by an older syncd carry whole seconds only. A file that has
// not changed since must still read as unchanged against them, and one that
// changed within that same second at the same size is indistinguishable -
// exactly as before - rather than suddenly looking changed.
func TestFastTwoWay_LegacySecondResolutionBaseline(t *testing.T) {
	prev := map[string]db.JobFileState{"doc": legacy(5)}
	res := FastCompare(FastTwoWay, tree(at(5, 123_456_789)), tree(at(5, 123_456_700)), prev, SkipSet{})
	requireTasks(t, res)
	if got := res.NewState["doc"]; !got.HasNsec {
		t.Fatalf("new baseline should carry full precision, got %+v", got)
	}

	res = FastCompare(FastTwoWay, tree(at(9, 123_456_789)), tree(at(5, 123_456_700)), prev, SkipSet{})
	requireTasks(t, res, "CopyL2R doc")
}

// fromTime is a scanned state for t, built the way toJobFileStates builds
// it: whole seconds and the sub-second part, never UnixNano().
func fromTime(size int64, t time.Time) db.JobFileState {
	return atSec(size, t.Unix(), int64(t.Nanosecond()))
}

// Codex review of #17: times outside UnixNano's range (roughly 1678-2262)
// must still order correctly. A source dated 1601 (the Windows epoch) once
// looked newer than a 2026 destination.
func TestCompareMtime_OutsideUnixNanoRange(t *testing.T) {
	y1601 := fromTime(1, time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC))
	y2026 := fromTime(1, time.Date(2026, 12, 14, 9, 0, 0, 500_000_000, time.UTC))
	y2300 := fromTime(1, time.Date(2300, 6, 1, 0, 0, 0, 250_000_000, time.UTC))
	y2300later := fromTime(1, time.Date(2300, 6, 1, 0, 0, 0, 750_000_000, time.UTC))

	if got := compareMtime(y1601, y2026, 1); got != -1 {
		t.Errorf("1601 vs 2026 = %d, want -1", got)
	}
	if got := compareMtime(y2300, y2026, 1); got != 1 {
		t.Errorf("2300 vs 2026 = %d, want 1", got)
	}
	if got := compareMtime(y2300, y2300later, 1); got != -1 {
		t.Errorf("sub-second order in 2300 = %d, want -1", got)
	}

	y1601.Size, y2026.Size = 3, 9
	res := FastCompare(FastUpdate, tree(y1601), tree(y2026), nil, SkipSet{})
	requireTasks(t, res)
}

// Review of #17: move detection keyed on size + whole seconds only.
// Two files that vanished in the same second collided, so neither move was
// found, and a new file that merely shared a vanished file's size and
// second was taken for it - renaming the old content into place on the
// other side while the baseline recorded the two as in sync.
func TestFastTwoWay_MoveSignatureUsesSubSecondPrecision(t *testing.T) {
	a, b := at(5, 100_000_000), at(5, 900_000_000)

	t.Run("same-second files are told apart", func(t *testing.T) {
		prev := map[string]db.JobFileState{"a": a, "b": b, "x": fine}
		left := map[string]db.JobFileState{"a2": a, "b2": b, "x": fine}
		right := map[string]db.JobFileState{"a": a, "b": b, "x": fine}
		res := FastCompare(FastTwoWay, left, right, prev, SkipSet{})
		requireTasks(t, res, "MoveR a2", "MoveR b2")
		for _, task := range res.Tasks {
			if want := map[string]string{"a2": "a", "b2": "b"}[task.RelPath]; task.OldRelPath != want {
				t.Fatalf("%s moved from %s, want %s", task.RelPath, task.OldRelPath, want)
			}
		}
	})

	t.Run("same size and second but a different time is not a move", func(t *testing.T) {
		prev := map[string]db.JobFileState{"a": a, "x": fine}
		left := map[string]db.JobFileState{"new": b, "x": fine}
		right := map[string]db.JobFileState{"a": a, "x": fine}
		res := FastCompare(FastTwoWay, left, right, prev, SkipSet{})
		requireTasks(t, res, "CopyL2R new", "DeleteR a")
	})

	t.Run("legacy baseline still detects a unique move", func(t *testing.T) {
		prev := map[string]db.JobFileState{"a": legacy(5)}
		left := map[string]db.JobFileState{"a2": at(5, 300_000_000)}
		right := map[string]db.JobFileState{"a": at(5, 300_000_000)}
		res := FastCompare(FastTwoWay, left, right, prev, SkipSet{})
		requireTasks(t, res, "MoveR a2")
	})
}
