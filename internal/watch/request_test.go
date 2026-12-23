package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	logPath       string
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
	f.logPath = filepath.Join(state, "l.log")
	logger, _ := runtime.NewLogger(true, f.logPath)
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

func (f *requestFixture) log(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// request asks for a sync and returns its cycle.
func (f *requestFixture) request(t *testing.T) runtime.CycleInfo {
	t.Helper()
	id, err := runtime.WriteSyncRequest(f.cfg.RequestPath)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if h, err := runtime.ReadHealth(f.cfg.HealthPath); err == nil {
			if c := h.Request(id); c != nil {
				return *c
			}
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
	if err != nil || h.RequestProtocol != runtime.SyncRequestProtocol {
		t.Errorf("health = %+v, %v", h, err)
	}

	// One cycle per request: the loop looks for one every 10 ms here, so a
	// request served again would show by now.
	time.Sleep(100 * time.Millisecond)
	if n := strings.Count(f.log(t), "sync requested"); n != 1 {
		t.Errorf("one request ran %d cycles", n)
	}

	// An earlier outcome is still there after later requests, so nobody
	// waiting for it misses it.
	for range 3 {
		f.request(t)
	}
	if h, err := runtime.ReadHealth(f.cfg.HealthPath); err != nil || len(h.Requests) != 4 || h.Requests[0].Cycle.Started != c.Started {
		t.Errorf("recorded requests = %+v, %v", h.Requests, err)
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

// Restarting the daemon keeps the outcomes someone may be waiting for, and
// the list does not grow without end.
func TestHealthRecorder_Requests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.status.json")
	base := runtime.Health{LocalRoot: "/l", RemoteRoot: "/r"}
	r := newHealthRecorder(path, base, nil)
	for i := range runtime.MaxHealthRequests + 2 {
		r.serve(fmt.Sprint(i))
		r.begin("full")
		r.end(runtime.CycleOK, nil, cycleOutcome{})
	}
	newHealthRecorder(path, base, nil)
	h, err := runtime.ReadHealth(path)
	if err != nil || len(h.Requests) != runtime.MaxHealthRequests || h.Request("1") != nil || h.Request("2") == nil {
		t.Errorf("requests = %+v, %v", h.Requests, err)
	}
	if h.Requests[0].ID != "2" {
		t.Errorf("oldest = %q, want 2", h.Requests[0].ID)
	}
}
