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

	"golang.org/x/sys/unix"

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
	// stopping is closed when the run is cancelled: a write that a stalled
	// reader blocks is then given up after eventWriteGrace, since it would
	// keep the run, and the job's lock, for as long as the reader likes.
	stopping <-chan struct{}
}

// eventWriteGrace is how long a cancelled run still waits for its reader; a
// variable for tests.
var eventWriteGrace = 2 * time.Second

func (e *eventWriter) emit(ev syncEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}
	ev.Version = syncEventVersion
	line, err := json.Marshal(ev)
	if err == nil {
		err = e.write(append(line, '\n'))
	}
	if err != nil {
		e.err = fmt.Errorf("write event: %w", err)
		e.onError()
	}
	return e.err
}

func (e *eventWriter) write(line []byte) error {
	done := make(chan error, 1)
	go func() {
		_, err := e.w.Write(line)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-e.stopping:
	}
	select {
	case err := <-done:
		return err
	case <-time.After(eventWriteGrace):
		return errors.New("the program reading the events stopped reading")
	}
}

// readerPollInterval is how often watchReader looks.
const readerPollInterval = 500 * time.Millisecond

// watchReader calls gone once the program reading w has closed its end, until
// ctx is done. Writing shows that too, but a run has nothing to write while it
// scans, waits for its answer or copies a large file. It sees pipes and
// sockets; for any other w it finds nothing.
func watchReader(ctx context.Context, w io.Writer, gone func()) {
	f, ok := w.(*os.File)
	if !ok {
		return
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return
	}
	ticker := time.NewTicker(readerPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		closed := false
		if conn.Control(func(fd uintptr) {
			// macOS reports the hang-up only to a poll that asks for
			// something; Linux calls it an error.
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
			n, err := unix.Poll(fds, 0)
			closed = err == nil && n > 0 && fds[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0
		}) != nil {
			return
		}
		if closed {
			gone()
			return
		}
	}
}

// runSyncEvents runs job, reporting to (and confirmed by) the program that
// started it. If that program goes away, a plan still waiting is declined,
// and a running sync is cancelled as by an interrupt, so copies in flight
// clean up. (It is gone when its end of stdout closes; closing stdin only
// declines, as a program may close it once it has answered.)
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
	events := &eventWriter{w: ropts.Stdout, onError: cancel, stopping: ctx.Done()}
	go watchReader(ctx, ropts.Stdout, cancel)
	report := &app.JobReport{}
	in := bufio.NewReader(ropts.Stdin)
	ropts.confirm = func(string) bool {
		if events.emit(syncEvent{Event: "plan", Job: report.Planned()}) != nil {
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
