package runtime

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSyncRequest_ServedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	if TakeSyncRequest(path) != "" || SyncRequestWaiting(path) {
		t.Fatal("a request before any was written")
	}
	id, created, err := WriteSyncRequest(path)
	if err != nil || !created || id == "" {
		t.Fatalf("write = %q %v %v", id, created, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("request file: %v %v", info, err)
	}
	// A second request joins the one still waiting.
	if again, created, err := WriteSyncRequest(path); err != nil || created || again != id {
		t.Errorf("second write = %q %v %v, want to join %q", again, created, err, id)
	}
	if got := TakeSyncRequest(path); got != id {
		t.Errorf("take = %q, want %q", got, id)
	}
	if got := TakeSyncRequest(path); got != "" {
		t.Errorf("served twice: %q", got)
	}
}

func TestSyncRequest_WithdrawOnlyItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	id, _, err := WriteSyncRequest(path)
	if err != nil {
		t.Fatal(err)
	}
	WithdrawSyncRequest(path, "someone else's")
	if !SyncRequestWaiting(path) {
		t.Fatal("withdrew another request")
	}
	WithdrawSyncRequest(path, id)
	if SyncRequestWaiting(path) {
		t.Error("the request is still there")
	}
}

// A writer that died before writing its ID must not block requests forever.
func TestSyncRequest_AbandonedEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := TakeSyncRequest(path); got != "" || !SyncRequestWaiting(path) {
		t.Fatalf("a file just created may still be being written: took %q", got)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, created, err := WriteSyncRequest(path); err != nil || !created {
		t.Errorf("write over an abandoned file: created %v, %v", created, err)
	}
}
