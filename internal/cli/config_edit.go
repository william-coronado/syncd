package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"syncd/internal/reconcile"
)

// configPath is the batch config file: cfgFile if given, else ~/.syncd.yaml.
func configPath(cfgFile string) (string, error) {
	if cfgFile != "" {
		return filepath.Abs(cfgFile)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".syncd.yaml"), nil
}

// addConfigJob appends job to the config file at path, creating the file if
// there is none.
func addConfigJob(path string, job SyncJob) error {
	return editConfigJobs(path, func(seq *yaml.Node, jobs []SyncJob) ([]SyncJob, error) {
		for _, j := range jobs {
			if j.Name == job.Name {
				return nil, fmt.Errorf("a job named %q already exists in %s", job.Name, path)
			}
		}
		entry := &yaml.Node{Kind: yaml.MappingNode}
		for _, kv := range [][2]string{{"name", job.Name}, {"left", job.Left}, {"right", job.Right}, {"mode", job.Mode}} {
			value := &yaml.Node{}
			value.SetString(kv[1]) // quoted if it would read as another type
			entry.Content = append(entry.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: kv[0]}, value)
		}
		seq.Content = append(seq.Content, entry)
		return append(slices.Clone(jobs), job), nil
	})
}

// removeConfigJob removes the job called name from the config file at path.
func removeConfigJob(path, name string) error {
	return editConfigJobs(path, func(seq *yaml.Node, jobs []SyncJob) ([]SyncJob, error) {
		at := -1
		for i, j := range jobs {
			if j.Name != name {
				continue
			}
			if at >= 0 {
				return nil, fmt.Errorf("%s has more than one job named %q; edit it by hand", path, name)
			}
			at = i
		}
		if at < 0 {
			return nil, fmt.Errorf("job %q not found in %s", name, path)
		}
		seq.Content = slices.Delete(seq.Content, at, at+1)
		return slices.Delete(slices.Clone(jobs), at, at+1), nil
	})
}

// editConfigJobs applies edit to the config file's job list and replaces
// the file atomically. It works on the parsed YAML tree, so comments and
// everything else in the file survive (blank lines and indentation may
// not). edit changes the sequence node and returns the jobs it should now
// hold; the new text is parsed back and must say exactly that, or the file
// is left alone.
func editConfigJobs(path string, edit func(seq *yaml.Node, jobs []SyncJob) ([]SyncJob, error)) error {
	// A config kept in a dotfiles repository is often a symlink: replace
	// the file it points to, not the link.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read config file: %w", err)
	}
	old, err := os.ReadFile(path)
	mode := os.FileMode(0o600)
	switch {
	case err == nil:
		if info, err := os.Stat(path); err == nil {
			mode = info.Mode().Perm()
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read config file: %w", err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(old, &doc); err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	var buf bytes.Buffer
	if doc.Kind == 0 && len(old) > 0 { // only comments, which yaml drops
		buf.Write(bytes.TrimRight(old, "\n"))
		buf.WriteByte('\n')
	}
	seq, err := jobsNode(&doc)
	if err != nil {
		return fmt.Errorf("config file %s: %w", path, err)
	}
	jobs, err := parseConfigJobs(old)
	if err != nil {
		return fmt.Errorf("config file %s: %w", path, err)
	}
	want, err := edit(seq, jobs)
	if err != nil {
		return err
	}

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := errors.Join(enc.Encode(&doc), enc.Close()); err != nil {
		return fmt.Errorf("write config file: %w", err)
	}
	if got, err := parseConfigJobs(buf.Bytes()); err != nil || !slices.Equal(got, want) {
		return fmt.Errorf("config file %s could not be edited safely (does it use YAML anchors?); edit it by hand", path)
	}
	return replaceFile(path, buf.Bytes(), mode)
}

// jobsNode finds the document's "jobs" sequence, adding an empty one to a
// document that has none. Keys match in any case, as viper reads them.
func jobsNode(doc *yaml.Node) (*yaml.Node, error) {
	if doc.Kind == 0 { // an empty file, or one holding only comments
		doc.Kind = yaml.DocumentNode
	}
	if len(doc.Content) == 0 {
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		root.Kind, root.Tag, root.Value = yaml.MappingNode, "", ""
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("it is not a YAML mapping")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if !strings.EqualFold(root.Content[i].Value, "jobs") {
			continue
		}
		seq := root.Content[i+1]
		if seq.Kind == yaml.ScalarNode && seq.Tag == "!!null" {
			seq.Kind, seq.Tag, seq.Value = yaml.SequenceNode, "", ""
		}
		if seq.Kind != yaml.SequenceNode {
			return nil, errors.New(`"jobs" is not a list`)
		}
		if len(seq.Content) == 0 {
			seq.Style = 0 // "jobs: []" continues as a block list
		}
		return seq, nil
	}
	seq := &yaml.Node{Kind: yaml.SequenceNode}
	root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "jobs"}, seq)
	return seq, nil
}

// parseConfigJobs reads the jobs of a config file's text, matching keys in
// any case as loadSyncConfig does.
func parseConfigJobs(text []byte) ([]SyncJob, error) {
	var top map[string]any
	if err := yaml.Unmarshal(text, &top); err != nil {
		return nil, err
	}
	jobs := []SyncJob{}
	for key, value := range top {
		if !strings.EqualFold(key, "jobs") || value == nil {
			continue
		}
		list, ok := value.([]any)
		if !ok {
			return nil, errors.New(`"jobs" is not a list`)
		}
		for i, item := range list {
			fields, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("job %d is not a mapping", i+1)
			}
			var j SyncJob
			for k, v := range fields {
				if v == nil {
					continue
				}
				text := fmt.Sprint(v)
				switch strings.ToLower(k) {
				case "name":
					j.Name = text
				case "left":
					j.Left = text
				case "right":
					j.Right = text
				case "mode":
					j.Mode = text
				}
			}
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}

// replaceFile writes data to path through a temporary file and a rename.
func replaceFile(path string, data []byte, mode os.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("write config file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
			err = fmt.Errorf("write config file: %w", err)
		}
	}()
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// newConfigJob validates the parts of a job to add. Roots are made absolute:
// a config file is not read from the directory it was written in.
func newConfigJob(name, left, right, mode string) (SyncJob, error) {
	if strings.TrimSpace(name) == "" {
		return SyncJob{}, errors.New("--name must not be empty")
	}
	if isAdHocJobName(name) {
		return SyncJob{}, fmt.Errorf("job name %q: names of the form cli-<12 hex digits> are reserved for --left/--right runs", name)
	}
	if left == "" || right == "" {
		return SyncJob{}, errors.New("--left and --right must not be empty")
	}
	switch reconcile.FastMode(mode) {
	case reconcile.FastMirror, reconcile.FastUpdate, reconcile.FastTwoWay:
	default:
		return SyncJob{}, fmt.Errorf("invalid mode %q (want mirror, update, or two-way)", mode)
	}
	absLeft, err := filepath.Abs(left)
	if err != nil {
		return SyncJob{}, fmt.Errorf("resolve --left: %w", err)
	}
	absRight, err := filepath.Abs(right)
	if err != nil {
		return SyncJob{}, fmt.Errorf("resolve --right: %w", err)
	}
	return SyncJob{Name: name, Left: absLeft, Right: absRight, Mode: mode}, nil
}
