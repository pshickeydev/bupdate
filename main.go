package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const usage = `bupdate - update Game Bub community cores (https://cores.gamebub.net/)

Usage:
  bupdate [flags] <verb> [verb flags]

Verbs:
  select                        interactive: pick cores, then install/update them
  list                          show all directory cores and install status
  check                         report outdated installed cores only
  update [-c id] [-y] [--install-new]
                                update installed cores (or one core);
                                --install-new also installs cores not on the card
  install -c id [-c id ...]     install cores not yet on the card
  uninstall -c id [--purge-data]
  prune -c id [--all] [--yes]   remove files not in the core's current release
  validate                      check installed cores for missing/invalid files
  backup [--dir path]           zip settings/ (and optionally cores/) off-card
  version                       print version

Global flags:
  -p <path>        Game Bub SD card root (or set card_path in settings)
  -s <file>        settings file (default ./bupdate_settings.json)
  -t <target>      hardware target filter (default from inventory: gamebub_rev4)
  --refresh        ignore inventory cache
  --offline        use cached inventory only
  --token <tok>    GitHub token for API rate limits
  --local <file>   use a local cores.json instead of fetching
  -y, --yes        assume yes for prompts; unattended mode
  -q, --quiet      minimize output
  --dry-run        print what would happen; write nothing
`

const versionString = "bupdate 0.1.0"

// globalFlags holds options shared by all verbs.
type globalFlags struct {
	path     string
	settings string
	target   string
	refresh  bool
	offline  bool
	token    string
	local    string
	yes      bool
	quiet    bool
	dryRun   bool
}

func registerGlobals(fs *flag.FlagSet) *globalFlags {
	g := &globalFlags{}
	fs.StringVar(&g.path, "p", "", "Game Bub SD card root")
	fs.StringVar(&g.settings, "s", "", "settings file")
	fs.StringVar(&g.target, "t", "", "hardware target (e.g. gamebub_rev4)")
	fs.BoolVar(&g.refresh, "refresh", false, "ignore inventory cache")
	fs.BoolVar(&g.offline, "offline", false, "use cached inventory only")
	fs.StringVar(&g.token, "token", "", "GitHub token")
	fs.StringVar(&g.local, "local", "", "local cores.json inventory")
	fs.BoolVar(&g.yes, "y", false, "assume yes; unattended")
	fs.BoolVar(&g.yes, "yes", false, "assume yes; unattended")
	fs.BoolVar(&g.quiet, "q", false, "quiet")
	fs.BoolVar(&g.quiet, "quiet", false, "quiet")
	fs.BoolVar(&g.dryRun, "dry-run", false, "print plan without writing")
	return g
}

// env builds the shared objects every verb needs.
type env struct {
	g         *globalFlags
	settings  *Settings
	card      *Card
	inv       *Inventory
	target    string
	token     string // resolved token (flag overrides settings); in-memory only
	installer *Installer
}

func newEnv(g *globalFlags, needCard bool) (*env, error) {
	e := &env{g: g}

	// Resolve the card path before loading settings: when no -s is given,
	// settings live on the card, and the card path may itself come from a
	// bootstrap settings file in the cwd (card_path key). Loading order:
	// flag path -> bootstrap settings (cwd) -> card -> card-local settings.
	cardPath := g.path
	if cardPath == "" {
		// Bootstrap: read card_path from the settings file the user pointed
		// at (-s), or the cwd default, before card-local settings exist.
		bootstrap, err := LoadSettings(g.settings, "")
		if err == nil && bootstrap.CardPath != "" {
			cardPath = bootstrap.CardPath
		}
	}
	if needCard {
		if cardPath == "" {
			return nil, fmt.Errorf("no card path: pass -p <path> or set card_path in settings")
		}
		abs, err := filepath.Abs(cardPath)
		if err != nil {
			return nil, err
		}
		cardPath = abs
	}

	s, err := LoadSettings(g.settings, cardPath)
	if err != nil {
		return nil, err
	}
	e.settings = s
	if cardPath != "" && s.CardPath == "" {
		// Inject the resolved path in-memory only. It persists as part of the
		// first action verb's own settings write (install/uninstall call
		// Save() after mutating); read-only and dry-run paths must never
		// write, so newEnv must not Save here.
		s.CardPath = cardPath
	}
	// A flag-supplied token is used in-memory only and never written to the
	// settings file: settings default to the card, and a PAT must not travel
	// on removable media.
	token := s.GitHubToken
	if g.token != "" {
		token = g.token
	}
	e.token = token

	src := InventorySource{
		LocalPath:   g.local,
		GitHubToken: token,
		Offline:     g.offline,
		Refresh:     g.refresh,
	}
	inv, err := src.Load()
	if err != nil {
		return nil, err
	}
	e.inv = inv

	e.target = g.target
	if e.target == "" {
		e.target = s.Target
	}
	if e.target == "" {
		e.target = inv.DefaultTarget
	}

	if needCard {
		if err := e.openCardAndInstaller(cardPath, s, token); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// openCardAndInstaller opens the card and builds the installer (with a host
// temp dir for staging). Shared by newEnv and newEnvList so every card-backed
// path gets a usable installer.
func (e *env) openCardAndInstaller(cardPath string, s *Settings, token string) error {
	card, err := Open(cardPath)
	if err != nil {
		return err
	}
	e.card = card
	tmpDir, err := os.MkdirTemp("", "bupdate-tmp-*")
	if err != nil {
		return err
	}
	e.installer = &Installer{
		Card:        card,
		TmpDir:      tmpDir,
		Settings:    s,
		DryRun:      e.g.dryRun,
		Quiet:       e.g.quiet,
		GitHubToken: token,
	}
	return nil
}

// newEnvList is like newEnv but tolerates a missing card: list works with or
// without one (showing nothing installed when the card is absent). The card
// path resolution (flag, then bootstrap settings) already happened in newEnv.
func newEnvList(g *globalFlags) (*env, error) {
	e, err := newEnv(g, false)
	if err != nil {
		return nil, err
	}
	if e.card == nil {
		// newEnv didn't open the card (needCard=false); try once more using
		// whatever card path was resolved, tolerating failure. When the card
		// opens, build the installer too (select installs through it).
		if cardPath := resolvedCardPath(g, e.settings); cardPath != "" {
			if abs, aerr := filepath.Abs(cardPath); aerr == nil {
				if oerr := e.openCardAndInstaller(abs, e.settings, e.token); oerr != nil {
					// Tolerant: list works without a card; select fails below
					// via the e.card == nil check in run().
					_ = oerr
				}
			}
		}
	}
	return e, nil
}

// resolvedCardPath returns the card path from the flag or settings, if any.
func resolvedCardPath(g *globalFlags, s *Settings) string {
	if g.path != "" {
		return g.path
	}
	if s != nil && s.CardPath != "" {
		return s.CardPath
	}
	return ""
}

// filtered returns cores matching the target, sorted by name.
func (e *env) filtered() []Core {
	var out []Core
	for _, c := range e.inv.Cores {
		if e.target != "" && !hasTarget(c.Targets, e.target) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func hasTarget(targets []string, t string) bool {
	for _, x := range targets {
		if x == t {
			return true
		}
	}
	return false
}

var knownVerbs = map[string]bool{
	"select": true, "list": true, "check": true, "update": true,
	"install": true, "uninstall": true, "prune": true, "validate": true,
	"backup": true,
}

// globalValueFlags takes a separate value token: "-p <v>", "--token <v>", ...
var globalValueFlags = map[string]bool{
	"-p": true, "-s": true, "-t": true,
	"--token": true, "--local": true,
	"--dir": true, // verb-specific, but harmless to skip pre-verb
	"-c":    true, // verb-specific; repeatable, takes a value
}

// globalBoolFlags carries no value token.
var globalBoolFlags = map[string]bool{
	"-y": true, "--yes": true, "-q": true, "--quiet": true,
	"--dry-run": true, "--refresh": true, "--offline": true,
	"--install-new": true, "--all": true, "--purge-data": true,
	"--cores": true,
}

// isGlobalValueFlag reports whether a flag is a global value-taking flag.
// The bool result is `ok`; the bool result's false case also carries the
// "consume the next token" signal:
//   - exact form ("-p"):        (true, true)  — consume the next token
//   - attached form ("-p=v"):   (false, true) — attached value, don't consume
//   - not a global value flag:  (false, false)
func isGlobalValueFlag(a string) (takesValue, ok bool) {
	if globalValueFlags[a] {
		return true, true
	}
	for _, prefix := range []string{"-p=", "-s=", "-t=", "--token=", "--local=", "--dir=", "-c="} {
		if strings.HasPrefix(a, prefix) {
			return false, true
		}
	}
	return false, false
}

// splitVerb separates the verb from leading global flags, so both
// "bupdate -p X list" and "bupdate list -p X" work. Verb flags may appear
// before the verb too (they are global-shaped); verb-specific semantics are
// applied by the verb's own flag parser after the verb is found.
func splitVerb(args []string) (verb string, rest []string, hasValueFlag bool) {
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if knownVerbs[a] {
			return a, append(append([]string{}, args[:i]...), args[i+1:]...), hasValueFlag
		}
		if a == "version" || a == "--version" || a == "-v" || a == "help" || a == "--help" || a == "-h" {
			return a, nil, hasValueFlag
		}
		if takesValue, ok := isGlobalValueFlag(a); ok {
			hasValueFlag = true
			// "-p <v>" consumes the next token; "-p=<v>" does not.
			if takesValue {
				i++
			}
			continue
		}
		if globalBoolFlags[a] {
			continue
		}
		if strings.HasPrefix(a, "-") {
			break
		}
	}
	// No verb found: return the ORIGINAL args (not args[i:]) so the implied
	// select (or the usage error) still sees every flag — e.g.
	// "bupdate -p /card" must reach select with -p intact.
	return "", args, hasValueFlag
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	verb, rest, hasValueFlag := splitVerb(os.Args[1:])
	switch verb {
	case "":
		// No verb found. If a value-taking global was seen (-p/-s/-t/--token/
		// --local), this is the implicit-picker form "bupdate [flags]" — run
		// select with the original args so flags like -p survive. Otherwise
		// report the trailing positional as an unknown-verb usage error.
		if hasValueFlag {
			run("select", rest)
		}
		fmt.Fprintf(os.Stderr, "unknown verb %q\n\n", rest[len(rest)-1])
		fmt.Print(usage)
		os.Exit(2)
	case "select":
		run(verb, rest)
	case "list", "check", "update", "install", "uninstall", "prune", "validate", "backup":
		run(verb, rest)
	case "version", "--version", "-v":
		fmt.Println(versionString)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown verb %q\n\n", verb)
		fmt.Print(usage)
		os.Exit(2)
	}
}

func run(verb string, args []string) {
	fs := flag.NewFlagSet(verb, flag.ExitOnError)
	g := registerGlobals(fs)

	var cores []string
	var purgeData, pruneAll, backupCores, installNew bool
	var backupDir string
	fs.Func("c", "core id (repeatable)", func(s string) error {
		cores = append(cores, s)
		return nil
	})
	fs.BoolVar(&purgeData, "purge-data", false, "also remove settings/<id>.json")
	fs.BoolVar(&pruneAll, "all", false, "prune all installed cores")
	fs.BoolVar(&backupCores, "cores", false, "include cores/ in backup")
	fs.BoolVar(&installNew, "install-new", false, "with update: also install directory cores not on the card")
	fs.StringVar(&backupDir, "dir", "", "backup output directory")

	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	// Verbs take no positional arguments; anything left after flag parsing is
	// a usage error, not a silently-ignored typo.
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "error: unexpected positional argument(s): %s\n\n", strings.Join(fs.Args(), " "))
		fmt.Print(usage)
		os.Exit(2)
	}

	// list/select tolerate a missing card at env-build time (select fails
	// below if the card is required and absent); other verbs require one.
	var e *env
	var err error
	if verb == "list" || verb == "select" {
		e, err = newEnvList(g)
	} else {
		e, err = newEnv(g, true)
	}
	if err != nil {
		fatal(err)
	}
	// Clean up the staging temp dir on every exit path — including the
	// fatalf calls inside the verbs — not just the success path. os.Exit
	// skips deferred functions, so the cleanup is wired through the fatal*
	// helpers via `setCleanup` plus the explicit success path below.
	setCleanup(func() {
		if e != nil && e.installer != nil && e.installer.TmpDir != "" {
			os.RemoveAll(e.installer.TmpDir)
		}
	})
	defer clearCleanup()

	if verb == "select" && e.card == nil {
		fatal(fmt.Errorf("select requires a card path (-p or card_path in settings)"))
	}
	var code int
	switch verb {
	case "select":
		code = cmdSelect(e)
	case "list":
		code = cmdList(e)
	case "check":
		code = cmdCheck(e)
	case "update":
		code = cmdUpdate(e, cores, installNew)
	case "install":
		code = cmdInstall(e, cores)
	case "uninstall":
		code = cmdUninstall(e, cores, purgeData)
	case "prune":
		code = cmdPrune(e, cores, pruneAll)
	case "validate":
		code = cmdValidate(e)
	case "backup":
		code = cmdBackup(e, backupDir, backupCores)
	}
	clearCleanup()
	if e != nil && e.installer != nil && e.installer.TmpDir != "" {
		os.RemoveAll(e.installer.TmpDir)
	}
	os.Exit(code)
}

// cleanupHook is called by the fatal* helpers before os.Exit. Set by run(),
// cleared on the success path. A plain package-level callback keeps the exit
// semantics simple: verbs use fatalf/fatal and nothing else can exit 1.
var cleanupHook func()

func setCleanup(fn func()) { cleanupHook = fn }
func clearCleanup()        { cleanupHook = nil }

func fatalExit(err error) {
	if cleanupHook != nil {
		cleanupHook()
	}
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}

func fatal(err error) {
	fatalExit(err)
}

func fatalf(format string, args ...any) {
	fatal(fmt.Errorf(format, args...))
}

// resolveCores maps -c ids to inventory cores; empty means "all (filtered)".
// Unknown ids are reported per-id (returned as errors) instead of aborting the
// whole run, preserving per-core failure isolation.
func (e *env) resolveCores(ids []string) ([]Core, []error) {
	byID := e.inv.ByID()
	if len(ids) == 0 {
		return e.filtered(), nil
	}
	var out []Core
	var errs []error
	for _, id := range ids {
		c, ok := byID[id]
		if !ok {
			errs = append(errs, fmt.Errorf("core %q not in directory (target %s)", id, e.target))
			continue
		}
		out = append(out, *c)
	}
	return out, errs
}

func installedMap(e *env) map[string]InstalledCore {
	m := map[string]InstalledCore{}
	if e.card == nil {
		return m
	}
	installed, err := e.card.ScanInstalled()
	if err != nil {
		return m
	}
	for _, ic := range installed {
		m[ic.ID] = ic
	}
	return m
}

// cmdSelect is the interactive picker: show the directory with install status,
// let the user choose cores by number (comma/space separated, or "all"), then
// install or update the selection.
func cmdSelect(e *env) int {
	if !isTerminal(os.Stdin) {
		fatalf("select requires an interactive terminal; use update/install with -c instead")
	}
	if e.installer == nil {
		fatalf("select requires a usable card (installer unavailable)")
	}
	installed := installedMap(e)
	cores := e.filtered()
	if len(cores) == 0 {
		fmt.Println("no cores in the directory for target", e.target)
		return 0
	}

	fmt.Printf("Game Bub cores (target %s)\n\n", e.target)
	for i, c := range cores {
		ic, has := installed[c.ID]
		state := "not installed"
		if has {
			if c.Latest != nil && ic.Version != "" && CompareVersions(ic.Version, c.Latest.Version) < 0 {
				state = fmt.Sprintf("installed %s -> %s available", ic.Version, c.Latest.Version)
			} else {
				state = "installed, up to date"
			}
		}
		latest := "-"
		if c.Latest != nil {
			latest = c.Latest.Version
		}
		fmt.Printf("  [%2d] %-24s %-32s %s\n", i+1, c.ID, truncateName(c.Name, 32), state+" (latest "+latest+")")
	}
	fmt.Println()
	fmt.Print("Choose cores by number (e.g. 1,3,5; 'a' for all; Enter to cancel): ")

	lr := newLineReader(os.Stdin)
	line := lr.read()
	line = strings.TrimSpace(line)
	if line == "" {
		fmt.Println("cancelled")
		return 0
	}

	var selected []Core
	if strings.EqualFold(line, "a") || strings.EqualFold(line, "all") {
		selected = cores
	} else {
		seen := map[int]bool{}
		for _, field := range strings.FieldsFunc(line, func(r rune) bool {
			return r == ',' || r == ' ' || r == ';'
		}) {
			n, err := strconv.Atoi(field)
			if err != nil || n < 1 || n > len(cores) {
				fmt.Fprintf(os.Stderr, "ignoring invalid choice %q\n", field)
				continue
			}
			if !seen[n] {
				seen[n] = true
				selected = append(selected, cores[n-1])
			}
		}
	}
	if len(selected) == 0 {
		fmt.Println("nothing selected")
		return 0
	}

	if !e.g.yes {
		// lr.read() cannot distinguish Enter from EOF, so the prompt must
		// default to "no": only an explicit y/yes proceeds.
		fmt.Printf("\nSelected %d core(s). Proceed? [y/N] ", len(selected))
		confirm := strings.TrimSpace(lr.read())
		if !strings.EqualFold(confirm, "y") && !strings.EqualFold(confirm, "yes") {
			fmt.Println("cancelled")
			return 0
		}
	}

	failed := 0
	for _, c := range selected {
		res := e.installer.Install(&c, false)
		printResult(res)
		if res.Action == "failed" {
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// truncateName shortens a name to at most max runes.
func truncateName(name string, max int) string {
	if runes := []rune(name); len(runes) > max {
		return string(runes[:max-3]) + "..."
	}
	return name
}

func cmdList(e *env) int {
	installed := installedMap(e)
	cores := e.filtered()
	fmt.Printf("%-28s %-30s %-10s %-10s %s\n", "ID", "NAME", "INSTALLED", "LATEST", "STATUS")
	for _, c := range cores {
		ic, has := installed[c.ID]
		installedVer := "-"
		status := "not installed"
		latest := "-"
		if c.Latest != nil {
			latest = c.Latest.Version
		}
		if has {
			installedVer = ic.Version
			if ic.Version == "" {
				installedVer = "?"
			}
			if c.Latest == nil {
				status = "no directory entry"
			} else if ic.Version == "" {
				status = "update?"
			} else if CompareVersions(ic.Version, c.Latest.Version) < 0 {
				status = "outdated"
			} else {
				status = "up-to-date"
			}
			// Change-detection: the card is the source of truth, but if the
			// install record disagrees with what is on the card, say so.
			if rec, ok := e.settings.Installed[c.ID]; ok && rec.Version != "" && ic.Version != "" && rec.Version != ic.Version {
				status = fmt.Sprintf("%s (record says %s)", status, rec.Version)
			}
			if cs := e.settings.CoreState(c.ID); cs.Skip {
				status = fmt.Sprintf("%s (skip)", status)
			} else if cs.PinnedVersion != "" {
				status = fmt.Sprintf("%s (pinned %s)", status, cs.PinnedVersion)
			}
		}
		name := c.Name
		if runes := []rune(name); len(runes) > 30 {
			name = string(runes[:27]) + "..."
		}
		fmt.Printf("%-28s %-30s %-10s %-10s %s\n", c.ID, name, installedVer, latest, status)
	}
	// Cores on the card that the directory no longer lists (plan: leave alone,
	// report; removal only via explicit uninstall).
	if orphans := orphanCores(e, installed); len(orphans) > 0 {
		fmt.Printf("\n%d core(s) on the card but not in the directory (left alone; remove with: bupdate uninstall -c <id>):\n", len(orphans))
		for _, id := range orphans {
			fmt.Printf("  %s\n", id)
		}
	}
	fmt.Printf("\n%d cores (target %s), %d installed\n", len(cores), e.target, len(installed))
	return 0
}

// orphanCores returns ids installed on the card but absent from the directory
// index (for the current target).
func orphanCores(e *env, installed map[string]InstalledCore) []string {
	byID := e.inv.ByID()
	var orphans []string
	for id := range installed {
		if _, ok := byID[id]; !ok {
			orphans = append(orphans, id)
		}
	}
	sort.Strings(orphans)
	return orphans
}

func cmdCheck(e *env) int {
	installed := installedMap(e)
	outdated := 0
	for _, c := range e.filtered() {
		ic, has := installed[c.ID]
		if !has || c.Latest == nil || ic.Version == "" {
			continue
		}
		if CompareVersions(ic.Version, c.Latest.Version) < 0 {
			cs := e.settings.CoreState(c.ID)
			if cs.Skip {
				// Skipped cores are not actionable; report, don't count.
				fmt.Printf("%s: %s -> %s (skipped, not actionable)\n", c.ID, ic.Version, c.Latest.Version)
			} else if cs.PinnedVersion != "" {
				// A pinned core is actionable only when the directory's latest
				// matches the pin (that is the version the user asked to stay
				// on); otherwise it is not.
				if versionMatches(c.Latest.Version, cs.PinnedVersion) {
					fmt.Printf("%s: %s -> %s (pinned at %s, actionable)\n", c.ID, ic.Version, c.Latest.Version, cs.PinnedVersion)
					outdated++
				} else {
					fmt.Printf("%s: %s -> %s (pinned at %s, not actionable)\n", c.ID, ic.Version, c.Latest.Version, cs.PinnedVersion)
				}
			} else {
				fmt.Printf("%s: %s -> %s\n", c.ID, ic.Version, c.Latest.Version)
				outdated++
			}
		}
	}
	if orphans := orphanCores(e, installed); len(orphans) > 0 {
		fmt.Printf("\n%d core(s) on the card but not in the directory (left alone):\n", len(orphans))
		for _, id := range orphans {
			fmt.Printf("  %s\n", id)
		}
	}
	if outdated == 0 {
		fmt.Println("no actionable updates")
	} else {
		fmt.Printf("\n%d core(s) outdated\n", outdated)
	}
	return 0
}

func cmdUpdate(e *env, ids []string, installNew bool) int {
	targets, errs := e.resolveCores(ids)
	failed := len(errs)
	for _, err := range errs {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	installed := installedMap(e)
	for _, c := range targets {
		_, has := installed[c.ID]
		// Without explicit -c, only cores already on the card are touched,
		// unless --install-new opts into installing directory cores too.
		if !has && len(ids) == 0 && !installNew {
			continue
		}
		res := e.installer.Install(&c, false)
		printResult(res)
		if res.Action == "failed" {
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func cmdInstall(e *env, ids []string) int {
	if len(ids) == 0 {
		fatalf("install requires -c <id> (repeatable)")
	}
	targets, errs := e.resolveCores(ids)
	failed := len(errs)
	for _, err := range errs {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	for _, c := range targets {
		res := e.installer.Install(&c, true)
		printResult(res)
		if res.Action == "failed" {
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func cmdUninstall(e *env, ids []string, purgeData bool) int {
	if len(ids) == 0 {
		fatalf("uninstall requires -c <id>")
	}
	if e.card == nil {
		fatalf("uninstall requires a card path (-p or card_path in settings)")
	}
	failed := 0
	for _, id := range ids {
		if err := SafeCoreID(id); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			failed++
			continue
		}
		dir := filepath.Join(e.card.CoresDir(), id)
		if _, err := os.Stat(dir); err != nil {
			fmt.Printf("%s: not installed\n", id)
			continue
		}
		if e.g.dryRun {
			fmt.Printf("[dry-run] would remove %s\n", dir)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "error: remove %s: %v\n", id, err)
			failed++
			continue
		}
		fmt.Printf("removed %s\n", id)
		if purgeData {
			sp := filepath.Join(e.card.SettingsDir(), id+".json")
			if err := os.Remove(sp); err == nil {
				fmt.Printf("removed settings %s\n", sp)
			} else if !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "warning: could not remove %s: %v\n", sp, err)
			}
		}
		delete(e.settings.Installed, id)
		if err := e.settings.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not save settings: %v\n", err)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func cmdPrune(e *env, ids []string, all bool) int {
	if len(ids) == 0 && !all {
		fatalf("prune requires -c <id> or --all")
	}
	// Upfront guard: prune without --yes on a non-interactive terminal would
	// download and extract every core's zip before failing per-core. Fail
	// once, before any work. Dry-run never prompts, so it is exempt.
	if !e.g.yes && !e.g.dryRun && !isTerminal(os.Stdin) {
		fatalf("prune requires --yes for non-interactive use (or --dry-run to preview)")
	}
	byID := e.inv.ByID()
	var targets []Core
	failed := 0
	if all {
		installed := installedMap(e)
		var orphans []string
		for id := range installed {
			if c, ok := byID[id]; ok {
				targets = append(targets, *c)
			} else {
				orphans = append(orphans, id)
			}
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i].ID < targets[j].ID })
		if len(orphans) > 0 {
			sort.Strings(orphans)
			fmt.Printf("note: %d installed core(s) not in the directory, skipped (prune needs a release to diff against): %s\n",
				len(orphans), strings.Join(orphans, ", "))
		}
	} else {
		var errs []error
		targets, errs = e.resolveCores(ids)
		for _, err := range errs {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		failed = len(errs)
	}
	for _, c := range targets {
		// Prune diffs the core dir against the *latest* release zip. That is
		// wrong for cores the user has marked skip or pinned: pruning a pinned
		// core deletes files belonging to the pinned build.
		if cs := e.settings.CoreState(c.ID); cs.Skip {
			fmt.Printf("%s: skipped (marked skip in settings)\n", c.ID)
			continue
		} else if cs.PinnedVersion != "" {
			fmt.Printf("%s: skipped (pinned at %s; prune unavailable for pinned cores)\n", c.ID, cs.PinnedVersion)
			continue
		}
		removed, err := e.installer.Prune(&c, e.g.yes)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", c.ID, err)
			failed++
			continue
		}
		if len(removed) > 0 {
			if e.g.dryRun {
				fmt.Printf("%s: would remove %d stale file(s)\n", c.ID, len(removed))
			} else {
				fmt.Printf("%s: removed %d stale file(s)\n", c.ID, len(removed))
			}
		} else {
			fmt.Printf("%s: nothing to prune\n", c.ID)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func cmdValidate(e *env) int {
	// newEnv(needCard=true) already guarantees a card; no nil check needed.
	problems := e.card.ValidateInstalled()
	if len(problems) == 0 {
		fmt.Println("all installed cores look valid")
		return 0
	}
	for _, p := range problems {
		fmt.Println(p)
	}
	return 1
}

// cardDir returns the card's absolute path (empty if unavailable).
func cardDir(e *env) string {
	if e == nil || e.card == nil {
		return ""
	}
	return e.card.Path
}

// isPathInside reports whether target is inside root (or equals it).
func isPathInside(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel == "." || !strings.HasPrefix(rel, "..")
}

func cmdBackup(e *env, dir string, withCores bool) int {
	if dir == "" {
		dir = e.settings.BackupDir
	}
	if dir == "" {
		dir = filepath.Join(filepath.Dir(e.card.Path), "bupdate-backups")
	}
	stamp := strings.ReplaceAll(time.Now().UTC().Format("2006-01-02T150405Z"), ":", "")
	out := filepath.Join(dir, fmt.Sprintf("gamebub-backup-%s.zip", stamp))
	// Refuse to write the archive onto the card itself: the walk would
	// include the growing archive, and the card is the thing being backed up.
	if e.g.dryRun {
		// Print before creating anything: dry-run must have no side effects.
		if isPathInside(cardDir(e), out) {
			fmt.Fprintf(os.Stderr, "note: target %s is inside the card (not actually written)\n", out)
		}
		fmt.Printf("[dry-run] would back up %s to %s\n", e.card.Path, out)
		return 0
	}
	if isPathInside(cardDir(e), out) {
		fatalf("backup target %s is inside the card; choose a --dir outside the card", out)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatal(err)
	}
	if err := zipDirectory(e.card.Path, out, withCores); err != nil {
		fatal(err)
	}
	fmt.Printf("backed up %s to %s\n", e.card.Path, out)
	return 0
}

func printResult(res InstallResult) {
	switch res.Action {
	case "installed", "updated":
		fmt.Printf("%s: %s (%s)\n", res.ID, res.Action, res.Version)
	case "up-to-date":
		fmt.Printf("%s: up to date (%s)\n", res.ID, res.Version)
	case "dry-run":
		fmt.Printf("%s: %s\n", res.ID, res.Details)
	case "skipped":
		fmt.Printf("%s: skipped (%s)\n", res.ID, res.Details)
	case "failed":
		fmt.Fprintf(os.Stderr, "%s: FAILED: %s\n", res.ID, res.Details)
	}
	for _, f := range res.ExtraFiles {
		fmt.Printf("  preserved extra file: %s\n", f)
	}
}
