package service

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	// Loaded reports whether the service manager is running it.
	Loaded bool
	Err    error
}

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
		s := Installed{Name: name, Path: filepath.Join(dir, e.Name()), Loaded: m.loaded(name)}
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
	return found, nil
}

// loaded reports whether the service is loaded (macOS) or active (Linux)
// right now.
func (m Manager) loaded(name string) bool {
	if m.GOOS == "darwin" {
		_, err := m.Run("launchctl", "print", fmt.Sprintf("gui/%d/%s", m.UID, Label(name)))
		return err == nil
	}
	out, _ := m.Run("systemctl", "--user", "is-active", UnitName(name))
	state := strings.TrimSpace(out)
	return state == "active" || state == "activating" || state == "deactivating"
}

// Stop stops the service but keeps its definition, so Start brings it back
// with the same settings - and so does the next login.
func (m Manager) Stop(name string) error {
	if _, err := m.definition(name); err != nil {
		return err
	}
	var out string
	if m.GOOS == "darwin" {
		out, _ = m.Run("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", m.UID, Label(name)))
	} else {
		out, _ = m.Run("systemctl", "--user", "stop", UnitName(name))
	}
	// As in Uninstall, the outcome is what counts: the command also fails
	// when there was nothing to stop.
	if m.stillRunning(name) {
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
	if m.loaded(name) {
		return nil
	}
	if m.GOOS == "darwin" {
		return m.bootstrap(fmt.Sprintf("gui/%d", m.UID), path)
	}
	if out, err := m.Run("systemctl", "--user", "start", UnitName(name)); err != nil {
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
