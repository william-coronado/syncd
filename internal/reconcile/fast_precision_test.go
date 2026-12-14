package reconcile

import (
	"testing"
	"time"

	"syncd/internal/db"
)

// WIL-8: the fast reconciler compared modification times as whole Unix
// seconds, so an older source and a destination edited 800 ms later in the
// same second looked equally old - and update mode, seeing different sizes,
// copied the older source over the newer edit.

const sec = int64(1_700_000_000)

// at is a scanned state: size plus a full-resolution mtime, sec seconds and
// ns nanoseconds past the epoch, as toJobFileStates records it.
func at(size, ns int64) db.JobFileState {
	full := sec*1_000_000_000 + ns
	return db.JobFileState{Size: size, Mtime: full / 1_000_000_000, MtimeNs: full}
}

// legacy is a job_state row written before mtime_ns existed: seconds only.
func legacy(size int64) db.JobFileState {
	return db.JobFileState{Size: size, Mtime: sec}
}

func hasTask(res FastResult, typ FastTaskType, rel string) bool {
	for _, task := range res.Tasks {
		if task.Type == typ && task.RelPath == rel {
			return true
		}
	}
	return false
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
			res := FastCompare(FastUpdate, map[string]db.JobFileState{"doc": tc.l}, map[string]db.JobFileState{"doc": tc.r}, nil, SkipSet{})
			if got := hasTask(res, CopyL2R, "doc"); got != tc.wantCopy {
				t.Fatalf("copy = %v, want %v (tasks %+v)", got, tc.wantCopy, res.Tasks)
			}
		})
	}
}

// A copy keeps the source's mtime only to the destination filesystem's
// precision: SMB/NTFS store 100 ns, HFS+ and many others whole seconds,
// exFAT 10 ms. Comparing at full resolution would see every such copy as
// different forever (mirror recopying on every run); the comparison has to
// happen at the precision both timestamps actually carry.
func TestCompareMtime_CoarserFilesystemPrecision(t *testing.T) {
	cases := []struct {
		name string
		a, b db.JobFileState
		want int
	}{
		{"ns vs its 100 ns truncation (SMB)", at(1, 123_456_789), at(1, 123_456_700), 0},
		{"ns vs its whole-second truncation", at(1, 123_456_789), at(1, 0), 0},
		{"ns vs its 10 ms truncation (exFAT)", at(1, 123_456_789), at(1, 120_000_000), 0},
		{"different 100 ns ticks", at(1, 123_456_800), at(1, 123_456_700), 1},
		{"sub-second order", at(1, 100_000_000), at(1, 900_000_000), -1},
		{"different seconds", at(1, 0), db.JobFileState{Size: 1, Mtime: sec + 1, MtimeNs: (sec + 1) * 1_000_000_000}, -1},
		{"legacy seconds-only row equals any time in that second", legacy(1), at(1, 999_999_999), 0},
		{"legacy seconds-only row, later second", legacy(1), db.JobFileState{Size: 1, Mtime: sec + 1, MtimeNs: (sec+1)*1_000_000_000 + 5}, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareMtime(tc.a, tc.b); got != tc.want {
				t.Fatalf("compareMtime = %d, want %d", got, tc.want)
			}
			if got := compareMtime(tc.b, tc.a); got != -tc.want {
				t.Fatalf("compareMtime reversed = %d, want %d", got, -tc.want)
			}
		})
	}
}

func TestFastMirror_SubSecondDifferenceCopies(t *testing.T) {
	res := FastCompare(FastMirror,
		map[string]db.JobFileState{"doc": at(5, 900_000_000)},
		map[string]db.JobFileState{"doc": at(5, 100_000_000)}, nil, SkipSet{})
	if !hasTask(res, CopyL2R, "doc") {
		t.Fatalf("mirror must copy a same-size file whose mtime differs within the second, tasks %+v", res.Tasks)
	}
	res = FastCompare(FastMirror,
		map[string]db.JobFileState{"doc": at(5, 123_456_789)},
		map[string]db.JobFileState{"doc": at(5, 123_456_700)}, nil, SkipSet{})
	if len(res.Tasks) != 0 {
		t.Fatalf("mirror must not recopy a file whose destination only lost sub-100 ns precision, tasks %+v", res.Tasks)
	}
}

func TestFastTwoWay_SubSecondConflictNewerWins(t *testing.T) {
	prev := map[string]db.JobFileState{"doc": at(1, 0)}
	res := FastCompare(FastTwoWay,
		map[string]db.JobFileState{"doc": at(2, 100_000_000)},
		map[string]db.JobFileState{"doc": at(3, 900_000_000)}, prev, SkipSet{})
	if !hasTask(res, ConflictR2L, "doc") {
		t.Fatalf("right is 800 ms newer: want ConflictR2L, tasks %+v", res.Tasks)
	}
}

// Rows written by an older syncd carry whole seconds only. A file that has
// not changed since must still read as unchanged against them, and one that
// changed within that same second at the same size is indistinguishable -
// exactly as before - rather than suddenly looking changed.
func TestFastTwoWay_LegacySecondResolutionBaseline(t *testing.T) {
	prev := map[string]db.JobFileState{"doc": legacy(5)}
	res := FastCompare(FastTwoWay,
		map[string]db.JobFileState{"doc": at(5, 123_456_789)},
		map[string]db.JobFileState{"doc": at(5, 123_456_700)}, prev, SkipSet{})
	if len(res.Tasks) != 0 {
		t.Fatalf("unchanged files against a legacy baseline must produce no tasks, got %+v", res.Tasks)
	}
	if got := res.NewState["doc"]; got.MtimeNs == 0 {
		t.Fatalf("new baseline should carry full precision, got %+v", got)
	}

	res = FastCompare(FastTwoWay,
		map[string]db.JobFileState{"doc": at(9, 123_456_789)},
		map[string]db.JobFileState{"doc": at(5, 123_456_700)}, prev, SkipSet{})
	if !hasTask(res, CopyL2R, "doc") {
		t.Fatalf("a size change against a legacy baseline must still copy, tasks %+v", res.Tasks)
	}
}

// fromTime is a scanned state for t, built the way toJobFileStates builds
// it: whole seconds from Unix(), full resolution from UnixNano() - which
// wraps for times outside roughly 1678-2262.
func fromTime(size int64, t time.Time) db.JobFileState {
	return db.JobFileState{Size: size, Mtime: t.Unix(), MtimeNs: t.UnixNano()}
}

// Codex review of #17: comparing absolute nanoseconds reversed the order of
// times whose UnixNano() overflows. A source dated 1601 (the Windows epoch)
// looked newer than a 2026 destination, and update mode copied it over.
func TestCompareMtime_OutsideUnixNanoRange(t *testing.T) {
	y1601 := fromTime(1, time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC))
	y2026 := fromTime(1, time.Date(2026, 12, 14, 9, 0, 0, 500_000_000, time.UTC))
	y2300 := fromTime(1, time.Date(2300, 6, 1, 0, 0, 0, 250_000_000, time.UTC))
	y2300later := fromTime(1, time.Date(2300, 6, 1, 0, 0, 0, 750_000_000, time.UTC))

	if got := compareMtime(y1601, y2026); got != -1 {
		t.Errorf("1601 vs 2026 = %d, want -1", got)
	}
	if got := compareMtime(y2300, y2026); got != 1 {
		t.Errorf("2300 vs 2026 = %d, want 1", got)
	}
	if got := compareMtime(y2300, y2300later); got != -1 {
		t.Errorf("sub-second order in 2300 = %d, want -1", got)
	}

	res := FastCompare(FastUpdate,
		map[string]db.JobFileState{"doc": {Size: 3, Mtime: y1601.Mtime, MtimeNs: y1601.MtimeNs}},
		map[string]db.JobFileState{"doc": {Size: 9, Mtime: y2026.Mtime, MtimeNs: y2026.MtimeNs}}, nil, SkipSet{})
	if hasTask(res, CopyL2R, "doc") {
		t.Fatalf("update copied a 1601 source over a 2026 destination: %+v", res.Tasks)
	}
}
