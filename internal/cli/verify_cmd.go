package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"syncd/internal/app"
)

var (
	verifyLeft      string
	verifyRight     string
	verifyJSON      bool
	verifyLimit     int
	verifyStateDirs []string
)

// Exit statuses of `syncd verify` (WIL-17); 1 stays "could not verify".
const (
	exitVerifyDifferences = 4
	exitVerifyUnreadable  = 5
)

var verifyCmd = &cobra.Command{
	Use:   "verify --left DIR --right DIR",
	Short: "Compare two trees by content without changing anything",
	Long: `Hash every file in both trees with BLAKE3 and report the differences.

Unlike 'sync --hash', verify is read-only: it writes, moves and deletes
nothing, opens no sync database (so no baseline changes), takes no lock and
never touches the trash. Every file is hashed, even when its size and
modification time match, so an edit that kept both is still found. The left
root's .syncdignore and the built-in ignores apply to both sides, as in a
sync, and syncd's own state directory is left out. The result is not a
point-in-time snapshot: verify trees that are at rest.

Paths are reported in five groups: only on the left, only on the right,
different content, unreadable (could not be listed, stat'ed or hashed, or
an in-flight syncd held entry), and
skipped (symlinks and special files, which syncd never syncs).

Exit status:
  0  the trees hold the same files with the same content
  1  verify could not run (a root is missing or unmounted, the roots
     overlap, a whole tree could not be read, bad flags)
  4  a file is missing from one side or differs in content
  5  no difference found, but some paths could not be read`,
	Args: cobra.NoArgs,
	RunE: runVerifyCmd,
}

func init() {
	verifyCmd.Flags().StringVar(&verifyLeft, "left", "", "first tree (its .syncdignore applies to both)")
	verifyCmd.Flags().StringVar(&verifyRight, "right", "", "second tree")
	verifyCmd.Flags().BoolVar(&verifyJSON, "json", false, "print the full report as JSON on stdout")
	verifyCmd.Flags().StringArrayVar(&verifyStateDirs, "state-dir", nil, "another syncd state directory to leave out, such as a watch daemon's --state-dir (repeatable; the default one is always left out)")
	verifyCmd.Flags().IntVar(&verifyLimit, "limit", 50, "paths listed per group in the text report (0 lists all; --json always lists all)")
	_ = verifyCmd.MarkFlagRequired("left")
	_ = verifyCmd.MarkFlagRequired("right")
	rootCmd.AddCommand(verifyCmd)
}

func runVerifyCmd(cmd *cobra.Command, _ []string) error {
	if verifyLimit < 0 {
		return fmt.Errorf("--limit must be >= 0")
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	opts := app.VerifyOptions{Left: verifyLeft, Right: verifyRight, StateDir: app.DefaultStateDir(), ExtraStateDirs: verifyStateDirs}
	if isTerminal(os.Stderr) {
		opts.Progress = func(side string, n int, done bool) {
			if done {
				fmt.Fprintf(os.Stderr, "hashed %s: %d file(s)\n", side, n)
			} else {
				fmt.Fprintf(os.Stderr, "hashing %s: %d file(s) so far\n", side, n)
			}
		}
	}
	report, err := app.Verify(ctx, opts)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if verifyJSON {
		if err := writeVerifyJSON(out, report); err != nil {
			return err
		}
	} else if err := writeVerifyText(out, report, verifyLimit); err != nil {
		return err
	}
	return report.Err()
}

// verifyJSONReport is the --json document: the report plus its outcome.
type verifyJSONReport struct {
	app.VerifyReport
	// Status is "identical", "different" or "unreadable", matching exit
	// status 0, 4 or 5.
	Status string `json:"status"`
}

func verifyStatus(r app.VerifyReport) string {
	switch {
	case r.Differences():
		return "different"
	case len(r.Unreadable) > 0:
		return "unreadable"
	}
	return "identical"
}

func writeVerifyJSON(w io.Writer, r app.VerifyReport) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(verifyJSONReport{VerifyReport: r, Status: verifyStatus(r)})
}

func writeVerifyText(w io.Writer, r app.VerifyReport, limit int) error {
	ew := &errWriter{w: w}
	ew.printf("verify %s\n    vs %s\n", displayName(r.Left), displayName(r.Right))
	ew.printf("compared %d file(s) on both sides: %d identical, %d different\n", r.Compared, r.Identical, len(r.Mismatched))
	group := func(label string, paths []string) {
		if len(paths) == 0 {
			return
		}
		ew.printf("%s (%d):\n", label, len(paths))
		for i, p := range paths {
			if limit > 0 && i == limit {
				ew.printf("    ... and %d more (--limit 0 or --json lists all)\n", len(paths)-limit)
				break
			}
			ew.printf("    %s\n", p) // already escaped
		}
	}
	issues := func(list []app.VerifyIssue) []string {
		out := make([]string, len(list))
		for i, is := range list {
			out[i] = fmt.Sprintf("%s [%s]: %s", displayName(is.Path), is.Side, displayName(is.Reason))
		}
		return out
	}
	names := func(paths []string) []string {
		out := make([]string, len(paths))
		for i, p := range paths {
			out[i] = displayName(p)
		}
		return out
	}
	group("DIFFERENT CONTENT", names(r.Mismatched))
	group("ONLY ON LEFT", names(r.OnlyLeft))
	group("ONLY ON RIGHT", names(r.OnlyRight))
	group("UNREADABLE", issues(r.Unreadable))
	group("SKIPPED (never synced)", issues(r.Skipped))
	switch verifyStatus(r) {
	case "identical":
		ew.printf("result: identical\n")
	case "different":
		ew.printf("result: DIFFERENT\n")
	default:
		ew.printf("result: no differences found, but %d path(s) could not be read\n", len(r.Unreadable))
	}
	return ew.err
}

// errWriter keeps the first write error, so a report that could not be
// written does not exit 0.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) printf(format string, args ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, args...)
	}
}

// displayName makes a path safe to print as one line of a text report: a
// name holding a newline or another control character (which could split
// an entry or drive the terminal) is shown Go-quoted, escapes and all.
// Other names are printed as they are. --json carries them exactly.
func displayName(s string) string {
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError || unicode.Is(unicode.Bidi_Control, r) {
			return strconv.QuoteToASCII(s)
		}
	}
	return s
}
