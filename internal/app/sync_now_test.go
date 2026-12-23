package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/runtime"
)

// A daemon that is alive but never reacts must not be waited for forever.
func TestSyncNow_DaemonNeverReacts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	origPoll, origReact := syncNowPollInterval, syncNowReactTime
	syncNowPollInterval, syncNowReactTime = 5*time.Millisecond, 30*time.Millisecond
	defer func() { syncNowPollInterval, syncNowReactTime = origPoll, origReact }()
	local, _ := filepath.EvalSymlinks(t.TempDir())
	remote, _ := filepath.EvalSymlinks(t.TempDir())
	paths, err := runtime.ResolvePaths(runtime.Config{LocalRoot: local, RemoteRoot: remote})
	if err != nil {
		t.Fatal(err)
	}
	h := runtime.Health{PID: os.Getpid(), LocalRoot: local, RemoteRoot: remote, Started: time.Now(), Heartbeat: time.Now(), RequestProtocol: runtime.SyncRequestProtocol}
	write := func() {
		if err := runtime.WriteHealth(paths.HealthPath, h); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(limit time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		_, err := SyncNow(ctx, SyncNowOptions{LocalRoot: local, RemoteRoot: remote, Wait: true})
		return err
	}
	write()
	if err := ask(10 * time.Second); err == nil || !strings.Contains(err.Error(), "has not reacted") {
		t.Errorf("idle and silent: %v", err)
	}
	// One that took the request but cannot say so may still get to it: with a
	// limit, wait that long.
	take := func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if runtime.TakeSyncRequest(paths.RequestPath) != "" {
				return
			}
		}
		t.Error("no request to take")
	}
	take() // the one above
	go take()
	if err := ask(300 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "stopped waiting") {
		t.Errorf("taken but not reported, with a limit: %v", err)
	}
	go take()
	if _, err := SyncNow(context.Background(), SyncNowOptions{LocalRoot: local, RemoteRoot: remote, Wait: true}); err == nil || !strings.Contains(err.Error(), "took the request") {
		t.Errorf("taken but not reported, with no limit: %v", err)
	}
	// One busy with a long cycle is silent too, and worth waiting for.
	h.CycleRunning = &runtime.CycleInfo{Kind: "full", Started: time.Now()}
	write()
	if err := ask(200 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "stopped waiting") {
		t.Errorf("busy: %v", err)
	}
}
