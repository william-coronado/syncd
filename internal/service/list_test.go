package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// awkwardArgs hold everything the two formats have to quote.
var awkwardArgs = []string{"watch", "--local", "/Users/me/My \"Projects\"", "--remote", `/mnt/a\b & <c>`, "--max-delete=25%", "--state-dir=/tmp/$x", ""}

func TestListReadsBackWhatInstallWrote(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			home := t.TempDir()
			r := &recorder{reply: func(c call) (string, error) {
				// Only the service called music is running.
				if strings.Contains(c.String(), "music") {
					return "active", nil
				}
				return stoppedReply(c)
			}}
			m := Manager{GOOS: goos, Home: home, UID: 501, Run: r.run}
			if got, err := m.List(); err != nil || len(got) != 0 {
				t.Fatalf("nothing installed: %v, %v", got, err)
			}
			for _, name := range []string{"music", ""} {
				path, err := m.DefinitionPath(name)
				if err != nil {
					t.Fatal(err)
				}
				spec := Spec{Name: name, Binary: "/usr/local/bin/syncd", Args: awkwardArgs, LogDir: home}
				text := RenderUnit(spec)
				if goos == "darwin" {
					text = RenderPlist(spec)
				}
				os.MkdirAll(filepath.Dir(path), 0o755)
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
				// A neighbour that is not a watch service.
				os.WriteFile(filepath.Join(filepath.Dir(path), "other"+filepath.Ext(path)), []byte("x"), 0o644)
			}
			got, err := m.List()
			if err != nil || len(got) != 2 {
				t.Fatalf("list = %+v, %v", got, err)
			}
			if got[0].Name != "" || got[0].Loaded || got[1].Name != "music" || !got[1].Loaded {
				t.Errorf("list = %+v", got)
			}
			want := append([]string{"/usr/local/bin/syncd"}, awkwardArgs...)
			for _, s := range got {
				if s.Err != nil || !slices.Equal(s.Command, want) {
					t.Errorf("%q command = %q (%v), want %q", s.Name, s.Command, s.Err, want)
				}
			}
		})
	}
}

func TestListReportsAnUnreadableDefinition(t *testing.T) {
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Run: (&recorder{}).run}
	path, _ := m.DefinitionPath("")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte("bplist00"), 0o644)
	got, err := m.List()
	if err != nil || len(got) != 1 || got[0].Err == nil || got[0].Command != nil {
		t.Errorf("list = %+v, %v", got, err)
	}
}

func TestStopAndStartKeepTheDefinition(t *testing.T) {
	orig := bootstrapRetryDelay
	bootstrapRetryDelay = time.Millisecond
	defer func() { bootstrapRetryDelay = orig }()
	for goos, verbs := range map[string][2]string{"darwin": {"bootout", "bootstrap"}, "linux": {"stop", "start"}} {
		t.Run(goos, func(t *testing.T) {
			running := true
			r := &recorder{}
			r.reply = func(c call) (string, error) {
				switch {
				case slices.Contains(c.args, verbs[0]):
					running = false
				case slices.Contains(c.args, verbs[1]):
					running = true
				case !running: // print, is-active
					return stoppedReply(c)
				}
				return "active", nil
			}
			m := Manager{GOOS: goos, Home: t.TempDir(), UID: 501, Run: r.run}
			if err := m.Stop(""); !errors.Is(err, ErrNotInstalled) {
				t.Errorf("stop with nothing installed: %v", err)
			}
			if err := m.Start(""); !errors.Is(err, ErrNotInstalled) {
				t.Errorf("start with nothing installed: %v", err)
			}
			if len(r.calls) != 0 {
				t.Fatalf("ran %q for a service that is not installed", r.lines())
			}
			path, _ := m.DefinitionPath("")
			os.MkdirAll(filepath.Dir(path), 0o755)
			os.WriteFile(path, []byte("definition"), 0o644)

			if err := m.Stop(""); err != nil || running {
				t.Errorf("stop: %v, running %v", err, running)
			}
			if _, err := os.Stat(path); err != nil {
				t.Error("stop removed the definition")
			}
			if err := m.Start(""); err != nil || !running {
				t.Errorf("start: %v, running %v", err, running)
			}
			n := len(r.calls)
			if err := m.Start(""); err != nil || len(r.calls) != n+1 {
				t.Errorf("starting a running service ran %q (%v)", r.lines()[n:], err)
			}
		})
	}
}

func TestStopReportsAServiceThatKeepsRunning(t *testing.T) {
	orig := bootstrapRetryDelay
	bootstrapRetryDelay = time.Millisecond
	defer func() { bootstrapRetryDelay = orig }()
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Run: (&recorder{}).run}
	path, _ := m.DefinitionPath("")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, nil, 0o644)
	if err := m.Stop(""); err == nil {
		t.Error("want an error")
	}
}

// A query that did not run says nothing about the service: Stop must not
// report success from it, nor retry it for minutes.
func TestStopAndListReportAnUnansweredQuery(t *testing.T) {
	for goos, query := range map[string]string{"darwin": "print", "linux": "is-active"} {
		t.Run(goos, func(t *testing.T) {
			r := &recorder{}
			r.reply = func(c call) (string, error) {
				if slices.Contains(c.args, query) {
					return "", errNoAnswer
				}
				return "", nil
			}
			m := Manager{GOOS: goos, Home: t.TempDir(), Run: r.run}
			path, _ := m.DefinitionPath("")
			os.MkdirAll(filepath.Dir(path), 0o755)
			os.WriteFile(path, nil, 0o644)
			if err := m.Stop(""); !errors.Is(err, errNoAnswer) {
				t.Errorf("stop: %v", err)
			}
			if len(r.calls) != 2 {
				t.Errorf("ran %q, want one stop and one query", r.lines())
			}
			if _, err := m.Uninstall(""); !errors.Is(err, errNoAnswer) {
				t.Errorf("uninstall: %v", err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Error("uninstall removed the definition of a service that may still run")
			}
			if got, err := m.List(); err != nil || len(got) != 1 || got[0].Loaded || !errors.Is(got[0].LoadedErr, errNoAnswer) {
				t.Errorf("list = %+v, %v", got, err)
			}
		})
	}
}

// launchctl also fails for other reasons than a service that is not loaded.
func TestStopReportsAQueryThatFailed(t *testing.T) {
	orig := bootstrapRetryDelay
	bootstrapRetryDelay = 0
	defer func() { bootstrapRetryDelay = orig }()
	failures := 0
	r := &recorder{}
	r.reply = func(c call) (string, error) {
		if slices.Contains(c.args, "print") && failures > 0 {
			failures--
			return "Input/output error", errors.New("exit status 5")
		}
		return stoppedReply(c)
	}
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Run: r.run}
	path, _ := m.DefinitionPath("")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, nil, 0o644)
	failures = 1000
	if err := m.Stop(""); err == nil || !strings.Contains(err.Error(), "could not confirm") {
		t.Errorf("stop: %v", err)
	}
	if got, err := m.List(); err != nil || len(got) != 1 || got[0].LoadedErr == nil {
		t.Errorf("list = %+v, %v", got, err)
	}
	failures = 2 // while it is being stopped, say
	if err := m.Stop(""); err != nil {
		t.Errorf("stop after passing failures: %v", err)
	}
}

// A query given up on must not go on running: status --all is run every few
// seconds.
func TestListEndsTheQueryItGivesUpOn(t *testing.T) {
	orig := listQueryTimeout
	listQueryTimeout = 500 * time.Millisecond
	defer func() { listQueryTimeout = orig }()
	bin := t.TempDir()
	script := "#!/bin/sh\necho $$ > " + bin + "/pid\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "launchctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Run: ExecRunner}
	path, _ := m.DefinitionPath("")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, nil, 0o644)
	got, err := m.List()
	if err != nil || len(got) != 1 || !errors.Is(got[0].LoadedErr, errNoAnswer) {
		t.Fatalf("list = %+v, %v; want a query that was ended", got, err)
	}
	text, err := os.ReadFile(filepath.Join(bin, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(text)))
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("the command (pid %d) is still running: %v", pid, err)
	}
}

func TestListDoesNotWaitForASlowServiceManager(t *testing.T) {
	orig := listQueryTimeout
	listQueryTimeout = 30 * time.Millisecond
	defer func() { listQueryTimeout = orig }()
	hang := make(chan struct{})
	defer close(hang)
	r := &recorder{reply: func(c call) (string, error) {
		if strings.Contains(c.String(), "slow") {
			<-hang
		}
		return "", nil
	}}
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Run: r.run}
	for _, name := range []string{"fast", "slow"} {
		path, _ := m.DefinitionPath(name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, nil, 0o644)
	}
	got, err := m.List()
	if err != nil || len(got) != 2 || !got[0].Loaded || got[0].LoadedErr != nil || got[1].LoadedErr == nil {
		t.Errorf("list = %+v, %v", got, err)
	}
}

// systemctl start waits for a unit that is still stopping; skipping it would
// leave the service stopped.
func TestStartALinuxServiceThatIsStillStopping(t *testing.T) {
	r := &recorder{reply: func(c call) (string, error) {
		if slices.Contains(c.args, "is-active") {
			return "deactivating", errors.New("exit status 3")
		}
		return "", nil
	}}
	m := Manager{GOOS: "linux", Home: t.TempDir(), Run: r.run}
	path, _ := m.DefinitionPath("")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, nil, 0o644)
	if err := m.Start(""); err != nil || !strings.Contains(strings.Join(r.lines(), "\n"), " start ") {
		t.Errorf("start ran %q (%v)", r.lines(), err)
	}
}
