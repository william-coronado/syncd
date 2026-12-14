package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"syncd/internal/app"
)

// captureOSStdout returns everything written to os.Stdout while fn runs.
func captureOSStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	fn()
	w.Close()
	os.Stdout = orig
	return <-done
}

type syncDoc struct {
	Version int                   `json:"version"`
	DryRun  bool                  `json:"dry_run"`
	Jobs    []app.JobReport       `json:"jobs"`
	Summary map[app.JobStatus]int `json:"summary"`
}

func decodeSyncDoc(t *testing.T, s string) syncDoc {
	t.Helper()
	var doc syncDoc
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON document:\n%s", s)
	}
	return doc
}

func TestSyncCmdJSON_DryRunStdoutIsOnlyJSON(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	for i := 0; i < 30; i++ {
		if err := os.WriteFile(filepath.Join(left, strings.Repeat("n", i+1)+" ü.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var cmdOut string
	var err error
	osOut := captureOSStdout(t, func() {
		t.Cleanup(func() { syncJSON, syncDryRun = false, false })
		cmdOut, err = executeRoot(t, "sync", "--left", left, "--right", right, "--json", "--dry-run")
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(osOut) != "" {
		t.Errorf("non-JSON output on os.Stdout:\n%s", osOut)
	}
	doc := decodeSyncDoc(t, cmdOut)
	if doc.Version != 1 || !doc.DryRun || len(doc.Jobs) != 1 || doc.Summary[app.StatusDryRun] != 1 {
		t.Fatalf("doc = %+v", doc)
	}
	if job := doc.Jobs[0]; len(job.Actions) != 30 || job.Counts["copy_left_to_right"] != 30 || job.Executed {
		t.Errorf("job = %+v", job)
	}
}

func TestSyncJobsJSON_BatchReportsEveryJob(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	okLeft, okRight := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(okLeft, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	declLeft, declRight := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(declLeft, "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobs := []SyncJob{
		{Name: "ok", Left: okLeft, Right: okRight, Mode: "two-way"},
		{Name: "bad-mode", Left: okLeft, Right: okRight, Mode: "sideways"},
		{Name: "declined", Left: declLeft, Right: declRight, Mode: "mirror"},
	}
	answers := map[string]bool{okLeft: true, declLeft: false}
	var out bytes.Buffer
	var err error
	osOut := captureOSStdout(t, func() {
		err = runSyncJobs(context.Background(), jobs, syncRunOptions{
			JSON: true, Stdout: &out, JobsDBPath: filepath.Join(t.TempDir(), "jobs.db"),
			confirm: func(summary string) bool {
				for root, yes := range answers {
					if strings.Contains(summary, root) {
						return yes
					}
				}
				return false
			},
		})
	})
	if err == nil || !strings.Contains(err.Error(), "1 of 3") {
		t.Errorf("err = %v, want one failed job of three", err)
	}
	if strings.TrimSpace(osOut) != "" {
		t.Errorf("non-JSON output on os.Stdout:\n%s", osOut)
	}
	doc := decodeSyncDoc(t, out.String())
	got := map[string]app.JobStatus{}
	for _, j := range doc.Jobs {
		got[j.Name] = j.Status
	}
	want := map[string]app.JobStatus{"ok": app.StatusCompleted, "bad-mode": app.StatusFailed, "declined": app.StatusDeclined}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("job %s: status %s, want %s", k, got[k], v)
		}
	}
	if doc.Jobs[1].Error == "" || len(doc.Jobs[1].Actions) != 0 {
		t.Errorf("failed job = %+v", doc.Jobs[1])
	}
	if doc.Jobs[2].Counts["copy_left_to_right"] != 1 || doc.Jobs[2].Executed {
		t.Errorf("declined job = %+v", doc.Jobs[2])
	}
	if _, err := os.Stat(filepath.Join(declRight, "b.txt")); !os.IsNotExist(err) {
		t.Error("a declined job copied a file")
	}
}

func TestStdinConfirm(t *testing.T) {
	var errOut bytes.Buffer
	c := &stdinConfirm{in: bufioReader("yes\nn\n"), err: &errOut}
	if !c.confirm("S1") || c.confirm("S2") || c.confirm("S3") {
		t.Error("answers: want yes, no, then EOF = no")
	}
	if !strings.Contains(errOut.String(), "S1") || !strings.Contains(errOut.String(), "[y/N]") {
		t.Errorf("prompt output:\n%s", errOut.String())
	}
}

func bufioReader(s string) *bufio.Reader { return bufio.NewReader(strings.NewReader(s)) }

// Without --yes, --json reads its answer from the command's input.
func TestSyncCmdJSON_ConfirmReadsCommandInput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	left, right := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(left, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootCmd.SetIn(strings.NewReader("yes\n"))
	t.Cleanup(func() { rootCmd.SetIn(nil); syncJSON = false })
	var out string
	var err error
	captureOSStdout(t, func() {
		out, err = executeRoot(t, "sync", "--left", left, "--right", right, "--mode", "mirror", "--json")
	})
	if err != nil {
		t.Fatal(err)
	}
	if doc := decodeSyncDoc(t, out); len(doc.Jobs) != 1 || doc.Jobs[0].Status != app.StatusCompleted {
		t.Fatalf("doc = %+v", doc)
	}
	if _, err := os.Stat(filepath.Join(right, "a.txt")); err != nil {
		t.Error("the confirmed job did not run")
	}
}

// A failed write of the document is reported even when a job failed too.
func TestSyncJobsJSON_WriteErrorNotHiddenByJobFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	jobs := []SyncJob{{Name: "bad", Left: t.TempDir(), Right: t.TempDir(), Mode: "sideways"}}
	var err error
	captureOSStdout(t, func() {
		err = runSyncJobs(context.Background(), jobs, syncRunOptions{JSON: true, Stdout: failingWriter{}, JobsDBPath: filepath.Join(t.TempDir(), "jobs.db")})
	})
	if err == nil || !strings.Contains(err.Error(), "write JSON report") || !strings.Contains(err.Error(), "1 of 1") {
		t.Errorf("err = %v", err)
	}
}
