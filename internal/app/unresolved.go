package app

import (
	"errors"
	"fmt"
	"strings"
)

// ErrUnresolvedConflicts reports two-way paths a run left untouched because
// both sides changed with the same modification time and different sizes
// (WIL-11): size+mtime cannot tell which edit is newer. The run's other
// work completed; these paths stay unresolved, and reported, every run
// until the user resolves them.
var ErrUnresolvedConflicts = errors.New("unresolved two-way conflicts")

// unresolvedLabel heads the unresolved group in a two-way summary.
const unresolvedLabel = "UNRESOLVED (changed on both sides, same modification time, different sizes: left untouched, resolve by hand)"

func unresolvedConflictsError(paths []string) error {
	const show = 10
	listed := paths
	more := ""
	if len(listed) > show {
		listed, more = listed[:show], fmt.Sprintf(" and %d more", len(paths)-show)
	}
	return fmt.Errorf("%w: %d path(s) changed on both sides with the same modification time and different sizes were left untouched: %s%s; keep the version you want on both sides, or run with --hash to compare contents (it keeps both as a conflict copy)",
		ErrUnresolvedConflicts, len(paths), strings.Join(listed, ", "), more)
}
