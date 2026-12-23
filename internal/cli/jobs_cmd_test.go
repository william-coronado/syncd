package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func runJobs(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetViper(t)
	jobsJSON, jobsCfgFile = false, ""
	return executeRoot(t, append([]string{"jobs"}, args...)...)
}

func TestJobsCmd_AddListRemove(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".syncd.yaml")

	out, err := runJobs(t, "list", "--json")
	if err != nil || !strings.Contains(out, `"jobs": []`) {
		t.Fatalf("no config: %v\n%s", err, out)
	}
	for _, name := range []string{"photos", "yes", "123"} { // YAML would read the last two as a bool and a number
		if _, err := runJobs(t, "add", "--name", name, "--left", "/a/"+name, "--right", "/b/"+name, "--mode", "two-way"); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(cfg); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("config file: %v %v", info, err)
	}
	if _, err := runJobs(t, "remove", "--name", "yes"); err != nil {
		t.Fatal(err)
	}
	out, err = runJobs(t, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Config string    `json:"config"`
		Jobs   []jobJSON `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []jobJSON{{"photos", "/a/photos", "/b/photos", "two-way"}, {"123", "/a/123", "/b/123", "two-way"}}
	if doc.Config != cfg || !slices.Equal(doc.Jobs, want) {
		t.Errorf("list = %+v, want %+v", doc, want)
	}
}

func TestEditConfigJobs_KeepsTheRestOfTheFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles.yaml")
	link := filepath.Join(dir, "config.yaml")
	text := `# my jobs
Jobs:
  # the camera roll
  - Name: photos # nightly
    left: /a
    right: /b
  - name: docs
    left: /c
    right: /d
    mode: update
other: kept
`
	if err := os.WriteFile(real, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := addConfigJob(link, SyncJob{Name: "new", Left: "/e", Right: "/f", Mode: "mirror"}); err != nil {
		t.Fatal(err)
	}
	if err := removeConfigJob(link, "docs"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# my jobs", "# the camera roll", "# nightly", "other: kept", "name: new"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("lost %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "docs") {
		t.Errorf("docs is still there:\n%s", b)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a file")
	}
	if info, _ := os.Stat(real); info.Mode().Perm() != 0o644 {
		t.Errorf("mode changed to %v", info.Mode())
	}
	if left, _ := os.ReadDir(dir); len(left) != 2 {
		t.Errorf("left temporary files: %v", left)
	}
}

func TestEditConfigJobs_EmptyShapes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, text := range []string{"", "# only a comment\n", "jobs:\n", "jobs: []\n", "other: 1\n"} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := addConfigJob(path, SyncJob{Name: "n", Left: "/l", Right: "/r", Mode: "update"}); err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		b, _ := os.ReadFile(path)
		if jobs, err := parseConfigJobs(b); err != nil || len(jobs) != 1 || jobs[0].Name != "n" {
			t.Errorf("%q became:\n%s", text, b)
		}
		if strings.Contains(text, "# only") && !strings.Contains(string(b), "# only") {
			t.Errorf("lost the comment:\n%s", b)
		}
	}
}

func TestEditConfigJobs_RefusesAndLeavesTheFileAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const twice = "jobs:\n- {name: a, left: /1, right: /2}\n- {name: a, left: /3, right: /4}\n"
	cases := map[string]struct {
		text string
		edit func(path string) error
	}{
		"duplicate add": {twice, func(p string) error {
			return addConfigJob(p, SyncJob{Name: "a", Left: "/l", Right: "/r", Mode: "update"})
		}},
		"ambiguous remove":        {twice, func(p string) error { return removeConfigJob(p, "a") }},
		"unknown remove":          {twice, func(p string) error { return removeConfigJob(p, "b") }},
		"malformed":               {"jobs: [\n", func(p string) error { return removeConfigJob(p, "a") }},
		"not a list":              {"jobs: hello\n", func(p string) error { return removeConfigJob(p, "a") }},
		"several documents":       {twice + "---\nother: 1\n", func(p string) error { return removeConfigJob(p, "b") }},
		"jobs twice":              {"Jobs:\n- {name: a, left: /1, right: /2}\njobs:\n- {name: b, left: /1, right: /2}\n", func(p string) error { return removeConfigJob(p, "a") }},
		"jobs shared by an alias": {"jobs: &j\n- {name: a, left: /1, right: /2}\n- {name: b, left: /1, right: /2}\nother: *j\n", func(p string) error { return removeConfigJob(p, "a") }},
		"anchor removed":          {"jobs:\n- &a {name: a, left: /1, right: /2}\n- *a\n- {name: b, left: /1, right: /2}\n", func(p string) error { return removeConfigJob(p, "a") }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.edit(path); err == nil {
				t.Error("want an error")
			}
			if b, _ := os.ReadFile(path); string(b) != c.text {
				t.Errorf("the file changed:\n%s", b)
			}
		})
	}
}

// Two edits at once must both survive.
func TestEditConfigJobs_Concurrent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "c.yaml")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if err := addConfigJob(path, SyncJob{Name: fmt.Sprint("j", i), Left: "/l", Right: "/r", Mode: "update"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if jobs, err := parseConfigJobs(b); err != nil || len(jobs) != 12 {
		t.Errorf("%d jobs left of 12 (%v)", len(jobs), err)
	}
}

// The check for an editor's save comes last, when all that is left is the
// rename.
func TestReplaceFile_ChecksRightBeforeTheRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(path, []byte("editor"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := errors.New("changed")
	err := replaceFile(path, []byte("ours"), 0o600, func() error {
		temps, _ := filepath.Glob(path + ".*.tmp")
		if len(temps) != 1 {
			t.Fatalf("temporary files = %q", temps)
		}
		if text, _ := os.ReadFile(temps[0]); string(text) != "ours" {
			t.Errorf("checked before the new file was written (%q)", text)
		}
		return changed
	})
	if !errors.Is(err, changed) {
		t.Errorf("err = %v", err)
	}
	if text, _ := os.ReadFile(path); string(text) != "editor" {
		t.Errorf("file = %q, want it left alone", text)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("left behind: %v", left)
	}
}

func TestEditConfigJobs_RefusesOtherFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	job := SyncJob{Name: "n", Left: "/l", Right: "/r", Mode: "update"}

	asJSON := filepath.Join(dir, "c.json")
	const text = `{"jobs": []}`
	os.WriteFile(asJSON, []byte(text), 0o600)
	if err := addConfigJob(asJSON, job); err == nil {
		t.Error("edited a JSON config")
	}
	if b, _ := os.ReadFile(asJSON); string(b) != text {
		t.Errorf("the JSON config became:\n%s", b)
	}

	dangling := filepath.Join(dir, "c.yaml")
	os.Symlink(filepath.Join(dir, "missing.yaml"), dangling)
	if err := addConfigJob(dangling, job); err == nil {
		t.Error("edited a dangling symlink")
	}
	if info, err := os.Lstat(dangling); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the dangling symlink was replaced")
	}
}

func TestNewConfigJob_Validates(t *testing.T) {
	for _, c := range [][4]string{
		{"", "/a", "/b", "mirror"}, {"cli-0123456789ab", "/a", "/b", "mirror"},
		{"x", "/a", "/a", "mirror"}, {"x", "/a", "/a/b", "mirror"},
		{"x", "", "/b", "mirror"}, {"x", "/a", "/b", ""}, {"x", "/a", "/b", "sideways"},
	} {
		if _, err := newConfigJob(c[0], c[1], c[2], c[3]); err == nil {
			t.Errorf("%q accepted", c)
		}
	}
	if j, err := newConfigJob("x", "rel", "/b/", "mirror"); err != nil || !filepath.IsAbs(j.Left) || j.Right != "/b" {
		t.Errorf("job = %+v, %v", j, err)
	}
}
