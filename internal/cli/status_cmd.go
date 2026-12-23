package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"syncd/internal/app"
)

var (
	statusLocal, statusRemote                    string
	statusStateDir, statusDBPath, statusLockPath string
	statusJSON, statusAll                        bool
)

// errStatusAttention is returned when the pair is not healthy, so scripts
// can tell "needs attention" (exit 6) from "could not run" (exit 1).
var errStatusAttention = errors.New("the pair needs attention")

const exitStatusAttention = 6

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show a watched root pair's sync health (read-only)",
	Long: `Show the sync health of the root pair a 'syncd watch' daemon keeps in sync:
whether the daemon is running, when both trees were last known in sync, the
last cycle's result, how many files are tracked, whether the remote is
available now, and any refused delete plan.

It is read-only: it takes no lock (it works while the daemon runs), creates
nothing, and changes no tree or sync history. Give the daemon's --local and
--remote, and --state-dir/--db-path/--lock-path if the daemon was given them.

With --all it finds the pairs itself - those of the installed watch services,
and any whose daemon recorded a status in the default state directory - and
shows each one.

States: healthy, never_synced, not_running, refused_deletes,
remote_unavailable, failing, stale (running but silent too long), unknown.
Exit status: 0 healthy (with --all: every pair), 6 any other state, 1 could not run.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if statusAll {
			if statusLocal != "" || statusRemote != "" || statusStateDir != "" || statusDBPath != "" || statusLockPath != "" {
				return errors.New("--all finds the pairs itself; it takes no --local, --remote, --state-dir, --db-path or --lock-path")
			}
			err := runStatusAll(cmd.Context(), cmd.OutOrStdout())
			cmd.SilenceErrors = errors.Is(err, errStatusAttention)
			return err
		}
		if statusLocal == "" || statusRemote == "" {
			return errStatusNeedsPair
		}
		rep, err := app.Status(context.Background(), app.StatusOptions{
			LocalRoot: statusLocal, RemoteRoot: statusRemote,
			StateDir: statusStateDir, DBPath: statusDBPath, LockPath: statusLockPath,
		})
		if err != nil {
			return err
		}
		cmd.SilenceUsage = true
		out := cmd.OutOrStdout()
		if statusJSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if err := enc.Encode(rep); err != nil {
				return err
			}
		} else {
			printStatus(out, rep, time.Now())
		}
		if rep.State != app.StateHealthy {
			cmd.SilenceErrors = true
			return errStatusAttention
		}
		return nil
	},
}

func printStatus(w io.Writer, r app.StatusReport, now time.Time) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	when := func(t *time.Time) string {
		if t == nil {
			return "never"
		}
		return fmt.Sprintf("%s (%s ago)", t.Local().Format("2006-01-02 15:04:05"), now.Sub(*t).Round(time.Second))
	}
	p("%s <-> %s\n", displayName(r.Local), displayName(r.Remote))
	q := displayName // every recorded string may hold control characters
	p("state:        %s - %s\n", r.State, q(r.Summary))
	switch {
	case !r.Daemon.Recorded:
		p("daemon:       no status recorded\n")
	case r.Daemon.Running != nil && *r.Daemon.Running:
		p("daemon:       running (pid %d, since %s)\n", r.Daemon.PID, when(r.Daemon.Started))
	default:
		p("daemon:       not running (last seen %s)\n", when(r.Daemon.Heartbeat))
	}
	if r.RemoteAvailable {
		p("remote:       available\n")
	} else {
		p("remote:       unavailable: %s\n", q(r.RemoteError))
	}
	p("last in sync: %s\n", when(r.LastFullSuccess))
	if c := r.LastCycle; c != nil {
		p("last cycle:   %s %s, %s", c.Kind, c.Result, when(&c.Finished))
		if c.FailedOperations > 0 {
			p(", %d failed operation(s)", c.FailedOperations)
		}
		if c.Unreadable > 0 {
			p(", %d unreadable path(s)", c.Unreadable)
		}
		p("\n")
		if c.Error != "" {
			p("              %s\n", q(c.Error))
		}
	}
	if c := r.CycleRunning; c != nil {
		p("running:      %s cycle since %s\n", c.Kind, when(&c.Started))
	}
	switch {
	case r.TrackedFiles != nil:
		p("tracked:      %d file(s)\n", *r.TrackedFiles)
	case r.TrackedError != "":
		p("tracked:      unknown (%s)\n", q(r.TrackedError))
	default:
		p("tracked:      none (no manifest)\n")
	}
	if r.UnresolvedConflicts != nil {
		p("conflicts:    %d unresolved; %d resolved by keeping both versions since the daemon started\n", *r.UnresolvedConflicts, r.ConflictsResolved)
	}
	if r.RefusalError != "" {
		p("refused:      record unreadable: %s\n", q(r.RefusalError))
	}
	if d := r.RefusedDeletes; d != nil {
		p("refused:      %s: %d local and %d remote deletion(s) of %d tracked; run 'syncd approve-deletes' to review\n",
			d.Time.Local().Format("2006-01-02 15:04:05"), d.Local, d.Remote, d.Tracked)
	}
	if r.DaemonDBPath != "" {
		p("note:         the daemon recorded using %s; pass it as --db-path to read that manifest\n", q(r.DaemonDBPath))
	}
	p("log:          %s\n", q(r.LogPath))
}

func init() {
	f := statusCmd.Flags()
	f.StringVar(&statusLocal, "local", "", "The daemon's local directory (required without --all)")
	f.StringVar(&statusRemote, "remote", "", "The daemon's remote directory (required without --all)")
	f.StringVar(&statusStateDir, "state-dir", "", "The daemon's --state-dir, if it was given one")
	f.StringVar(&statusDBPath, "db-path", "", "The daemon's --db-path, if it was given one")
	f.StringVar(&statusLockPath, "lock-path", "", "The daemon's --lock-path, if it was given one")
	f.BoolVar(&statusJSON, "json", false, "Print the status as one JSON document")
	f.BoolVar(&statusAll, "all", false, "Show every watched pair found on this machine")
	rootCmd.AddCommand(statusCmd)
}
