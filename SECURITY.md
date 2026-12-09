# Security Policy

## Supported Versions

Security fixes apply to the latest release series on `main`:

| Version | Supported |
|---|---|
| `v1.2.x` / `main` | Yes |
| `< v1.2.0` | No |

---

## Security & Trust Model

`teleconvert` is designed to orchestrate video encoding across machines on a **trusted private network** (LAN, WireGuard, Tailscale, etc.). Operators should be aware of the following boundaries:

1. **SSH Host-Key Verification:**
   - `SSHWorker.connect` uses `ssh.InsecureIgnoreHostKey()`, and `rsync` transfers pass `-o StrictHostKeyChecking=no`.
   - Do **not** run `teleconvert` against untrusted hosts or over untrusted public networks without an authenticated tunnel (such as WireGuard or an SSH jump host).
2. **SSH Authentication:**
   - Only private-key authentication via `ssh_key` is supported (`ssh.ParsePrivateKey`). Store private keys with strict permissions (`chmod 600`).
3. **Command & Path Quoting:**
   - `{{.Input}}` and `{{.Output}}` are automatically POSIX-single-quoted (`shellQuote`) before command template substitution.
   - Remote `rsync` transfers use `-s` (`--secluded-args`) and single-quoted SSH identity paths to prevent shell splitting on filenames containing spaces or special characters.
   - Note that `node.Command` in `teleconvert.yaml` is executed as a shell template on configured workers and is therefore treated as trusted operator input.
4. **Terminal Output Isolation:**
   - Untrusted filenames and remote encoder output are sanitized (`stripANSI`, `sanitizeUntrusted`, `sanitizeDisplayLine`) before TUI rendering to strip OSC, DCS, C1, non-SGR CSI, and C0 control sequences.
5. **Data Safety:**
   - Remote uploads use `.part` staging + atomic `mv` + MD5 checksum comparison; local downloads stage to `<output>.tmp` before `os.Rename`.
   - Source files are never deleted unless `-delete-source` is explicitly set and conversion + finalization succeed without interruption.

---

## Reporting a Vulnerability

If you discover a security vulnerability in `teleconvert`:

- **Do not** open a public GitHub issue with exploit details.
- Report the issue privately using **GitHub Security Advisories** on the repository (`https://github.com/Alchemist-Aloha/teleconvert/security/advisories/new`).
- Include steps to reproduce, affected versions/configurations, and potential impact. We will acknowledge receipt and coordinate a fix before public disclosure.
