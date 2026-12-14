package app

import (
	"errors"
	"fmt"
	"sort"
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

// UnresolvedConflictsError is the ErrUnresolvedConflicts a run returns:
// Paths holds every unresolved path, sorted, for a caller that needs them
// all; the message names the first few, since the run's summary has
// already listed every one under UNRESOLVED.
type UnresolvedConflictsError struct {
	Paths []string
}

func (e *UnresolvedConflictsError) Is(target error) bool { return target == ErrUnresolvedConflicts }

func (e *UnresolvedConflictsError) Error() string {
	const show = 10
	listed := e.Paths
	more := ""
	if len(listed) > show {
		listed, more = listed[:show], fmt.Sprintf(" and %d more (all listed under UNRESOLVED above)", len(e.Paths)-show)
	}
	return fmt.Sprintf("%v: %d path(s) changed on both sides with the same modification time and different sizes were left untouched: %s%s; keep the version you want on both sides, or run with --hash to compare contents (it keeps both as a conflict copy)",
		ErrUnresolvedConflicts, len(e.Paths), strings.Join(listed, ", "), more)
}

func unresolvedConflictsError(paths []string) error {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	return &UnresolvedConflictsError{Paths: sorted}
}

// unresolvedSummary is the UNRESOLVED part of a two-way summary on its
// own, for an unattended run that shows no confirm prompt.
func unresolvedSummary(opts SyncOptions, paths []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sync %q (%s): %d unresolved conflict(s)", opts.Name, opts.Mode, len(paths))
	appendUnresolvedGroup(&b, paths)
	return b.String()
}

// appendUnresolvedGroup lists every unresolved path - never capped like
// other summary groups, since each one needs the user.
func appendUnresolvedGroup(b *strings.Builder, paths []string) {
	if len(paths) == 0 {
		return
	}
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	fmt.Fprintf(b, "\n  %s: %d", unresolvedLabel, len(sorted))
	for _, p := range sorted {
		fmt.Fprintf(b, "\n    %s", p)
	}
}
