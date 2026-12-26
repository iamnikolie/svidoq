package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrNoChecks means the profile has no checks file.
var ErrNoChecks = errors.New("no checks configured")

// Check is one saved question about the data. Its query selects what should
// not be there, so any row it returns is a violation.
type Check struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Schema      string `yaml:"schema"`
	SQL         string `yaml:"sql"`
}

// ChecksPath is the profile's checks file, next to its config.
func (c *Config) ChecksPath() string { return filepath.Join(filepath.Dir(c.path), "checks.yaml") }

// Checks reads the profile's checks in file order. An unknown field is an
// error: a misspelt one would otherwise make a check that silently never runs
// as meant.
func (c *Config) Checks() ([]Check, error) {
	path := c.ChecksPath()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: create %s (see 'svidoq skill', \"Saved checks\")", ErrNoChecks, path)
		}

		return nil, fmt.Errorf("read checks %s: %w", path, err)
	}

	var file struct {
		Checks []Check `yaml:"checks"`
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse checks %s: %w", path, err)
	}

	if len(file.Checks) == 0 {
		return nil, fmt.Errorf("%w: %s lists none", ErrNoChecks, path)
	}

	seen := map[string]bool{}

	for i, k := range file.Checks {
		switch {
		case k.Name == "":
			return nil, fmt.Errorf("%s: check %d has no name", path, i+1)
		case seen[k.Name]:
			return nil, fmt.Errorf("%s: check %q is listed twice", path, k.Name)
		case k.Schema == "":
			return nil, fmt.Errorf("%s: check %q has no schema", path, k.Name)
		case strings.TrimSpace(k.SQL) == "":
			return nil, fmt.Errorf("%s: check %q has no sql", path, k.Name)
		}

		seen[k.Name] = true
	}

	return file.Checks, nil
}
