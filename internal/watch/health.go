package watch

import (
	"os"
	"time"

	"syncd/internal/runtime"
)

// healthRecorder keeps the daemon's runtime.Health and writes it to path
// after every change (WIL-15). A nil recorder, or one with no path, records
// nothing. Writing is best-effort: a failure is logged once and never
// affects syncing. Used only from Run's goroutine.
type healthRecorder struct {
	path   string
	h      runtime.Health
	logger *runtime.Logger
	warned bool
	now    func() time.Time
}

func newHealthRecorder(path string, base runtime.Health, logger *runtime.Logger) *healthRecorder {
	if path == "" {
		return nil
	}
	r := &healthRecorder{path: path, h: base, logger: logger, now: time.Now}
	// A restart does not forget when the pair was last known in sync.
	if prev, err := runtime.ReadHealth(path); err == nil && prev.LocalRoot == base.LocalRoot && prev.RemoteRoot == base.RemoteRoot {
		r.h.LastFullSuccess = prev.LastFullSuccess
	}
	r.h.PID = os.Getpid()
	r.h.Started = r.now()
	r.write()
	return r
}

func (r *healthRecorder) write() {
	r.h.Heartbeat = r.now()
	if err := runtime.WriteHealth(r.path, r.h); err != nil && !r.warned {
		r.warned = true
		r.logger.Warn("watch: could not record health for 'syncd status'", map[string]any{"error": err.Error()})
	}
}

// begin records that a cycle of kind started.
func (r *healthRecorder) begin(kind string) {
	if r == nil {
		return
	}
	r.h.CycleRunning = &runtime.CycleInfo{Kind: kind, Started: r.now()}
	r.write()
}

// end records how the running cycle ended.
func (r *healthRecorder) end(result string, err error, out cycleOutcome) {
	if r == nil {
		return
	}
	c := runtime.CycleInfo{Kind: "full", Started: r.now()}
	if r.h.CycleRunning != nil {
		c = *r.h.CycleRunning
	}
	c.Finished = r.now()
	c.Result = result
	c.FailedOperations = out.failures
	c.Unreadable = out.unreadable
	if err != nil {
		c.Error = err.Error()
	}
	r.h.CycleRunning = nil
	r.h.LastCycle = &c
	r.h.ConflictsResolved += out.conflicts
	if result == runtime.CycleRemoteUnavailable {
		r.h.RemoteAvailable = false
		r.h.RemoteError = c.Error
	} else {
		r.h.RemoteAvailable = true
		r.h.RemoteError = ""
	}
	if result == runtime.CycleOK {
		r.h.ConsecutiveFailures = 0
		if c.Kind == "full" {
			t := c.Finished
			r.h.LastFullSuccess = &t
		}
	} else {
		r.h.ConsecutiveFailures++
	}
	r.write()
}

// abandon forgets the running cycle without recording an outcome (it was
// cut short by shutdown).
func (r *healthRecorder) abandon() {
	if r == nil {
		return
	}
	r.h.CycleRunning = nil
	r.write()
}

// stop records a clean shutdown.
func (r *healthRecorder) stop() {
	if r == nil {
		return
	}
	t := r.now()
	r.h.Stopped = &t
	r.h.CycleRunning = nil
	r.write()
}
