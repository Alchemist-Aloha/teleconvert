# Teleconvert Troubleshooting Guide

Common setup, runtime, and packaging issues along with concrete diagnostics and fixes.

---

## SSH & Remote Worker Issues

### `Skip node <name>: heartbeat failed`

- **Cause:** `teleconvert` could not connect via TCP/SSH or run `ls /tmp >/dev/null` on the remote host within the 10-second timeout.
- **Checks:**
  - Verify `address` (`host:port`), `user`, and `ssh_key` in your config (`teleconvert config list`).
  - Confirm the SSH private key is **unencrypted** (no passphrase); `golang.org/x/crypto/ssh` `ParsePrivateKey` does not prompt for passphrases.
  - Test manually with `ssh -i <ssh_key> -p <port> <user>@<host> 'ls /tmp'`.

### `Skip node <name>: command "<bin>" not found`

- **Cause:** `command -v '<bin>' >/dev/null 2>&1` failed in a non-interactive `sh -c` SSH session.
- **Fix:** Ensure `ffmpeg` or `HandBrakeCLI` is installed in a system `PATH` directory (such as `/usr/bin` or `/usr/local/bin`), or specify the full executable path in `command` (e.g., `'/opt/bin/ffmpeg' -i {{.Input}} ...`). Note that non-interactive SSH shells often do not load `~/.bashrc` or `~/.zshrc`.

### `rsync upload failed` or `rsync download failed`

- **Cause:** `rsync` is missing on either the local orchestrator or the remote worker, `ssh_key` permissions are too open (`chmod 600 ~/.ssh/id_rsa`), or `tmp_dir` lacks disk space.
- **Check:** Run with `-verbose` (`-v`) to inspect the exact `rsync` command and captured stderr detail.

---

## Job Execution & Discovery Issues

### `Node <name> slot <i> busy with pid <pid>`

- **Cause:** `<tmp_dir>/teleconvert.<i>.pid` exists on the worker and a process with that PID is currently alive (`kill -0 <pid>` succeeds).
- **Fix:** Wait for the active encoder to finish, or if the PID belongs to an unrelated recycled process after an abrupt power loss, verify with `ps -p <pid>` and remove the stale `.pid` file in `tmp_dir`.

### `remote output ... missing or empty`

- **Cause:** The encoder exited with status `0` without writing a non-empty file to `{{.Output}}`.
- **Common mistakes:**
  - Wrapping `{{.Input}}` or `{{.Output}}` in extra quotes inside `teleconvert.yaml` (`"{{.Output}}"`), which creates a file named `'...'` literally or breaks argument parsing. Remove the quotes; `teleconvert` quotes placeholders automatically.
  - Passing `-output-ext` that conflicts with container options hardcoded in `command` (for example `-output-ext .mp4` when `HandBrakeCLI` has `-f mkv`).

### `output path ... would overwrite input file` or `output path collision`

- **Cause:**
  - Overwrite: `-output-dir` points to the source directory while `-output-ext` matches the source extension (e.g., `.mp4` -> `.mp4`). Choose a different `-output-dir` or `-output-ext`, or omit `-output-dir` to use the `converted/` subdirectory.
  - Collision: Two files in the same folder differ only by extension (e.g., `movie.mp4` and `movie.avi` both mapping to `converted/movie.mp4`). Move or convert one separately.

### Re-running or Resetting Finished Jobs

- `teleconvert` records job status beside each source file in `.teleconvert_status.json`.
- Jobs with `"status": "done"` are skipped on future runs; `"pending"` and `"failed"` jobs are retried automatically.
- To re-encode a completed directory from scratch, remove or edit the entries in `<sourceDir>/.teleconvert_status.json`.

---

## Terminal UI & AppImage Issues

### Dashboard does not appear (prints plain `[worker#0]` lines instead)

- **Cause:** Either stdout/stdin is not a TTY (e.g., piped through `tee`, CI, or non-interactive SSH), `term.MakeRaw` failed, or the terminal is smaller than `40x14` (minimum render dimensions).
- **Fix:** Run directly in an interactive terminal resized to at least 40 columns by 14 rows.

### AppImage fails with `dlopen(): error loading libfuse.so.2`

- **Cause:** Minimal Linux distributions (such as Ubuntu 24.04 or containers) often omit FUSE2 (`libfuse2`).
- **Fix:** Run the AppImage in extract-and-run mode without FUSE:
  ```bash
  APPIMAGE_EXTRACT_AND_RUN=1 ./teleconvert_linux_amd64.AppImage -version
  ```
