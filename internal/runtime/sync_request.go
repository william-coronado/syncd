package runtime

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"time"
)

// A sync request is how `syncd sync-now` asks a running watch daemon for a
// whole-tree cycle: a random ID left at RuntimePaths.RequestPath, which the
// daemon removes when it starts that cycle and lists in Health.Requests when
// the cycle ends. A file rather than a signal: a daemon too old to know the
// request ignores it, where an unhandled signal would kill it mid-copy.
//
// The file is a symbolic link whose target is the ID (it points nowhere):
// creating one is atomic and exclusive, content included, so a request is
// never seen half-written. Only the daemon removes it, so the one it removes
// is always the one it read.

// SyncRequestProtocol is the version of the above: how a request is made and
// how its outcome is reported. A daemon serves only its own, so change it
// with either; sync-now then asks for a restart instead of waiting for an
// answer that never comes.
const SyncRequestProtocol = 2

// WriteSyncRequest leaves a request at path and returns its ID. If one is
// already waiting, that one's ID is returned instead: the cycle it gets
// starts after this call too.
func WriteSyncRequest(path string) (string, error) {
	id := rand.Text()
	for range 100 {
		err := os.Symlink(id, path)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("write sync request: %w", err)
		}
		if waiting, err := os.Readlink(path); err == nil {
			return waiting, nil
		}
		// Taken in between, or not a request: the daemon clears those.
		time.Sleep(20 * time.Millisecond)
	}
	return "", fmt.Errorf("write sync request: %s is not a sync request; remove it and try again", path)
}

// SyncRequestWaiting reports whether a request file is at path.
func SyncRequestWaiting(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TakeSyncRequest removes the request at path and returns its ID, or "" if
// there is none to serve. One that cannot be removed is not served: it
// would start a cycle every time it was looked at. For the daemon that holds
// the pair's lock only.
func TakeSyncRequest(path string) string {
	id, err := os.Readlink(path)
	if errors.Is(err, os.ErrNotExist) {
		return "" // and nothing to remove: a request may appear right now
	}
	if os.Remove(path) != nil {
		return ""
	}
	return id // "" if it was not a request
}
