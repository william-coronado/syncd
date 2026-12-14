package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// version names a release build. Set it with
// -ldflags "-X syncd/internal/cli.version=v1.2.3"; left empty, the version Go
// derives from the checkout is reported instead.
var version string

// revision and modified, when revision is set, replace the commit and
// clean/dirty state Go stamped: -ldflags "-X syncd/internal/cli.revision=<sha>
// -X syncd/internal/cli.modified=true|false". deploy/deploy.sh sets them from
// git, because Go 1.26 stamps a build from a linked worktree inside its main
// checkout with the main checkout's commit.
var revision, modified string

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print which build of syncd this is",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		// A report that could not be written must not exit 0.
		_, err := fmt.Fprint(cmd.OutOrStdout(), rootCmd.Version)
		return err
	},
}

func init() {
	info, _ := debug.ReadBuildInfo()
	// Setting Version also gives the root command its --version flag.
	rootCmd.Version = describeBuild(buildStamp{version, revision, modified}, info)
	rootCmd.SetVersionTemplate("{{.Version}}")
	rootCmd.AddCommand(versionCmd)
}

// buildStamp holds the -ldflags overrides; empty fields keep what Go stamped.
type buildStamp struct {
	version  string
	revision string
	modified string // "true" or "false"; read only with revision
}

// describeBuild renders the report printed by `version` and `--version`.
// info is nil when the binary carries no build information. Go stamps the
// revision only when building from a git checkout, not for go run or go test.
func describeBuild(override buildStamp, info *debug.BuildInfo) string {
	name, goVersion, revision := "(devel)", runtime.Version(), "unknown"
	if info != nil {
		goVersion = info.GoVersion
		if info.Main.Version != "" {
			name = info.Main.Version
		}
		var sha, state string
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				sha = s.Value
			case "vcs.modified":
				state = cleanOrDirty(s.Value)
			}
		}
		if sha != "" {
			revision = sha + state
		}
	}
	if override.revision != "" {
		revision = override.revision + cleanOrDirty(override.modified)
		// Go's pseudo-version embeds the commit it stamped, which the
		// override exists to correct.
		name = "(devel)"
	}
	if override.version != "" {
		name = override.version
	}
	return fmt.Sprintf("syncd %s\nrevision: %s\ngo: %s\nplatform: %s/%s\n",
		name, revision, goVersion, runtime.GOOS, runtime.GOARCH)
}

func cleanOrDirty(modified string) string {
	switch modified {
	case "true":
		return " (dirty)"
	case "false":
		return " (clean)"
	}
	return ""
}
