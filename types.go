package main

// Inventory types mirroring https://cores.gamebub.net/cores.json (schema_version 1,
// produced by gamebub/core-directory scripts/build.py).

// ReleaseRecord is the latest stable release of a core's repo.
type ReleaseRecord struct {
	Tag         string   `json:"tag"`
	Version     string   `json:"version"`
	ReleaseDate string   `json:"release_date"`
	PublishedAt string   `json:"published_at"`
	ReleaseURL  string   `json:"release_url"`
	DownloadURL string   `json:"download_url"`
	AssetName   string   `json:"asset_name"`
	AssetSize   int64    `json:"asset_size"`
	AssetSHA256 string   `json:"asset_sha256"`
	ZipLayout   string   `json:"zip_layout"` // "<id>" or "cores/<id>"
	CorePath    string   `json:"core_path"`  // dir containing core.json, relative to zip root
	MinFirmware string   `json:"min_firmware"`
	Targets     []string `json:"targets"`
}

// Core is one entry in the directory.
type Core struct {
	ID          string         `json:"id"` // Author.CoreName, matches /sdcard/cores/<id>
	RepoID      int64          `json:"repo_id"`
	Repo        string         `json:"repo"`
	RepoURL     string         `json:"repo_url"`
	Name        string         `json:"name"`
	Author      string         `json:"author"`
	Description *string        `json:"description"`
	License     *string        `json:"license"`
	URL         *string        `json:"url"`
	MinFirmware *string        `json:"min_firmware"`
	Targets     []string       `json:"targets"`
	Latest      *ReleaseRecord `json:"latest"`
}

// Inventory is the full cores.json payload.
type Inventory struct {
	SchemaVersion int               `json:"schema_version"`
	GeneratedAt   string            `json:"generated_at"`
	DefaultTarget string            `json:"default_target"`
	Targets       map[string]string `json:"targets"`
	Cores         []Core            `json:"cores"`
}

// ByID returns a map of core id -> core.
func (inv *Inventory) ByID() map[string]*Core {
	m := make(map[string]*Core, len(inv.Cores))
	for i := range inv.Cores {
		m[inv.Cores[i].ID] = &inv.Cores[i]
	}
	return m
}
