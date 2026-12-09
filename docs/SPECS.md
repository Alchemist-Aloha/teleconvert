# Teleconvert Technical Specification (`SPECS.md`)

**Status:** Current (`main` / `v1.2.x` + post-v1.2.0 hardening & AppImage packaging)  
**Module:** `teleconvert` (`go 1.27.1`)  
**License:** MIT  

This document is the comprehensive technical specification for **teleconvert**, describing its architecture, CLI contracts, configuration schema, file discovery rules, crash-recovery ledger, local and SSH worker execution protocols, orchestration lifecycle, terminal UI behavior, packaging pipeline, and security boundaries.

---

## 1. Introduction, Goals, and Non-Goals

### 1.1 Overview

`teleconvert` is a single-binary Go CLI that distributes video transcoding jobs across the local host and remote SSH-accessible machines without installing a daemon, agent, message broker, or container runtime on worker hosts.

### 1.2 Goals

- **Agentless Remote Execution:** Operate on any POSIX-like SSH host with `sh`, `rsync`, `md5sum`, `tail`, and an encoder binary (such as `ffmpeg` or `HandBrakeCLI`).
- **Crash-Safe Resume & Source Preservation:** Persist per-job status beside source media in `.teleconvert_status.json`, upload via atomic `.part` rename + MD5 verification, download via `.tmp` rename, and never delete source files unless `-delete-source` is enabled and conversion succeeded.
- **Process-Group Cleanup:** Start encoders in isolated sessions so clean shutdown (`Ctrl-C`, `q`, `SIGTERM`) terminates wrapper shells and child encoder processes cleanly and reverts interrupted jobs to `pending`.
- **Responsive Terminal UI & Script-Friendly Fallback:** Render a differential alternate-screen dashboard on interactive TTYs while falling back cleanly to line-oriented prefixed output when redirected.
- **Self-Contained Distribution:** Ship static `CGO_ENABLED=0` binaries for Linux and macOS (`amd64`/`arm64`), native Linux packages (`.deb`, `.rpm`, `.pkg.tar.zst`), and portable Linux `.AppImage` bundles.

### 1.3 Non-Goals

- Acting as a persistent background server, REST/gRPC API, or multi-user queue scheduler.
- Performing automatic SSH host-key trust management (`known_hosts`) or password/keyboard-interactive SSH authentication (key-based auth on trusted LAN/private hosts is assumed).
- Interpreting encoder-specific codecs/presets beyond rendering `{{.Input}}` and `{{.Output}}` command templates and parsing progress telemetry.

---

## 2. System Architecture & Package Layout

### 2.1 High-Level Component Flow

```mermaid
flowchart TD
    CLI["main.go & config_cli.go (CLI Entry Point)"] -->|"convert"| ORCH["internal/orchestrator (Scheduler & Job Lifecycle)"]
    CLI -->|"config list/add/set/remove"| CFG["internal/config (YAML Load/Save/Validate)"]
    ORCH --> CFG
    ORCH --> DISC["internal/discovery (Media Walk & Path Mapping)"]
    ORCH --> LEDGER["internal/ledger (Router & .teleconvert_status.json)"]
    ORCH --> TUI["internal/tui (Dashboard & Progress Parsers)"]
    ORCH --> WORKER["internal/worker (Worker Interface)"]
    WORKER --> LOCAL["LocalWorker (os/exec + Setsid)"]
    WORKER --> SSH["SSHWorker (x/crypto/ssh + rsync)"]
```

### 2.2 Repository Layout & Dependency Boundaries

| Path | Responsibility | Dependency Constraints |
|---|---|---|
| `main.go` | Flag parsing, `config` subcommand dispatch, `orchestrator.New` / `Run` | Calls `internal/config` and `internal/orchestrator` |
| `config_cli.go` | `teleconvert config` subcommands (`list`, `add`, `set`, `remove`) | Calls `internal/config` |
| `internal/config` | YAML schema, home expansion, template AST validation, `IsLocalAddress`, atomic save | Standard library + `go.yaml.in/yaml/v4` |
| `internal/discovery` | Video file discovery, output path mapping, collision & overwrite prevention | Standard library only |
| `internal/ledger` | Per-directory JSON ledger persistence and stale-job crash recovery | Standard library only |
| `internal/worker` | `Worker` interface plus `LocalWorker` and `SSHWorker` implementations | Must have **zero** terminal or `internal/tui` dependencies |
| `internal/orchestrator` | Slot health checks, concurrency scheduling, job lifecycle, cleanup, signal handling | Coordinates `config`, `discovery`, `ledger`, `worker`, `tui` |
| `internal/tui` | Raw-mode alternate-screen dashboard, differential renderer, scrollback, progress parsers | Sole component allowed to write terminal output in interactive mode |
| `packaging/` & `dist.sh` | Desktop entry, SVG icon, AppDir staging, `nfpm` & `appimagetool` release pipeline | Standalone release tooling |

### 2.3 Core Architectural Invariants

1. **Dashboard Output Exclusivity:** While interactive mode is active, `tui.Dashboard` is the sole owner of terminal stdout. Worker subprocess `stdout`/`stderr` must never connect directly to `os.Stdout` or `os.Stderr`.
2. **Non-Blocking Non-TTY Execution:** Redirected or CI execution emits line-buffered `[slot]` output and exits automatically upon completion.
3. **Stable `worker.Worker` Interface:** Kept UI-independent and shared across `LocalWorker`, `SSHWorker`, and test mocks (`mockWorker`, `flexWorker`).
4. **Source Media Safety:** Local workers read source media directly without copying; source files are never included in cleanup paths and are deleted only when `-delete-source` is `true`, `ctx.Err() == nil`, and output finalization succeeds.

---

## 3. CLI Interface Specification

### 3.1 Conversion Entry Point (`teleconvert`)

Defined in `main.go`:

| Flag | Type | Default | Description |
|---|---|---|---|
| `-config` | `string` | `~/.config/teleconvert/teleconvert.yaml` | Path to teleconvert YAML config file |
| `-input` | `string` | `""` (**required** unless `-version`) | Input video file or directory to walk recursively |
| `-output-dir` | `string` | `""` | Output root directory; defaults to `<sourceDir>/converted` |
| `-output-ext` | `string` | `".mp4"` | Target extension (leading `.` added automatically if omitted) |
| `-delete-source` | `bool` | `false` | Delete source file after successful conversion and rename |
| `-continue-on-error` | `bool` | `true` | Continue remaining jobs if an individual job fails |
| `-verbose`, `-v` | `bool` | `false` | Emit verbose diagnostic logs to dashboard / stdout |
| `-local` | `bool` | `false` | Restrict execution to nodes where `config.IsLocalAddress(address)` is `true` |
| `-poll-interval` | `duration` | `2s` | Poll interval for monitoring local/remote worker PIDs and logs |
| `-version` | `bool` | `false` | Print `teleconvert <version>` (`v1.2.0` unless overridden via `-ldflags`) and exit `0` |

**Exit Codes:**
- `0`: Version printed, or all discovered/pending jobs succeeded (or already marked `done` in ledger).
- `1`: Configuration, discovery, slot availability, runtime job failure(s), or signal/user interruption.
- `2`: Missing `-input` flag when `-version` is not set (or `flag.Parse` error).

### 3.2 Configuration Subcommand (`teleconvert config`)

Defined in `config_cli.go`, dispatched when `os.Args[1] == "config"`:

| Subcommand | Aliases | Required Flags | Optional Flags | Behavior |
|---|---|---|---|---|
| `list` | `ls` | — | `-config` | Prints tab-aligned `NAME  ADDRESS  USER  CONC  COMMAND` table |
| `add` | — | `-name`, `-address`, `-command` | `-config`, `-user`, `-ssh-key`, `-max-concurrent`, `-tmp-dir` | Creates config file if absent; rejects duplicate node names; applies defaults |
| `set` | `update`, `edit` | `-name` | `-config`, `-address`, `-user`, `-ssh-key`, `-max-concurrent`, `-command`, `-tmp-dir` | Updates only explicitly passed flags (`fs.Visit`) on an existing node |
| `remove` | `rm`, `delete` | `-name` | `-config` | Removes named node; fails if node not found or if removing the last node |
| `help` | `-h`, `--help` | — | — | Prints config CLI usage to stdout |

Saving via `config.Save` validates the full resulting configuration and atomically rewrites the YAML file (`~/.config/teleconvert/teleconvert.yaml` by default). YAML comments are not preserved, and `~/` in `ssh_key` is stored expanded if previously loaded via `config.Load`.

---

## 4. Configuration Specification (`internal/config`)

### 4.1 Config Path Resolution

`DefaultConfigPath()` resolves `$HOME/.config/teleconvert/teleconvert.yaml` via `os.UserHomeDir()`, falling back to `"teleconvert.yaml"` if the home directory cannot be determined. Both `Load(path)` and `Save(path, cfg)` expand a leading `~/` via `expandHome`.

### 4.2 YAML Schema (`Config` & `Node`)

```yaml
nodes:
  - name: "workstation-01"       # Required, unique across nodes
    address: "192.168.1.100:22"  # Required; localhost/127.0.0.1/::1/[::1] => LocalWorker
    user: "user"                 # Required at buildSlots time for remote SSH nodes
    ssh_key: "~/.ssh/id_rsa"     # Required at buildSlots time for remote SSH nodes (~ expanded on Load)
    max_concurrent: 2            # Optional; <= 0 defaults to 1
    command: "HandBrakeCLI -i {{.Input}} -o {{.Output}} -e x265" # Required Go template
    tmp_dir: "/tmp/teleconvert"  # Optional; "" defaults to "/tmp/teleconvert"
```

### 4.3 Validation Rules (`(*Config).Validate`)

1. `len(c.Nodes) >= 1` (`"config must contain at least one node"`).
2. Every node requires a non-empty, unique `name`, non-empty `address`, and non-empty `command`.
3. **Command Template Validation:**
   - Parses `n.Command` with `text/template` (registering `quote` function).
   - Dry-run executes with dummy `{Input: "in", Output: "out"}` to catch syntax errors and unknown fields (`{{.Unknown}}`).
   - Recursively walks the template AST (`text/template/parse` via `collectTemplateFields`) covering `ListNode`, `ActionNode`, `PipeNode`, `CommandNode`, `FieldNode`, `IfNode`, `RangeNode`, `WithNode`, and `TemplateNode` to ensure both `.Input` and `.Output` fields are referenced (supporting pipelines like `{{.Input | quote}}`).
4. Defaults applied in-place: `MaxConcurrent <= 0` -> `1`; `TmpDir == ""` -> `"/tmp/teleconvert"`.

### 4.4 Local Address Classification (`IsLocalAddress`)

`IsLocalAddress(addr)` trims whitespace, lowercases, and returns `true` for:
- Exact loopback hosts: `"localhost"`, `"127.0.0.1"`, `"::1"`, `"[::1]"`.
- Host+port forms parsed via `net.SplitHostPort` (e.g., `"localhost:22"`, `"127.0.0.1:2222"`, `"[::1]:22"`).
- Unbracketed `"::1:<port>"` prefix (e.g., `"::1:22"`).

All other addresses route to `SSHWorker`.

### 4.5 Atomic Config Persistence (`Save`)

`Save(path, cfg)` validates `cfg`, dumps YAML (`indent=2`, `lineWidth=-1`), creates parent directories (`0o755`), writes `<path>.tmp` (`0o644`), and atomically replaces `<path>` via `os.Rename`. If `os.Rename` fails, `<path>.tmp` is removed before returning the error.

---

## 5. Input Discovery & Output Mapping (`internal/discovery`)

### 5.1 Supported Video Extensions

Case-insensitive match against `filepath.Ext`:

`.mp4`, `.mkv`, `.mov`, `.avi`, `.wmv`, `.webm`, `.m4v`, `.flv`, `.mpg`, `.mpeg`, `.ts`

### 5.2 Path Normalization & Mapping Rules

`Discover(inputPath, outputDir, outputExt)` resolves `inputPath` via `filepath.Abs`, normalizes `outputExt` (default `".mp4"`, prepending `.` if missing), and resolves non-empty `outputDir` via `filepath.Abs` so relative paths (`./out`) and trailing slashes (`/path/out/`) compare accurately.

| Input Mode | `-output-dir` | Mapped Output Path | Notes |
|---|---|---|---|
| Single file `/a/b/clip.mov` | `""` | `/a/b/converted/clip.<ext>` | Matches directory default; avoids source overwrite |
| Single file `/a/b/clip.mov` | `/out` | `/out/clip.<ext>` | Output placed directly inside `/out` |
| Directory `/src` | `""` | `<fileDir>/converted/<stem>.<ext>` | Recursive walk; per-directory `converted/` folder |
| Directory `/src` | `/out` | `/out/<relDir>/<stem>.<ext>` | Preserves relative directory hierarchy from `/src` |

### 5.3 Exclusion & Safety Rules

1. **Explicit Output Directory Skip:** When `-output-dir` is given during a directory walk, if `path == outputDir && path != inputDir`, `filepath.SkipDir` skips re-discovering previously converted outputs. Setting `-output-dir` equal to `-input` still walks `-input` (allowing format conversion like `.avi` -> `.mkv`), while rejecting any file whose output equals its input.
2. **Managed `converted/` Directory Skip:** Any subdirectory named `converted` is skipped during recursive discovery **only if** its parent directory contains a sibling `.teleconvert_status.json` file. Source directories coincidentally named `converted` without a sibling ledger are still walked.
3. **In-Place Overwrite Rejection:** If `outPath == inputPath` (in either single-file or directory mode), `Discover` returns an explicit overwrite error before creating directories.
4. **Output Filename Collision Rejection:** If two source files in the same directory map to the same output path (e.g., `movie.mp4` and `movie.avi` both targeting `movie.mkv`), `Discover` aborts with an error naming both inputs and the colliding output.
5. **Deferred Directory Creation:** During directory discovery, output parent directories (`os.MkdirAll(..., 0o755)`) are created **only after** the entire `filepath.WalkDir` passes overwrite and collision validation.

---

## 6. Persistent Ledger & Crash Recovery (`internal/ledger`)

### 6.1 Per-Source-Directory Routing

`ledger.Router` manages one `.teleconvert_status.json` file per unique `filepath.Dir(job.InputPath)`. Ledgers are always stored beside source files, never inside `converted/` subdirectories or a shared root file.

### 6.2 File Format (`State` & `Entry`)

```json
{
  "version": 1,
  "jobs": {
    "/media/season1/ep1.mkv": {
      "status": "done",
      "worker_node": "workstation-01",
      "updated_at": "2026-12-09T14:30:00Z"
    },
    "/media/season1/ep2.mkv": {
      "status": "pending",
      "updated_at": "2026-12-09T14:31:10Z",
      "last_error": "interrupted"
    }
  }
}
```

### 6.3 Job Status Lifecycle & Recovery

```mermaid
stateDiagram-v2
    [*] --> pending : "InitJobs (new entry)"
    pending --> transferring : "executeJob starts"
    transferring --> working : "StartCommand succeeds"
    working --> done : "Download + rename + optional delete succeed"
    working --> failed : "DeleteSource fails after output rename"
    transferring --> pending : "Error or interrupt"
    working --> pending : "Error, non-zero exit, or interrupt"
    transferring --> pending : "InitJobs crash recovery on restart"
    working --> pending : "InitJobs crash recovery on restart"
    failed --> transferring : "Retry on next run"
```

- On startup, `InitJobs` registers unseen paths as `pending` and resets any stale `working` or `transferring` entries left by an unclean crash back to `pending` (clearing `worker_node` and `last_error`).
- Jobs already marked `done` are skipped by the orchestrator on subsequent runs.
- Every `Ledger` mutation is protected by a per-ledger `sync.Mutex` and written atomically via `<path>.tmp` + `os.Rename`.

---

## 7. Worker Execution Protocol (`internal/worker`)

### 7.1 `Worker` Interface Contract

Defined in `internal/worker/worker.go` (14 methods):

```go
type Worker interface {
    Node() config.Node
    Heartbeat(ctx context.Context) error
    CheckCommand(ctx context.Context, cmd string) error
    EnsureDir(ctx context.Context, dir string) error
    ReadPID(ctx context.Context, pidFile string) (int, error)
    IsProcessRunning(ctx context.Context, pid int) (bool, error)
    UploadAtomic(ctx context.Context, localPath, remoteFinalPath string) (remotePartPath string, err error)
    MD5(ctx context.Context, path string) (string, error)
    StartCommand(ctx context.Context, command, pidFile, exitFile, stderrLog string) (int, error)
    WaitForExit(ctx context.Context, pid int, exitFile, stderrLog string, pollInterval time.Duration, stderrSink io.Writer) (int, error)
    FileExistsNonZero(ctx context.Context, path string) (bool, error)
    Download(ctx context.Context, remotePath, localPath string) error
    Remove(ctx context.Context, paths ...string) error
    SignalTERM(ctx context.Context, pid int) error
}
```

### 7.2 Deterministic Paths & Command Rendering

- **Job Hash ID:** `jobIDFromPath(inputPath)` computes `"teleconvert-" + hex(sha256(inputPath)[:16])` (44 characters, no path separators).
- **Remote Staging Paths (`remoteJobPaths`):**
  - Input: `<TmpDir>/<jobID>.input<safeExt>`
  - Output: `<TmpDir>/<jobID>.output<safeExt>`
  - `safeRemoteExtension` permits only lowercase alphanumeric extensions up to 16 characters; non-conforming extensions are omitted.
- **Per-Slot Control Files (`buildSlots`):**
  - `<TmpDir>/teleconvert.<slotIdx>.pid`
  - `<TmpDir>/teleconvert.<slotIdx>.exit`
  - `<TmpDir>/teleconvert.<slotIdx>.stderr.log`
- **Template Rendering (`renderCommand`):** Pre-quotes `Input` and `Output` using POSIX single-quote `shellQuote` (`'...'`, escaping `'` as `'"'"'`) before executing `text/template`. Templates must **not** wrap `{{.Input}}` or `{{.Output}}` in extra quotes.

### 7.3 `LocalWorker` Semantics (`internal/worker/local.go`)

- **Direct Input Access:** Orchestrator passes `job.InputPath` directly as `remoteInput`; no staging copy or MD5 verification is executed for local nodes. Temporary encoded output still targets `TmpDir`.
- **Process Group Isolation (`StartCommand`):** Checks `ctx.Err()`, creates parent dirs, removes stale `.pid`/`.exit` files, opens `stderrLog` (`O_CREATE|O_WRONLY|O_TRUNC`), runs `sh -c "<cmd>\nec=$?; echo $ec > <exitFile>; exit $ec"` with `SysProcAttr{Setsid: true}`, writes PID to `pidFile`, closes parent log FD, and spawns a background reaper goroutine (`cmd.Wait()`) to prevent zombie processes.
- **Process Group Termination (`SignalTERM`):** Sends `SIGTERM` to `-pid` (falling back to `pid` on `ESRCH`), ignores `ESRCH`, polls at 50ms intervals for up to 5 seconds (breaking early on `ctx.Done()`), and escalates to `SIGKILL` on `-pid` and `pid` if still alive.
- **Polling & Log Streaming (`WaitForExit`):** Defaults `pollInterval <= 0` to `2s`, checks `ctx.Err()` on every loop iteration, incrementally streams `stderrLog` bytes via `streamNewLog`, and parses exit status from `exitFile` after exit.
- **Atomic Upload Cleanup (`UploadAtomic`):** Removes `<dst>.part` if `copyFile` or `os.Rename` fails.

### 7.4 `SSHWorker` Semantics (`internal/worker/ssh.go`)

- **SSH Connection (`connect`):** Reads private key file (`ssh.ParsePrivateKey`), parses host/port via `splitSSHAddress` (supporting hostnames, IPv4, bare IPv6, bracketed `[IPv6]`, and `[IPv6]:port`, defaulting port to `22`), dials TCP with a 10s timeout, and performs SSH handshake (`ssh.InsecureIgnoreHostKey()`, 10s timeout).
- **Synchronized Command Runner (`run`):** Executes `sh -c <quotedCommand>` over a new SSH session using a mutex-protected `lockedBuffer` shared by `sess.Stdout` and `sess.Stderr` to prevent data races. Canceling `ctx` closes the SSH session and returns `ctx.Err()`.
- **Command Probing (`CheckCommand`):** Uses POSIX `command -v <cmd> >/dev/null 2>&1`.
- **File Transfers (`UploadAtomic` & `Download`):** Uses `rsync -avz -s -e "ssh [-i '<key>'] -p <port> -o StrictHostKeyChecking=no"`. Flag `-s` (`--secluded-args`) preserves spaces and special characters in remote paths; IPv6 hosts are bracketed as `user@[host]:path`. Uploads target `<remoteFinal>.part` and promote atomically via `mv`.
- **Remote Process Launch (`StartCommand`):** Runs `set -e; rm -f <pid> <exit>; nohup setsid sh -c '<cmd>\nec=$?; echo $ec > <exit>; exit $ec' ><log> 2>&1 </dev/null & pid=$!; echo $pid > <pid>`, then verifies `ReadPID > 0`.
- **Log Streaming & Exit (`WaitForExit`):** Polls `kill -0 <pid>` and streams appended log bytes via `tail -c +<offset+1> <log>`; guards `pollInterval <= 0` (`2s`), checks `ctx.Err()` every tick, and propagates `runner` errors when reading `exitFile`.
- **Remote Process-Group Termination (`SignalTERM`):** Sends `kill -TERM -- -<pid> || kill -TERM <pid>`, waits up to 5 seconds (`50 * 0.1s`), then sends `kill -KILL -- -<pid>`.

---

## 8. Orchestrator Scheduling, Lifecycle & Shutdown (`internal/orchestrator`)

### 8.1 Slot Construction (`buildSlots`)

For each node in config order:
1. If `--local` is enabled and `!config.IsLocalAddress(node.Address)`, skip node.
2. For remote nodes, verify non-empty `user` and `ssh_key` (skip with log if missing).
3. Run `w.Heartbeat(setupCtx)` (skip on error).
4. Extract leading executable token via `extractExecutable(node.Command)` (skipping leading unquoted `KEY=VALUE` assignments and unquoting single/double-quoted paths) and verify via `w.CheckCommand(setupCtx, cmdName)`.
5. For `i := 0 .. node.MaxConcurrent-1`, inspect `teleconvert.<i>.pid`; if `ReadPID` returns `> 0` and `IsProcessRunning` is `true`, skip that busy slot; otherwise register slot `<node.Name>#<i>`.

Signal (`SIGINT`, `SIGTERM`) and dashboard quit (`<-o.ui.Quit()`) watchers are active during `buildSlots` via a cancelable `setupCtx`, aborting startup cleanly before returning.

### 8.2 Remote Job Execution Sequence

```mermaid
sequenceDiagram
    participant O as "Orchestrator"
    participant L as "Ledger"
    participant W as "Worker (SSH)"
    O->>L: "Set(transferring)"
    O->>W: "EnsureDir(TmpDir)"
    O->>W: "UploadAtomic(src, remoteInput)"
    O->>W: "MD5(remoteInput) vs local MD5"
    O->>W: "StartCommand(cmd, pid, exit, log)"
    O->>L: "Set(working)"
    loop "Poll until exited or ctx canceled"
        O->>W: "WaitForExit (stream log + IsProcessRunning)"
    end
    O->>W: "FileExistsNonZero(remoteOutput)"
    O->>W: "Download(remoteOutput, OutputPath.tmp)"
    O->>O: "os.Rename(.tmp -> OutputPath)"
    opt "-delete-source enabled"
        O->>O: "os.Remove(InputPath)"
    end
    O->>L: "Set(done)"
    O->>W: "Remove(remote temp files)"
```

### 8.3 Concurrency, Failure Semantics & Clean Shutdown

- **Worker Pool Loop:** Dispatches `pending` jobs to `freeSlots` (`go o.runJob(...)`) as long as `runCtx.Err() == nil`, and listens on `<-o.ui.Retry()` to append failed jobs (`requeueFailed`) to the end of `pending` mid-run.
- **Failure Propagation & Retry:** Tracks `failedJobs` (preserving order) and `firstErr`.
  - When `ContinueOnErr` is `false`, the first job failure triggers `stopAndDrain()` and `Run` returns `job failed: <err>`.
  - When `ContinueOnErr` is `true`, remaining jobs finish; if any jobs failed and the session is interactive (`canPrompt()`), `waitForFailedAction` waits for either `<-o.ui.Retry()` (re-queueing failed jobs to the end of `pending`, resetting their ledger status to `pending`, decrementing dashboard failed count via `RetryQueued`, and resuming the dispatch loop) or `q`/`Ctrl-C`/`SIGTERM` (returning `<failedCount> of <total> jobs failed: <firstErr>`). Non-interactive runs return the error immediately.
- **Interruption (`SIGINT`, `SIGTERM`, `q`, or parent `ctx` cancel):**
  1. `stopAndDrain()` cancels `runCtx` first so in-flight workers abort transfers/waits and never finalize outputs (`os.Rename`) or delete sources (`-delete-source`).
  2. Executes `cleanKill` with a 15s bounded `context.Background()` timeout: signals active PIDs (`SignalTERM`), removes remote temp files and non-empty `OutputPath + ".tmp"` (even if PID recovery is `0`), and resets ledger entries to `pending` (`"interrupted"`).
  3. Drains every remaining `inFlight` goroutine from `results` before returning from `Run` and closing `ui.Dashboard`.
- **Race Prevention After Exit:** Immediately after `WaitForExit` finishes, `executeJob` deletes `job.InputPath` from the `active` map so `cleanKill` cannot signal a dead/reused PID or overwrite a completed `done` status.
- **Post-Completion Dismissal:** Interactive TTY runs keep the dashboard open until `q`, `Ctrl-C`, `SIGTERM`, or `ctx.Done()`. Non-interactive runs return immediately.

---

## 9. Terminal Dashboard (TUI) Specification (`internal/tui`)

### 9.1 Mode Detection & Lifecycle

- **Interactive Activation:** Enabled when both `out` and `in` are `*os.File` terminals (`term.IsTerminal`). `Start()` switches stdin into raw mode (`term.MakeRaw`), enters alternate screen (`\x1b[?1049h`), hides the cursor (`\x1b[?25l`), enables X10/SGR mouse reporting (`\x1b[?1000h\x1b[?1006h`), and launches `readKeys` and `renderLoop`. If `MakeRaw` fails, it falls back cleanly to non-interactive mode.
- **Differential Synchronized Rendering:** `renderLoop` renders immediately on startup, on 250ms ticks, and on demand via a buffered `redraw` channel. `writeChangedRows` wraps updates in synchronized output markers (`\x1b[?2026h` ... `\x1b[?2026l`), clears only on terminal resize (`\x1b[2J`), and emits cursor-addressed row updates (`\x1b[<row>;1H...`) only for rows whose rendered content changed.
- **Idempotent Shutdown (`Close`):** Guarded by `closeOnce` and `stopOnce`. Waits for `renderWG`, renders a final frame, disables mouse tracking (`\x1b[?1006l\x1b[?1000l`), restores cursor visibility and main screen buffer (`\x1b[?25h\x1b[?1049l`), and restores `term.State` only if `started && interactive`.
- **Non-Interactive Mode:** `Event` writes messages and `workerWriter.Write` writes line-buffered `[slot] <line>\n` under `d.mu` (preventing concurrent write races), flushing any trailing unterminated partial line in `JobFinished`.

### 9.2 Layout, Viewport Scrolling & Scrollback

Minimum terminal dimensions to render: `width >= 40`, `height >= 14`.

- **Header Action Button & Hitboxes:** Row 1 displays title, dynamic progress bar, stats, and a clickable `[r] Retry failed (N)` / `[r] Retry` button (`buttonRegion`, highlighted when `failed > 0`, dimmed otherwise). Every render updates `dashboardLayout` (`workers`, `events`, `output` `paneRegion` coordinates and `retryButton` bounds) for mouse hit-testing.
- **Vertical Partitioning:** Reserves 1 title row, 1 footer row, and 6 panel border rows (`contentRows = height - 8`).
  - `workerRows = min(max(2, len(workers)), max(2, contentRows/3))`
  - `eventRows = max(2, (contentRows - workerRows)/2)`
  - `outputRows = max(2, contentRows - workerRows - eventRows)`
- **Worker Viewport Scrolling:** Tracks `workerOffset` so `selected` stays visible when changing selection (`workerOffsetPinned == false`), while letting mouse wheel or focused Workers scrolling pin `workerOffset` freely without snapping back; when `len(workers) > workerRows`, the Workers panel header displays `[start-end/total]`.
- **Events & Encoder Log Scrollback:** Events and per-worker encoder lines are capped at `maxLogLines = 500`. Both **Teleconvert output** (`eventScroll`) and per-worker **Encoder output** (`w.scroll`) maintain anchored scrollback positions when scrolled up (`scroll > 0`), re-clamp on terminal resize, and highlight the active focused panel title (`focusedPane`).

### 9.3 Progress Telemetry & Worker Status Display

| Signal / Pattern | Matched Output | Bar / Percentage Behavior | Persisted to Scrollback? |
|---|---|---|---|
| HandBrake task | `Encoding: task <t> of <n> ... <p>%` | `((t - 1) + p/100) / n * 100` | Filtered (transient) |
| Generic encoding % | `Encoding` + `<p>%` | `clamp(p)` | Filtered (transient) |
| FFmpeg duration | `Duration: HH:MM:SS.ff` | Sets `w.duration` (seconds) | Preserved |
| FFmpeg time | `time=HH:MM:SS.ff` or `out_time=...` | `clockSeconds / w.duration * 100` | Filtered (transient) |
| FFmpeg out_time us/ms | `out_time_us=<n>` / `out_time_ms=<n>` | `(micros / 1e6) / w.duration * 100` | Filtered (transient) |
| FFmpeg/HandBrake status | `^(frame\|fps\|bitrate\|...)=` or `^(Encoding\|Scanning\|Muxing):.*%` | Keeps state | Filtered (transient) |
| Worker `idle` | — | Blank bar + blank `%` (no animation) | — |
| Worker active (unknown %) | `preparing`/`uploading`/`verifying`/`starting`/`encoding` | Animated bouncing `activityBar` + `--.-%` | — |
| Worker `failed` (unknown %) | — | Static empty bar + `--.-%` | — |
| `etaLabel` | Active `"encoding"` with `0 < progress < 100` | `elapsed * (100 - progress) / progress` (suppressed when `idle`, `downloading`, `done`, or `failed`) | — |

### 9.4 Untrusted Text Sanitization & Width Calculation

- **Escape Sequence Stripping:** `stripANSI` removes OSC (`\x1b]...\x07` / `\x1b\\`), DCS/PM/APC (`\x1b[PX^_]...\x1b\\`), CSI (`\x1b[...`), C1 CSI (`\u009b...`), 2/3-byte ESC sequences, and bare `\x1b`. `sanitizeUntrusted` strips all ANSI/ESC and C0/C1/DEL control chars (`\t` becomes `' '`), applied to worker IDs, stage names, filenames, event messages, and encoder log lines.
- **Border-Safe Styled Rows:** `sanitizeDisplayLine` preserves only valid SGR color/style sequences (`\x1b\[[0-9;]*m`, such as selection highlight `\x1b[7m>\x1b[0m`) outside OSC/DCS blocks.
- **Cell-Width & SGR-Preserving Truncation:** `runeWidth` returns `0` for zero-width/combining runes, `2` for East Asian Wide / Fullwidth / CJK / Emoji ranges, and `1` otherwise. `truncateStyled` truncates by display cell budget while copying SGR escapes intact and appending `\x1b[0m` if truncated mid-style. `wrapLine` wraps event log lines by display cell width with a 10-space continuation indent aligned under `HH:MM:SS  `.

### 9.5 Keyboard & Mouse Input Bindings

`readKeys` buffers split multi-byte escape sequences across terminal reads, and `handleKeyInput` / `handleEscapeSequence` / `handleMouseEventLocked` process batched keyboard inputs, CSI/SS3 sequences, SGR mouse (`\x1b[<Cb;Cx;CyM`/`m`), and legacy X10 mouse (`\x1b[M` + 3 raw payload bytes):

| Input | Action |
|---|---|
| Left-click `[r] Retry failed` (Row 1) | Re-queue failed jobs to the end of the queue (when `failed > 0`) |
| Left-click Workers panel / row | Focus Workers pane and select the clicked slot (`workerOffset + rowOffset`) |
| Left-click Events / Output panel | Focus `Teleconvert output` or `Encoder output` pane for keyboard scrolling |
| Mouse wheel up / down | Scroll whichever pane (`Workers`, `Teleconvert output`, or `Encoder output`) contains the cursor (`mouseScrollStep = 3` for logs, `1` row for Workers) |
| `↓`, `j`, `Tab`, `\x1bOB` | Select next worker slot (wraps, unpins viewport) |
| `↑`, `k`, `Shift-Tab` (`\x1b[Z`), `\x1bOA` | Select previous worker slot (wraps, unpins viewport) |
| `1`–`9` | Select worker slot `1`–`9` directly (if registered) |
| `Page Up`, `u` | Scroll focused pane up (older) |
| `Page Down`, `d` | Scroll focused pane down (newer) |
| `g`, `Home`, `\x1bOH` | Jump to oldest buffered output (or top of Workers) in focused pane |
| `G`, `End`, `\x1bOF` | Jump to live output (or bottom of Workers) in focused pane |
| `r`, `R` | Trigger retry of failed jobs (when `failed > 0`) |
| `q`, `Ctrl-C` (`\x03`) | Request clean shutdown (or dismiss post-completion dashboard) |

---

## 10. Build, Packaging, Release & Security Posture

### 10.1 Dependencies (`go.mod`)

- `go 1.27.1`
- `go.yaml.in/yaml/v4 v4.0.0-rc.6`
- `golang.org/x/crypto v0.57.0`
- `golang.org/x/term v0.46.0`
- `github.com/pkg/sftp v1.13.11` (indirect/helper present in `ssh.go`; transfers use `rsync`)

### 10.2 Release Matrix (`dist.sh` & `.github/workflows/build.yml`)

`dist.sh` cross-compiles with `CGO_ENABLED=0` and `-trimpath -ldflags="-s -w -X main.version=v${VERSION}"`:

| Platform | Artifacts Produced in `dist/` | Tooling |
|---|---|---|
| `linux/amd64` | `.tar.gz`, `.deb`, `.rpm`, `.pkg.tar.zst`, `.AppImage` | `go build`, `tar`, `nfpm` (`v2.43.3`), `appimagetool-x86_64.AppImage` + `runtime-x86_64` |
| `linux/arm64` | `.tar.gz`, `.deb`, `.rpm`, `.pkg.tar.zst`, `.AppImage` | `go build`, `tar`, `nfpm` (`v2.43.3`), `appimagetool-x86_64.AppImage` + `runtime-aarch64` |
| `darwin/amd64` | `.tar.gz` | `go build`, `tar` |
| `darwin/arm64` | `.tar.gz` | `go build`, `tar` |
| All | `checksums.txt` | `sha256sum` across all produced artifacts |

**AppImage Packaging (`AppDir`):**
- Stages `usr/bin/teleconvert`, `usr/share/teleconvert/example-config.yaml`, `packaging/teleconvert.desktop`, `packaging/teleconvert.svg`, `.DirIcon` -> `teleconvert.svg`, and `AppRun`.
- `AppRun` restores the caller's original working directory (`$OWD`) before `exec "$HERE/usr/bin/teleconvert" "$@"` so relative `-input`, `-output-dir`, and `-config` arguments work seamlessly.
- CI runs `appimagetool` with `APPIMAGE_EXTRACT_AND_RUN=1 --no-appstream --runtime-file ...` (no FUSE required on `ubuntu-latest`), validates architectures via `file`, executes `./dist/teleconvert_linux_amd64.AppImage -version`, and verifies `sha256sum -c checksums.txt`.

### 10.3 Security & Trust Boundaries

- **Trusted Network SSH Model:** Both `SSHWorker` (`ssh.InsecureIgnoreHostKey()`) and `rsync` (`-o StrictHostKeyChecking=no`) skip SSH host-key verification. `teleconvert` assumes workers reside on trusted LAN/private networks (or WireGuard/Tailscale tunnels) and authenticates solely via private SSH keys.
- **Shell Injection Prevention:** All filenames, temp paths, log paths, PID files, and SSH key paths passed to shell commands or `rsync -e` are quoted via `shellQuote` or passed as direct `exec.Command` arguments; `rsync` uses `-s` (`--secluded-args`) to avoid remote shell splitting.
- **Terminal Escape Isolation:** Untrusted media filenames and remote encoder output cannot inject cursor movement, title changes (OSC), or terminal resets into the dashboard.
