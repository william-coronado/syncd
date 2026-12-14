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

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print which build of syncd this is",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, _ []string) {
		fmt.Fprint(cmd.OutOrStdout(), rootCmd.Version)
	},
}

func init() {
	info, _ := debug.ReadBuildInfo()
	// Setting Version also gives the root command its --version flag.
	rootCmd.Version = describeBuild(version, info)
	rootCmd.SetVersionTemplate("{{.Version}}")
	rootCmd.AddCommand(versionCmd)
}

// describeBuild renders the report printed by `version` and `--version`.
// info is nil when the binary carries no build information. Go stamps the
// revision only when building from a git checkout, not for go run or go test.
func describeBuild(override string, info *debug.BuildInfo) string {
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
				state = " (clean)"
				if s.Value == "true" {
					state = " (dirty)"
				}
			}
		}
		if sha != "" {
			revision = sha + state
		}
	}
	if override != "" {
		name = override
	}
	return fmt.Sprintf("syncd %s\nrevision: %s\ngo: %s\nplatform: %s/%s\n",
		name, revision, goVersion, runtime.GOOS, runtime.GOARCH)
}
