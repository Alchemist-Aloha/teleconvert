# Contributing to Teleconvert

Contributions are welcome! Please read the architecture invariants and testing requirements below before opening a pull request.

---

## Development Prerequisites

- Go `1.27.1` or newer (matching [go.mod](go.mod))
- Git
- Optional for release packaging checks: `nfpm`, `appimagetool`, `desktop-file-validate`

---

## Building and Running Locally

```bash
# Build binary in repository root
go build -o teleconvert .

# Run unit tests (use GOCACHE=/tmp/teleconvert-go-cache if default cache is read-only)
go test ./...

# Run with race detector
go test -race ./...

# Static analysis
go vet ./...
```

---

## Code Style & Go Conventions

- Format all Go files with `gofmt` (`gofmt -w ...`) and keep `git diff --check` clean.
- Wrap contextual errors with `%w` (`fmt.Errorf("context: %w", err)`).
- Keep functions focused with shallow nesting and early returns; avoid duplicating non-trivial logic across local/SSH workers or CLI handlers.
- Add concise docstrings on exported types and functions, and comment the non-obvious *why* rather than the *what*.

---

## Architectural Invariants

1. **TUI Output Ownership:** [internal/tui/dashboard.go](internal/tui/dashboard.go) is the sole component permitted to write to stdout while interactive mode is active. Never wire subprocess stdout/stderr directly to `os.Stdout` or `os.Stderr`.
2. **Worker Isolation:** Keep [internal/worker](internal/worker) free of terminal or UI imports. Preserve the `worker.Worker` interface contract in [internal/worker/worker.go](internal/worker/worker.go) across `LocalWorker`, `SSHWorker`, and test doubles.
3. **Terminal Safety:** Normalize all untrusted log text, worker names, and filenames (`sanitizeUntrusted` / `sanitizeDisplayLine`) so embedded newlines, carriage returns, C0/C1 controls, or non-SGR escape sequences cannot escape panel borders.
4. **Source & Process Safety:**
   - Interrupted jobs must revert to `pending` in the ledger and clean up temporary artifacts without deleting source files.
   - Local and remote encoder processes must run in dedicated sessions/process groups so clean shutdown stops child encoders as well.

---

## Testing Guidelines

- Add focused regression tests for every parser, terminal layout, keyboard, worker, discovery, config, or orchestrator fix.
- Keep unit tests self-contained using synthetic encoder output and mock/stub workers—never require `ffmpeg`, `HandBrakeCLI`, live SSH hosts, or network access to pass `go test ./...`.
- Always run `go test -race ./...` when modifying goroutines, channels, signals, dashboard state, or worker output handling.
- See [docs/TESTING.md](docs/TESTING.md) for package coverage details and test patterns.

---

## Pull Request Checklist

- [ ] `gofmt` applied and `git diff --check` passes cleanly
- [ ] `go vet ./...` reports zero issues
- [ ] `go test -race ./...` passes across all 7 packages
- [ ] New flags, configuration options, or behavioral changes are documented in [README.md](README.md) and [docs/SPECS.md](docs/SPECS.md)
