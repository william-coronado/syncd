package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/runtime"
)

func TestSyncNow_ServedByARunningDaemon(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	local, remote := t.TempDir(), t.TempDir()
	writeFiles(t, remote, ".synclock", "from-remote")
	pair := []string{"--local", local, "--remote", remote}
	t.Cleanup(func() { syncNowOpts, syncNowTimeout, syncNowJSON = app.SyncNowOptions{}, 0, false })

	if _, err := executeRoot(t, append([]string{"sync-now"}, pair...)...); !errors.Is(err, app.ErrDaemonNotRunning) {
		t.Fatalf("without a daemon: err = %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runWatch(ctx, app.WatchConfig{LocalRoot: local, RemoteRoot: remote, Silent: true, Workers: 1,
			RemotePoll: time.Hour, DeepScan: time.Hour, Debounce: 20 * time.Millisecond})
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		rep, err := app.Status(ctx, app.StatusOptions{LocalRoot: local, RemoteRoot: remote})
		if err == nil && rep.Daemon.Recorded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not start")
		}
	}

	out, err := executeRoot(t, append([]string{"sync-now", "--wait", "--json", "--timeout", "30s"}, pair...)...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res app.SyncNowResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if res.RequestID == "" || res.Cycle == nil || res.Cycle.Kind != "full" || res.Cycle.Result != runtime.CycleOK {
		t.Errorf("result = %s", out)
	}
	if _, err := os.Stat(filepath.Join(local, "from-remote")); err != nil {
		t.Error("the requested cycle did not sync")
	}
}

// fakeDaemon records health as a live daemon (this process) that never
// serves anything.
func fakeDaemon(t *testing.T, mod func(*runtime.Health)) (local, remote string, paths runtime.RuntimePaths) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	local, _ = filepath.EvalSymlinks(t.TempDir())
	remote, _ = filepath.EvalSymlinks(t.TempDir())
	paths, err := runtime.ResolvePaths(runtime.Config{LocalRoot: local, RemoteRoot: remote})
	if err != nil {
		t.Fatal(err)
	}
	h := runtime.Health{PID: os.Getpid(), LocalRoot: local, RemoteRoot: remote, Started: time.Now(), Heartbeat: time.Now(), RequestProtocol: runtime.SyncRequestProtocol}
	if mod != nil {
		mod(&h)
	}
	if err := runtime.WriteHealth(paths.HealthPath, h); err != nil {
		t.Fatal(err)
	}
	return local, remote, paths
}

// Giving up must not take the request away from others waiting for it.
func TestSyncNow_TimeoutLeavesTheRequest(t *testing.T) {
	local, remote, paths := fakeDaemon(t, nil)
	other, err := runtime.WriteSyncRequest(paths.RequestPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := app.SyncNow(ctx, app.SyncNowOptions{LocalRoot: local, RemoteRoot: remote, Wait: true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if got := runtime.TakeSyncRequest(paths.RequestPath); got != other {
		t.Errorf("waiting request = %q, want %q", got, other)
	}
}

// A daemon that took the request and then died never reports it: its
// successor has to be asked again.
func TestSyncNow_AsksARestartedDaemonAgain(t *testing.T) {
	local, remote, paths := fakeDaemon(t, nil)
	type outcome struct {
		res app.SyncNowResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := app.SyncNow(ctx, app.SyncNowOptions{LocalRoot: local, RemoteRoot: remote, Wait: true})
		done <- outcome{res, err}
	}()
	take := func() string {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if id := runtime.TakeSyncRequest(paths.RequestPath); id != "" {
				return id
			}
		}
		t.Fatal("no request was made")
		return ""
	}
	first := take()
	h, err := runtime.ReadHealth(paths.HealthPath)
	if err != nil {
		t.Fatal(err)
	}
	h.Started = h.Started.Add(time.Second) // the next daemon
	if err := runtime.WriteHealth(paths.HealthPath, h); err != nil {
		t.Fatal(err)
	}
	second := take()
	h.Requests = []runtime.RequestInfo{{ID: second, Cycle: runtime.CycleInfo{Kind: "full", Result: runtime.CycleOK}}}
	if err := runtime.WriteHealth(paths.HealthPath, h); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.res.Cycle == nil || got.res.RequestID != second || first == second {
		t.Errorf("result = %+v, %v", got.res, got.err)
	}
}

// The first version of sync-now used another kind of request file, and said
// only that it took requests.
func TestSyncNow_RefusesTheFirstVersionsDaemon(t *testing.T) {
	local, remote, paths := fakeDaemon(t, func(h *runtime.Health) { h.RequestProtocol = 0 })
	text, err := os.ReadFile(paths.HealthPath)
	if err != nil {
		t.Fatal(err)
	}
	text = bytes.Replace(text, []byte("{"), []byte(`{"accepts_requests": true,`), 1)
	if err := os.WriteFile(paths.HealthPath, text, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := app.SyncNow(ctx, app.SyncNowOptions{LocalRoot: local, RemoteRoot: remote, Wait: true}); err == nil || !strings.Contains(err.Error(), "restart it") {
		t.Errorf("err = %v, want it to ask for a restart", err)
	}
}

func TestSyncNow_ChecksWhoseDaemonItIs(t *testing.T) {
	_, _, paths := fakeDaemon(t, nil)
	_, err := app.SyncNow(context.Background(), app.SyncNowOptions{LocalRoot: t.TempDir(), RemoteRoot: t.TempDir(), LockPath: paths.LockPath})
	if err == nil || runtime.SyncRequestWaiting(paths.RequestPath) {
		t.Errorf("asked another pair's daemon (err %v)", err)
	}
}

func TestSyncNow_RefusesADaemonThatCannotServeIt(t *testing.T) {
	stopped := time.Now()
	for name, mod := range map[string]func(*runtime.Health){
		"older": func(h *runtime.Health) { h.RequestProtocol = 0 },
		"newer": func(h *runtime.Health) { h.RequestProtocol++ },
		"ended": func(h *runtime.Health) { h.Stopped = &stopped },
	} {
		t.Run(name, func(t *testing.T) {
			local, remote, paths := fakeDaemon(t, mod)
			if _, err := app.SyncNow(context.Background(), app.SyncNowOptions{LocalRoot: local, RemoteRoot: remote}); err == nil {
				t.Error("want an error")
			}
			if runtime.SyncRequestWaiting(paths.RequestPath) {
				t.Error("left a request nobody will serve")
			}
		})
	}
}
