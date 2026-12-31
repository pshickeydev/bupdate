package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeCoreZip builds an in-memory release zip for a core.
// layout is the literal zip dir prefix: "" (root layout) or "cores".
// extra maps additional files (relative to the core dir) to content.
func makeCoreZip(t *testing.T, id, version, layout string, extra map[string][]byte) []byte {
	t.Helper()
	coreJSON := fmt.Sprintf(`{
  "min_firmware": "1.1.0",
  "metadata": {"id": %q, "name": "Test Core", "author": "Tester", "version": %q},
  "bitstreams": [{"target": "gamebub_rev4", "filename": "test-gamebub_rev4.bit"}]
}`, id, version)
	entries := map[string][]byte{
		filepath.ToSlash(filepath.Join(layout, id, "core.json")):             []byte(coreJSON),
		filepath.ToSlash(filepath.Join(layout, id, "test-gamebub_rev4.bit")): []byte("BITSTREAM-" + version),
	}
	for k, v := range extra {
		entries[filepath.ToSlash(filepath.Join(layout, id, k))] = v
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o644)
		fw, err := w.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		fw.Write(content)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func sha256hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// testEnv builds a fake card + local HTTP server serving a release zip.
type testEnv struct {
	card      *Card
	srv       *httptest.Server
	zipData   []byte
	settings  *Settings
	installer *Installer
	core      *Core
}

func newTestEnv(t *testing.T, id, version, layout string, extra map[string][]byte) *testEnv {
	t.Helper()
	zipData := makeCoreZip(t, id, version, layout, extra)
	sum := sha256hex(zipData)

	var downloadURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.Write(zipData)
	}))
	t.Cleanup(srv.Close)
	downloadURL = srv.URL + "/release.zip"

	cardDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cardDir, "cores"), 0o755); err != nil {
		t.Fatal(err)
	}
	card, err := Open(cardDir)
	if err != nil {
		t.Fatal(err)
	}

	core := &Core{
		ID:      id,
		Name:    "Test Core",
		Author:  "Tester",
		Targets: []string{"gamebub_rev4"},
		Latest: &ReleaseRecord{
			Tag:         "v" + version,
			Version:     version,
			DownloadURL: downloadURL,
			AssetName:   "release.zip",
			AssetSHA256: sum,
			CorePath:    filepath.ToSlash(filepath.Join(layout, id)),
			ZipLayout:   layout,
			Targets:     []string{"gamebub_rev4"},
		},
	}

	settings, err := LoadSettings(filepath.Join(t.TempDir(), "settings.json"), "")
	if err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	installer := &Installer{Card: card, TmpDir: tmpDir, Settings: settings, Quiet: true}
	return &testEnv{card: card, srv: srv, zipData: zipData, settings: settings, installer: installer, core: core}
}

func TestInstallFreshAndUpgrade(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "cores", nil)
	env.core.Latest.CorePath = "cores/Tester.Core"

	// Fresh install.
	res := env.installer.Install(env.core, false)
	if res.Action != "installed" {
		t.Fatalf("fresh install action = %q (%s)", res.Action, res.Details)
	}
	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	if _, err := os.Stat(filepath.Join(coreDir, "core.json")); err != nil {
		t.Fatalf("core.json missing after install: %v", err)
	}
	v, err := readCoreJSONVersion(filepath.Join(coreDir, "core.json"))
	if err != nil || v != "1.0.0" {
		t.Fatalf("installed version = %q, %v", v, err)
	}

	// Second run: up to date.
	res = env.installer.Install(env.core, false)
	if res.Action != "up-to-date" {
		t.Fatalf("second install action = %q (%s)", res.Action, res.Details)
	}

	// Upgrade: swap the server payload to 1.1.0.
	newZip := makeCoreZip(t, "Tester.Core", "1.1.0", "cores", nil)
	env.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newZip)
	})
	env.core.Latest.Version = "1.1.0"
	env.core.Latest.Tag = "v1.1.0"
	env.core.Latest.AssetSHA256 = sha256hex(newZip)

	res = env.installer.Install(env.core, false)
	if res.Action != "updated" {
		t.Fatalf("upgrade action = %q (%s)", res.Action, res.Details)
	}
	v, _ = readCoreJSONVersion(filepath.Join(coreDir, "core.json"))
	if v != "1.1.0" {
		t.Fatalf("version after upgrade = %q", v)
	}

	// No staging junk left under cores/ (firmware list_cores scans it).
	entries, _ := os.ReadDir(env.card.CoresDir())
	for _, e := range entries {
		if strings.Contains(e.Name(), "bupdate") || strings.Contains(e.Name(), ".old") || strings.Contains(e.Name(), ".new") {
			t.Errorf("staging junk left in cores/: %s", e.Name())
		}
	}
}

func TestInstallPreservesUserFiles(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", map[string][]byte{
		"bios.bin": []byte("OLD-BIOS"),
	})
	env.core.Latest.CorePath = "Tester.Core"

	// Install first so the core exists, then simulate a manual BIOS copy.
	if res := env.installer.Install(env.core, false); res.Action != "installed" {
		t.Fatalf("initial install: %q (%s)", res.Action, res.Details)
	}
	userFile := filepath.Join(env.card.CoresDir(), "Tester.Core", "user-note.txt")
	if err := os.WriteFile(userFile, []byte("important"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Upgrade without bios.bin in the new zip.
	newZip := makeCoreZip(t, "Tester.Core", "1.1.0", "", nil)
	env.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newZip)
	})
	env.core.Latest.Version = "1.1.0"
	env.core.Latest.AssetSHA256 = sha256hex(newZip)

	res := env.installer.Install(env.core, false)
	if res.Action != "updated" {
		t.Fatalf("action = %q (%s)", res.Action, res.Details)
	}
	// User file must survive.
	if _, err := os.Stat(userFile); err != nil {
		t.Errorf("user file destroyed by update: %v", err)
	}
	if len(res.ExtraFiles) == 0 {
		t.Errorf("expected preserved-file report, got %v", res.ExtraFiles)
	}
	// The release's bios.bin (from the 1.0.0 zip) is replaced/kept per overlay rules;
	// since the new zip lacks it, the old one remains (never delete).
	if _, err := os.Stat(filepath.Join(env.card.CoresDir(), "Tester.Core", "bios.bin")); err != nil {
		t.Errorf("release bios.bin removed by update (should persist): %v", err)
	}
}

func TestInstallRejectsOversizedAsset(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	// Inventory claims the asset is tiny; the server sends more.
	env.core.Latest.AssetSize = 10

	res := env.installer.Install(env.core, false)
	if res.Action != "failed" {
		t.Fatalf("expected failure for oversized asset, got %q (%s)", res.Action, res.Details)
	}
	if !strings.Contains(res.Details, "byte limit") && !strings.Contains(res.Details, "expected at most") {
		t.Errorf("details = %q", res.Details)
	}
	if _, err := os.Stat(filepath.Join(env.card.CoresDir(), "Tester.Core")); !os.IsNotExist(err) {
		t.Error("core dir created despite rejected download")
	}
}

func TestInstallSanitizesAssetName(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	// Hostile feed: asset name tries to escape the staging dir.
	env.core.Latest.AssetName = "../../../evil.zip"

	res := env.installer.Install(env.core, false)
	if res.Action != "installed" {
		t.Fatalf("expected install to succeed with sanitized name, got %q (%s)", res.Action, res.Details)
	}
	// The evil path must not exist anywhere near staging or the card.
	if _, err := os.Stat(filepath.Join(env.card.Path, "..", "evil.zip")); err == nil {
		t.Error("asset name escaped staging dir")
	}
}

func TestInstallMultiCoreZipPlacesOnlyRequestedCore(t *testing.T) {
	// A release zip containing two cores; installing one must not create the
	// other's directory on the card.
	id := "Tester.Core"
	other := "Other.Core"
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, cid := range []string{id, other} {
		coreJSON := fmt.Sprintf(`{"metadata":{"id":%q,"name":"n","author":"a","version":"1.0.0"}}`, cid)
		for name, content := range map[string]string{
			"cores/" + cid + "/core.json": coreJSON,
			"cores/" + cid + "/x.bit":     "bits-" + cid,
		} {
			hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
			fw, _ := w.CreateHeader(hdr)
			fw.Write([]byte(content))
		}
	}
	w.Close()
	zipData := buf.Bytes()
	sum := sha256hex(zipData)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipData)
	}))
	t.Cleanup(srv.Close)

	cardDir := t.TempDir()
	os.MkdirAll(filepath.Join(cardDir, "cores"), 0o755)
	card, err := Open(cardDir)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := LoadSettings(filepath.Join(t.TempDir(), "s.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	in := &Installer{Card: card, TmpDir: t.TempDir(), Settings: settings, Quiet: true}

	core := &Core{
		ID: id,
		Latest: &ReleaseRecord{
			Version:     "1.0.0",
			DownloadURL: srv.URL + "/r.zip",
			AssetName:   "multi.zip",
			AssetSHA256: sum,
			CorePath:    "cores/" + id,
		},
	}
	res := in.Install(core, false)
	if res.Action != "installed" {
		t.Fatalf("action = %q (%s)", res.Action, res.Details)
	}
	if _, err := os.Stat(filepath.Join(cardDir, "cores", id, "core.json")); err != nil {
		t.Errorf("requested core missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cardDir, "cores", other)); !os.IsNotExist(err) {
		t.Error("unrequested core from the same zip was installed")
	}
}

func TestInstallSHA256Mismatch(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	env.core.Latest.AssetSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"

	res := env.installer.Install(env.core, false)
	if res.Action != "failed" {
		t.Fatalf("expected failure on sha mismatch, got %q", res.Action)
	}
	if !strings.Contains(res.Details, "sha256 mismatch") {
		t.Errorf("details = %q", res.Details)
	}
	// Nothing installed.
	if _, err := os.Stat(filepath.Join(env.card.CoresDir(), "Tester.Core")); !os.IsNotExist(err) {
		t.Error("core dir created despite failed install")
	}
}

func TestExtractZipRejectsTraversal(t *testing.T) {
	// Build a zip with a ../evil entry and run it through the production
	// extraction path (not a test-local reimplementation).
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fw, _ := w.Create("../evil.txt")
	fw.Write([]byte("bad"))
	w.Close()

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := extractZipFiles(zr.File, dest); err == nil {
		t.Fatal("expected error for traversal path")
	}
	if _, err := os.Stat(filepath.Join(dest, "..", "evil.txt")); err == nil {
		t.Error("traversal file was written")
	}
}

func TestLocateCoreInMultiCoreZip(t *testing.T) {
	// A zip containing two cores; each must be locatable via core_path.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, id := range []string{"A.One", "B.Two"} {
		dir := "cores/" + id + "/"
		coreJSON := fmt.Sprintf(`{"metadata":{"id":%q,"name":"n","author":"a","version":"1.0.0"}}`, id)
		for name, content := range map[string]string{
			dir + "core.json": coreJSON,
			dir + "x.bit":     "bits",
		} {
			hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
			fw, _ := w.CreateHeader(hdr)
			fw.Write([]byte(content))
		}
	}
	w.Close()

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := extractZipFiles(zr.File, dest); err != nil {
		t.Fatal(err)
	}

	in := &Installer{}
	for _, id := range []string{"A.One", "B.Two"} {
		core := &Core{ID: id, Latest: &ReleaseRecord{CorePath: "cores/" + id}}
		got, err := in.locateCoreInZip(dest, core)
		if err != nil {
			t.Fatalf("locate %s: %v", id, err)
		}
		if filepath.Base(got) != id {
			t.Errorf("locate %s = %s", id, got)
		}
	}
}

func TestFailedMergeRestoresOldCore(t *testing.T) {
	// Simulate a merge failure by making the destination a read-only file
	// where a directory is needed: overlayMerge's MkdirAll then fails.
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"

	if res := env.installer.Install(env.core, false); res.Action != "installed" {
		t.Fatalf("initial install: %q", res.Action)
	}
	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	// Block directory creation inside the core dir by replacing a subdirectory
	// path with a regular file. The 2.0.0 zip ships a subdir "assets/" that
	// cannot be created because "assets" exists as a file.
	if err := os.WriteFile(filepath.Join(coreDir, "assets"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	newZip := makeCoreZip(t, "Tester.Core", "2.0.0", "", map[string][]byte{
		"assets/inner.dat": []byte("data"),
	})
	env.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newZip)
	})
	env.core.Latest.Version = "2.0.0"
	env.core.Latest.AssetSHA256 = sha256hex(newZip)

	res := env.installer.Install(env.core, false)
	if res.Action != "failed" {
		t.Fatalf("expected failed merge, got %q", res.Action)
	}
	// Old core.json (version 1.0.0) must be restored.
	v, err := readCoreJSONVersion(filepath.Join(coreDir, "core.json"))
	if err != nil || v != "1.0.0" {
		t.Errorf("after failed merge: version = %q, err = %v", v, err)
	}
}

func TestPruneRemovesStaleFiles(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"

	res := env.installer.Install(env.core, false)
	if res.Action != "installed" {
		t.Fatalf("install failed: %s", res.Details)
	}
	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	stale := filepath.Join(coreDir, "old-bitstream.bit")
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	removed, err := env.installer.Prune(env.core, true)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(removed) != 1 || removed[0] != "old-bitstream.bit" {
		t.Fatalf("removed = %v", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale file still present")
	}
	// core.json and bitstream survive.
	if _, err := os.Stat(filepath.Join(coreDir, "core.json")); err != nil {
		t.Error("core.json removed by prune")
	}
}

func TestValidateFindsMissingBitstream(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	env.installer.Install(env.core, false)

	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	os.Remove(filepath.Join(coreDir, "test-gamebub_rev4.bit"))

	problems := env.card.ValidateInstalled()
	if len(problems) == 0 {
		t.Fatal("expected missing-bitstream problem")
	}
	if !strings.Contains(problems[0], "missing") {
		t.Errorf("problem = %q", problems[0])
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	s, err := LoadSettings(path, "")
	if err != nil {
		t.Fatal(err)
	}
	s.CardPath = "/tmp/card"
	s.SetCoreState("A.B", CoreState{Skip: true, PinnedVersion: "1.2.3"})
	s.RecordInstall("A.B", InstalledRecord{Version: "1.2.3"})
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	s2, err := LoadSettings(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if s2.CardPath != "/tmp/card" {
		t.Errorf("card_path = %q", s2.CardPath)
	}
	cs := s2.CoreState("A.B")
	if !cs.Skip || cs.PinnedVersion != "1.2.3" {
		t.Errorf("core state = %+v", cs)
	}
	if s2.Installed["A.B"].Version != "1.2.3" {
		t.Errorf("installed = %+v", s2.Installed["A.B"])
	}
}

// TestSelectEnvBuildsInstaller covers the select happy-path wiring: the env
// built for select must have a usable installer (regression: newEnvList used
// to leave e.installer nil, panicking once a user picked cores).
func TestSelectEnvBuildsInstaller(t *testing.T) {
	cardDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cardDir, "cores"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Hermetic inventory: newEnvList loads it eagerly, and the test must not
	// depend on network access (README: tests require no network).
	invPath := filepath.Join(t.TempDir(), "cores.json")
	inv := Inventory{
		SchemaVersion: 1,
		Cores:         []Core{{ID: "Tester.Core", Name: "Test Core", Targets: []string{"gamebub_rev4"}}},
	}
	data, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	g := &globalFlags{path: cardDir, local: invPath}
	e, err := newEnvList(g)
	if err != nil {
		t.Fatal(err)
	}
	if e.card == nil {
		t.Fatal("card not opened")
	}
	if e.installer == nil {
		t.Fatal("installer not built for select path")
	}
	if e.installer.Card != e.card {
		t.Error("installer card mismatch")
	}
	if e.installer.TmpDir == "" {
		t.Error("installer has no temp dir")
	}
	os.RemoveAll(e.installer.TmpDir)
}

func TestSplitVerb(t *testing.T) {
	cases := []struct {
		args     []string
		wantVerb string
		wantRest []string
	}{
		{[]string{"list"}, "list", nil},
		{[]string{"-p", "/card", "list"}, "list", []string{"-p", "/card"}},
		{[]string{"--dry-run", "-p", "/card", "list"}, "list", []string{"--dry-run", "-p", "/card"}},
		{[]string{"-y", "update"}, "update", []string{"-y"}},
		{[]string{"-q", "--refresh", "check"}, "check", []string{"-q", "--refresh"}},
		{[]string{"--install-new", "-t", "gamebub_rev2", "update"}, "update", []string{"--install-new", "-t", "gamebub_rev2"}},
		{[]string{"prune", "--all"}, "prune", []string{"--all"}},
		{[]string{"version"}, "version", nil},
		{[]string{"-s", "/tmp/s.json", "check"}, "check", []string{"-s", "/tmp/s.json"}},
		{[]string{"-p=/card", "list"}, "list", []string{"-p=/card"}},
		// No verb: original args returned intact so the implied select still
		// sees -p (bupdate -p /card must work).
		{[]string{"-y", "-p", "/card"}, "", []string{"-y", "-p", "/card"}},
		// Unknown flag stops the scan; original args returned so main() can
		// report the trailing positional as an unknown-verb usage error.
		{[]string{"--bogus", "list"}, "", []string{"--bogus", "list"}},
	}
	for _, tc := range cases {
		verb, rest, _ := splitVerb(tc.args)
		if verb != tc.wantVerb {
			t.Errorf("splitVerb(%v) verb = %q, want %q", tc.args, verb, tc.wantVerb)
		}
		if len(rest) != len(tc.wantRest) {
			t.Errorf("splitVerb(%v) rest = %v, want %v", tc.args, rest, tc.wantRest)
			continue
		}
		for i := range rest {
			if rest[i] != tc.wantRest[i] {
				t.Errorf("splitVerb(%v) rest = %v, want %v", tc.args, rest, tc.wantRest)
				break
			}
		}
	}
}

func TestExtractRejectsSymlinkEntry(t *testing.T) {
	// A real `zip -y` archive stores symlink entries with the Unix mode bits
	// (S_IFLNK) in external_attr; Go's zip reader surfaces them via
	// Mode()&ModeSymlink. Extraction must refuse such entries (a zip symlink
	// could point anywhere and redirect writes through it).
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fh := &zip.FileHeader{Name: "cores/X.Core/link", Method: zip.Store}
	fh.SetMode(os.ModeSymlink | 0o777)
	fw, err := w.CreateHeader(fh)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write([]byte("/etc/passwd"))
	fh2 := &zip.FileHeader{Name: "cores/X.Core/core.json", Method: zip.Store}
	fw2, err := w.CreateHeader(fh2)
	if err != nil {
		t.Fatal(err)
	}
	fw2.Write([]byte(`{"metadata":{"id":"X.Core"}}`))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if zr.File[0].Mode()&os.ModeSymlink == 0 {
		t.Fatal("test fixture did not produce a symlink entry")
	}
	dest := t.TempDir()
	if err := extractZipFiles(zr.File, dest); err == nil {
		t.Fatal("expected symlink rejection")
	}
	if _, err := os.Lstat(filepath.Join(dest, "cores/X.Core/link")); err == nil {
		t.Error("symlink entry was written despite rejection")
	}
}

func TestLocateCoreInZipRejectsEscapingCorePath(t *testing.T) {
	// A hostile feed sets core_path outside the extract dir; locateCoreInZip
	// must not return it even if a core.json exists there.
	extractDir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "core.json"), []byte(`{"metadata":{"id":"Evil.Core"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(extractDir, outside)
	if err != nil {
		t.Fatal(err)
	}
	core := &Core{ID: "Evil.Core", Latest: &ReleaseRecord{CorePath: rel}}
	in := &Installer{}
	if _, err := in.locateCoreInZip(extractDir, core); err == nil {
		t.Error("locateCoreInZip returned a path escaping extractDir")
	}
}

func TestExtractRejectsOversizedEntry(t *testing.T) {
	// Build a real zip, then forge the local-file-header uncompressed size to
	// exceed the per-entry cap (the Go zip reader trusts these fields for
	// Size/UncompressedSize64). Extraction must refuse before copying.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fw, err := w.Create("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(bytes.Repeat([]byte("A"), 1024))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()

	// Forge BOTH size fields: the Go zip reader takes UncompressedSize64 from
	// the central directory, and a real attacker forges whichever the reader
	// trusts. Local header: uncompressed size at +22. Central directory:
	// find its entry signature (PK\x01\x02) and forge the size at +24.
	binary.LittleEndian.PutUint32(data[22:], uint32(maxUncompressedEntry+1))
	cdSig := []byte("PK\x01\x02")
	cdOff := -1
	for i := 0; i+4 <= len(data); i++ {
		if bytes.Equal(data[i:i+4], cdSig) {
			cdOff = i
			break
		}
	}
	if cdOff < 0 {
		t.Fatal("central directory not found")
	}
	// Central header: 0 sig, 4 vermade, 6 verneed, 8 flags, 10 method, 12
	// modtime, 14 moddate, 16 crc32, 20 compsize, 24 uncompsize, 28 namelen.
	binary.LittleEndian.PutUint32(data[cdOff+24:], uint32(maxUncompressedEntry+1))

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := extractZipFiles(zr.File, dest); err == nil {
		t.Fatal("expected rejection of oversized entry")
	}
	if _, err := os.Stat(filepath.Join(dest, "big.bin")); !os.IsNotExist(err) {
		t.Error("oversized entry was written despite the cap")
	}
}

func TestPruneNeverDeletesFilesJSONAssets(t *testing.T) {
	// A core whose files.json declares a fixed-filename BIOS asset that the
	// release zip does not ship. Prune must not list or delete it, while a
	// genuinely stale file is still a candidate.
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", map[string][]byte{
		"files.json": []byte(`{"files":[
			{"id":0,"label":"ROM","user_selected":true,"extensions":["rom"]},
			{"id":1,"label":"BIOS","filename":"bios.bin","exact_size":"0x100"}
		]}`),
		"bios.bin": bytes.Repeat([]byte("B"), 0x100),
	})
	if res := env.installer.Install(env.core, false); res.Action != "installed" {
		t.Fatalf("install: %q (%s)", res.Action, res.Details)
	}
	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	stale := filepath.Join(coreDir, "old_stale.bin")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	// New release ships neither bios.bin nor old_stale.bin.
	newZip := makeCoreZip(t, "Tester.Core", "2.0.0", "", map[string][]byte{
		"core.json": []byte(`{"metadata":{"id":"Tester.Core","name":"n","author":"a","version":"2.0.0"}}`),
	})
	env.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newZip)
	})
	env.core.Latest.Version = "2.0.0"
	env.core.Latest.AssetSHA256 = sha256hex(newZip)

	removed, err := env.installer.Prune(env.core, true)
	if err != nil {
		t.Fatal(err)
	}
	// Only the genuinely stale file is a candidate; bios.bin is protected.
	if len(removed) != 1 || removed[0] != "old_stale.bin" {
		t.Errorf("removed = %v, want [old_stale.bin]", removed)
	}
	if _, err := os.Stat(filepath.Join(coreDir, "bios.bin")); err != nil {
		t.Errorf("files.json-declared BIOS was deleted: %v", err)
	}
}

func TestPruneDryRunDeletesNothing(t *testing.T) {
	// Install a core, then plant a stale file the new release does not ship.
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	if res := env.installer.Install(env.core, false); res.Action != "installed" {
		t.Fatalf("install: %q", res.Action)
	}
	coreDir := filepath.Join(env.card.CoresDir(), "Tester.Core")
	stale := filepath.Join(coreDir, "old_extra.bin")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	// New release without the stale file.
	newZip := makeCoreZip(t, "Tester.Core", "2.0.0", "", map[string][]byte{
		"core.json": []byte(`{"metadata":{"id":"Tester.Core","name":"n","author":"a","version":"2.0.0"}}`),
	})
	env.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(newZip)
	})
	env.core.Latest.Version = "2.0.0"
	env.core.Latest.AssetSHA256 = sha256hex(newZip)

	// Dry-run prune must list the stale file but delete nothing.
	env.installer.DryRun = true
	removed, err := env.installer.Prune(env.core, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "old_extra.bin" {
		t.Errorf("removed = %v, want [old_extra.bin]", removed)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("dry-run prune deleted a file: %v", err)
	}
	// Core dir still intact at 1.0.0.
	if v, err := readCoreJSONVersion(filepath.Join(coreDir, "core.json")); err != nil || v != "1.0.0" {
		t.Errorf("core changed by dry-run: version=%q err=%v", v, err)
	}
}

func TestTokenNotPersistedOnCard(t *testing.T) {
	cardDir := t.TempDir()
	// Settings defaulted onto the card must not keep a token.
	s, err := LoadSettings("", cardDir)
	if err != nil {
		t.Fatal(err)
	}
	s.GitHubToken = "ghp_secret"
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cardDir, "bupdate_settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ghp_secret") {
		t.Error("token written to card-local settings")
	}

	// A token already present in a card-local file is stripped on load.
	if err := os.WriteFile(filepath.Join(cardDir, "bupdate_settings.json"),
		[]byte(`{"github_token": "ghp_secret"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s2, err := LoadSettings("", cardDir)
	if err != nil {
		t.Fatal(err)
	}
	if s2.GitHubToken != "" {
		t.Error("token survived load from card-local settings")
	}

	// An explicit -s settings file outside the card keeps its token.
	extDir := t.TempDir()
	extPath := filepath.Join(extDir, "custom.json")
	if err := os.WriteFile(extPath, []byte(`{"github_token": "ghp_secret"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s3, err := LoadSettings(extPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if s3.GitHubToken != "ghp_secret" {
		t.Error("token stripped from explicit settings file")
	}
}

func TestInstallRefusesUnverifiedAsset(t *testing.T) {
	// The README promises every download is SHA-256 verified before it
	// touches the card. An inventory entry without a checksum must fail
	// closed, not install.
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	env.core.Latest.AssetSHA256 = ""

	res := env.installer.Install(env.core, false)
	if res.Action != "failed" {
		t.Fatalf("expected failure for missing sha256, got %q (%s)", res.Action, res.Details)
	}
	if !strings.Contains(res.Details, "asset_sha256") {
		t.Errorf("details = %q, want mention of asset_sha256", res.Details)
	}
	if _, err := os.Stat(filepath.Join(env.card.CoresDir(), "Tester.Core")); !os.IsNotExist(err) {
		t.Error("core dir created despite unverified install")
	}
}

func TestPruneRefusesUnverifiedAsset(t *testing.T) {
	env := newTestEnv(t, "Tester.Core", "1.0.0", "", nil)
	env.core.Latest.CorePath = "Tester.Core"
	if res := env.installer.Install(env.core, false); res.Action != "installed" {
		t.Fatalf("install: %q (%s)", res.Action, res.Details)
	}
	env.core.Latest.AssetSHA256 = ""
	_, err := env.installer.Prune(env.core, true)
	if err == nil {
		t.Fatal("expected prune to refuse an unverified asset")
	}
	if !strings.Contains(err.Error(), "asset_sha256") {
		t.Errorf("err = %q, want mention of asset_sha256", err)
	}
}

func TestSafeCoreID(t *testing.T) {
	for _, ok := range []string{"yank.CPS1", "alanswx.AppleIIgs", "Retro-Bub.Lynx"} {
		if err := SafeCoreID(ok); err != nil {
			t.Errorf("SafeCoreID(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "nodot", "../etc", "a/b", "a..b/..", "."} {
		if err := SafeCoreID(bad); err == nil {
			t.Errorf("SafeCoreID(%q) should fail", bad)
		}
	}
}

// Ensure inventory JSON parsing matches the real schema.
func TestParseInventorySchema(t *testing.T) {
	data, err := json.Marshal(Inventory{
		SchemaVersion: 1,
		DefaultTarget: "gamebub_rev4",
		Cores: []Core{{
			ID:     "a.b",
			Latest: &ReleaseRecord{Version: "1.0.0", AssetSHA256: "abc"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := parseInventory(data)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Cores[0].Latest.AssetSHA256 != "abc" {
		t.Error("sha not parsed")
	}
	if _, err := parseInventory([]byte(`{"schema_version": 2}`)); err == nil {
		t.Error("expected schema version rejection")
	}
}

func TestFetchNeverSendsTokenToNonGitHubHosts(t *testing.T) {
	// The token is only meaningful for the GitHub API. Sending it to the
	// default inventory host (or any other host) must not happen.
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"schema_version":1,"default_target":"gamebub_rev4","targets":{},"cores":[{"id":"a.b","name":"x","targets":["gamebub_rev4"],"latest":{"version":"1.0.0"}}]}`))
	}))
	defer srv.Close()
	src := InventorySource{URL: srv.URL, GitHubToken: "ghp_TESTTOKEN123", CacheDir: t.TempDir()}
	if _, err := src.Load(); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" {
		t.Errorf("token sent to non-GitHub host: %q", gotAuth)
	}
}

func TestIsGitHubAPI(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://api.github.com/user", true},
		{"https://api.github.com", true},
		{"http://api.github.com/user", false}, // plain http must never be authenticated
		{"https://evil-api.github.com.attacker.example/user", false},
		{"https://cores.gamebub.net/cores.json", false},
		{"https://github.com/owner/repo/releases", false}, // not the API host
		{"https://api.github.com.evil.example/x", false},
	}
	for _, c := range cases {
		if got := isGitHubAPI(c.url); got != c.want {
			t.Errorf("isGitHubAPI(%q) = %v, want %v", c.url, got, c.want)
		}
	}
}

func TestRelativeSSettingsInsideCardIsCardLocal(t *testing.T) {
	// A relative -s path that resolves inside the card must be treated as
	// card-local: a token in it is stripped and never written back. This is
	// the case clean-string equality missed (relative vs absolute card path).
	cardDir := t.TempDir()
	relSettings := "bupdate_settings.json"
	absSettings := filepath.Join(cardDir, relSettings)
	if err := os.WriteFile(absSettings, []byte(`{"github_token": "ghp_secret"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate cwd == cardDir so the relative path resolves onto the card.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cardDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	s, err := LoadSettings(relSettings, cardDir)
	if err != nil {
		t.Fatal(err)
	}
	if !s.onCard {
		t.Error("relative -s resolving inside the card should be marked onCard")
	}
	if s.GitHubToken != "" {
		t.Error("token survived load from relative -s inside the card")
	}
	// Save must not write the token either.
	s.GitHubToken = "ghp_secret"
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(absSettings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ghp_secret") {
		t.Error("token written to card-local settings via relative -s")
	}
}

func TestExplicitSSettingsOnCardIsCardLocal(t *testing.T) {
	// An explicit -s pointing at the card's own default settings file must
	// be treated as card-local: a token in it is stripped and never written
	// back.
	cardDir := t.TempDir()
	cardSettings := filepath.Join(cardDir, "bupdate_settings.json")
	if err := os.WriteFile(cardSettings, []byte(`{"github_token": "ghp_secret", "card_path": "`+cardDir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(cardSettings, cardDir)
	if err != nil {
		t.Fatal(err)
	}
	if s.GitHubToken != "" {
		t.Error("token survived load from explicit -s at card path")
	}
	if !s.onCard {
		t.Error("explicit -s at card path should be marked onCard")
	}
	// Save must not write the token either.
	s.GitHubToken = "ghp_secret"
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cardSettings)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ghp_secret") {
		t.Error("token written to card-local settings via explicit -s")
	}
}

func TestLineReaderReadsFullLines(t *testing.T) {
	// fmt.Scanln was replaced by a shared-line-reader: both the selection
	// line and the confirmation line must be read from the same stream.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	go func() {
		w.Write([]byte("1 3 5\ny\n"))
		w.Close()
	}()
	lr := newLineReader(r)
	if got := lr.read(); got != "1 3 5" {
		t.Errorf("line 1 = %q", got)
	}
	if got := lr.read(); got != "y" {
		t.Errorf("line 2 = %q", got)
	}
}

func TestSplitVerbAcceptsVerbFlagsPreVerb(t *testing.T) {
	// Verb flags may appear before the verb, not just after it.
	for _, tc := range []struct {
		args     []string
		wantVerb string
	}{
		{[]string{"-c", "yank.CPS1", "install"}, "install"},
		{[]string{"--dir", "/tmp/backup", "backup"}, "backup"},
		{[]string{"--cores", "backup"}, "backup"},
		{[]string{"--all", "prune"}, "prune"},
		{[]string{"--install-new", "update"}, "update"},
		{[]string{"--purge-data", "uninstall", "-c", "yank.CPS1"}, "uninstall"},
	} {
		verb, _, _ := splitVerb(tc.args)
		if verb != tc.wantVerb {
			t.Errorf("splitVerb(%v) verb = %q, want %q", tc.args, verb, tc.wantVerb)
		}
	}
}

func TestIsPathInside(t *testing.T) {
	root := t.TempDir()
	if !isPathInside(root, filepath.Join(root, "gamebub-backup-x.zip")) {
		t.Error("expected archive path inside card to be detected")
	}
	if !isPathInside(root, filepath.Join(root, "sub", "x.zip")) {
		t.Error("expected nested path inside card to be detected")
	}
	if isPathInside(root, filepath.Join(t.TempDir(), "x.zip")) {
		t.Error("external path must not be reported as inside the card")
	}
	if !isPathInside(root, root) {
		t.Error("root itself should be reported as inside")
	}
	if isPathInside("", filepath.Join(t.TempDir(), "x.zip")) {
		t.Error("empty root must not match")
	}
}
