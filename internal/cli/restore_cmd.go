package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"syncd/internal/app"
	"syncd/internal/fs"
)

var (
	restoreList, restoreForce, restoreJSON   bool
	restoreRoot, restorePath, restoreVersion string
	restoreTo, restoreStateDir               string
)

var restoreCmd = &cobra.Command{
	Use:   "restore",
	Short: "List and restore files syncd moved to its local trash",
	Long: `When sync or watch deletes a file on a local disk, it moves it to the trash
in its state directory (<state-dir>/trash/<day>/<root>-<id>/<path>); a path
deleted again the same day gets a .HHMMSS suffix. This lists those versions
and copies one back.

  syncd restore --list [--root DIR] [--path PATH]
  syncd restore --root DIR --path PATH [--version ID|DAY] [--to FILE] [--force]

--root is the sync root the file was deleted from and --path its path
inside it. With several versions, pick one with --version: its ID from
--list, or a day (YYYY-MM-DD) holding just one. The trash keeps its copy.
Missing parent directories are created. An existing file at the
destination is never touched unless --force, which first keeps a copy of it
in the trash; --to restores somewhere else instead.

Files deleted on a network filesystem (the share side of a watch pair) are
removed outright, never trashed: recover those from the server's own
recycle bin. Pass --state-dir if the deleting command was given one.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		stateDir := restoreStateDir
		if stateDir == "" {
			stateDir = app.DefaultStateDir()
			if stateDir == "" {
				return errors.New("cannot find the default state directory (no home directory): pass --state-dir")
			}
		}
		trashDir := filepath.Join(stateDir, fs.TrashDirName)
		out := cmd.OutOrStdout()
		if restoreList {
			var folders []string
			if restoreRoot != "" {
				folders = app.TrashRootFolders(restoreRoot)
			}
			versions, err := app.ListTrash(trashDir, folders, restorePath)
			if errors.Is(err, app.ErrNoTrash) && restoreRoot != "" {
				return fmt.Errorf("%w%s", err, app.NetworkHint(restoreRoot))
			}
			if err != nil {
				return err
			}
			return printTrashVersions(out, versions, restoreRoot)
		}
		if restoreRoot == "" || restorePath == "" {
			return errors.New("--root and --path are required (or --list to browse)")
		}
		res, err := app.Restore(app.RestoreOptions{
			TrashDir: trashDir, Root: restoreRoot, Path: restorePath,
			Version: restoreVersion, To: restoreTo, Force: restoreForce,
		})
		if err != nil {
			return err
		}
		if restoreJSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		fmt.Fprintf(out, "restored %s (trashed %s) to %s\n", res.Version.ID, versionWhen(res.Version), displayName(res.Destination))
		if res.Replaced {
			fmt.Fprintln(out, "the file it replaced was kept in the trash")
		}
		return nil
	},
}

// trashListing is the --list --json document.
type trashListing struct {
	Versions []app.TrashVersion `json:"versions"`
	// NetworkNote, set when --root is on a network filesystem, explains
	// that deletions there were never trashed.
	NetworkNote string `json:"network_note,omitempty"`
}

func versionWhen(v app.TrashVersion) string {
	if v.Time == "" {
		return v.Day
	}
	return v.Day + " " + v.Time
}

func printTrashVersions(out io.Writer, versions []app.TrashVersion, root string) error {
	if restoreJSON {
		doc := trashListing{Versions: versions}
		if doc.Versions == nil {
			doc.Versions = []app.TrashVersion{}
		}
		if root != "" {
			doc.NetworkNote = strings.TrimPrefix(app.NetworkHint(root), "; ")
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(doc)
	}
	if len(versions) == 0 {
		fmt.Fprintln(out, "no trashed files match")
		if root != "" && fs.OnNetworkFilesystem(root) {
			fmt.Fprintf(out, "%s is on a network filesystem: syncd deletes files there outright, without a local trash copy; look in the server's own recycle bin (on a Synology share, #recycle)\n", root)
		}
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TRASHED\tROOT\tPATH\tSIZE\tMODIFIED\tID")
	for _, v := range versions {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", versionWhen(v), v.RootFolder, displayName(v.Path), v.Size,
			v.ModTime.Local().Format("2006-01-02 15:04"), displayName(v.ID))
	}
	return tw.Flush()
}

func init() {
	f := restoreCmd.Flags()
	f.BoolVar(&restoreList, "list", false, "List trashed versions instead of restoring")
	f.StringVar(&restoreRoot, "root", "", "The sync root the file was deleted from")
	f.StringVar(&restorePath, "path", "", "The file's path inside --root (with --list: a file or directory to list)")
	f.StringVar(&restoreVersion, "version", "", "Which version: its ID from --list, or a day (YYYY-MM-DD) holding just one")
	f.StringVar(&restoreTo, "to", "", "Restore to this file instead of --root/--path")
	f.BoolVar(&restoreForce, "force", false, "Replace an existing destination file, keeping a copy of it in the trash")
	f.StringVar(&restoreStateDir, "state-dir", "", "The state directory whose trash to use (default ~/.local/state/syncd)")
	f.BoolVar(&restoreJSON, "json", false, "Print the listing or result as JSON")
	rootCmd.AddCommand(restoreCmd)
}
