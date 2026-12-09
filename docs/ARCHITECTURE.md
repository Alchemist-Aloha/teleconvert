# Teleconvert Architecture Guide

This guide explains the package structure, concurrency ownership, extension points, and design invariants of `teleconvert` for contributors and maintainers. For complete protocol details and CLI/config contracts, see [SPECS.md](SPECS.md).

---

## Package Boundaries & Import Graph

`teleconvert` follows a flat root CLI entry point paired with focused internal packages under `internal/`:

```mermaid
flowchart LR
    MAIN["main & config_cli"] --> CONFIG["internal/config"]
    MAIN --> ORCH["internal/orchestrator"]
    ORCH --> CONFIG
    ORCH --> DISC["internal/discovery"]
    ORCH --> LEDGER["internal/ledger"]
    ORCH --> TUI["internal/tui"]
    ORCH --> WORKER["internal/worker"]
    WORKER --> CONFIG
```

Key boundary rules:
- **`internal/worker` has no UI dependencies.** Neither `LocalWorker` nor `SSHWorker` imports `internal/tui` or writes directly to `os.Stdout`/`os.Stderr`. Encoder logs flow through an `io.Writer` sink supplied by the orchestrator (`ui.WorkerWriter(slotName)`).
- **`internal/config`, `internal/discovery`, and `internal/ledger` are self-contained.** They have no dependencies on `worker`, `orchestrator`, or `tui`, making them straightforward to test in isolation.
- **`internal/tui` owns all interactive terminal output.** While `Dashboard` is in interactive raw mode, no other package writes to stdout or stderr.

---

## Concurrency & Ownership Model

```mermaid
flowchart TD
    RUN["Orchestrator.Run (Main Loop)"] -->|"spawns per slot"| JOB["runJob / executeJob Goroutines"]
    RUN -->|"during buildSlots"| SETUP["Setup Signal/Quit Watcher"]
    JOB -->|"writes via WorkerWriter"| TUI["tui.Dashboard (mu)"]
    JOB -->|"updates"| ROUTER["ledger.Router -> per-dir Ledger (mu)"]
    LOCAL["LocalWorker.StartCommand"] -->|"reaps child"| REAP["cmd.Wait Goroutine"]
    TUI -->|"owns"| RENDER["renderLoop Goroutine"]
    TUI -->|"owns"| KEYS["readKeys Goroutine"]
```

### Synchronization & Shutdown Rules

1. **Orchestrator Scheduling (`internal/orchestrator/orchestrator.go`):**
   - `buildSlots` checks node health, executable availability, and active slot PIDs under a cancelable `setupCtx` watched by a dedicated goroutine so `Ctrl-C`, `SIGTERM`, or `q` cancels setup immediately.
   - The main loop tracks `inFlight` worker goroutines and receives completions over a buffered `results` channel (`len(pending)`).
   - `active` (`map[string]activeProc`) is guarded by `activeMu`. Jobs register before `StartCommand` and unregister immediately after `WaitForExit` completes so `cleanKill` never signals an already-exited PID or overwrites a `done` status.
   - `stopAndDrain()` cancels `runCtx`, runs `cleanKill` under a bounded 15-second context, and drains every remaining `inFlight` job from `results` before `Run` returns and `defer o.ui.Close()` restores the terminal.

2. **Dashboard Locking (`internal/tui/dashboard.go`):**
   - A single `sync.Mutex` (`d.mu`) serializes state mutations (`workers`, `events`, `selected`, `workerOffset`), terminal frame rendering, non-interactive `d.out` writes, and keyboard handling.
   - `renderLoop` runs on a 250ms ticker plus an immediate non-blocking `redraw` signal channel; `Close()` is guarded by `sync.Once` (`closeOnce` and `stopOnce`) and waits on `renderWG` before restoring terminal modes.

3. **Per-Directory Ledger Locking (`internal/ledger/ledger.go`):**
   - `Router` creates one `*Ledger` instance per unique source directory (`filepath.Dir(job.InputPath)`).
   - Each `*Ledger` holds its own `sync.Mutex` and persists state via temp-file write + `os.Rename`, so jobs in different directories do not contend on a single lock or status file.

4. **Local Process Reaping (`internal/worker/local.go`):**
   - `LocalWorker.StartCommand` detaches commands into a new session (`SysProcAttr{Setsid: true}`) and launches `go func() { _ = cmd.Wait() }()` so completed encoders are reaped promptly without leaving zombie processes.

---

## Extension Points

### Adding or Customizing a `Worker`

All worker backends satisfy `worker.Worker` in `internal/worker/worker.go`:
- Keep the interface signature intact unless all callers and test doubles (`LocalWorker`, `SSHWorker`, `mockWorker`, `flexWorker`) are updated together.
- Respect `ctx` cancellation in long-running methods (`UploadAtomic`, `WaitForExit`, `Download`).
- Route process output solely through `stderrSink` passed to `WaitForExit`.

### Supporting Additional Encoder Progress Formats

Progress parsing lives in `updateProgress` in `internal/tui/dashboard.go`:
- Return `true` only for high-frequency transient progress lines (so they update the worker progress bar without flooding the 500-line scrollback buffer).
- Return `false` for diagnostics, warnings, and summary metadata lines so they remain visible in the **Encoder output** pane.
- Add synthetic unit tests in `internal/tui/dashboard_test.go` whenever extending parser regexes.

---

## Design Invariants

- **Atomic durability:** Config saves (`config.Save`), ledger updates (`ledger.persistLocked`), remote uploads (`UploadAtomic`), and downloaded outputs (`executeJob`) all write to a temporary file first and promote via `os.Rename`.
- **Untrusted input isolation:** File paths, node IDs, and remote encoder logs pass through `sanitizeUntrusted` / `sanitizeDisplayLine` before entering terminal panels, stripping CSI/OSC/DCS/C1/C0 escape sequences and measuring East Asian Wide / CJK cell widths accurately.
- **No external binary requirement in unit tests:** All packages test cleanly using synthetic encoder output, mock workers, and `SSHWorker.runner` hooks.
