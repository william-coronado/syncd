package runtime

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSyncRequest_ServedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	if TakeSyncRequest(path) != "" || SyncRequestWaiting(path) {
		t.Fatal("a request before any was written")
	}
	id, err := WriteSyncRequest(path)
	if err != nil || id == "" || !SyncRequestWaiting(path) {
		t.Fatalf("write = %q %v", id, err)
	}
	// A second request joins the one still waiting.
	if again, err := WriteSyncRequest(path); err != nil || again != id {
		t.Errorf("second write = %q %v, want to join %q", again, err, id)
	}
	if got := TakeSyncRequest(path); got != id {
		t.Errorf("take = %q, want %q", got, id)
	}
	if got := TakeSyncRequest(path); got != "" {
		t.Errorf("served twice: %q", got)
	}
	if next, err := WriteSyncRequest(path); err != nil || next == id {
		t.Errorf("a new request reused the served one: %q %v", next, err)
	}
}

// Whatever the timing, every request made is one that gets served.
func TestSyncRequest_NoneIsLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	served := map[string]bool{}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			if id := TakeSyncRequest(path); id != "" {
				served[id] = true
				continue
			}
			select {
			case <-stop:
				// One made since the last look is still there to take.
				if id := TakeSyncRequest(path); id != "" {
					served[id] = true
				}
				return
			default:
			}
		}
	}()
	var mu sync.Mutex
	var asked []string
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				id, err := WriteSyncRequest(path)
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				asked = append(asked, id)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	close(stop)
	<-stopped
	for _, id := range asked {
		if !served[id] {
			t.Fatalf("request %q was never served", id)
		}
	}
}

// Something else at the request's path is cleared by the daemon, and only
// then can a request be made.
func TestSyncRequest_ForeignFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sync-now")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		if got := TakeSyncRequest(path); got != "" {
			t.Errorf("served %q", got)
		}
	}()
	if _, err := WriteSyncRequest(path); err != nil {
		t.Error(err)
	}
}
