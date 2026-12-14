package reconcile

import (
	"reflect"
	"testing"

	"syncd/internal/db"
)

// WIL-11: both sides changed with the same mtime and different sizes. The
// reconciler leaves both alone and records no baseline (it cannot pick a
// winner without content), but must say so.
func TestFastTwoWay_TiedConflictIsReportedUnresolved(t *testing.T) {
	left := map[string]db.JobFileState{"doc": {Size: 3, Mtime: 100}, "same": {Size: 1, Mtime: 5}}
	right := map[string]db.JobFileState{"doc": {Size: 9, Mtime: 100}, "same": {Size: 1, Mtime: 5}}
	res := FastCompare(FastTwoWay, left, right, nil, SkipSet{})
	if len(res.Tasks) != 0 {
		t.Fatalf("tasks = %+v, want none", res.Tasks)
	}
	if !reflect.DeepEqual(res.Unresolved, []string{"doc"}) {
		t.Fatalf("Unresolved = %v, want [doc]", res.Unresolved)
	}
	if _, ok := res.NewState["doc"]; ok {
		t.Fatal("an unresolved conflict must not get a fabricated baseline")
	}
	if _, ok := res.NewState["same"]; !ok {
		t.Fatal("identical files should still be baselined")
	}
}
