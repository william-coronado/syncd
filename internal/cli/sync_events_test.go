package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"syncd/internal/app"
)

func decodeEvents(t *testing.T, s string) []syncEvent {
	t.Helper()
	var evs []syncEvent
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		var ev syncEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("not one JSON event per line: %v\n%s", err, line)
		}
		if ev.Version != syncEventVersion {
			t.Errorf("event version = %d", ev.Version)
		}
		evs = append(evs, ev)
	}
	return evs
}

func eventNames(evs []syncEvent) string {
	var names []string
	for _, ev := range evs {
		if len(names) == 0 || names[len(names)-1] != ev.Event {
			names = append(names, ev.Event)
		}
	}
	return strings.Join(names, " ")
}

func writeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func eventOptions(t *testing.T, stdin io.Reader, stdout io.Writer) syncRunOptions {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return syncRunOptions{Stdin: stdin, Stdout: stdout, JobsDBPath: filepath.Join(t.TempDir(), "jobs.db")}
}

func TestSyncEvents_PlanThenProgressThenResult(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "a", "b", "c")
	writeFiles(t, right, "old")
	var out bytes.Buffer
	ropts := eventOptions(t, strings.NewReader("y\n"), &out)
	if err := runSyncEvents(context.Background(), SyncJob{Name: "j", Left: left, Right: right, Mode: "mirror"}, ropts); err != nil {
		t.Fatal(err)
	}
	evs := decodeEvents(t, out.String())
	if got := eventNames(evs); got != "plan progress result" {
		t.Fatalf("events = %s", got)
	}
	plan := evs[0].Job
	if plan.Status != app.StatusPlanned || plan.Executed || plan.Counts["copy_left_to_right"] != 3 || plan.Counts["delete_right"] != 1 {
		t.Errorf("plan = %+v", plan)
	}
	if !slices.IsSortedFunc(plan.Actions, func(a, b app.ReportAction) int { return strings.Compare(a.Path, b.Path) }) {
		t.Errorf("plan is not sorted by path: %+v", plan.Actions)
	}
	if plan.Files == nil || plan.Files.Left != 3 || plan.Files.Right != 1 {
		t.Errorf("plan files = %+v, want 3 left and 1 right", plan.Files)
	}
	if last := evs[len(evs)-2].Progress; last == nil || last.Done != 4 || last.Total != 4 {
		t.Errorf("last progress = %+v, want 4 of 4", last)
	}
	if res := evs[len(evs)-1].Job; res.Status != app.StatusCompleted || !res.Executed {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(right, "a")); err != nil {
		t.Error("the confirmed plan did not run")
	}
}

func TestSyncEvents_AnythingButYesDeclines(t *testing.T) {
	for _, answer := range []string{"", "n\n", "yep\n"} {
		t.Run(fmt.Sprintf("%q", answer), func(t *testing.T) {
			left, right := t.TempDir(), t.TempDir()
			writeFiles(t, left, "a")
			var out bytes.Buffer
			ropts := eventOptions(t, strings.NewReader(answer), &out)
			if err := runSyncEvents(context.Background(), SyncJob{Name: "j", Left: left, Right: right, Mode: "mirror"}, ropts); err != nil {
				t.Fatalf("declining is not a failure: %v", err)
			}
			evs := decodeEvents(t, out.String())
			if got := eventNames(evs); got != "plan result" || evs[1].Job.Status != app.StatusDeclined {
				t.Errorf("events = %s, result %+v", got, evs[len(evs)-1].Job)
			}
			if _, err := os.Stat(filepath.Join(right, "a")); !os.IsNotExist(err) {
				t.Error("a declined plan copied a file")
			}
		})
	}
}

// The hash engine has no progress, but its plan, totals and answer work alike.
func TestSyncEvents_HashEngine(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "a", "b")
	var out bytes.Buffer
	ropts := eventOptions(t, strings.NewReader("yes\n"), &out)
	ropts.UseHash = true
	if err := runSyncEvents(context.Background(), SyncJob{Name: "j", Left: left, Right: right, Mode: "two-way"}, ropts); err != nil {
		t.Fatal(err)
	}
	evs := decodeEvents(t, out.String())
	if got := eventNames(evs); got != "plan result" {
		t.Fatalf("events = %s", got)
	}
	if f := evs[0].Job.Files; f == nil || f.Left != 2 || f.Right != 0 {
		t.Errorf("plan files = %+v", f)
	}
	if evs[1].Job.Status != app.StatusCompleted {
		t.Errorf("result = %+v", evs[1].Job)
	}
}

func TestSyncEvents_FailureBeforePlanningStillEndsWithResult(t *testing.T) {
	var out bytes.Buffer
	ropts := eventOptions(t, strings.NewReader(""), &out)
	err := runSyncEvents(context.Background(), SyncJob{Name: "j", Left: t.TempDir(), Right: t.TempDir(), Mode: "sideways"}, ropts)
	if err == nil {
		t.Fatal("want an error")
	}
	evs := decodeEvents(t, out.String())
	if len(evs) != 1 || evs[0].Event != "result" || evs[0].Job.Status != app.StatusFailed || evs[0].Job.Error == "" {
		t.Errorf("events = %+v", evs)
	}
}

// An interrupt must end a run that is waiting for its answer.
func TestSyncEvents_CancelWhileWaitingDeclines(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "a")
	in, answer := io.Pipe()
	defer answer.Close()
	outR, outW := io.Pipe()
	ropts := eventOptions(t, in, outW)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := runSyncEvents(ctx, SyncJob{Name: "j", Left: left, Right: right, Mode: "mirror"}, ropts)
		outW.Close()
		done <- err
	}()
	sc := bufio.NewScanner(outR)
	if !sc.Scan() || !strings.Contains(sc.Text(), `"event":"plan"`) {
		t.Fatalf("first event = %q", sc.Text())
	}
	cancel()
	go io.Copy(io.Discard, outR)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for an answer after being cancelled")
	}
	if _, err := os.Stat(filepath.Join(right, "a")); !os.IsNotExist(err) {
		t.Error("a cancelled plan copied a file")
	}
}

func TestSyncCmdEvents_RefusesABatch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := filepath.Join(t.TempDir(), "jobs.yaml")
	if err := os.WriteFile(cfg, []byte("jobs:\n- {name: a, left: /a, right: /b}\n- {name: b, left: /c, right: /d}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syncEvents, syncCfgFile = false, "" })
	if _, err := executeRoot(t, "sync", "--config", cfg, "--events"); err == nil || !strings.Contains(err.Error(), "exactly one job") {
		t.Errorf("err = %v", err)
	}
}

// syncdHelperEnv makes TestSyncdHelperProcess act as the syncd binary, for
// tests that need a real process (signals, broken pipes).
const syncdHelperEnv = "SYNCD_TEST_HELPER_ARGS"

func TestSyncdHelperProcess(t *testing.T) {
	raw := os.Getenv(syncdHelperEnv)
	if raw == "" {
		t.Skip("run by other tests")
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	rootCmd.SetArgs(args)
	Execute()
	os.Exit(0)
}

func syncdProcess(t *testing.T, home string, args ...string) *exec.Cmd {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSyncdHelperProcess$")
	cmd.Env = append(os.Environ(), "HOME="+home, syncdHelperEnv+"="+string(raw))
	return cmd
}

// startEvents starts a mirror of files under --events and reads up to its plan.
func startEvents(t *testing.T, left, right string, extra ...string) (cmd *exec.Cmd, stdin io.WriteCloser, stdout io.ReadCloser, events *bufio.Reader, stderr *bytes.Buffer) {
	t.Helper()
	cmd = syncdProcess(t, t.TempDir(), append([]string{"sync", "--left", left, "--right", right, "--mode", "mirror", "--events"}, extra...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if stdout, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	stderr = &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	events = bufio.NewReaderSize(stdout, 1<<20)
	line, err := events.ReadString('\n')
	if err != nil || !strings.Contains(line, `"event":"plan"`) {
		t.Fatalf("first event: %v %.100q", err, line)
	}
	return cmd, stdin, stdout, events, stderr
}

// waitExit waits for cmd to end by itself with status 1, not from a signal.
func waitExit(t *testing.T, cmd *exec.Cmd, stderr *bytes.Buffer) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("err = %v, want a failed exit\n%s", err, stderr.String())
		}
		if ws := exit.Sys().(syscall.WaitStatus); ws.Signaled() || ws.ExitStatus() != 1 {
			t.Errorf("status = %v, want exit 1 (not a signal)\n%s", exit, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still running")
	}
}

// When the program reading the events dies during the copy, the sync must
// stop through its normal cancellation, not be killed by SIGPIPE with
// staged copies left behind.
func TestSyncEvents_ReaderGoneMidCopyCancelsCleanly(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	const files = 6000
	for i := 0; i < files; i++ {
		writeFiles(t, left, fmt.Sprintf("f%04d", i))
	}
	cmd, stdin, stdout, events, stderr := startEvents(t, left, right)
	io.WriteString(stdin, "y\n")
	line, err := events.ReadString('\n')
	if err != nil || !strings.Contains(line, `"event":"progress"`) {
		t.Fatalf("second event: %v %.100q", err, line)
	}
	stdout.Close()
	waitExit(t, cmd, stderr)
	entries, err := os.ReadDir(right)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == files {
		t.Error("the whole sync ran after its reader was gone")
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "f") {
			t.Errorf("left behind %s", e.Name())
		}
	}
}

// A reader that dies before answering, its stdin still held open by someone
// else, must not leave the run waiting with the job's lock.
func TestSyncEvents_ReaderGoneWhileWaitingEndsTheRun(t *testing.T) {
	for name, engine := range map[string][]string{"fast": nil, "hash": {"--hash", "--mode", "two-way"}} {
		t.Run(name, func(t *testing.T) {
			left, right := t.TempDir(), t.TempDir()
			writeFiles(t, left, "a")
			cmd, _, stdout, _, stderr := startEvents(t, left, right, engine...)
			stdout.Close()
			waitExit(t, cmd, stderr)
			if _, err := os.Stat(filepath.Join(right, "a")); !os.IsNotExist(err) {
				t.Error("an unanswered plan copied a file")
			}
		})
	}
}

// The hash engine reports no progress, so nothing it writes would show that
// the reader is gone.
func TestWatchReader(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gone := make(chan struct{})
	go watchReader(ctx, w, func() { close(gone) })
	select {
	case <-gone:
		t.Fatal("an open reader was reported gone")
	case <-time.After(readerPollInterval * 3 / 2):
	}
	r.Close()
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("a closed reader was not noticed")
	}
}

// A reader that keeps its end open but stops reading blocks the write; an
// interrupt must still end the run.
func TestSyncEvents_InterruptWithAStalledReader(t *testing.T) {
	orig := eventWriteGrace
	eventWriteGrace = 20 * time.Millisecond
	defer func() { eventWriteGrace = orig }()
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "a")
	stalled, outW := io.Pipe() // never read
	defer stalled.Close()
	ropts := eventOptions(t, strings.NewReader("y\n"), outW)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		done <- runSyncEvents(ctx, SyncJob{Name: "j", Left: left, Right: right, Mode: "mirror"}, ropts)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("want an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still blocked on its reader after being cancelled")
	}
	if _, err := os.Stat(filepath.Join(right, "a")); !os.IsNotExist(err) {
		t.Error("a plan nobody saw copied a file")
	}
}

func TestSyncEvents_NothingToDoIsNotAsked(t *testing.T) {
	for _, hash := range []bool{false, true} {
		left, right := t.TempDir(), t.TempDir()
		writeFiles(t, left, "a")
		writeFiles(t, right, "a")
		when := time.Now().Add(-time.Hour)
		os.Chtimes(filepath.Join(left, "a"), when, when)
		os.Chtimes(filepath.Join(right, "a"), when, when)
		var out bytes.Buffer
		ropts := eventOptions(t, strings.NewReader(""), &out)
		ropts.UseHash = hash
		if err := runSyncEvents(context.Background(), SyncJob{Name: "j", Left: left, Right: right, Mode: "two-way"}, ropts); err != nil {
			t.Fatal(err)
		}
		evs := decodeEvents(t, out.String())
		if len(evs) != 1 || evs[0].Job == nil || evs[0].Job.Status != app.StatusNoChanges {
			t.Errorf("hash %v: events = %s", hash, out.String())
		}
	}
}
