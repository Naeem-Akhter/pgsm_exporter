// Package targets reads the --config.targets file: the PostgreSQL
// servers one exporter watches, each under its own name.
package targets

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Target is one server to watch.
type Target struct {
	// Name becomes the target label on every series of this server.
	Name string `yaml:"name"`
	// Exactly one of DSN, DSNFile and DSNEnv says where the connection
	// string comes from. DSNFile and DSNEnv keep credentials out of the
	// targets file, so it can live in a ConfigMap or a repository.
	DSN     string `yaml:"dsn"`
	DSNFile string `yaml:"dsn_file"`
	DSNEnv  string `yaml:"dsn_env"`
}

type file struct {
	Targets []Target `yaml:"targets"`
}

// validName keeps target names short, readable label values.
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,62}$`)

// Load reads and checks a targets file. It does not resolve DSNs; see
// ResolveDSN.
func Load(path string) ([]Target, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse checks a targets file's content.
func Parse(b []byte) ([]Target, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true) // a misspelt key is an error, not a silent default
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("targets file: %w", err)
	}
	if len(f.Targets) == 0 {
		return nil, errors.New("targets file: no targets")
	}
	seen := map[string]bool{}
	for i, t := range f.Targets {
		switch {
		case !validName.MatchString(t.Name):
			return nil, fmt.Errorf("targets file: target %d: name %q must be 1-63 letters, digits, '_', '.' or '-'", i+1, t.Name)
		case seen[t.Name]:
			return nil, fmt.Errorf("targets file: target %q is listed twice", t.Name)
		}
		seen[t.Name] = true
		n := 0
		for _, s := range []string{t.DSN, t.DSNFile, t.DSNEnv} {
			if s != "" {
				n++
			}
		}
		if n != 1 {
			return nil, fmt.Errorf("targets file: target %q needs exactly one of dsn, dsn_file and dsn_env", t.Name)
		}
	}
	return f.Targets, nil
}

// ResolveDSN returns the target's connection string. Errors name the file
// or variable, never its content.
func (t Target) ResolveDSN() (string, error) {
	switch {
	case t.DSNFile != "":
		b, err := os.ReadFile(t.DSNFile)
		if err != nil {
			return "", fmt.Errorf("target %q: %w", t.Name, err)
		}
		dsn := strings.TrimSpace(string(b))
		if dsn == "" {
			return "", fmt.Errorf("target %q: %s is empty", t.Name, t.DSNFile)
		}
		return dsn, nil
	case t.DSNEnv != "":
		dsn := os.Getenv(t.DSNEnv)
		if dsn == "" {
			return "", fmt.Errorf("target %q: environment variable %s is not set", t.Name, t.DSNEnv)
		}
		return dsn, nil
	default:
		return t.DSN, nil
	}
}
