// Package config reads and writes the AutoGlue profiles in
// ~/.config/autoglue-ssh/config.json. The file keeps the shape the bash gluekube_ssh and the
// codespace's cde-init.sh write ({"profiles":[{"name","api_key","api_endpoint"}]}).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// Endpoints of the two hosted AutoGlue APIs (the "Prod" and "Nonprod" choices of the bash menu).
const (
	ProdEndpoint    = "https://autoglue.glueopshosted.com/api/v1"
	NonprodEndpoint = "https://autoglue.glueopshosted.rocks/api/v1"
)

// Profile is one AutoGlue API key and the endpoint it is for.
type Profile struct {
	Name        string `json:"name"`
	APIKey      string `json:"api_key"`
	APIEndpoint string `json:"api_endpoint"`
}

// File is the config file.
type File struct {
	Profiles []Profile `json:"profiles"`
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidName reports whether name can be a profile name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Find returns the profile called name.
func (f File) Find(name string) (Profile, bool) {
	for _, p := range f.Profiles {
		if p.Name == name {
			return p, true
		}
	}
	return Profile{}, false
}

// Names lists the profile names in file order.
func (f File) Names() []string {
	names := make([]string, 0, len(f.Profiles))
	for _, p := range f.Profiles {
		names = append(names, p.Name)
	}
	return names
}

// Add appends p. A name already in the file is an error: the bash script appended a second
// profile of the same name, which then shadowed nothing and could not be selected.
func (f *File) Add(p Profile) error {
	if _, ok := f.Find(p.Name); ok {
		return fmt.Errorf("profile %q already exists", p.Name)
	}
	f.Profiles = append(f.Profiles, p)
	return nil
}

// Remove deletes every profile called name and reports whether there was one.
func (f *File) Remove(name string) bool {
	kept := f.Profiles[:0:0]
	for _, p := range f.Profiles {
		if p.Name != name {
			kept = append(kept, p)
		}
	}
	removed := len(kept) != len(f.Profiles)
	f.Profiles = kept
	return removed
}

// DefaultPath is ~/.config/autoglue-ssh/config.json.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(home, ".config", "autoglue-ssh", "config.json"), nil
}

// Store is the config file at Path.
type Store struct{ Path string }

// Load reads the file; a missing file is an empty one.
func (s Store) Load() (File, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return File{Profiles: []Profile{}}, nil
	}
	if err != nil {
		return File{}, fmt.Errorf("read %s: %w", s.Path, err)
	}
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return File{}, fmt.Errorf("parse %s: %w", s.Path, err)
	}
	if f.Profiles == nil {
		f.Profiles = []Profile{}
	}
	return f, nil
}

// Save writes the file atomically with mode 0600 (it holds API keys), creating its directory
// with mode 0700. A file the bash script left more open is tightened by the next save.
func (s Store) Save(f File) error {
	if f.Profiles == nil {
		f.Profiles = []Profile{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return fmt.Errorf("write %s: %w", s.Path, err)
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.Path); err != nil {
		return fmt.Errorf("write %s: %w", s.Path, err)
	}
	return nil
}
