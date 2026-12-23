package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// Health is what a running watch daemon records about itself for `syncd
// status` (WIL-15), in RuntimePaths.HealthPath. The daemon rewrites it
// atomically at the start and end of every cycle, so a reader never sees a
// partial file and never needs the daemon's lock.
type Health struct {
	PID        int    `json:"pid"`
	LocalRoot  string `json:"local_root"`
	RemoteRoot string `json:"remote_root"`
	DBPath     string `json:"db_path"`
	LogPath    string `json:"log_path"`
	// RemotePollSeconds is the daemon's --remote-poll: how often it runs a
	// whole-tree cycle, so how old Heartbeat may get while it is healthy.
	RemotePollSeconds float64   `json:"remote_poll_seconds"`
	Started           time.Time `json:"started"`
	// Heartbeat is when the daemon last wrote this file.
	Heartbeat time.Time `json:"heartbeat"`
	// Stopped is set on a clean shutdown.
	Stopped *time.Time `json:"stopped,omitempty"`
	// CycleRunning is set while a cycle is in progress (a deep scan over
	// SMB can take long without a heartbeat).
	CycleRunning *CycleInfo `json:"cycle_running,omitempty"`
	// LastCycle is the most recent finished (or skipped) cycle.
	LastCycle *CycleInfo `json:"last_cycle,omitempty"`
	// LastFullSuccess is when a whole-tree cycle last finished with no
	// error and no failed operation: both trees were last known in sync.
	LastFullSuccess *time.Time `json:"last_full_success,omitempty"`
	// RequestProtocol is the SyncRequestProtocol this daemon serves `syncd
	// sync-now` with; 0 if it does not. (The first version of sync-now had
	// "accepts_requests" here, and could not read today's requests.)
	RequestProtocol int `json:"request_protocol,omitempty"`
	// Requests are the last requested cycles that ended, oldest first (at
	// most MaxHealthRequests): more than one, so that whoever asked for an
	// earlier one still finds it.
	Requests []RequestInfo `json:"requests,omitempty"`
	// RemoteAvailable is whether the remote canary was readable at the
	// last cycle; RemoteError says why not.
	RemoteAvailable bool   `json:"remote_available"`
	RemoteError     string `json:"remote_error,omitempty"`
	// ConsecutiveFailures counts cycles in a row that failed or were
	// skipped; 0 after any successful one.
	ConsecutiveFailures int `json:"consecutive_failures"`
	// ConflictsResolved counts conflicts (changed on both sides) this
	// daemon has resolved by keeping both versions.
	ConflictsResolved int `json:"conflicts_resolved"`
}

// MaxHealthRequests is how many requested cycles Health keeps.
const MaxHealthRequests = 16

// Request returns the requested cycle id, or nil if none is recorded.
func (h Health) Request(id string) *CycleInfo {
	for _, r := range h.Requests {
		if r.ID == id {
			return &r.Cycle
		}
	}
	return nil
}

// RequestInfo is a cycle run because `syncd sync-now` asked for it.
type RequestInfo struct {
	ID    string    `json:"id"`
	Cycle CycleInfo `json:"cycle"`
}

// CycleInfo describes one cycle.
type CycleInfo struct {
	// Kind is "full" (remote poll, deep scan, rescan) or "scoped" (a batch
	// of local changes).
	Kind     string    `json:"kind"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	// Result is one of CycleOK, CycleFailed, CycleIncomplete,
	// CycleRemoteUnavailable, CycleRefusedDeletes; empty while running.
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	// FailedOperations is how many file or directory operations failed.
	FailedOperations int `json:"failed_operations"`
	// Unreadable is how many paths the scan could not read (the cycle
	// could not vouch for them; see the log).
	Unreadable int `json:"unreadable,omitempty"`
}

// Cycle results.
const (
	CycleOK     = "ok"
	CycleFailed = "failed"
	// CycleIncomplete: no error, but some paths could not be read.
	CycleIncomplete        = "incomplete"
	CycleRemoteUnavailable = "remote_unavailable"
	CycleRefusedDeletes    = "refused_deletes"
)

// WriteHealth replaces path with h, atomically (path+".tmp", then rename)
// and readable only by the user. Only the daemon holding the pair's lock
// writes it. The temporary is created afresh and exclusively, so a link
// planted at its name is removed, never written through.
func WriteHealth(path string, h Health) error {
	b, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	tmp := HealthTempPath(path)
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("write health: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stateFileMode)
	if err != nil {
		return fmt.Errorf("write health: %w", err)
	}
	_, werr := f.Write(append(b, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write health: %w", werr)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write health: %w", err)
	}
	return nil
}

// HealthTempPath is the temporary file WriteHealth writes path through.
func HealthTempPath(path string) string { return path + ".tmp" }

// ReadHealth reads the health file at path. A missing file is reported as
// an error matching os.ErrNotExist.
func ReadHealth(path string) (Health, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Health{}, err
	}
	var h Health
	if err := json.Unmarshal(b, &h); err != nil {
		return Health{}, fmt.Errorf("read health %s: %w", path, err)
	}
	return h, nil
}

// ProcessAlive reports whether a process with pid exists (signal 0). A
// process owned by someone else (EPERM) counts as alive.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// DaemonAlive reports whether the daemon that recorded h is still running:
// its pid exists and that process started no later than h.Started, so a
// pid reused by a later process does not count. If the process's start
// time cannot be read, a live pid is taken as the daemon.
func DaemonAlive(h Health) bool {
	if !ProcessAlive(h.PID) {
		return false
	}
	start, err := processStartTime(h.PID)
	if err != nil || h.Started.IsZero() {
		return true
	}
	// A little slack: the daemon records Started just after it starts.
	return !start.After(h.Started.Add(2 * time.Second))
}
