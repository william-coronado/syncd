package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"syncd/internal/app"
	"syncd/internal/runtime"
)

func runStatus(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Cleanup(func() {
		statusLocal, statusRemote, statusStateDir, statusDBPath, statusLockPath, statusJSON, statusAll = "", "", "", "", "", false, false
		statusCmd.SilenceUsage, statusCmd.SilenceErrors = false, false
	})
	return executeRoot(t, append([]string{"status"}, args...)...)
}

func TestStatusCmd_NeverSynced(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	local, remote := t.TempDir(), t.TempDir()
	out, err := runStatus(t, "--local", local, "--remote", remote)
	if exitCode(err) != exitStatusAttention {
		t.Fatalf("err = %v (exit %d)", err, exitCode(err))
	}
	if !strings.Contains(out, "never_synced") {
		t.Errorf("output:\n%s", out)
	}
}

func TestStatusCmd_HealthyJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	local, remote := t.TempDir(), t.TempDir()
	local, _ = filepath.EvalSymlinks(local)
	remote, _ = filepath.EvalSymlinks(remote)
	if err := os.WriteFile(filepath.Join(remote, ".synclock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "st")
	paths, err := runtime.ResolvePaths(runtime.Config{LocalRoot: local, RemoteRoot: remote, StateDir: state})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := runtime.WriteHealth(paths.HealthPath, runtime.Health{
		PID: os.Getpid(), Heartbeat: now, RemotePollSeconds: 30, LastFullSuccess: &now, RemoteAvailable: true,
		LastCycle: &runtime.CycleInfo{Kind: "full", Finished: now, Result: runtime.CycleOK},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := runStatus(t, "--local", local, "--remote", remote, "--state-dir", state, "--json")
	if err != nil {
		t.Fatalf("err = %v, output:\n%s", err, out)
	}
	var rep app.StatusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if rep.State != app.StateHealthy || !rep.RemoteAvailable {
		t.Errorf("report = %+v", rep)
	}
}
