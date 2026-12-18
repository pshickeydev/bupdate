package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// CoreState is per-core user configuration.
type CoreState struct {
	Skip          bool   `json:"skip,omitempty"`
	PinnedVersion string `json:"pinned_version,omitempty"`
}

// InstalledRecord is bookkeeping for what bupdate last installed.
type InstalledRecord struct {
	Version     string `json:"version,omitempty"`
	Tag         string `json:"tag,omitempty"`
	InstalledAt string `json:"installed_at,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
}

// Settings is bupdate_settings.json.
type Settings struct {
	CardPath    string                     `json:"card_path,omitempty"`
	Target      string                     `json:"target,omitempty"` // empty -> inventory default
	GitHubToken string                     `json:"github_token,omitempty"`
	BackupDir   string                     `json:"backup_dir,omitempty"`
	Cores       map[string]CoreState       `json:"cores,omitempty"`
	Installed   map[string]InstalledRecord `json:"installed,omitempty"`

	path   string // file this was loaded from
	onCard bool   // true when this file lives on the card (tokens never persist there)
}

const defaultSettingsName = "bupdate_settings.json"

// LoadSettings reads settings from path. When path is empty, settings default
// to <cardPath>/bupdate_settings.json if cardPath is given (state travels with
// the card), otherwise ./bupdate_settings.json. Missing file yields defaults.
func LoadSettings(path, cardPath string) (*Settings, error) {
	s := &Settings{
		Target:    "",
		Cores:     map[string]CoreState{},
		Installed: map[string]InstalledRecord{},
		path:      path,
	}
	if path == "" {
		if cardPath != "" {
			path = filepath.Join(cardPath, defaultSettingsName)
			s.onCard = true
		} else {
			path = defaultSettingsName
		}
	}
	// An explicit -s pointing at the card's own settings file is the same
	// file the default would use: treat it as card-local so tokens never
	// persist there.
	if !s.onCard && cardPath != "" {
		cardSettings := filepath.Join(cardPath, defaultSettingsName)
		// Compare on cleaned paths: "/card/bupdate_settings.json" and
		// "/card/./bupdate_settings.json" are the same file.
		if filepath.Clean(path) == filepath.Clean(cardSettings) {
			s.onCard = true
		}
	}
	s.path = path
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if s.Cores == nil {
		s.Cores = map[string]CoreState{}
	}
	if s.Installed == nil {
		s.Installed = map[string]InstalledRecord{}
	}
	// A token must never live on removable media: strip it from card-local
	// settings files (the in-memory value still works for this run).
	if s.GitHubToken != "" && s.onCard {
		fmt.Fprintf(os.Stderr, "warning: ignoring github_token in card-local settings %s (tokens are not persisted on the card)\n", path)
		s.GitHubToken = ""
	}
	return s, nil
}

// Path returns the settings file location.
func (s *Settings) Path() string { return s.path }

// Save writes settings atomically. Tokens are never written to card-local
// settings files.
func (s *Settings) Save() error {
	if s.onCard {
		s.GitHubToken = ""
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// CoreState returns per-core state. Mutations must be followed by SetCoreState.
func (s *Settings) CoreState(id string) CoreState {
	if s.Cores == nil {
		s.Cores = map[string]CoreState{}
	}
	return s.Cores[id]
}

// SetCoreState stores per-core state.
func (s *Settings) SetCoreState(id string, cs CoreState) {
	if s.Cores == nil {
		s.Cores = map[string]CoreState{}
	}
	s.Cores[id] = cs
}

// RecordInstall updates the installed bookkeeping for a core.
func (s *Settings) RecordInstall(id string, rec InstalledRecord) {
	if s.Installed == nil {
		s.Installed = map[string]InstalledRecord{}
	}
	rec.InstalledAt = time.Now().UTC().Format(time.RFC3339)
	s.Installed[id] = rec
}
