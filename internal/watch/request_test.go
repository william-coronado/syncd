package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/db"
	"syncd/internal/fs"
	"syncd/internal/reconcile"
	"syncd/internal/runtime"
)

// requestFixture is a running loop that syncs only when asked to: its poll
// and deep scan are an hour away.
type requestFixture struct {
	local, remote string
	cfg           LoopConfig
}

func startRequestLoop(t *testing.T, files int, prepare func(f *requestFixture, p *app.RobustParams)) *requestFixture {
	t.Helper()
	orig := requestInterval
	requestInterval = 10 * time.Millisecond
	f := &requestFixture{local: t.TempDir(), remote: t.TempDir()}
	state := t.TempDir()
	f.cfg = LoopConfig{
		RemotePoll: time.Hour, DeepScan: time.Hour, Debounce: 10 * time.Millisecond,
		HealthPath: filepath.Join(state, "p.status.json"), RequestPath: filepath.Join(state, "p.sync-now"),
		Health: runtime.Health{LocalRoot: f.local, RemoteRoot: f.remote},
	}
	os.WriteFile(filepath.Join(f.remote, ".synclock"), nil, 0o644)
	for i := 0; i < files; i++ {
		os.WriteFile(filepath.Join(f.remote, fmt.Sprintf("r%02d", i)), []byte("data"), 0o644)
	}
	dbh, err := db.Open(filepath.Join(state, "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	logger, _ := runtime.NewLogger(true, filepath.Join(state, "l.log"))
	m, _ := fs.LoadIgnoreMatcher(f.local)
	p := app.RobustParams{LocalRoot: f.local, RemoteRoot: f.remote, Workers: 2, Repo: db.NewManifestRepo(dbh), DB: dbh, Logger: logger}
	if prepare != nil {
		prepare(f, &p)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, p, m, f.cfg) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		dbh.Close()
		logger.Close()
		requestInterval = orig
	})
	return f
}

// request asks for a sync and returns its cycle.
func (f *requestFixture) request(t *testing.T) runtime.CycleInfo {
	t.Helper()
	id, _, err := runtime.WriteSyncRequest(f.cfg.RequestPath)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if h, err := runtime.ReadHealth(f.cfg.HealthPath); err == nil && h.LastRequest != nil && h.LastRequest.ID == id {
			return h.LastRequest.Cycle
		}
	}
	t.Fatal("the request was not served")
	return runtime.CycleInfo{}
}

func TestRun_SyncRequestRunsOneFullCycle(t *testing.T) {
	f := startRequestLoop(t, 1, nil)
	c := f.request(t)
	if c.Kind != "full" || c.Result != runtime.CycleOK {
		t.Errorf("cycle = %+v", c)
	}
	if _, err := os.Stat(filepath.Join(f.local, "r00")); err != nil {
		t.Error("the requested cycle did not fetch the remote file")
	}
	if runtime.SyncRequestWaiting(f.cfg.RequestPath) {
		t.Error("the request was served but not removed")
	}
	h, err := runtime.ReadHealth(f.cfg.HealthPath)
	if err != nil || !h.AcceptsRequests {
		t.Errorf("health = %+v, %v", h, err)
	}
}

func TestRun_SyncRequestObeysTheCanary(t *testing.T) {
	f := startRequestLoop(t, 1, func(f *requestFixture, _ *app.RobustParams) {
		os.Remove(filepath.Join(f.remote, ".synclock"))
	})
	if c := f.request(t); c.Result != runtime.CycleRemoteUnavailable {
		t.Errorf("cycle = %+v", c)
	}
	if _, err := os.Stat(filepath.Join(f.local, "r00")); !os.IsNotExist(err) {
		t.Error("synced without the canary")
	}
}

func TestRun_SyncRequestObeysTheDeleteLimit(t *testing.T) {
	limit, err := reconcile.ParseDeleteLimit("50%")
	if err != nil {
		t.Fatal(err)
	}
	f := startRequestLoop(t, 40, func(f *requestFixture, p *app.RobustParams) {
		p.MaxDelete = limit
		// Already identical on both sides: files the first cycle downloaded
		// would come back as a local batch, racing with the wipe below.
		for i := 0; i < 40; i++ {
			os.WriteFile(filepath.Join(f.local, fmt.Sprintf("r%02d", i)), []byte("data"), 0o644)
		}
	})
	if c := f.request(t); c.Result != runtime.CycleOK {
		t.Fatalf("first cycle = %+v", c)
	}
	// Wiped on the remote side, which nothing watches.
	for i := 0; i < 40; i++ {
		if err := os.Remove(filepath.Join(f.remote, fmt.Sprintf("r%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if c := f.request(t); c.Result != runtime.CycleRefusedDeletes {
		t.Errorf("cycle = %+v, want it refused", c)
	}
	if left, _ := os.ReadDir(f.local); len(left) != 40 {
		t.Errorf("%d local files left, want all 40", len(left))
	}
}
