package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultInventoryURL = "https://cores.gamebub.net/cores.json"
	inventoryCacheTTL   = 30 * time.Minute
)

// InventorySource resolves the core directory index.
type InventorySource struct {
	URL         string // empty -> default
	LocalPath   string // if set, read this file instead of fetching
	CacheDir    string // where to cache fetched inventory; empty -> user cache dir
	GitHubToken string // optional; only used for API calls, downloads are release URLs
	Offline     bool   // use cache even if stale; error if no cache
	Refresh     bool   // ignore cache TTL
}

// cacheDir returns the directory used for the fetched-inventory cache.
func (s InventorySource) cacheDir() (string, error) {
	if s.CacheDir != "" {
		return s.CacheDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}
	return filepath.Join(base, "bupdate"), nil
}

// cachePath returns the cache file path without creating anything.
func (s InventorySource) cachePath() (string, error) {
	dir, err := s.cacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "cores.json"), nil
}

// ensureCacheDir creates the cache directory, only when a fetch will write to
// it (dry-run/offline/--local must not mutate the host cache).
func (s InventorySource) ensureCacheDir(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

// Load returns the parsed inventory.
func (s InventorySource) Load() (*Inventory, error) {
	if s.LocalPath != "" {
		data, err := os.ReadFile(s.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("local inventory: %w", err)
		}
		return parseInventory(data)
	}

	cachePath, err := s.cachePath()
	if err != nil {
		return nil, err
	}

	stale := true
	if fi, err := os.Stat(cachePath); err == nil {
		if !s.Refresh && time.Since(fi.ModTime()) < inventoryCacheTTL {
			stale = false
		}
	}

	if !stale || s.Offline {
		if data, err := os.ReadFile(cachePath); err == nil {
			inv, perr := parseInventory(data)
			if perr != nil {
				return nil, fmt.Errorf("cached inventory invalid: %w", perr)
			}
			return inv, nil
		} else if s.Offline {
			return nil, fmt.Errorf("offline mode but no cached inventory at %s", cachePath)
		}
	}

	url := s.URL
	if url == "" {
		url = defaultInventoryURL
	}
	data, err := s.fetch(url)
	if err != nil {
		// Fall back to stale cache rather than failing outright.
		if cached, rerr := os.ReadFile(cachePath); rerr == nil {
			if inv, perr := parseInventory(cached); perr == nil {
				fmt.Fprintf(os.Stderr, "warning: fetch failed (%v); using stale cache\n", err)
				return inv, nil
			}
		}
		return nil, err
	}
	inv, err := parseInventory(data)
	if err != nil {
		return nil, err
	}
	// Best-effort cache write; only create the cache dir when actually
	// fetching (offline/dry-run/--local leave the host cache untouched).
	if err := s.ensureCacheDir(cachePath); err == nil {
		_ = os.WriteFile(cachePath, data, 0o644)
	}
	return inv, nil
}

// isGitHubAPI reports whether rawURL points at the GitHub REST API. Only
// these hosts receive the bearer token — downloads and the default inventory
// host get the request without auth.
func isGitHubAPI(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	return host == "api.github.com" || strings.HasSuffix(host, ".api.github.com")
}

func (s InventorySource) fetch(url string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// A GitHub PAT must never leave this machine except to the GitHub API.
	// Inventory is fetched from cores.gamebub.net (plain HTTPS), where no
	// token is needed; attaching it would leak it to whatever host answers.
	if s.GitHubToken != "" && isGitHubAPI(url) {
		req.Header.Set("Authorization", "Bearer "+s.GitHubToken)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func parseInventory(data []byte) (*Inventory, error) {
	var inv Inventory
	if err := json.Unmarshal(data, &inv); err != nil {
		return nil, fmt.Errorf("parse inventory: %w", err)
	}
	if inv.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported inventory schema_version %d (expected 1)", inv.SchemaVersion)
	}
	if len(inv.Cores) == 0 {
		return nil, fmt.Errorf("inventory contains no cores")
	}
	return &inv, nil
}

// DownloadFile streams url to path, verifying sha256 if expected is non-empty.
// maxBytes caps the download (0 = uncapped); it guards against a corrupt or
// hostile feed reporting a huge asset. quiet suppresses the progress line.
// Returns the number of bytes written.
func DownloadFile(url, path, expectedSHA256 string, maxBytes int64, quiet bool) (int64, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	// No client-level Timeout: it is a total deadline and would kill a slow
	// but progressing download mid-copy. Bound the wait for response headers
	// instead; payload size and integrity are already bounded (maxBytes,
	// sha256).
	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 2 * time.Minute,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s: %s", url, resp.Status)
	}

	if !quiet {
		if resp.ContentLength > 0 {
			fmt.Printf("  downloading %s (%.1f MiB)\n", filepath.Base(url), float64(resp.ContentLength)/(1024*1024))
		} else {
			fmt.Printf("  downloading %s\n", filepath.Base(url))
		}
	}

	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return 0, fmt.Errorf("download %s: asset reports %d bytes, expected at most %d", url, resp.ContentLength, maxBytes)
	}

	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	w := io.MultiWriter(f, h)
	var body io.Reader = resp.Body
	if maxBytes > 0 {
		// Allow one byte past the limit so we can detect overflow.
		body = io.LimitReader(resp.Body, maxBytes+1)
	}
	n, err := io.Copy(w, body)
	closeErr := f.Close()
	if err != nil {
		os.Remove(tmp)
		return 0, fmt.Errorf("download %s: %w", url, err)
	}
	if closeErr != nil {
		os.Remove(tmp)
		return 0, closeErr
	}
	if maxBytes > 0 && n > maxBytes {
		os.Remove(tmp)
		return 0, fmt.Errorf("download %s: exceeded %d byte limit", url, maxBytes)
	}

	if expectedSHA256 != "" {
		got := hex.EncodeToString(h.Sum(nil))
		if got != expectedSHA256 {
			os.Remove(tmp)
			return 0, fmt.Errorf("sha256 mismatch for %s: want %s, got %s", filepath.Base(url), expectedSHA256, got)
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return n, nil
}
