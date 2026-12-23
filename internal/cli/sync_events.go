package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"syncd/internal/app"
)

// syncEventVersion is the event format's version; it changes only when a
// field is removed or changes meaning.
const syncEventVersion = 1

// syncEvent is one line of `syncd sync --events`.
//
//	plan      Job is the planned job (status "planned"). The run now waits
//	          for one line on stdin: "y" or "yes" runs exactly this plan,
//	          anything else, or end of input, declines it. Not sent with
//	          --yes or --dry-run, or when there is nothing to do.
//	progress  Progress is how far the transfers are (fast engine only).
//	result    Job is the finished job's report. Always the last event.
type syncEvent struct {
	Version  int            `json:"version"`
	Event    string         `json:"event"`
	Job      *app.JobReport `json:"job,omitempty"`
	Progress *syncProgress  `json:"progress,omitempty"`
}

// syncProgress counts finished actions, and the bytes they transferred.
type syncProgress struct {
	Done  int   `json:"done"`
	Total int   `json:"total"`
	Bytes int64 `json:"bytes"`
}

// eventWriter writes events, one per line, from any goroutine. The first
// failed write calls onError and is remembered; later events are dropped.
type eventWriter struct {
	mu      sync.Mutex
	w       io.Writer
	onError func()
	err     error
}

func (e *eventWriter) emit(ev syncEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}
	ev.Version = syncEventVersion
	if err := json.NewEncoder(e.w).Encode(ev); err != nil {
		e.err = fmt.Errorf("write event: %w", err)
		e.onError()
	}
	return e.err
}

// runSyncEvents runs job, reporting to (and confirmed by) the program that
// started it. If that program goes away - its end of stdout or stdin
// closes - a plan still waiting is declined, and a running sync is
// cancelled as by an interrupt, so copies in flight clean up.
func runSyncEvents(ctx context.Context, job SyncJob, ropts syncRunOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// By default a write to a closed stdout kills a Go process outright.
	// With SIGPIPE handled the write fails instead, and onError cancels.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	if ropts.Stdout == nil {
		ropts.Stdout = os.Stdout
	}
	if ropts.Stdin == nil {
		ropts.Stdin = os.Stdin
	}
	events := &eventWriter{w: ropts.Stdout, onError: cancel}
	report := &app.JobReport{}
	in := bufio.NewReader(ropts.Stdin)
	ropts.confirm = func(string) bool {
		plan := *report
		plan.Status = app.StatusPlanned
		if events.emit(syncEvent{Event: "plan", Job: &plan}) != nil {
			return false
		}
		return readAnswer(ctx, in)
	}
	if !ropts.UseHash {
		ropts.progress = &eventProgress{events: events, now: time.Now}
	}

	runErr := runSyncJob(ctx, job, ropts, report)
	if report.Status == "" { // failed before SyncOnce started
		report = app.FailedJobReport(job.Name, job.Left, job.Right, job.Mode, ropts.UseHash, runErr)
	}
	if errors.Is(runErr, app.ErrAborted) {
		runErr = nil // declining is an answer, not a failure
	}
	return errors.Join(runErr, events.emit(syncEvent{Event: "result", Job: report}))
}

// readAnswer reads one line and reports whether it says yes. It stops
// waiting, as a no, when ctx is cancelled.
func readAnswer(ctx context.Context, in *bufio.Reader) bool {
	answer := make(chan string, 1)
	go func() {
		line, _ := in.ReadString('\n')
		answer <- line
	}()
	select {
	case <-ctx.Done():
		return false
	case line := <-answer:
		if ctx.Err() != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		}
		return false
	}
}

// eventProgressInterval limits how often progress is reported.
const eventProgressInterval = 200 * time.Millisecond

// eventProgress is the execute.ProgressSink behind "progress" events: one
// at the start, at most one per interval, and one at the end.
type eventProgress struct {
	events *eventWriter
	now    func() time.Time

	mu   sync.Mutex
	p    syncProgress
	last time.Time
}

func (e *eventProgress) Start(total int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.p = syncProgress{Total: total}
	e.send()
}

func (e *eventProgress) Advance(n int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.p.Done++
	e.p.Bytes += n
	if e.now().Sub(e.last) >= eventProgressInterval {
		e.send()
	}
}

func (e *eventProgress) Done() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.send()
}

func (e *eventProgress) send() {
	e.last = e.now()
	p := e.p
	_ = e.events.emit(syncEvent{Event: "progress", Progress: &p})
}
