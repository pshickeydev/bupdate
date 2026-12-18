# bupdate

A pupdate-style utility for keeping **Game Bub** community cores
([cores.gamebub.net](https://cores.gamebub.net/)) up to date on your microSD card.

Point it at the card, and it lists every core in the community directory with
what's installed and what's new, then installs or updates the ones you pick.
Cores come straight from the directory's [cores.json](https://cores.gamebub.net/cores.json)
API, verified by SHA-256 before anything touches the card.

```
$ bupdate list -p /run/media/you/GAMEBUB
ID                           NAME                           INSTALLED  LATEST     STATUS
apolkosnik.3DO               3DO                            -          0.11.0     not installed
yank.CPS1                    Capcom CPS-1                   0.9.0      1.0.0      outdated
...
$ bupdate update -p /run/media/you/GAMEBUB
yank.CPS1: updated (1.0.0)
```

## Install

Grab the latest release binary for your platform, or build from source:

```
go build -o bupdate .
```

No runtime dependencies — one static binary.

## Usage

```
bupdate [flags] <verb> [verb flags]
```

Flags may appear before or after the verb. Verbs take no positional
arguments — a trailing positional is a usage error.

### Verbs

| Verb | What it does |
|------|--------------|
| `select` | Interactive picker: lists cores with install status, you choose by number (`1,3,5` or `a` for all), then installs/updates the selection. Requires a terminal. |
| `list` | All directory cores with installed/latest versions and status. Works without a card. Reports cores on the card that the directory no longer lists (left alone; remove with `uninstall`). |
| `check` | Report outdated installed cores only; writes nothing. Pinned/skipped cores are reported but not counted as actionable. |
| `update [-c id]` | Update installed cores (or one). Skips pins and `skip` entries. |
| `install -c id` | Install cores not yet on the card (repeatable). |
| `uninstall -c id [--purge-data]` | Remove a core dir; `--purge-data` also removes `settings/<id>.json`. |
| `prune -c id \| --all [--yes]` | Remove files in a core dir that aren't in its current release (stale bitstreams). Lists first, confirms unless `-y`. |
| `validate` | Check installed cores for missing/invalid `core.json` or bitstreams. |
| `backup [--dir p] [--cores]` | Zip the card's non-core data (`settings/` and other card-root files) off-card. `--cores` additionally includes the `cores/` subtree. Refuses to write the archive onto the card itself. |
| `version` | Print version. |

### Global flags

| Flag | Meaning |
|------|---------|
| `-p <path>` | Game Bub SD card root (or set `card_path` in settings). |
| `-s <file>` | Settings file (default `<card>/bupdate_settings.json`; cwd fallback when no card path). |
| `-t <target>` | Hardware target filter (default `gamebub_rev4`; use `gamebub_rev2` for the vertical DIY unit). |
| `--refresh` | Ignore the inventory cache and re-fetch. |
| `--offline` | Use the cached inventory only. |
| `--token <tok>` | GitHub token, used only for the GitHub API (e.g. a future API-backed inventory). Sent nowhere else: inventory fetches and downloads go out without auth. Kept in memory only — never written to a card-local settings file. |
| `--local <file>` | Use a local `cores.json` instead of fetching. |
| `-y, --yes` | Assume yes; unattended mode. Non-zero exit if any core failed. |
| `-q, --quiet` | Minimal output. |
| `--dry-run` | Print the plan; write nothing. |
| `--install-new` | With `update`: also install directory cores not on the card (off by default; `update` only touches installed cores unless this is set or `-c` names them). |

### Examples

```
bupdate select -p /mnt/gamebub               # interactive: pick cores, then update
bupdate list -p /mnt/gamebub                 # what's available and installed?
bupdate check -p /mnt/gamebub                # what's outdated?
bupdate update -p /mnt/gamebub -y            # update everything, unattended (cron/CI)
bupdate update -p /mnt/gamebub -c yank.CPS1  # update one core
bupdate install -p /mnt/gamebub -c jeremy.SNES -c yank.NeoGeo
bupdate validate -p /mnt/gamebub             # sanity-check installed cores
bupdate prune -p /mnt/gamebub -c yank.CPS1   # clean stale files from a core
bupdate backup -p /mnt/gamebub --dir ~/backups
```

## How updates work (and what they never do)

- **Source of truth for "installed" is the card itself**: bupdate reads
  `metadata.version` from each `/cores/<id>/core.json`. The settings file's
  `installed` map is only bookkeeping.
- **SHA-256 verified**: every download is checked against the directory's
  `asset_sha256` before extraction. A mismatch aborts that core and leaves the
  old version untouched.
- **Overlay-merge, never wipe**: new release files are copied *over* the
  existing core dir. Updates never delete anything, because core dirs can hold
  user-supplied files (a manually copied BIOS, per a core's docs) that a clean
  replace would destroy. Use `prune` explicitly to remove stale files.
- **Staging happens off-card**: downloads and extraction go to a host temp
  dir, never under `/sdcard/cores/` — the handheld's firmware scans every
  subdirectory there and would show staging junk on the Cores screen.
- **`/sdcard/settings/` is never touched** by update/install. Per-core user
  settings live there, separate from the core dir.
- **Per-core failure isolation**: one bad core never aborts the run; the exit
  code is 1 if any core failed.

## Settings file

`bupdate_settings.json` is created **on the card** by default (so state travels
with it), or wherever `-s <file>` points. With no `-p`/card path it falls back
to the current working directory.

```json
{
  "card_path": "/run/media/you/GAMEBUB",
  "target": "gamebub_rev4",
  "github_token": null,
  "backup_dir": null,
  "cores": {
    "yank.CPS1": { "skip": false, "pinned_version": "1.0.0" }
  },
  "installed": {
    "yank.CPS1": { "version": "1.0.0", "tag": "v1.0.0", "installed_at": "..." }
  }
}
```

- `cores.<id>.skip` — never touch this core during `update`/`prune`. `check`
  and `list` still report it, but mark it not actionable.
- `cores.<id>.pinned_version` — stay on this version; `update` skips the core
  unless the directory's latest matches the pin. `check` and `list` still
  report a pinned core as outdated, marked as pinned.

## Development

```
go test ./...        # unit + end-to-end tests against a fake card and local HTTP server
go build -o bupdate .
```

Tests cover semver comparison, zip-slip rejection, fresh install, upgrade,
user-file preservation, SHA mismatch, prune, validate, and settings
round-trip — no network or hardware required.

## Credits

Modeled on [mattpannella/pupdate](https://github.com/mattpannella/pupdate) for
the Analogue Pocket. Core data from the
[Game Bub Core Directory](https://github.com/gamebub/core-directory).