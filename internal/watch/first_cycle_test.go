package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/db"
	"syncd/internal/fs"
	"syncd/internal/runtime"
)

// WIL-14: FirstFullCycleMessage was logged after a whole-tree cycle whose
// actions failed (the failure count was discarded), so a deploy check
// reported a broken daemon as working. It must wait for a cycle with no
// failed operation and no error - whether a poll or a deep scan - and then
// appear exactly once.
func TestRun_FirstFullCycleMessageWaitsForACleanCycle(t *testing.T) {
	for _, trigger := range []string{"poll", "deep-scan"} {
		t.Run(trigger, func(t *testing.T) {
			local, remote := t.TempDir(), t.TempDir()
			os.WriteFile(filepath.Join(remote, ".synclock"), []byte("x"), 0o644)
			// A file on one side and a directory of the same name on the
			// other: the upload and the directory creation both fail.
			os.WriteFile(filepath.Join(local, "doc"), []byte("data"), 0o644)
			if err := os.Mkdir(filepath.Join(remote, "doc"), 0o755); err != nil {
				t.Fatal(err)
			}
			dbh, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer dbh.Close()
			logPath := filepath.Join(t.TempDir(), "l.log")
			logger, err := runtime.NewLogger(true, logPath)
			if err != nil {
				t.Fatal(err)
			}
			defer logger.Close()
			m, err := fs.LoadIgnoreMatcher(local)
			if err != nil {
				t.Fatal(err)
			}
			p := app.RobustParams{LocalRoot: local, RemoteRoot: remote, Workers: 1, Repo: db.NewManifestRepo(dbh), DB: dbh, Logger: logger}
			cfg := LoopConfig{RemotePoll: 60 * time.Millisecond, DeepScan: time.Hour, Debounce: 10 * time.Millisecond}
			if trigger == "deep-scan" {
				cfg.RemotePoll, cfg.DeepScan = time.Hour, 60*time.Millisecond
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); Run(ctx, p, m, cfg) }()
			defer func() { cancel(); <-done }()

			logText := func() string { b, _ := os.ReadFile(logPath); return string(b) }
			// Several full cycles run and fail.
			deadline := time.Now().Add(3 * time.Second)
			for strings.Count(logText(), "scan remote: done") < 3 {
				if time.Now().After(deadline) {
					t.Fatalf("full cycles did not run; log:\n%s", logText())
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Not even as part of another line: deploy.sh greps for it.
			if strings.Contains(logText(), "first full cycle") {
				t.Fatalf("%q logged after cycles with failed operations; log:\n%s", FirstFullCycleMessage, logText())
			}

			// Resolve the mismatch; a later cycle succeeds.
			if err := os.Remove(filepath.Join(remote, "doc")); err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(3 * time.Second)
			for !strings.Contains(logText(), FirstFullCycleMessage) {
				if time.Now().After(deadline) {
					t.Fatalf("%q never logged after the mismatch was resolved; log:\n%s", FirstFullCycleMessage, logText())
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(300 * time.Millisecond) // more clean cycles
			if n := strings.Count(logText(), FirstFullCycleMessage); n != 1 {
				t.Fatalf("%q logged %d times, want once", FirstFullCycleMessage, n)
			}
		})
	}
}
