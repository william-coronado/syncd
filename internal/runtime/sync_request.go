package runtime

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// A sync request is how `syncd sync-now` asks a running watch daemon for a
// whole-tree cycle: a file holding a random ID, at RuntimePaths.RequestPath,
// that the daemon removes when it starts that cycle and names in
// Health.LastRequest when the cycle ends. A file rather than a signal: a
// daemon too old to know the request ignores it, where an unhandled signal
// would kill it mid-copy.

// requestWriteGrace is how long a request file may stay empty (created, its
// ID not written yet) before it is taken for one whose writer died.
const requestWriteGrace = 2 * time.Second

// WriteSyncRequest leaves a request at path and returns its ID. If one is
// already waiting, that one's ID is returned (created false): the cycle it
// gets starts after this call too.
func WriteSyncRequest(path string) (id string, created bool, err error) {
	id = rand.Text()
	deadline := time.Now().Add(2 * requestWriteGrace)
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stateFileMode)
		if err == nil {
			_, werr := f.WriteString(id + "\n")
			if err := errors.Join(werr, f.Close()); err != nil {
				_ = os.Remove(path)
				return "", false, fmt.Errorf("write sync request: %w", err)
			}
			return id, true, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", false, fmt.Errorf("write sync request: %w", err)
		}
		if waiting := readSyncRequest(path); waiting != "" {
			return waiting, false, nil
		}
		if time.Now().After(deadline) {
			return "", false, fmt.Errorf("write sync request: %s exists but holds no request; remove it and try again", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readSyncRequest returns the ID waiting at path, or "". An empty file past
// its grace period is removed.
func readSyncRequest(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	// Only a whole line: the writer may be part-way through.
	if id, _, ok := strings.Cut(string(b), "\n"); ok {
		return strings.TrimSpace(id)
	}
	if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > requestWriteGrace {
		_ = os.Remove(path)
	}
	return ""
}

// SyncRequestWaiting reports whether a request file is at path.
func SyncRequestWaiting(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TakeSyncRequest removes the request at path and returns its ID, or "" if
// there is none to serve. One that cannot be removed is not served: it
// would start a cycle every time it was looked at.
func TakeSyncRequest(path string) string {
	id := readSyncRequest(path)
	if id == "" || os.Remove(path) != nil {
		return ""
	}
	return id
}

// WithdrawSyncRequest removes the request at path if it is still id.
func WithdrawSyncRequest(path, id string) {
	if readSyncRequest(path) == id {
		_ = os.Remove(path)
	}
}
