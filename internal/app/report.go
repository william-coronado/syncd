package app

import (
	"errors"
	"path/filepath"
	"slices"
	"sort"

	"syncd/internal/reconcile"
)

// JobReport is a machine-readable account of one sync job (WIL-16): what
// it planned, what happened, and why it stopped if it did. SyncOnce fills
// the one SyncOptions.Report points at; `syncd sync --json` prints them.
// Every list is sorted and never nil, so it encodes as [] rather than null.
type JobReport struct {
	Name   string `json:"name"`
	Left   string `json:"left"`  // absolute
	Right  string `json:"right"` // absolute
	Mode   string `json:"mode"`  // mirror, update or two-way
	Engine string `json:"engine"`
	// Status is the job's outcome; see the JobStatus constants.
	Status JobStatus `json:"status"`
	// Error is the job's error, if it ended with one.
	Error string `json:"error,omitempty"`
	// DryRun reports a preview: Actions were planned, nothing ran.
	DryRun bool `json:"dry_run"`
	// Executed reports that execution of a non-empty plan began. Some
	// actions may still have failed, been deferred, or (on cancellation)
	// never started: each of those is in Failures or Deferred. False for
	// a dry run, a plan with nothing to do, a declined or refused run,
	// and a run that failed or was cancelled before executing.
	Executed bool `json:"executed"`
	// Files is how many files the scan found on each side: what the plan's
	// deletions are judged against. Nil if the job stopped before planning.
	Files *SideCounts `json:"files,omitempty"`
	// Counts is the number of planned actions per action name.
	Counts map[string]int `json:"counts"`
	// Actions is every planned action - the whole plan, never truncated.
	Actions []ReportAction `json:"actions"`
	// Conflicts are paths changed on both sides that the plan resolves
	// (keeping the losing version as a conflict copy).
	Conflicts []string `json:"conflicts"`
	// Unresolved are two-way conflicts the fast engine could not resolve
	// (both sides changed with equal mtimes): left untouched, exit 3.
	Unresolved []string `json:"unresolved"`
	// Failures are actions that were attempted and failed.
	Failures []ReportFailure `json:"failures"`
	// Deferred are actions skipped because their destination changed
	// after the scan; the next run plans them afresh.
	Deferred []ReportAction `json:"deferred"`
	// DeleteRefusal is set when an unattended (--yes) run planned more
	// deletions than --max-delete allows and was refused before changing
	// anything.
	DeleteRefusal *DeleteRefusalReport `json:"delete_refusal,omitempty"`
	// FailedOperations counts every failed operation, including directory
	// operations, which Failures does not list.
	FailedOperations int `json:"failed_operations"`
}

// SideCounts is a number of files per side.
type SideCounts struct {
	Left  int `json:"left"`
	Right int `json:"right"`
}

// JobStatus is a JobReport's outcome.
type JobStatus string

const (
	// StatusPlanned: the plan is waiting for confirmation. Only the "plan"
	// event of `syncd sync --events` carries it; no finished job does.
	StatusPlanned JobStatus = "planned"
	// StatusDryRun: --dry-run; Actions is the preview.
	StatusDryRun JobStatus = "dry_run"
	// StatusNoChanges: nothing to do (a two-way baseline may still have
	// been recorded).
	StatusNoChanges JobStatus = "no_changes"
	// StatusCompleted: every planned action ran.
	StatusCompleted JobStatus = "completed"
	// StatusUnresolved: completed, but Unresolved conflicts remain.
	StatusUnresolved JobStatus = "unresolved"
	// StatusDeclined: the confirmation prompt was answered no.
	StatusDeclined JobStatus = "declined"
	// StatusRefused: over --max-delete; nothing was changed.
	StatusRefused JobStatus = "refused"
	// StatusFailed: the job, or some of its actions, failed.
	StatusFailed JobStatus = "failed"
)

// ReportAction is one planned operation. Action is engine-neutral
// (copy_left_to_right, delete_right, move_left, conflict_left_wins,
// conflict_keep_both, mkdir_right, rmdir_left, ...); Type is the engine's
// own name for it (CopyL2R, UPLOAD, MKDIR_REMOTE, ...).
type ReportAction struct {
	Action string `json:"action"`
	Type   string `json:"type"`
	Path   string `json:"path"`
	// From is a move's source path.
	From string `json:"from,omitempty"`
}

// ReportFailure is an action that failed.
type ReportFailure struct {
	ReportAction
	Error string `json:"error"`
}

// DeleteRefusalReport details a run refused by its delete limit.
type DeleteRefusalReport struct {
	Side    string `json:"side"`
	Deletes int    `json:"deletes"`
	Total   int    `json:"total"`
	Limit   string `json:"limit"`
}

// newJobReport starts r for opts.
func (r *JobReport) start(opts SyncOptions) {
	if r == nil {
		return
	}
	r.Name = opts.Name
	r.Left, r.Right = absOrRaw(opts.Left), absOrRaw(opts.Right)
	r.Mode = string(opts.Mode)
	r.Engine = "fast"
	if opts.UseHash {
		r.Engine = "hash"
		r.Mode = string(reconcile.FastTwoWay)
	}
	r.DryRun = opts.DryRun
	r.Status, r.Error, r.Executed, r.DeleteRefusal, r.FailedOperations = "", "", false, nil, 0
	r.Files = nil
	r.Counts = map[string]int{}
	r.Actions, r.Conflicts, r.Unresolved = []ReportAction{}, []string{}, []string{}
	r.Failures, r.Deferred = []ReportFailure{}, []ReportAction{}
}

var fastActionNames = map[reconcile.FastTaskType]string{
	reconcile.CopyL2R:     "copy_left_to_right",
	reconcile.CopyR2L:     "copy_right_to_left",
	reconcile.DeleteL:     "delete_left",
	reconcile.DeleteR:     "delete_right",
	reconcile.MoveL:       "move_left",
	reconcile.MoveR:       "move_right",
	reconcile.ConflictL2R: "conflict_left_wins",
	reconcile.ConflictR2L: "conflict_right_wins",
}

var robustActionNames = map[string]string{
	string(reconcile.ActionUpload):       "copy_left_to_right",
	string(reconcile.ActionDownload):     "copy_right_to_left",
	string(reconcile.ActionDeleteLocal):  "delete_left",
	string(reconcile.ActionDeleteRemote): "delete_right",
	string(reconcile.ActionConflict):     "conflict_keep_both",
	string(DirCreateLocal):               "mkdir_left",
	string(DirCreateRemote):              "mkdir_right",
	string(DirRemoveLocal):               "rmdir_left",
	string(DirRemoveRemote):              "rmdir_right",
}

func actionName(names map[string]string, typ string) string {
	if n, ok := names[typ]; ok {
		return n
	}
	return typ
}

func fastReportAction(t reconcile.FastTask) ReportAction {
	name, ok := fastActionNames[t.Type]
	if !ok {
		name = string(t.Type)
	}
	return ReportAction{Action: name, Type: string(t.Type), Path: t.RelPath, From: t.OldRelPath}
}

func robustReportAction(a reconcile.Action) ReportAction {
	return ReportAction{Action: actionName(robustActionNames, string(a.Type)), Type: string(a.Type), Path: a.Path}
}

// scanned records how many files each side holds.
func (r *JobReport) scanned(left, right int) {
	if r != nil {
		r.Files = &SideCounts{Left: left, Right: right}
	}
}

// planFast records a fast plan.
func (r *JobReport) planFast(tasks []reconcile.FastTask, unresolved []string) {
	if r == nil {
		return
	}
	for _, t := range tasks {
		ra := fastReportAction(t)
		r.addAction(ra)
		if t.Type == reconcile.ConflictL2R || t.Type == reconcile.ConflictR2L {
			r.Conflicts = append(r.Conflicts, t.RelPath)
		}
	}
	r.Unresolved = append(r.Unresolved, unresolved...)
}

// planRobust records a --hash plan: file actions plus the directory
// operations that change a tree.
func (r *JobReport) planRobust(actions []reconcile.Action, dirOps []DirOp) {
	if r == nil {
		return
	}
	r.Actions, r.Conflicts, r.Counts = []ReportAction{}, []string{}, map[string]int{}
	for _, a := range actions {
		r.addAction(robustReportAction(a))
		if a.Type == reconcile.ActionConflict {
			r.Conflicts = append(r.Conflicts, a.Path)
		}
	}
	for _, op := range dirOps {
		r.addAction(dirReportAction(op))
	}
}

func dirReportAction(op DirOp) ReportAction {
	return ReportAction{Action: actionName(robustActionNames, string(op.Kind)), Type: string(op.Kind), Path: op.Path}
}

func (r *JobReport) addAction(ra ReportAction) {
	r.Actions = append(r.Actions, ra)
	r.Counts[ra.Action]++
}

// fail records a failed action. Not safe for concurrent use: callers on
// several goroutines serialize their calls.
func (r *JobReport) fail(ra ReportAction, err error) {
	if r == nil {
		return
	}
	r.Failures = append(r.Failures, ReportFailure{ReportAction: ra, Error: err.Error()})
}

func (r *JobReport) setExecuted() {
	if r != nil {
		r.Executed = true
	}
}

func (r *JobReport) deferFast(tasks []reconcile.FastTask) {
	if r == nil {
		return
	}
	for _, t := range tasks {
		r.Deferred = append(r.Deferred, fastReportAction(t))
	}
}

// finish sets r's status from the job's error and sorts its lists.
func (r *JobReport) finish(err error) {
	if r == nil {
		return
	}
	var dle *reconcile.DeleteLimitError
	switch {
	case errors.As(err, &dle):
		r.Status = StatusRefused
		r.DeleteRefusal = &DeleteRefusalReport{Side: dle.Side, Deletes: dle.Deletes, Total: dle.Total, Limit: dle.Limit}
	case errors.Is(err, ErrAborted):
		r.Status = StatusDeclined
	case errors.Is(err, ErrUnresolvedConflicts):
		r.Status = StatusUnresolved
	case err != nil:
		r.Status = StatusFailed
	case r.DryRun:
		r.Status = StatusDryRun
	case len(r.Actions) == 0:
		r.Status = StatusNoChanges
	default:
		r.Status = StatusCompleted
	}
	if err != nil {
		r.Error = err.Error()
	}
	if len(r.Actions) == 0 {
		r.Executed = false // nothing to carry out
	}
	if r.FailedOperations < len(r.Failures) {
		r.FailedOperations = len(r.Failures)
	}
	r.sort()
	r.Left, r.Right = filepath.Clean(r.Left), filepath.Clean(r.Right)
}

// sort orders every list by path.
func (r *JobReport) sort() {
	for _, list := range [][]ReportAction{r.Actions, r.Deferred} {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].Path != list[j].Path {
				return list[i].Path < list[j].Path
			}
			return list[i].Action < list[j].Action
		})
	}
	sort.SliceStable(r.Failures, func(i, j int) bool { return r.Failures[i].Path < r.Failures[j].Path })
	sort.Strings(r.Conflicts)
	sort.Strings(r.Unresolved)
}

// Planned returns the report of a plan waiting for confirmation, sorted like
// a finished one. It shares nothing with r that the run goes on to change.
func (r *JobReport) Planned() *JobReport {
	p := *r
	p.Status = StatusPlanned
	p.Actions, p.Deferred = slices.Clone(r.Actions), slices.Clone(r.Deferred)
	p.Failures = slices.Clone(r.Failures)
	p.Conflicts, p.Unresolved = slices.Clone(r.Conflicts), slices.Clone(r.Unresolved)
	p.sort()
	return &p
}

// FailedJobReport is the report of a job that failed before SyncOnce ran
// (an invalid mode, a held lock).
func FailedJobReport(name, left, right, mode string, useHash bool, err error) *JobReport {
	r := &JobReport{}
	r.start(SyncOptions{Name: name, Left: left, Right: right, Mode: reconcile.FastMode(mode), UseHash: useHash})
	r.finish(err)
	return r
}
