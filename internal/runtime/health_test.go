package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHealthRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.status.json")
	if _, err := ReadHealth(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	in := Health{PID: 42, LocalRoot: "/l", Heartbeat: now, LastCycle: &CycleInfo{Kind: "full", Result: CycleOK, Finished: now}}
	if err := WriteHealth(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadHealth(path)
	if err != nil {
		t.Fatal(err)
	}
	if out.PID != 42 || !out.Heartbeat.Equal(now) || out.LastCycle == nil || out.LastCycle.Result != CycleOK {
		t.Errorf("round trip = %+v", out)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != stateFileMode {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
	if _, err := os.Stat(HealthTempPath(path)); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

func TestProcessAlive(t *testing.T) {
	if !ProcessAlive(os.Getpid()) {
		t.Error("own process reported dead")
	}
	if ProcessAlive(0) || ProcessAlive(-1) {
		t.Error("non-positive pid reported alive")
	}
}
