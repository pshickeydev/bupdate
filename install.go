package main

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// lineReader reads whole lines from f. A single scanner is kept per f so
// buffered input is not lost between successive reads.
type lineReader struct {
	scanner *bufio.Scanner
}

func newLineReader(f *os.File) *lineReader {
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return &lineReader{scanner: s}
}

// read returns one line, trimming the trailing newline. Returns "" on EOF or
// error (never blocks past the end of input).
func (lr *lineReader) read() string {
	if !lr.scanner.Scan() {
		return ""
	}
	return strings.TrimRight(lr.scanner.Text(), "\r\n")
}

// Installer performs downloads, extraction, and overlay-merge onto a card.
type Installer struct {
	Card        *Card
	TmpDir      string // host temp dir for staging; never under the card
	Settings    *Settings
	DryRun      bool
	Quiet       bool // suppress progress output
	GitHubToken string
}

// Result of installing/updating one core.
type InstallResult struct {
	ID         string
	Action     string // "installed", "updated", "up-to-date", "skipped", "failed"
	Version    string // version now on the card (or attempted)
	Details    string
	ExtraFiles []string // user files preserved (informational)
}

func (in *Installer) logf(format string, args ...any) {
	if !in.Quiet {
		fmt.Printf(format+"\n", args...)
	}
}

// coreDir returns the on-card directory for a core id.
func (in *Installer) coreDir(id string) string {
	return filepath.Join(in.Card.CoresDir(), id)
}

// Install installs or updates a single core.
//   - if installed already and installed version >= latest -> no-op unless force
//   - downloads, verifies sha256, extracts to staging, overlay-merges
func (in *Installer) Install(core *Core, force bool) InstallResult {
	res := InstallResult{ID: core.ID}
	if core.Latest == nil {
		res.Action, res.Details = "failed", "inventory entry has no latest release"
		return res
	}
	if err := SafeCoreID(core.ID); err != nil {
		res.Action, res.Details = "failed", err.Error()
		return res
	}
	// Fail closed: the README promises every download is SHA-256 verified
	// before it touches the card. An entry without a checksum must not be
	// installed, even if the feed is trusted.
	if core.Latest.AssetSHA256 == "" {
		res.Action, res.Details = "failed", "inventory entry has no asset_sha256; refusing to install unverified"
		return res
	}

	installedVersion := ""
	if ic, ok := in.findInstalled(core.ID); ok {
		installedVersion = ic.Version
	}

	cs := in.Settings.CoreState(core.ID)
	if cs.Skip && !force {
		res.Action, res.Details = "skipped", "marked skip in settings"
		return res
	}
	if cs.PinnedVersion != "" {
		if installedVersion == cs.PinnedVersion {
			res.Action, res.Details = "skipped", fmt.Sprintf("pinned at %s", cs.PinnedVersion)
			return res
		}
		// Pin set and installed differs (or nothing installed yet): only
		// proceed when the directory's latest matches the pin; otherwise
		// leave the core alone. This also covers fresh installs, which must
		// not silently install a version other than the pin.
		if !versionMatches(core.Latest.Version, cs.PinnedVersion) {
			res.Action, res.Details = "skipped", fmt.Sprintf("pinned at %s; latest is %s", cs.PinnedVersion, core.Latest.Version)
			return res
		}
	}

	if installedVersion != "" && !force && CompareVersions(installedVersion, core.Latest.Version) >= 0 {
		res.Action, res.Version, res.Details = "up-to-date", installedVersion, installedVersion
		return res
	}

	if in.DryRun {
		action := "install"
		if installedVersion != "" {
			action = "update"
		}
		res.Action = "dry-run"
		if installedVersion != "" {
			res.Details = fmt.Sprintf("[dry-run] would %s %s -> %s", action, installedVersion, core.Latest.Version)
		} else {
			res.Details = fmt.Sprintf("[dry-run] would %s -> %s", action, core.Latest.Version)
		}
		res.Version = core.Latest.Version
		return res
	}

	// Download to staging. AssetName comes from a remote feed: sanitize it
	// so it can never escape the staging dir.
	assetName := filepath.Base(strings.ReplaceAll(core.Latest.AssetName, "\\", "/"))
	if assetName == "" || assetName == "." || assetName == ".." {
		assetName = "release.zip"
	}
	staging, err := os.MkdirTemp(in.TmpDir, "bupdate-*")
	if err != nil {
		res.Action, res.Details = "failed", fmt.Sprintf("staging dir: %v", err)
		return res
	}
	defer os.RemoveAll(staging)

	zipPath := filepath.Join(staging, assetName)
	if _, err := DownloadFile(core.Latest.DownloadURL, zipPath, core.Latest.AssetSHA256, core.Latest.AssetSize, in.Quiet); err != nil {
		res.Action, res.Details = "failed", err.Error()
		return res
	}

	// Extract and locate the core dir inside the zip.
	extractDir := filepath.Join(staging, "extract")
	if err := extractZip(zipPath, extractDir); err != nil {
		res.Action, res.Details = "failed", err.Error()
		return res
	}
	srcDir, err := in.locateCoreInZip(extractDir, core)
	if err != nil {
		res.Action, res.Details = "failed", err.Error()
		return res
	}

	// Back up existing core dir to staging (host temp, never on the card).
	destDir := in.coreDir(core.ID)
	var backupDir string
	if _, err := os.Stat(destDir); err == nil {
		backupDir = filepath.Join(staging, "old-core")
		if err := copyDir(destDir, backupDir); err != nil {
			res.Action, res.Details = "failed", fmt.Sprintf("backup: %v", err)
			return res
		}
	}

	// Overlay-merge: copy new files over the existing dir. Never delete.
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		in.restore(destDir, backupDir)
		res.Action, res.Details = "failed", fmt.Sprintf("mkdir: %v", err)
		return res
	}
	extraFiles, err := overlayMerge(srcDir, destDir)
	if err != nil {
		details := fmt.Sprintf("merge: %v", err)
		if rerr := in.restore(destDir, backupDir); rerr != nil {
			// The staging dir (and backupDir with it) is removed when Install
			// returns, so a path in the error message would be stale by the
			// time the user reads it. Move the backup somewhere durable first.
			keep := backupDir
			if moved, merr := os.MkdirTemp("", "bupdate-rollback-*"); merr == nil {
				dst := filepath.Join(moved, "old-core")
				if rerr2 := os.Rename(backupDir, dst); rerr2 == nil {
					keep = dst
				}
			}
			details += fmt.Sprintf("; ROLLBACK FAILED (%v) — core dir may be broken, old core preserved at %s", rerr, keep)
		}
		res.Action, res.Details = "failed", details
		return res
	}

	// Record what we installed.
	rec := InstalledRecord{
		Version: core.Latest.Version,
		Tag:     core.Latest.Tag,
		SHA256:  core.Latest.AssetSHA256,
	}
	in.Settings.RecordInstall(core.ID, rec)
	if err := in.Settings.Save(); err != nil {
		in.logf("warning: could not save settings: %v", err)
	}

	action := "updated"
	if installedVersion == "" {
		action = "installed"
	}
	res.Action = action
	res.Version = core.Latest.Version
	res.ExtraFiles = extraFiles
	return res
}

// findInstalled looks up an installed core by id.
func (in *Installer) findInstalled(id string) (InstalledCore, bool) {
	installed, err := in.Card.ScanInstalled()
	if err != nil {
		return InstalledCore{}, false
	}
	for _, ic := range installed {
		if ic.ID == id {
			return ic, true
		}
	}
	return InstalledCore{}, false
}

// restore puts a backed-up core dir back in place after a failed merge.
// On a fresh install (no backup) it removes the partially-created dir so the
// card never keeps a broken core (firmware would skip or warn on it).
// Returns an error if the card is left in an inconsistent state.
func (in *Installer) restore(destDir, backupDir string) error {
	if backupDir == "" {
		return os.RemoveAll(destDir)
	}
	if err := os.RemoveAll(destDir); err != nil {
		return err
	}
	return copyDir(backupDir, destDir)
}

// locateCoreInZip finds the core directory inside the extracted zip.
// Uses core_path from the inventory when present; falls back to searching for
// <id>/core.json or cores/<id>/core.json.
func (in *Installer) locateCoreInZip(extractDir string, core *Core) (string, error) {
	candidates := []string{}
	if core.Latest.CorePath != "" {
		candidates = append(candidates, core.Latest.CorePath)
	}
	candidates = append(candidates,
		filepath.Join("cores", core.ID),
		core.ID,
	)
	for _, c := range candidates {
		p := filepath.Join(extractDir, filepath.FromSlash(c))
		// core_path comes from a remote feed: reject anything that escapes
		// extractDir (same reasoning as the AssetName sanitization).
		if rel, err := filepath.Rel(extractDir, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			if _, err := os.Stat(filepath.Join(p, "core.json")); err == nil {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("core dir %q not found in zip (looked for %s)", core.ID, strings.Join(candidates, ", "))
}

// extractZip extracts a zip file safely (no path traversal, no symlinks).
func extractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer r.Close()
	return extractZipFiles(r.File, destDir)
}

// extractZipFiles extracts zip entries into destDir with safety checks.
// Separated from extractZip so tests exercise the same production code.
func extractZipFiles(files []*zip.File, destDir string) error {
	var total uint64
	for _, f := range files {
		if !f.FileInfo().IsDir() {
			total += f.UncompressedSize64
			if total > maxUncompressedTotal {
				return fmt.Errorf("zip: %d bytes uncompressed exceeds %d byte limit", total, maxUncompressedTotal)
			}
		}
	}
	for _, f := range files {
		name := filepath.Clean(f.Name)
		if strings.HasPrefix(name, "..") || strings.Contains(name, ".."+string(os.PathSeparator)) || filepath.IsAbs(name) {
			return fmt.Errorf("unsafe path in zip: %q", f.Name)
		}
		// zip.File.Mode() synthesizes ModeSymlink from the Unix mode bits in
		// external_attr (creator=Unix); entries created on DOS/Windows carry
		// no type bits, so a mode check alone would miss real symlink entries
		// from `zip -y`. Rejecting non-regular, non-dir files covers symlinks,
		// devices, and fifos; dir entries are created explicitly below.
		if mode := f.Mode(); !mode.IsDir() && !mode.IsRegular() {
			return fmt.Errorf("unsupported non-regular file in zip: %q", f.Name)
		}
		target := filepath.Join(destDir, name)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := extractZipFile(f, target); err != nil {
			return err
		}
	}
	return nil
}

// Extraction caps: a corrupt or hostile zip must not fill the host disk or the
// SD card. Per-entry and per-archive uncompressed limits, checked against the
// zip header AND enforced while copying (a lying header still can't overflow).
const (
	maxUncompressedEntry = 512 << 20 // 512 MiB per file
	maxUncompressedTotal = 2 << 30   // 2 GiB per archive
)

func extractZipFile(f *zip.File, target string) error {
	if f.UncompressedSize64 > maxUncompressedEntry {
		return fmt.Errorf("zip entry %q: %d bytes uncompressed exceeds %d byte limit", f.Name, f.UncompressedSize64, maxUncompressedEntry)
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode().Perm())
	if err != nil {
		return err
	}
	defer out.Close()
	// Enforce the header limit even if the header lies.
	_, err = io.Copy(out, io.LimitReader(rc, maxUncompressedEntry+1))
	if err == nil {
		if sz, serr := out.Seek(0, io.SeekEnd); serr == nil && sz > maxUncompressedEntry {
			err = fmt.Errorf("zip entry %q exceeded %d byte limit", f.Name, maxUncompressedEntry)
		}
	}
	return err
}

// overlayMerge copies files from src over dst, replacing same-path files and
// adding new ones. It never deletes anything in dst. Returns the list of
// files that existed in dst but not in src (preserved user files), relative
// to dst. Iterative (no recursion) to avoid deep-tree stack issues.
func overlayMerge(src, dst string) ([]string, error) {
	preserved := []string{}
	type dirJob struct{ src, dst string }
	jobs := []dirJob{{src, dst}}
	for len(jobs) > 0 {
		job := jobs[0]
		jobs = jobs[1:]

		srcEntries, err := os.ReadDir(job.src)
		if err != nil {
			return nil, err
		}
		srcSet := map[string]bool{}
		for _, e := range srcEntries {
			srcSet[e.Name()] = true
			s := filepath.Join(job.src, e.Name())
			d := filepath.Join(job.dst, e.Name())
			if e.IsDir() {
				if err := os.MkdirAll(d, 0o755); err != nil {
					return nil, err
				}
				jobs = append(jobs, dirJob{s, d})
				continue
			}
			if err := copyFile(s, d); err != nil {
				return nil, err
			}
		}
		// Note dst entries not present in src (informational only).
		dstEntries, err := os.ReadDir(job.dst)
		if err != nil {
			// dst may not exist for a fresh install — that's normal.
			if !os.IsNotExist(err) {
				return nil, err
			}
			continue
		}
		for _, e := range dstEntries {
			if !srcSet[e.Name()] {
				base, err := filepath.Rel(dst, job.dst)
				if err != nil {
					return nil, err
				}
				rel := e.Name()
				if base != "." {
					rel = filepath.Join(base, e.Name())
				}
				preserved = append(preserved, filepath.ToSlash(rel))
			}
		}
	}
	return preserved, nil
}

// copyFile copies src to dst, creating parent dirs.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err != nil {
		out.Close()
		return err
	}
	// Flush to the card before closing: on removable/vfat media a swallowed
	// writeback error means "installed" reported for data that never landed.
	// Sync the write handle (not a read-only reopen: Windows FlushFileBuffers
	// requires GENERIC_WRITE).
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyDir recursively copies a directory.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

// filesJSONFilenames returns the set of fixed `filename` entries declared in a
// core dir's files.json (slash-separated, relative to the core dir). These are
// required core assets — BIOS, boot ROMs, save files — that the release zip
// does not ship, so prune must never treat them as stale.
func (in *Installer) filesJSONFilenames(coreDir string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(coreDir, "files.json"))
	if err != nil {
		return out // no files.json -> nothing declared, nothing protected
	}
	var doc struct {
		Files []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return out
	}
	for _, f := range doc.Files {
		if f.Filename != "" {
			out[filepath.ToSlash(filepath.Clean(f.Filename))] = true
		}
	}
	return out
}

// Prune removes files in a core dir that are not present in the core's current
// release zip. Files declared in files.json with a fixed filename (required
// core assets such as BIOS) are never removed. It lists what would be removed
// and requires confirmation unless yes is true.
func (in *Installer) Prune(core *Core, yes bool) ([]string, error) {
	if err := SafeCoreID(core.ID); err != nil {
		return nil, err
	}
	// Check interactivity before downloading anything: a piped/cron run
	// without --yes should fail fast, not burn bandwidth per core first.
	// Dry-run never prompts, so it is exempt.
	if !yes && !in.DryRun && !isTerminal(os.Stdin) {
		return nil, fmt.Errorf("%s: refusing to prompt on a non-interactive terminal; re-run with --yes to confirm pruning", core.ID)
	}
	if core.Latest == nil {
		return nil, fmt.Errorf("%s has no release in the directory", core.ID)
	}
	// Fail closed: prune downloads the release zip to diff against it; an
	// entry without a checksum must not be fetched.
	if core.Latest.AssetSHA256 == "" {
		return nil, fmt.Errorf("%s: inventory entry has no asset_sha256; refusing to prune unverified", core.ID)
	}
	destDir := in.coreDir(core.ID)
	if _, err := os.Stat(destDir); err != nil {
		return nil, fmt.Errorf("%s is not installed", core.ID)
	}

	staging, err := os.MkdirTemp(in.TmpDir, "bupdate-prune-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)

	assetName := filepath.Base(strings.ReplaceAll(core.Latest.AssetName, "\\", "/"))
	if assetName == "" || assetName == "." || assetName == ".." {
		assetName = "release.zip"
	}
	zipPath := filepath.Join(staging, assetName)
	if _, err := DownloadFile(core.Latest.DownloadURL, zipPath, core.Latest.AssetSHA256, core.Latest.AssetSize, in.Quiet); err != nil {
		return nil, err
	}
	extractDir := filepath.Join(staging, "extract")
	if err := extractZip(zipPath, extractDir); err != nil {
		return nil, err
	}
	srcDir, err := in.locateCoreInZip(extractDir, core)
	if err != nil {
		return nil, err
	}

	releaseFiles, err := listFilesRel(srcDir)
	if err != nil {
		return nil, err
	}
	installedFiles, err := listFilesRel(destDir)
	if err != nil {
		return nil, err
	}

	// Files that files.json declares with a fixed `filename` are required core
	// assets (BIOS, boot ROMs, save files) that live in the core dir but are
	// NOT shipped in the release zip. Deleting them would break the core, so
	// they are never prune candidates. The metadata files themselves
	// (core.json, files.json, settings.json) are likewise core-owned, not
	// release assets, and must never be pruned.
	protected := in.filesJSONFilenames(destDir)
	for _, m := range []string{"core.json", "files.json", "settings.json"} {
		protected[m] = true
	}

	var stale []string
	for f := range installedFiles {
		if !releaseFiles[f] && !protected[f] {
			stale = append(stale, f)
		}
	}
	if len(stale) == 0 {
		return nil, nil
	}

	fmt.Printf("%s: %d file(s) not in release %s:\n", core.ID, len(stale), core.Latest.Tag)
	for _, f := range stale {
		fmt.Printf("  %s\n", f)
	}
	if in.DryRun {
		fmt.Printf("  [dry-run] would remove the %d file(s) above\n", len(stale))
		return stale, nil
	}
	if !yes {
		fmt.Print("remove these files? [y/N] ")
		answer := newLineReader(os.Stdin).read()
		if strings.ToLower(answer) != "y" && strings.ToLower(answer) != "yes" {
			return nil, nil
		}
	}
	for _, f := range stale {
		p := filepath.Join(destDir, filepath.FromSlash(f))
		if err := os.Remove(p); err != nil {
			return stale, fmt.Errorf("remove %s: %w", f, err)
		}
		// Clean up empty parent dirs.
		dir := filepath.Dir(p)
		for dir != destDir {
			if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
				break
			}
			os.Remove(dir)
			dir = filepath.Dir(dir)
		}
	}
	return stale, nil
}

// listFilesRel returns the set of file paths (relative, slash-separated) under root.
func listFilesRel(root string) (map[string]bool, error) {
	set := map[string]bool{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		set[filepath.ToSlash(rel)] = true
		return nil
	})
	return set, err
}

// isTerminal is implemented per-OS in isterminal_linux.go / isterminal_other.go.

// versionMatches compares two version strings loosely (equal if Compare == 0).
func versionMatches(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return CompareVersions(a, b) == 0
}

// sha256File returns the hex sha256 of a file.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readCoreJSONVersion reads metadata.version from a core.json path.
func readCoreJSONVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc struct {
		Metadata struct {
			Version string `json:"version"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", err
	}
	return doc.Metadata.Version, nil
}
