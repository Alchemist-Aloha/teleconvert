# Changelog

All notable changes to `teleconvert` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and releases use Semantic Versioning.

---

## [Unreleased]

---

## [v1.3.0] - 2026-12-09

### Added
- Mouse-enabled TUI overhaul (`internal/tui`, `internal/orchestrator`): SGR & X10 mouse click worker/pane selection, location-aware wheel scrolling across Workers, Teleconvert output (with new Events scrollback), and Encoder output panes, plus a clickable `[r] Retry failed` header button and `r`/`R` shortcut to append failed jobs to the end of the pending queue mid-run or post-completion.
- Linux `amd64` (`x86_64`) and `arm64` (`aarch64`) `.AppImage` builds in `dist.sh` and `.github/workflows/build.yml` with `packaging/teleconvert.desktop`, `packaging/teleconvert.svg`, `$OWD`-preserving `AppRun`, checksum verification, and CI caching.
- Comprehensive project documentation: `docs/SPECS.md`, `docs/ARCHITECTURE.md`, `docs/CONFIGURATION.md`, `docs/TESTING.md`, `docs/TROUBLESHOOTING.md`, `CONTRIBUTING.md`, `CHANGELOG.md`, and `SECURITY.md`.
- Added root `LICENSE` file (MIT).

### Changed
- Added native Linux package installation instructions (`.deb`, `.rpm`, `.pkg.tar.zst`, `.AppImage`) to `README.md`.
- Cleaned up completed implementation plan and design spec files from `docs/superpowers/`.

### Fixed
- **Config (`internal/config`):** Fixed `IsLocalAddress` handling of bracketed IPv6 loopback (`[::1]`, `[::1]:port`), added Go `text/template` syntax/execution/AST field validation in `Config.Validate()`, and cleaned up temporary files when `Save` rename fails.
- **Discovery (`internal/discovery`):** Normalized explicit `-output-dir` with `filepath.Abs` so relative and trailing-slash output paths skip correctly, defaulted single-file mode to a `converted/` subdirectory beside the input file, rejected in-place overwrites before creating directories, and deferred output directory creation until after collision checks pass.
- **Workers (`internal/worker`):**
  - `LocalWorker`: isolated commands into dedicated sessions (`Setsid: true`) with background `cmd.Wait()` reaping, process-group `SIGTERM` with 5-second `SIGKILL` escalation ignoring `ESRCH`, `.part` cleanup on `UploadAtomic` error, and `ctx.Err()`/`pollInterval` guards in `WaitForExit`.
  - `SSHWorker`: eliminated concurrent stdout/stderr write races in `run` with `lockedBuffer`, switched `CheckCommand` to POSIX `command -v`, added IPv6-safe `splitSSHAddress`, quoted `-i` SSH key paths and `rsync -s` args, and propagated `WaitForExit` context/exit-file errors.
- **Dashboard (`internal/tui`):** Synchronized non-interactive writes and line-buffered `[slot]` output with final partial-line flush, hardened escape sequence sanitization (OSC/DCS/C1/2-byte ESC), added display-cell width (`runeWidth`) and SGR-preserving truncation (`truncateStyled`), added worker viewport scrolling (`workerOffset`), suppressed idle/failed animations and stale ETAs, clamped scrollback on resize, and parsed batched keyboard/SS3/Shift-Tab sequences.
- **Orchestrator (`internal/orchestrator`):** Returned non-zero errors when jobs fail, added setup-phase signal/quit cancellation, drained all in-flight worker goroutines before closing the dashboard on interrupt/abort, guarded output finalization and `-delete-source` against canceled contexts, extracted executables safely past leading `KEY=VALUE` env assignments, and ensured `cleanKill` removes temp files even when no PID is recorded.

---

## [v1.2.0] - 2026-09-30

### Added
- `teleconvert config` CLI subcommands (`list`, `add`, `set`, `remove`) for viewing and editing worker nodes atomically.
- Release packaging script `dist.sh` and `nfpm.yaml` producing `.tar.gz`, `.deb`, `.rpm`, and `.pkg.tar.zst` packages plus `checksums.txt`.
- GitHub Actions `nfpm` binary caching in `.github/workflows/build.yml`.

### Changed
- Updated Go dependencies (including `go.yaml.in/yaml/v4`) and bumped embedded version to `v1.2.0`.

---

## [v1.1.0] - 2026-08-14

### Added
- `-local` CLI flag to restrict conversion jobs to local machine nodes.

### Changed
- Froze elapsed duration upon job completion and suppressed ETA at `100%`.
- Updated dashboard diagram and flag documentation in `README.md`.

---

## [v1.0.0] - 2026-07-29

### Added
- Initial release (`v1.0.0`) with `-version` flag, `install.sh` checksum-verified installer, and MIT License.
- Interactive alternate-screen TUI dashboard (`internal/tui`) with differential rendering, HandBrake/FFmpeg progress parsing, scrollback, and keyboard navigation.
- Distributed local and SSH job orchestration (`internal/orchestrator`) with direct-source execution for local workers, deterministic SHA-256 remote job IDs, atomic `rsync` uploads with MD5 verification, per-source-directory `.teleconvert_status.json` ledgers (`internal/ledger`), and process-group `SIGTERM`/`SIGKILL` shutdown cleanup.

[Unreleased]: https://github.com/Alchemist-Aloha/teleconvert/compare/v1.3.0...HEAD
[v1.3.0]: https://github.com/Alchemist-Aloha/teleconvert/compare/v1.2.0...v1.3.0
[v1.2.0]: https://github.com/Alchemist-Aloha/teleconvert/compare/v1.1.0...v1.2.0
[v1.1.0]: https://github.com/Alchemist-Aloha/teleconvert/compare/v1.0.0...v1.1.0
[v1.0.0]: https://github.com/Alchemist-Aloha/teleconvert/releases/tag/v1.0.0
