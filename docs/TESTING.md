# Teleconvert Testing Guide

`teleconvert` is tested entirely without external encoders (`ffmpeg`, `HandBrakeCLI`), live SSH hosts, or network access. All encoder and remote interactions are verified using synthetic streams, mock workers, and isolated local shell tests.

---

## Test Suite Overview

The repository contains unit, concurrency, and regression tests across **7 Go packages** (**125 tests** total):

| Package | Statement Coverage | Key Focus Areas |
|---|---|---|
| `teleconvert` (root) | `59.4%` | `teleconvert config` CLI subcommands, partial updates, validation errors |
| `internal/config` | `63.1%` | YAML parsing, `IsLocalAddress` IPv4/IPv6 loopback, Go template AST checks |
| `internal/discovery` | `87.7%` | Single-file/directory discovery, `-output-dir` normalization, collision & overwrite rejection |
| `internal/ledger` | `79.0%` | Per-directory `Router`, atomic JSON writes, stale `working` crash recovery |
| `internal/orchestrator` | `78.5%` | 100-job slot stress, interrupt/signal draining, MD5 mismatch, cleanup, `extractExecutable` |
| `internal/tui` | `73.0%` | Progress parsers, escape/CJK sanitization, SGR truncation, scrollback, batched keys, non-TTY races |
| `internal/worker` | `51.2%` | `LocalWorker` session/process-group teardown, `SSHWorker` `command -v`, IPv6/`rsync` args, `lockedBuffer` |

---

## Running Tests

If your default Go build cache is read-only or sandboxed, set `GOCACHE=/tmp/teleconvert-go-cache`:

```bash
# Run the full test suite
GOCACHE=/tmp/teleconvert-go-cache go test -v ./...

# Run with Go's race detector across all packages
GOCACHE=/tmp/teleconvert-go-cache go test -race ./...

# Check statement coverage per package
GOCACHE=/tmp/teleconvert-go-cache go test -cover ./...

# Skip shell integration tests in internal/worker
GOCACHE=/tmp/teleconvert-go-cache go test -short ./...

# Static analysis and formatting checks
GOCACHE=/tmp/teleconvert-go-cache go vet ./...
gofmt -w .
git diff --check
```

---

## Testing Patterns & Conventions

### 1. Synthetic Encoder Streams (`internal/tui`)

`dashboard_test.go` exercises progress parsing, log filtering, and layout rendering deterministically without a live TTY:
- Writes synthetic HandBrake (`Encoding: task 1 of 2, ...`) and FFmpeg (`Duration:`, `time=`, `out_time_us=`) bytes to `Dashboard.WorkerWriter(...)`.
- Calls `renderFrameLocked(width, height, fixedNow)` directly to verify fixed-width panel borders, CJK cell widths, SGR truncation, idle/failed bar suppression, and viewport scrolling.
- Calls `handleKeyInput(...)` with batched byte slices and raw ANSI CSI/SS3 sequences.

### 2. Mocked SSH Execution (`internal/worker/ssh_test.go`)

`SSHWorker` exposes an internal `runner func(ctx context.Context, command string) (string, error)` hook so tests can assert exact remote shell commands (`command -v`, `nohup setsid sh -c`, `kill -TERM -- -<pid>`) and simulate runner/context errors without opening TCP connections.

### 3. Real Process-Group Tests (`internal/worker/local_test.go`)

Non-`-short` runs start real `sh` child sessions using `SysProcAttr{Setsid: true}`, spawn background sub-processes (`sleep 30`), and verify `SignalTERM` terminates the entire process group and handles already-exited PIDs (`ESRCH`) cleanly.

### 4. Orchestrator Lifecycle & Stress (`internal/orchestrator/orchestrator_test.go`)

Uses `mockWorker` and `flexWorker` implementations of `worker.Worker` alongside a mock `sigNotify` hook to verify:
- High-concurrency scheduling (`TestOrchestratorSlotStress` with 100 jobs).
- Failure propagation for both `ContinueOnErr: true` and `false`.
- Signal and context cancellation during both `buildSlots` and active upload/encode execution, verifying zero lingering goroutines under `-race`, source preservation with `DeleteSource: true`, and ledger reversion to `pending`.

### 5. Packaging Verification (`dist.sh`)

You can verify `dist.sh` AppImage staging and checksum generation locally without network downloads by placing temporary `nfpm` / `appimagetool` stubs on `PATH` (or via `NFPM` / `APPIMAGETOOL` / `APPIMAGE_RUNTIME_DIR`) and validating `packaging/teleconvert.desktop` with `desktop-file-validate`.
