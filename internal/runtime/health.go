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

// CycleInfo describes one cycle.
type CycleInfo struct {
	// Kind is "full" (remote poll, deep scan, rescan) or "scoped" (a batch
	// of local changes).
	Kind     string    `json:"kind"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	// Result is one of CycleOK, CycleFailed, CycleRemoteUnavailable,
	// CycleRefusedDeletes; empty while running.
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	// FailedOperations is how many file or directory operations failed.
	FailedOperations int `json:"failed_operations"`
}

// Cycle results.
const (
	CycleOK                = "ok"
	CycleFailed            = "failed"
	CycleRemoteUnavailable = "remote_unavailable"
	CycleRefusedDeletes    = "refused_deletes"
)

// WriteHealth replaces path with h, atomically (path+".tmp", then rename)
// and readable only by the user. Only the daemon holding the pair's lock
// writes it, so the fixed temporary name cannot collide.
func WriteHealth(path string, h Health) error {
	b, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	tmp := HealthTempPath(path)
	if err := os.WriteFile(tmp, append(b, '\n'), stateFileMode); err != nil {
		return fmt.Errorf("write health: %w", err)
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
