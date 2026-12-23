package cli

import (
	"context"
	"fmt"
	"io"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"syncd/internal/app"
	"syncd/internal/runtime"
)

var (
	syncNowOpts    app.SyncNowOptions
	syncNowTimeout time.Duration
	syncNowJSON    bool
)

var syncNowCmd = &cobra.Command{
	Use:   "sync-now",
	Short: "Ask a running watch daemon to sync its pair now",
	Long: `Ask the 'syncd watch' daemon for a root pair to run a whole-tree cycle now
instead of at its next remote poll. ('syncd sync' cannot do this: the daemon
holds the pair's lock.) If a cycle is running, the requested one follows it.

The daemon treats it like any other cycle: it is skipped if the share is not
available, and refused if it would delete more than --max-delete allows.

Give the daemon's --local and --remote, and --state-dir/--lock-path if the
daemon was given them. Exit status: 0 requested (with --wait: the cycle
succeeded), 6 the cycle did not succeed, 1 could not ask or stopped waiting.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if syncNowTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, syncNowTimeout)
			defer cancel()
		}
		res, err := app.SyncNow(ctx, syncNowOpts)
		if err != nil {
			return err
		}
		if syncNowJSON {
			err = encodeJSON(cmd.OutOrStdout(), res)
		} else {
			err = printSyncNow(cmd.OutOrStdout(), res)
		}
		if err == nil && res.Cycle != nil && res.Cycle.Result != runtime.CycleOK {
			cmd.SilenceErrors = true
			return errStatusAttention
		}
		return err
	},
}

func printSyncNow(out io.Writer, res app.SyncNowResult) error {
	c := res.Cycle
	if c == nil {
		_, err := fmt.Fprintln(out, "requested; see 'syncd status' for the outcome, or use --wait")
		return err
	}
	msg := fmt.Sprintf("cycle finished in %s: %s", c.Finished.Sub(c.Started).Round(time.Millisecond), c.Result)
	if c.Error != "" {
		msg += ": " + displayName(c.Error)
	}
	if c.FailedOperations > 0 {
		msg += fmt.Sprintf(" (%d failed operation(s); see the log)", c.FailedOperations)
	}
	_, err := fmt.Fprintln(out, msg)
	return err
}

func init() {
	f := syncNowCmd.Flags()
	f.StringVar(&syncNowOpts.LocalRoot, "local", "", "The daemon's local directory (required)")
	f.StringVar(&syncNowOpts.RemoteRoot, "remote", "", "The daemon's remote directory (required)")
	f.StringVar(&syncNowOpts.StateDir, "state-dir", "", "The daemon's --state-dir, if it was given one")
	f.StringVar(&syncNowOpts.LockPath, "lock-path", "", "The daemon's --lock-path, if it was given one")
	f.BoolVar(&syncNowOpts.Wait, "wait", false, "Wait for the cycle to end and report how it went")
	f.DurationVar(&syncNowTimeout, "timeout", 0, "With --wait: give up after this long (0: no limit)")
	f.BoolVar(&syncNowJSON, "json", false, "Print the outcome as one JSON document")
	_ = syncNowCmd.MarkFlagRequired("local")
	_ = syncNowCmd.MarkFlagRequired("remote")
	rootCmd.AddCommand(syncNowCmd)
}
