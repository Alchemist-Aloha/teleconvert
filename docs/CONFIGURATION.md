# Teleconvert Configuration Guide

`teleconvert` reads worker definitions from a YAML file (default `~/.config/teleconvert/teleconvert.yaml`) and validates all nodes before starting any conversions.

---

## Managing Config via CLI

You can inspect or edit worker definitions without hand-editing YAML:

```bash
# List configured nodes
teleconvert config list

# Add a remote SSH node
teleconvert config add \
  -name workstation-01 \
  -address 192.168.1.100:22 \
  -user media \
  -ssh-key ~/.ssh/id_ed25519 \
  -max-concurrent 2 \
  -command 'HandBrakeCLI -i {{.Input}} -o {{.Output}} -e x265 -q 24 -O'

# Update only selected fields on an existing node
teleconvert config set -name workstation-01 -max-concurrent 4

# Remove a node (cannot remove the last remaining node)
teleconvert config remove -name workstation-01
```

Pass `-config /path/to/teleconvert.yaml` to any `teleconvert config` subcommand to target a non-default file. Note that saving rewrites the YAML file atomically, so manual YAML comments are not preserved.

---

## YAML Schema Reference

```yaml
nodes:
  - name: "remote-x265"
    address: "192.168.1.100:22"
    user: "user"
    ssh_key: "~/.ssh/id_rsa"
    max_concurrent: 2
    command: "HandBrakeCLI -i {{.Input}} -o {{.Output}} -e x265 -q 27.0 -f mkv -O"
    tmp_dir: "/tmp/teleconvert"

  - name: "local-encoder"
    address: "localhost"
    max_concurrent: 1
    command: "ffmpeg -i {{.Input}} -c:v libx265 -crf 22 -c:a copy {{.Output}}"
    tmp_dir: "/tmp/teleconvert"
```

### Node Fields

| Field | Required | Default | Description |
|---|---|---|---|
| `name` | Yes | — | Unique identifier displayed in the dashboard and ledger |
| `address` | Yes | — | Hostname or IP (`host`, `host:port`, `[ipv6]:port`, or loopback for local mode) |
| `user` | Remote only | `""` | SSH login username (ignored for local addresses) |
| `ssh_key` | Remote only | `""` | Path to unencrypted private SSH key (`~/` expanded on load) |
| `max_concurrent` | No | `1` | Maximum parallel job slots assigned to this node (`<= 0` defaults to `1`) |
| `command` | Yes | — | Go `text/template` command containing `{{.Input}}` and `{{.Output}}` |
| `tmp_dir` | No | `"/tmp/teleconvert"` | Working directory for temporary staging/output/PID/log files |

---

## Local vs. Remote Node Detection

`config.IsLocalAddress` treats the following addresses (with or without a port) as local workers (`LocalWorker`):

- `localhost`, `localhost:<port>`
- `127.0.0.1`, `127.0.0.1:<port>`
- `::1`, `[::1]`, `[::1]:<port>`, `::1:<port>`

Local workers read source files directly from `-input` (no staging copy or transfer MD5) and write temporary encoded files inside `tmp_dir` before atomic placement at the destination.

For remote addresses, `SSHWorker` defaults port to `22` when omitted and accepts IPv4, hostnames, bare IPv6 (`2001:db8::1`), and bracketed IPv6 (`[2001:db8::1]:2222`).

---

## Remote Worker Prerequisites

Each remote SSH node must satisfy:

1. **Key-based SSH access:** Passwordless public-key authentication using an unencrypted private key readable by `teleconvert` (`ssh.ParsePrivateKey`).
2. **Tools on default `PATH`:** `sh`, `rsync`, `md5sum`, `tail`, and the encoder executable referenced in `command` (checked via POSIX `command -v`).
3. **Writable `tmp_dir`:** Sufficient free disk space in `tmp_dir` to hold both the uploaded input video and the transcoded output file for `max_concurrent` active jobs simultaneously.
4. **Local `rsync`:** The orchestrator machine must also have `rsync` and `ssh` installed for remote file transfers.

---

## Command Template Recipes

`teleconvert` pre-quotes `{{.Input}}` and `{{.Output}}` with POSIX single-quoting before rendering `command`.

> [!IMPORTANT]
> Do **not** wrap `{{.Input}}` or `{{.Output}}` in quotes inside your YAML `command` template (for example, write `-i {{.Input}}`, not `-i "{{.Input}}"`). Adding extra quotes turns the literal single quotes into part of the filename.

### HandBrakeCLI (1080p x265 MKV)

```yaml
command: "HandBrakeCLI -i {{.Input}} -o {{.Output}} -e x265 -q 27.0 -a 1 -E fdk_aac -B 160 -6 stereo -f mkv --deinterlace -w 1920 -l 1080 -O"
```

### FFmpeg Software x265

```yaml
command: "ffmpeg -y -i {{.Input}} -c:v libx265 -crf 22 -preset medium -c:a aac -b:a 160k {{.Output}}"
```

### FFmpeg with Leading Environment Variables (e.g., GPU Selection)

`buildSlots` skips leading `KEY=VALUE` assignments before probing the executable via `command -v`:

```yaml
command: "CUDA_VISIBLE_DEVICES=0 ffmpeg -y -i {{.Input}} -c:v hevc_nvenc -cq 24 -c:a copy {{.Output}}"
```

### Quoted Encoder Path Containing Spaces

```yaml
command: "'/opt/my encoders/ffmpeg' -y -i {{.Input}} -c:v libx264 -crf 20 {{.Output}}"
```

---

## Output Path & Flag Interaction

- **Default output path:** `<sourceDir>/converted/<name><-output-ext>` for both single-file and recursive directory inputs.
- **Explicit `-output-dir`:** Preserves the relative subdirectory tree under `-output-dir` for directory inputs; places the single file inside `-output-dir` for single-file inputs.
- **`-local`:** Skips all remote SSH nodes even if defined in `teleconvert.yaml`.
- **`-delete-source`:** Removes the input file **only after** encoding, remote download, and atomic rename to the final output path all succeed without interruption.
