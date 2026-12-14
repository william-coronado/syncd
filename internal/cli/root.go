package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"syncd/internal/app"
)

var rootCmd = &cobra.Command{
	Use:   "syncd",
	Short: "Fast ad-hoc and always-on directory synchronization",
	// Execute prints the returned error itself; without this cobra prints
	// it too, so every failure showed up twice.
	SilenceErrors: true,
	// Usage help is for mistakes in how the command was invoked (unknown
	// flag, missing required flag), which cobra reports before any
	// PersistentPreRun. Once a command actually starts running, a runtime
	// failure (missing source dir, held lock, failed copy) must not bury
	// its error under the full flag listing.
	PersistentPreRun: func(cmd *cobra.Command, _ []string) {
		cmd.SilenceUsage = true
	},
}

// Execute runs the root command; each subcommand registers itself in its own file's init().
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		if !errors.Is(err, errStatusAttention) { // status has said why
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(exitCode(err))
	}
}

// exitUnresolvedConflicts is the exit status of a sync that completed but
// left two-way conflicts it could not resolve (WIL-11), so scripts can
// tell it from a failure (1).
const exitUnresolvedConflicts = 3

func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, app.ErrUnresolvedConflicts):
		return exitUnresolvedConflicts
	case errors.Is(err, app.ErrVerifyDifferences):
		return exitVerifyDifferences
	case errors.Is(err, app.ErrVerifyUnreadable):
		return exitVerifyUnreadable
	case errors.Is(err, errStatusAttention):
		return exitStatusAttention
	default:
		return 1
	}
}
