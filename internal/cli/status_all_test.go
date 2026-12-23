package cli

import (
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
	"syncd/internal/service"
)

func TestFindPairs_ServicesAndRecordedDaemonsOnce(t *testing.T) {
	served, servedRemote, _ := fakeDaemon(t, nil) // sets HOME; also recorded by its daemon
	state := app.DefaultStateDir()
	record := func(name string, h runtime.Health) {
		if err := runtime.WriteHealth(filepath.Join(state, name), h); err != nil {
			t.Fatal(err)
		}
	}
	byHand := runtime.Health{LocalRoot: t.TempDir(), RemoteRoot: t.TempDir(), DBPath: "/own.db", LogPath: "/own.log"}
	record("own-lock.status.json", byHand)
	if err := os.WriteFile(filepath.Join(state, "broken.status.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	services := []service.Installed{
		{Name: "", Loaded: true, Command: []string{"/bin/syncd", "watch", "--local", served, "--remote", servedRemote, "--silent", "--flag-from-the-future=1"}},
		{Name: "nas", Command: []string{"/bin/syncd", "watch", "--local", "/l", "--remote", "/r", "--state-dir=/st"}},
		{Name: "bad", Err: errors.New("bad definition")},
		{Name: "odd", Command: []string{"/bin/other"}},
	}
	targets, owners, problems := findPairs(services, state)
	if len(targets) != 3 {
		t.Fatalf("targets = %+v", targets)
	}
	if targets[0].LocalRoot != served || owners[0] == nil || !owners[0].Loaded {
		t.Errorf("served pair = %+v %+v", targets[0], owners[0])
	}
	if targets[1].StateDir != "/st" || owners[1].Name != "nas" || owners[1].Loaded {
		t.Errorf("second service = %+v %+v", targets[1], owners[1])
	}
	if targets[2].LocalRoot != byHand.LocalRoot || targets[2].LockPath != filepath.Join(state, "own-lock.lock") || owners[2] != nil {
		t.Errorf("daemon started by hand = %+v %+v", targets[2], owners[2])
	}
	if targets[2].DBPath != "/own.db" || targets[2].LogPath != "/own.log" {
		t.Errorf("recorded paths not used: %+v", targets[2])
	}
	if len(problems) != 3 {
		t.Errorf("problems = %q, want the bad and odd services and the broken file", problems)
	}
}

// Finding the pairs resolves their roots, which an unreachable share blocks.
func TestFindPairs_UnreachableRootDoesNotBlock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	origWait, origPath := pairLocateTimeout, healthPathOf
	hang := make(chan struct{})
	pairLocateTimeout = 50 * time.Millisecond
	healthPathOf = func(o app.StatusOptions) (string, error) {
		if o.RemoteRoot == "/Volumes/dead" {
			<-hang
		}
		return app.HealthPath(o)
	}
	defer func() { close(hang); pairLocateTimeout, healthPathOf = origWait, origPath }()

	// The dead pair's daemon also recorded a status: still one pair.
	state := app.DefaultStateDir()
	dead := app.StatusOptions{LocalRoot: "/l", RemoteRoot: "/Volumes/dead"}
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runtime.WriteHealth(unresolvedHealthPath(dead), runtime.Health{LocalRoot: "/l", RemoteRoot: "/Volumes/dead"}); err != nil {
		t.Fatal(err)
	}
	services := []service.Installed{
		{Name: "a", Command: []string{"syncd", "watch", "--local", "/l", "--remote", "/Volumes/dead"}},
		{Name: "b", Command: []string{"syncd", "watch", "--local", "/l", "--remote", "/r"}},
	}
	done := make(chan []*pairService, 1)
	go func() {
		_, owners, _ := findPairs(services, state)
		done <- owners
	}()
	select {
	case owners := <-done:
		if len(owners) != 2 || owners[0] == nil || owners[1] == nil {
			t.Errorf("owners = %+v, want both services and nothing else", owners)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on an unreachable root")
	}
}

func TestFindPairs_PrefersTheServiceThatRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	command := []string{"syncd", "watch", "--local", "/l", "--remote", "/r"}
	targets, owners, problems := findPairs([]service.Installed{
		{Name: "old", Command: command},
		{Name: "used", Command: append(command, "--db-path=/db"), Loaded: true},
		{Name: "unsure", Command: command, LoadedErr: errors.New("no answer")},
	}, app.DefaultStateDir())
	if len(targets) != 1 || owners[0].Name != "used" || targets[0].DBPath != "/db" {
		t.Errorf("targets = %+v, owners = %+v", targets, owners)
	}
	if len(problems) != 1 {
		t.Errorf("problems = %q, want the unanswered query", problems)
	}
}

func TestPairServiceState(t *testing.T) {
	for want, s := range map[string]service.Installed{
		"loaded":  {Loaded: true},
		"stopped": {},
		"unknown": {LoadedErr: errors.New("no answer")},
	} {
		if got := newPairService(s); got.State != want || got.Loaded != s.Loaded {
			t.Errorf("service = %+v, want %s", got, want)
		}
	}
}

// One unreachable share must not hide the other pairs.
func TestStatusOfAll_OnePairHangs(t *testing.T) {
	orig := pairStatusTimeout
	pairStatusTimeout = 50 * time.Millisecond
	defer func() { pairStatusTimeout = orig }()
	hang := make(chan struct{})
	defer close(hang)
	targets := []app.StatusOptions{{LocalRoot: "hangs"}, {LocalRoot: "answers"}, {LocalRoot: "fails"}}
	pairs := statusOfAll(context.Background(), targets, make([]*pairService, 3), func(_ context.Context, o app.StatusOptions) (app.StatusReport, error) {
		switch o.LocalRoot {
		case "hangs":
			<-hang
		case "fails":
			return app.StatusReport{}, errors.New("boom")
		}
		return app.StatusReport{Local: o.LocalRoot, State: app.StateHealthy}, nil
	})
	if pairs[0].State != app.StateUnknown || !strings.Contains(pairs[0].Summary, "no answer") || pairs[0].Local != "hangs" {
		t.Errorf("hanging pair = %+v", pairs[0].StatusReport)
	}
	if pairs[1].State != app.StateHealthy {
		t.Errorf("answering pair = %+v", pairs[1].StatusReport)
	}
	if pairs[2].State != app.StateUnknown || pairs[2].Summary != "boom" {
		t.Errorf("failing pair = %+v", pairs[2].StatusReport)
	}
}

func TestStatusCmd_AllJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	out, err := runStatus(t, "--all", "--json")
	if err != nil || !strings.Contains(out, `"pairs": []`) || !strings.Contains(out, `"problems": []`) {
		t.Fatalf("nothing watched: %v\n%s", err, out)
	}
	local, _, _ := fakeDaemon(t, nil)
	out, err = runStatus(t, "--all", "--json")
	if exitCode(err) != exitStatusAttention { // no canary on the remote
		t.Errorf("err = %v", err)
	}
	var doc statusAllDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(doc.Pairs) != 1 || doc.Pairs[0].Local != local || doc.Pairs[0].State != app.StateRemoteUnavailable {
		t.Errorf("doc = %+v", doc)
	}
}

func TestStatusCmd_NeedsAPairOrAll(t *testing.T) {
	if _, err := runStatus(t); !errors.Is(err, errStatusNeedsPair) {
		t.Errorf("no flags: %v", err)
	}
	if _, err := runStatus(t, "--all", "--local", "/x"); err == nil {
		t.Error("--all with --local accepted")
	}
}

func TestApproveDeletesCmd_Fingerprint(t *testing.T) {
	local, remote, paths := fakeDaemon(t, nil)
	if err := runtime.WriteDeleteRefusal(paths.RefusalPath, runtime.DeleteRefusal{Fingerprint: "seen", Local: 3}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { approveLocal, approveRemote, approveFingerprint, approveJSON = "", "", "", false })
	args := []string{"approve-deletes", "--local", local, "--remote", remote, "--json", "--fingerprint"}
	if _, err := executeRoot(t, append(args, "older")...); !errors.Is(err, app.ErrRefusalChanged) {
		t.Errorf("stale fingerprint: %v", err)
	}
	// An empty one, as from a script's unset variable, must not mean "any".
	if _, err := executeRoot(t, append(args, "")...); err == nil {
		t.Error("an empty --fingerprint was accepted")
	}
	if _, err := os.Stat(paths.ApprovePath); !os.IsNotExist(err) {
		t.Fatal("approved a refusal nobody saw")
	}
	out, err := executeRoot(t, append(args, "seen")...)
	if err != nil || !strings.Contains(out, `"fingerprint": "seen"`) {
		t.Errorf("%v\n%s", err, out)
	}
	if !runtime.ConsumeDeleteApproval(paths.ApprovePath, "seen") {
		t.Error("the approval was not recorded")
	}
}
