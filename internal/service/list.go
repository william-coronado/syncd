package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Installed is a service definition found on this machine.
type Installed struct {
	// Name is the service's --name ("" for the default one).
	Name string
	// Path is its definition file.
	Path string
	// Command is what it runs: the binary, then its arguments. Nil if the
	// definition could not be read (Err says why).
	Command []string
	// Loaded reports whether the service manager is running it; LoadedErr
	// says why that is not known.
	Loaded    bool
	LoadedErr error
	Err       error
}

// listQueryTimeout bounds asking the service manager about every service
// List found; a variable for tests.
var listQueryTimeout = 3 * time.Second

// listQueryGrace is how long List waits for a command it ended to be gone.
const listQueryGrace = 250 * time.Millisecond

// List returns the installed watch services, sorted by name.
func (m Manager) List() ([]Installed, error) {
	sample, err := m.DefinitionPath("")
	if err != nil {
		return nil, err
	}
	dir, base := filepath.Split(sample)
	ext := filepath.Ext(base)
	base = strings.TrimSuffix(base, ext)
	sep := "." // com.syncd.watch.NAME
	if m.GOOS == "linux" {
		sep = "-" // syncd-watch-NAME
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	var found []Installed
	for _, e := range entries {
		stem, ok := strings.CutSuffix(e.Name(), ext)
		if !ok {
			continue
		}
		var name string
		if stem != base {
			if name, ok = strings.CutPrefix(stem, base+sep); !ok || name == "" || validateName(name) != nil {
				continue
			}
		}
		s := Installed{Name: name, Path: filepath.Join(dir, e.Name())}
		text, err := os.ReadFile(s.Path)
		if err == nil {
			if m.GOOS == "darwin" {
				s.Command, err = plistCommand(string(text))
			} else {
				s.Command, err = unitCommand(string(text))
			}
		}
		if err != nil {
			s.Err = fmt.Errorf("read service definition %s: %w", s.Path, err)
		}
		found = append(found, s)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	m.queryLoaded(found)
	return found, nil
}

// queryLoaded fills in Loaded for every service, asking about all of them
// at once and giving up on the slow ones after listQueryTimeout.
func (m Manager) queryLoaded(services []Installed) {
	type answer struct {
		loaded bool
		err    error
	}
	ctx, cancel := context.WithTimeout(context.Background(), listQueryTimeout)
	defer cancel()
	answers := make([]chan answer, len(services))
	for i, s := range services {
		answers[i] = make(chan answer, 1)
		go func() {
			loaded, err := m.loaded(ctx, s.Name)
			answers[i] <- answer{loaded, err}
		}()
	}
	// The commands end with ctx; wait a moment longer to see that they did,
	// so that none is left running.
	giveUp, stop := context.WithTimeout(context.Background(), listQueryTimeout+listQueryGrace)
	defer stop()
	for i := range services {
		var a answer
		select {
		case a = <-answers[i]:
		case <-giveUp.Done():
			a.err = fmt.Errorf("no answer within %s", listQueryTimeout)
		}
		services[i].Loaded = a.loaded
		if a.err != nil {
			services[i].LoadedErr = fmt.Errorf("could not tell whether the service %s is running: %w", Label(services[i].Name), a.err)
		}
	}
}

// loaded reports whether the service is loaded (macOS) or active (Linux)
// right now. An error means the service manager did not say.
func (m Manager) loaded(ctx context.Context, name string) (bool, error) {
	if m.GOOS == "darwin" {
		_, loaded, err := m.launchctlPrint(ctx, name)
		return loaded, err
	}
	// It prints the state, and fails for any but active.
	out, err := m.Run(ctx, "systemctl", "--user", "is-active", UnitName(name))
	switch strings.TrimSpace(out) {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true, nil
	case "inactive", "failed", "maintenance", "unknown":
		return false, nil
	}
	if err == nil {
		err = errors.New("unexpected answer")
	}
	return false, fmt.Errorf("systemctl --user is-active: %w: %s", err, out)
}

// Stop stops the service but keeps its definition, so Start brings it back
// with the same settings - and so does the next login.
func (m Manager) Stop(name string) error {
	if _, err := m.definition(name); err != nil {
		return err
	}
	var out string
	if m.GOOS == "darwin" {
		out, _ = m.run("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", m.UID, Label(name)))
	} else {
		out, _ = m.run("systemctl", "--user", "stop", UnitName(name))
	}
	// As in Uninstall, the outcome is what counts: the command also fails
	// when there was nothing to stop.
	running, err := m.stillRunning(name)
	if err != nil {
		return fmt.Errorf("told the service to stop, but could not confirm that it did: %w", err)
	}
	if running {
		return fmt.Errorf("the service is still running after being told to stop: %s", out)
	}
	return nil
}

// Start starts an installed service. One already running is left alone.
func (m Manager) Start(name string) error {
	path, err := m.definition(name)
	if err != nil {
		return err
	}
	if m.GOOS == "darwin" {
		// bootstrap fails for a service already loaded.
		if loaded, err := m.loaded(context.Background(), name); err != nil || loaded {
			return err
		}
		return m.bootstrap(fmt.Sprintf("gui/%d", m.UID), path)
	}
	// Nothing to check first: it leaves a running service alone, and waits
	// for one that is still stopping before starting it again.
	if out, err := m.run("systemctl", "--user", "start", UnitName(name)); err != nil {
		return fmt.Errorf("systemctl --user start: %w: %s", err, out)
	}
	return nil
}

// ErrNotInstalled reports that there is no definition for a service.
var ErrNotInstalled = errors.New("the service is not installed; use 'syncd service install'")

// definition returns the path of name's definition, which must exist.
func (m Manager) definition(name string) (string, error) {
	if err := validateName(name); err != nil {
		return "", err
	}
	path, err := m.DefinitionPath(name)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w (no %s)", ErrNotInstalled, path)
	} else if err != nil {
		return "", err
	}
	return path, nil
}

// plistCommand returns the ProgramArguments of a launchd plist in XML form,
// as RenderPlist writes it.
func plistCommand(text string) ([]string, error) {
	dec := xml.NewDecoder(strings.NewReader(text))
	wanted, inArray := false, false
	var args []string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil, errors.New("no ProgramArguments")
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch {
			case el.Name.Local == "key":
				var key string
				if err := dec.DecodeElement(&key, &el); err != nil {
					return nil, err
				}
				wanted = key == "ProgramArguments"
			case el.Name.Local == "array" && wanted:
				inArray = true
			case el.Name.Local == "string" && inArray:
				var arg string
				if err := dec.DecodeElement(&arg, &el); err != nil {
					return nil, err
				}
				args = append(args, arg)
			}
		case xml.EndElement:
			if inArray && el.Name.Local == "array" {
				return args, nil
			}
		}
	}
}

// unitCommand returns the ExecStart words of a systemd unit, undoing the
// quoting systemdQuote does.
func unitCommand(text string) ([]string, error) {
	for _, line := range strings.Split(text, "\n") {
		if value, ok := strings.CutPrefix(line, "ExecStart="); ok {
			return systemdUnquote(value)
		}
	}
	return nil, errors.New("no ExecStart")
}

func systemdUnquote(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	quoted, started := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			quoted, started = !quoted, true
		case c == ' ' && !quoted:
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case c == '\\' && quoted && i+1 < len(s):
			i++
			switch s[i] {
			case 'n':
				word.WriteByte('\n')
			case 't':
				word.WriteByte('\t')
			default:
				word.WriteByte(s[i])
			}
		case (c == '%' || c == '$') && i+1 < len(s) && s[i+1] == c:
			i++
			word.WriteByte(c)
		default:
			word.WriteByte(c)
			started = true
		}
	}
	if quoted {
		return nil, errors.New("ExecStart has an unclosed quote")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}
