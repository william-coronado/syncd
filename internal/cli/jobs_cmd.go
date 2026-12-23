package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"syncd/internal/reconcile"
)

var (
	jobsCfgFile                             string
	jobsJSON                                bool
	jobsName, jobsLeft, jobsRight, jobsMode string
)

var jobsCmd = &cobra.Command{
	Use:   "jobs",
	Short: "List, add or remove the sync jobs in the config file",
	Long: `Manage the jobs 'syncd sync' runs from its config file (~/.syncd.yaml, or
--config). Editing keeps the file's comments. Removing a job removes only its
entry: no synced file is touched.`,
}

var jobsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the configured jobs",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := configPath(jobsCfgFile)
		if err != nil {
			return err
		}
		cfg, err := loadSyncConfig(jobsCfgFile)
		if err != nil {
			return err
		}
		return printJobs(cmd.OutOrStdout(), path, cfg.Jobs)
	},
}

var jobsAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a job (nothing is synced until you run it)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := configPath(jobsCfgFile)
		if err != nil {
			return err
		}
		job, err := newConfigJob(jobsName, jobsLeft, jobsRight, jobsMode)
		if err != nil {
			return err
		}
		if err := addConfigJob(path, job); err != nil {
			return err
		}
		if jobsJSON {
			return encodeJSON(cmd.OutOrStdout(), jobEntry(job))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "added %q to %s\n", job.Name, displayName(path))
		return err
	},
}

var jobsRemoveCmd = &cobra.Command{
	Use:   "remove",
	Short: "Remove a job from the config file (synced files are not touched)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := configPath(jobsCfgFile)
		if err != nil {
			return err
		}
		if err := removeConfigJob(path, jobsName); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "removed %q from %s\n", jobsName, displayName(path))
		return err
	},
}

func init() {
	jobsCmd.PersistentFlags().StringVar(&jobsCfgFile, "config", "", "Config file (default $HOME/.syncd.yaml)")
	jobsListCmd.Flags().BoolVar(&jobsJSON, "json", false, "Print the jobs as one JSON document")
	jobsAddCmd.Flags().BoolVar(&jobsJSON, "json", false, "Print the added job as JSON")

	jobsAddCmd.Flags().StringVar(&jobsName, "name", "", "Job name (required)")
	jobsAddCmd.Flags().StringVar(&jobsLeft, "left", "", "Left folder (required)")
	jobsAddCmd.Flags().StringVar(&jobsRight, "right", "", "Right folder (required)")
	// No default: mirror deletes, so it has to be asked for.
	jobsAddCmd.Flags().StringVar(&jobsMode, "mode", "", "mirror (make right match left, deleting extras), update or two-way (required)")
	for _, name := range []string{"name", "left", "right", "mode"} {
		_ = jobsAddCmd.MarkFlagRequired(name)
	}
	jobsRemoveCmd.Flags().StringVar(&jobsName, "name", "", "Job name (required)")
	_ = jobsRemoveCmd.MarkFlagRequired("name")

	jobsCmd.AddCommand(jobsListCmd, jobsAddCmd, jobsRemoveCmd)
	rootCmd.AddCommand(jobsCmd)
}

// jobJSON is a configured job as --json prints it.
type jobJSON struct {
	Name  string `json:"name"`
	Left  string `json:"left"`
	Right string `json:"right"`
	Mode  string `json:"mode"`
}

func jobEntry(j SyncJob) jobJSON {
	mode := j.Mode
	if mode == "" {
		mode = string(reconcile.FastMirror) // what a job without one runs as
	}
	return jobJSON{Name: j.Name, Left: j.Left, Right: j.Right, Mode: mode}
}

func printJobs(out io.Writer, path string, jobs []SyncJob) error {
	entries := make([]jobJSON, 0, len(jobs))
	for _, j := range jobs {
		entries = append(entries, jobEntry(j))
	}
	if jobsJSON {
		return encodeJSON(out, struct {
			Config string    `json:"config"`
			Jobs   []jobJSON `json:"jobs"`
		}{path, entries})
	}
	if len(entries) == 0 {
		_, err := fmt.Fprintf(out, "no jobs in %s\n", displayName(path))
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMODE\tLEFT\tRIGHT")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", displayName(e.Name), displayName(e.Mode), displayName(e.Left), displayName(e.Right))
	}
	return tw.Flush()
}

func encodeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
