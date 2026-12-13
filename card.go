package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Card represents a Game Bub microSD card (or a directory tree mimicking one).
type Card struct {
	Path string // root; /sdcard/cores == <Path>/cores
}

// InstalledCore is a core found on the card.
type InstalledCore struct {
	ID       string   // folder name == metadata.id
	Dir      string   // absolute path to core dir
	Name     string   // metadata.name (may be empty on broken cores)
	Version  string   // metadata.version (may be empty)
	Problems []string // validation warnings
}

// Open validates that path looks like a Game Bub card root. A card is valid
// when it has a cores/ directory OR the firmware's other card markers
// (settings/, system/, roms/) — a freshly imaged card has no cores/ yet; the
// firmware creates it on first core install, so an empty cores/ is a normal
// state, not an error.
func Open(path string) (*Card, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	coresDir := filepath.Join(abs, "cores")
	if fi, err := os.Stat(coresDir); err == nil && fi.IsDir() {
		return &Card{Path: abs}, nil
	}
	// No cores/: accept if any other firmware card marker exists.
	for _, marker := range []string{"settings", "system", "roms"} {
		if fi, err := os.Stat(filepath.Join(abs, marker)); err == nil && fi.IsDir() {
			return &Card{Path: abs}, nil
		}
	}
	return nil, fmt.Errorf("%s does not look like a Game Bub card (no cores/, settings/, system/, or roms/)", abs)
}

// CoresDir returns the cores directory path.
func (c *Card) CoresDir() string { return filepath.Join(c.Path, "cores") }

// SettingsDir returns the per-core settings directory path.
func (c *Card) SettingsDir() string { return filepath.Join(c.Path, "settings") }

// ScanInstalled lists every core directory under cores/.
// Entries that are not directories or lack a readable core.json are skipped
// (matching firmware list_cores behavior); problems are recorded on the core.
// A missing cores/ (fresh card) yields an empty list, not an error.
func (c *Card) ScanInstalled() ([]InstalledCore, error) {
	entries, err := os.ReadDir(c.CoresDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []InstalledCore
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(c.CoresDir(), e.Name())
		ic := InstalledCore{ID: e.Name(), Dir: dir}
		coreJSON := filepath.Join(dir, "core.json")
		data, err := os.ReadFile(coreJSON)
		if err != nil {
			if os.IsNotExist(err) {
				continue // not a core dir (or broken); firmware skips it too
			}
			ic.Problems = append(ic.Problems, fmt.Sprintf("cannot read core.json: %v", err))
			out = append(out, ic)
			continue
		}
		var doc struct {
			Metadata struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			ic.Problems = append(ic.Problems, fmt.Sprintf("invalid core.json: %v", err))
			out = append(out, ic)
			continue
		}
		if doc.Metadata.ID != "" && doc.Metadata.ID != e.Name() {
			ic.Problems = append(ic.Problems, fmt.Sprintf("metadata.id %q does not match folder %q", doc.Metadata.ID, e.Name()))
		}
		ic.Name = doc.Metadata.Name
		ic.Version = doc.Metadata.Version
		out = append(out, ic)
	}
	return out, nil
}

// ValidateInstalled checks core dirs for missing bitstreams referenced by core.json.
func (c *Card) ValidateInstalled() []string {
	installed, err := c.ScanInstalled()
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, ic := range installed {
		problems = append(problems, ic.Problems...)
		data, err := os.ReadFile(filepath.Join(ic.Dir, "core.json"))
		if err != nil {
			continue
		}
		var doc struct {
			Bitstreams []struct {
				Target   string `json:"target"`
				Filename string `json:"filename"`
			} `json:"bitstreams"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		for _, b := range doc.Bitstreams {
			if b.Filename == "" {
				continue
			}
			if _, err := os.Stat(filepath.Join(ic.Dir, filepath.FromSlash(b.Filename))); err != nil {
				problems = append(problems, fmt.Sprintf("%s: bitstream %s missing", ic.ID, b.Filename))
			}
		}
	}
	return problems
}

// SafeCoreID rejects path traversal and malformed ids.
func SafeCoreID(id string) error {
	if id == "" || id != strings.TrimSpace(id) {
		return fmt.Errorf("invalid core id %q", id)
	}
	if strings.ContainsAny(id, `/\`) || id == "." || id == ".." || strings.Contains(id, "..") {
		return fmt.Errorf("invalid core id %q", id)
	}
	if !strings.Contains(id, ".") {
		return fmt.Errorf("core id %q must be Author.CoreName", id)
	}
	return nil
}
