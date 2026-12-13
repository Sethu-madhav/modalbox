# `modalbox` — Universal Modal Devbox CLI & Proxy

A single zero-CGO static Go binary that turns auto-pausing (**$0/hr idle**) [Modal](https://modal.com) Sandboxes into permanent cloud devboxes for **Claude Desktop (Code tab SSH + SFTP)**, **Claude Code (SSH & MCP)**, **Codex Desktop**, **T3 Code (HTTPS/WSS)**, and **Cursor / VS Code Remote-SSH**.

## Highlights

- **Native OpenSSH + SFTP, Zero Open Ports:** Managed `~/.ssh/config` (`Host modalbox-*`) streams binary SSH/SFTP over Modal's exec stream into on-demand `/usr/sbin/sshd -i -e` — **0 MB idle `sshd` RAM** and zero exposed SSH ports.
- **Auto-Wake & $0 Idle:** Persistent Sandboxes (`dev`, `lite`) pause natively; `gpu` Sandboxes enable `enable_exit_snapshot` and automatically recover snapshots across both manual `pause` and 5–10m auto-idle timeouts. Cross-process file locking (`flock` / `LockFileEx`) prevents duplicate wakes when IDEs open concurrent SSH/SFTP connections.
- **Single-Port HTTP/WSS Reverse Proxy + Multi-Mac Hub:** `modalbox serve` routes `<box>.localhost:4321`, `<box>.<tailnet>.ts.net`, and `/m/<box>/*` with transparent wake-on-request, O(1)-memory WebSocket streaming, Bearer auth injection, CSWSH/DNS-rebinding protection, and Hub-bridged SSH (`GET /api/v1/boxes/{name}/ssh`) so secondary laptops need **zero local Modal credentials**.
- **Built-in MCP Server:** `modalbox mcp` exposes `modalbox_list`, `modalbox_create`, `modalbox_wake`, `modalbox_pause`, `modalbox_exec`, and `modalbox_status` over stdio JSON-RPC 2.0.
- **Universal Devbox Image:** Ubuntu 24.04 with `claude`, `codex`, `t3`, Go, Node.js 22, Python 3, `gh`, `ripgrep`, `fd`, `tmux`, and **lazy `dockerd`** (0 MB idle RAM until first `docker` command on `dev` VM boxes).
- **Cross-Platform:** Static binaries for **macOS** (`arm64`/`amd64`), **Linux** (`amd64`/`arm64`), and **Windows** (`amd64`/`arm64`).

---

## Install

### macOS & Linux

```bash
# Install to ~/.local/bin/modalbox (or pass -d /opt/homebrew/bin)
./scripts/install.sh

# Or via Make
make install                    # installs to ~/.local/bin/modalbox
PREFIX=/opt/homebrew/bin make install
```

### Windows (PowerShell)

```powershell
.\scripts\install.ps1
```

### Cross-Compile Release Binaries (All 6 Targets)

```bash
make build-all   # emits darwin/linux/windows arm64+amd64 binaries + checksums.txt in ./dist/
```

---

## Quickstart

1. **Authenticate with Modal** (any of these sources is detected automatically):
   - `~/.modal.toml` (via `modal token set`)
   - Environment variables: `MODAL_TOKEN_ID` and `MODAL_TOKEN_SECRET`
   - macOS Keychain (`service="modalbox"` or `"modal"`)

2. **Initialize local state & `~/.ssh/config` ($0 cost):**
   ```bash
   modalbox init
   modalbox doctor
   ```

3. **Create and connect to a devbox:**
   ```bash
   # Full VM devbox with lazy Docker (30m auto-idle)
   modalbox up dev1 --profile dev

   # Lightweight gVisor devbox (lowest idle RAM, fastest boot)
   modalbox up fast --profile lite

   # GPU devbox on gVisor (5-10m auto-idle, auto exit-snapshot)
   modalbox up ml --profile gpu --gpu L4

   # Connect via SSH / SFTP (auto-wakes if paused)
   modalbox ssh dev1
   modalbox ssh dev1 -- claude
   sftp modalbox-dev1

   # Pause immediately ($0/hr) or delete permanently
   modalbox pause dev1
   modalbox rm dev1
   ```

---

## Machine Profiles & Guardrails

| Profile | Runtime | Resources | Default Idle Timeout | Persistence |
| :--- | :--- | :--- | :--- | :--- |
| `dev` | `vm` | Burst above floor (`0.5` CPU / `512 MiB`) | `30m` (`1800s`) | Native Persistent Sandbox (`sx-*`) + lazy `dockerd` |
| `lite` | `gvisor` | Burst above floor (`0.25` CPU / `256 MiB`) | `30m` (`1800s`) | Native Persistent Sandbox (`sx-*`) |
| `gpu` | `gvisor` | `--gpu` required (`T4`, `L4`, `A10G`, `A100`, `H100`, `H200`, `B200`) | `10m` (enforced `5m`–`10m`) | `enable_exit_snapshot` + `SnapshotFilesystem` on pause (`gpu` + `vm` is rejected) |

---

## Connecting Clients

Run `modalbox pair <name>` at any time for copy-paste snippets for every client below.

### Claude Desktop (MCP + Code Tab SSH/SFTP)

Add `modalbox mcp` to `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS) or `%APPDATA%\Claude\claude_desktop_config.json` (Windows):

```json
{
  "mcpServers": {
    "modalbox": {
      "command": "/opt/homebrew/bin/modalbox",
      "args": ["mcp"]
    }
  }
}
```

Once connected, you can ask Claude to create/wake/pause/exec on boxes (e.g. *"Create a sandbox named `ml` with an L4 GPU"*), and attach Claude Desktop's **Code tab** via SSH (`Host: modalbox-ml`, `User: dev`, `Workspace: /home/dev/workspace`).

### Claude Code CLI

```bash
# Control devboxes via MCP from local Claude Code
claude mcp add --scope user --transport stdio modalbox -- modalbox mcp

# Or run Claude Code directly inside a devbox
modalbox ssh dev1 -- claude
```

### Codex Desktop & Cursor / VS Code Remote-SSH

```bash
# Codex Desktop app-server over SSH
ssh modalbox-dev1 -- codex app-server

# Cursor / VS Code Remote-SSH
cursor --remote ssh-remote+modalbox-dev1 /home/dev/workspace
code   --remote ssh-remote+modalbox-dev1 /home/dev/workspace
```

### T3 Code & Multi-Mac Hub (`modalbox serve`)

```bash
# On your primary Mac / always-on Mac mini:
modalbox up web --profile dev --t3
modalbox serve --tailscale --hub-token "<random-secret>"

# Optional: run automatically at login via macOS LaunchAgent
modalbox serve --tailscale --install-launchd

# On a secondary Mac/Windows laptop (no Modal credentials needed):
modalbox init --hub https://<mac-mini>.<tailnet>.ts.net --hub-token "<random-secret>"
modalbox ls
modalbox ssh web
```

---

## CLI Commands

| Command | Description |
| :--- | :--- |
| `modalbox init [--hub URL] [--hub-token TOK]` | Initialize `~/.modalbox`, SSH keypair, and `~/.ssh/config` block |
| `modalbox up <name> [--profile dev\|lite\|gpu] [--gpu TYPE] [--idle DUR] [--t3] [--secret NAME]` | Create a devbox |
| `modalbox ls [--json]` | List all boxes |
| `modalbox status <name> [--json]` | Live status refresh from Modal + recent lifecycle events |
| `modalbox ssh <name> [-- cmd...]` | Open interactive SSH or run a remote command |
| `modalbox ssh-proxy <host>` | Internal OpenSSH `ProxyCommand` transport (raw stdout only) |
| `modalbox wake <name>` / `pause <name>` / `rm <name> [--force]` | Lifecycle management |
| `modalbox serve [--addr HOST:PORT] [--tailscale] [--install-launchd] [--hub-token TOK]` | Single-port HTTP/WSS reverse proxy + Hub API |
| `modalbox pair <name>` | Print client connection snippets |
| `modalbox mcp` | Run stdio JSON-RPC 2.0 MCP server |
| `modalbox doctor` | Read-only environment, auth, SSH/SFTP, and hub health check |

---

## Development & Verification

```bash
make check       # go vet + go test -race + bash -n on all scripts
make build       # static stripped ./bin/modalbox
make build-all   # cross-compile all 6 OS/arch targets into ./dist/
make smoke       # live end-to-end Modal verification (creates, SSH, SFTP, pause, auto-resume, force-rm cleanup)
```

See [NOTES.md](NOTES.md) for Modal Go SDK (`v0.12.0`) internals and architecture notes.
