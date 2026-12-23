package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"syncd/internal/app"
	"syncd/internal/runtime"
	"syncd/internal/service"
)

// statusAllDocument is `syncd status --all --json`'s output.
type statusAllDocument struct {
	// Version changes only when a field is removed or changes meaning.
	Version int          `json:"version"`
	Pairs   []pairStatus `json:"pairs"`
	// Problems are services or status files that could not be read.
	Problems []string `json:"problems"`
}

// pairStatus is one watched pair: its status, and how to address its daemon.
type pairStatus struct {
	app.StatusReport
	// StateDir and LockPath are the overrides the pair's daemon runs with,
	// to pass on to sync-now, approve-deletes and restore. Empty: none.
	StateDir string `json:"state_dir,omitempty"`
	LockPath string `json:"lock_path,omitempty"`
	// Service is the installed service that watches the pair, if any.
	Service *pairService `json:"service,omitempty"`
}

type pairService struct {
	Name string `json:"name"`
	// Loaded: the service manager is running it. (Its daemon may still be
	// waiting for the share.)
	Loaded bool `json:"loaded"`
	// State is "loaded", "stopped", or "unknown" if the service manager did
	// not say (Problems has why).
	State string `json:"state"`
}

func newPairService(s service.Installed) *pairService {
	p := &pairService{Name: s.Name, Loaded: s.Loaded, State: "stopped"}
	switch {
	case s.LoadedErr != nil:
		p.State = "unknown"
	case s.Loaded:
		p.State = "loaded"
	}
	return p
}

// pairStatusTimeout bounds one pair's status: a share whose server went
// away can block a stat for minutes, which must not hide the other pairs.
var pairStatusTimeout = 5 * time.Second

// pairLocateTimeout bounds finding out which pairs the services watch, which
// resolves their roots and so can block on an unreachable share too.
var pairLocateTimeout = 2 * time.Second

// healthPathOf is app.HealthPath; a variable for tests.
var healthPathOf = app.HealthPath

// findPairs lists the pairs known on this machine: those of the installed
// watch services, then those a daemon has recorded a status for in the
// default state directory (one started by hand).
func findPairs(services []service.Installed, stateDir string) (targets []app.StatusOptions, owners []*pairService, problems []string) {
	at := map[string]int{} // by health file, which identifies a pair
	add := func(path string, opts app.StatusOptions, svc *pairService) {
		i, known := at[path]
		switch {
		case !known:
			at[path] = len(targets)
			targets, owners = append(targets, opts), append(owners, svc)
		case svc != nil && svc.Loaded && !owners[i].Loaded:
			// Two services for one pair: the one that runs is its daemon.
			targets[i], owners[i] = opts, svc
		}
	}

	var served []app.StatusOptions
	var servedBy []*pairService
	for _, s := range services {
		err := s.Err
		if err == nil {
			var opts app.StatusOptions
			if opts, err = watchServiceTarget(s.Command); err == nil {
				served = append(served, opts)
				servedBy = append(servedBy, newPairService(s))
			}
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
		if s.LoadedErr != nil {
			problems = append(problems, s.LoadedErr.Error())
		}
	}
	for i, path := range locatePairs(served) {
		add(path, served[i], servedBy[i])
	}

	entries, err := os.ReadDir(stateDir) // sorted by name
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		problems = append(problems, err.Error())
	}
	for _, e := range entries {
		stem, ok := strings.CutSuffix(e.Name(), ".status.json")
		if !ok {
			continue
		}
		file := filepath.Join(stateDir, e.Name())
		h, err := runtime.ReadHealth(file)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		// The daemon recorded its resolved roots and the files it uses:
		// nothing to look up on either root.
		opts := app.StatusOptions{LocalRoot: h.LocalRoot, RemoteRoot: h.RemoteRoot, DBPath: h.DBPath, LogPath: h.LogPath}
		if unresolvedHealthPath(opts) != file {
			// Named after a --lock-path of its own.
			opts.LockPath = filepath.Join(stateDir, stem+".lock")
		}
		add(file, opts, nil)
	}
	return targets, owners, problems
}

// locatePairs returns each target's health file, resolving the roots of all
// of them at once. One whose roots do not answer within pairLocateTimeout is
// located by its roots as given: at worst, a pair behind a symlink that is
// also unreachable is listed twice.
func locatePairs(targets []app.StatusOptions) []string {
	locate := healthPathOf // read here: an abandoned lookup outlives the call
	results := make([]chan string, len(targets))
	for i, opts := range targets {
		results[i] = make(chan string, 1)
		go func() {
			path, err := locate(opts)
			if err != nil {
				path = unresolvedHealthPath(opts)
			}
			results[i] <- path
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), pairLocateTimeout)
	defer cancel()
	paths := make([]string, len(targets))
	for i, opts := range targets {
		select {
		case paths[i] = <-results[i]:
		case <-ctx.Done():
			paths[i] = unresolvedHealthPath(opts)
		}
	}
	return paths
}

// unresolvedHealthPath is app.HealthPath without touching the roots, so it
// does not block on an unreachable share.
func unresolvedHealthPath(opts app.StatusOptions) string {
	paths, err := runtime.LocatePathsUnresolved(runtime.Config{
		LocalRoot: opts.LocalRoot, RemoteRoot: opts.RemoteRoot,
		StateDir: opts.StateDir, LockPath: opts.LockPath,
	})
	if err != nil {
		return opts.LocalRoot + "\x00" + opts.RemoteRoot // still tells the pairs apart
	}
	return paths.HealthPath
}

// watchServiceTarget reads the pair and state locations out of a service's
// command line, with the daemon's own flag definitions.
func watchServiceTarget(command []string) (app.StatusOptions, error) {
	if len(command) < 2 || command[1] != "watch" {
		return app.StatusOptions{}, fmt.Errorf("a watch service runs an unexpected command: %q", command)
	}
	var o watchFlags
	cmd := &cobra.Command{}
	addWatchFlags(cmd, &o)
	// A newer or older syncd may have installed it: skip flags unknown here.
	cmd.FParseErrWhitelist.UnknownFlags = true
	if err := cmd.ParseFlags(command[2:]); err != nil {
		return app.StatusOptions{}, fmt.Errorf("a watch service runs %q: %w", command, err)
	}
	if o.local == "" || o.remote == "" {
		return app.StatusOptions{}, fmt.Errorf("a watch service runs %q, without --local and --remote", command)
	}
	return app.StatusOptions{LocalRoot: o.local, RemoteRoot: o.remote, StateDir: o.stateDir, DBPath: o.dbPath, LogPath: o.logPath, LockPath: o.lockPath}, nil
}

// statusOfAll reads every target's status concurrently, each within
// pairStatusTimeout.
func statusOfAll(ctx context.Context, targets []app.StatusOptions, owners []*pairService, status func(context.Context, app.StatusOptions) (app.StatusReport, error)) []pairStatus {
	results := make([]chan app.StatusReport, len(targets))
	for i, opts := range targets {
		results[i] = make(chan app.StatusReport, 1)
		go func() {
			rep, err := status(ctx, opts)
			if err != nil {
				rep = unknownStatus(opts, err.Error())
			}
			results[i] <- rep
		}()
	}
	deadline := time.After(pairStatusTimeout)
	expired := false
	pairs := make([]pairStatus, len(targets))
	for i, opts := range targets {
		pairs[i] = pairStatus{StateDir: opts.StateDir, LockPath: opts.LockPath, Service: owners[i]}
		if !expired {
			select {
			case pairs[i].StatusReport = <-results[i]:
				continue
			case <-deadline:
				expired = true
			}
		}
		select {
		case pairs[i].StatusReport = <-results[i]:
		default:
			pairs[i].StatusReport = unknownStatus(opts, fmt.Sprintf("no answer within %s; the share may be unreachable", pairStatusTimeout))
		}
	}
	return pairs
}

func unknownStatus(opts app.StatusOptions, why string) app.StatusReport {
	return app.StatusReport{Local: opts.LocalRoot, Remote: opts.RemoteRoot, State: app.StateUnknown, Summary: why}
}

func runStatusAll(ctx context.Context, out io.Writer) error {
	m, err := newServiceManager()
	if err != nil {
		return err
	}
	services, err := m.List()
	if err != nil {
		return err
	}
	targets, owners, problems := findPairs(services, app.DefaultStateDir())
	doc := statusAllDocument{Version: 1, Pairs: statusOfAll(ctx, targets, owners, app.Status), Problems: problems}
	if doc.Problems == nil {
		doc.Problems = []string{}
	}
	if statusJSON {
		if err := encodeJSON(out, doc); err != nil {
			return err
		}
	} else {
		if len(doc.Pairs) == 0 {
			fmt.Fprintln(out, "no watched pairs found")
		}
		for i, p := range doc.Pairs {
			if i > 0 {
				fmt.Fprintln(out)
			}
			printStatus(out, p.StatusReport, time.Now())
			if s := p.Service; s != nil {
				fmt.Fprintf(out, "service:      %s, %s\n", service.Label(s.Name), s.State)
			}
		}
		for _, problem := range doc.Problems {
			fmt.Fprintln(os.Stderr, displayName(problem))
		}
	}
	if len(doc.Problems) > 0 {
		return errStatusAttention
	}
	for _, p := range doc.Pairs {
		if p.State != app.StateHealthy {
			return errStatusAttention
		}
	}
	return nil
}

var errStatusNeedsPair = errors.New("--local and --remote are required (or --all)")
