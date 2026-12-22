# `modalbox` — Universal Modal Devbox CLI & Proxy

[![CI](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml/badge.svg)](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A single zero-CGO static Go binary that turns auto-pausing (**$0/hr idle**) [Modal](https://modal.com) Sandboxes into permanent cloud devboxes for **Claude Desktop (Code tab SSH + SFTP)**, **Claude Code (SSH & MCP)**, **Codex Desktop**, **T3 Code (HTTPS/WSS)**, and **Cursor / VS Code Remote-SSH**.

## Highlights

- **Native OpenSSH + SFTP, Zero Open Ports:** Managed `~/.ssh/config` (`Host modalbox-*`) streams binary SSH/SFTP over Modal's exec stream into on-demand `/usr/sbin/sshd -i -e` — **0 MB idle `sshd` RAM**, zero exposed SSH ports, and optional SSH agent forwarding (`init --forward-agent` / `ssh -A`).
- **Auto-Wake, Volumes, Snapshots & Spend Visibility:** Persistent Sandboxes (`dev`, `lite`) pause natively; `gpu` Sandboxes enable `enable_exit_snapshot` and automatically recover snapshots across pauses and 5–10m idle timeouts. Attach shared Modal Volumes (`--volume`), save reusable snapshots (`modalbox snapshot` / `up --from`), bootstrap repos and `.env` files (`--repo`, `--env-file`), track active hourly spend (`modalbox ls --refresh`), and pause everything in one command (`modalbox pause --all`).
- **Fork for Parallel Agents:** `modalbox fork dev1 -n 5 --collect ./forks -- claude -p "..."` snapshots a box once, starts five clones from it, runs the command in all of them at the same time, saves what each one changed as a git patch, and pauses them at **$0/hr**.
- **Single-Port Multi-Preview HTTP/WSS Reverse Proxy + Multi-Mac Hub:** `modalbox serve` routes `<box>.localhost:4321`, `<box>-<port>.localhost:4321`, `<box>.<tailnet>.ts.net`, and `/m/<box>[:<port>]/*` with transparent wake-on-request, extra preview ports (`--port` / `modalbox ports`), O(1)-memory WebSocket streaming, Bearer auth injection, CSWSH/DNS-rebinding protection, and Hub-bridged SSH (`GET /api/v1/boxes/{name}/ssh`) so secondary laptops need **zero local Modal credentials**.
- **Built-in MCP Server & One-Command Client Setup:** `modalbox mcp` exposes `modalbox_list`, `modalbox_create`, `modalbox_wake`, `modalbox_pause`, `modalbox_exec`, `modalbox_status`, `modalbox_snapshot`, and `modalbox_rm` over stdio JSON-RPC 2.0. Run `modalbox setup <claude-desktop|claude-code|codex|cursor|all>` to wire local clients automatically.
- **Universal Devbox Image:** Ubuntu 24.04 with `claude`, `codex`, `t3`, Go, Node.js 22, Python 3, `gh`, `ripgrep`, `fd`, `tmux`, and **lazy `dockerd`** (0 MB idle RAM until first `docker` command on `dev` VM boxes).
- **Cross-Platform:** Static binaries for **macOS** (`arm64`/`amd64`), **Linux** (`amd64`/`arm64`), and **Windows** (`amd64`/`arm64`).

---

## Install

### macOS & Linux

Downloads the binary for your OS and CPU from the latest [release](https://github.com/Sethu-madhav/modalbox/releases) and verifies its SHA-256. No Go toolchain needed.

```bash
curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | bash
```

It installs to `~/.local/bin/modalbox`. To choose the directory or pin a version, pass options after `bash -s --`:

```bash
curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | bash -s -- --dir /opt/homebrew/bin --version v0.1.0
```

### Windows (PowerShell)

```powershell
irm https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.ps1 | iex
```

### With Go

```bash
go install github.com/Sethu-madhav/modalbox/cmd/modalbox@latest
```

### From Source

```bash
git clone https://github.com/Sethu-madhav/modalbox.git && cd modalbox
./scripts/install.sh   # builds with Go and installs to ~/.local/bin/modalbox (-d DIR to change)
make install           # the same via Make (PREFIX=/opt/homebrew/bin to change the directory)
make build-all         # all six darwin/linux/windows arm64+amd64 binaries + checksums.txt in ./dist/
```

On Windows, run `.\scripts\install.ps1` from the checkout.

---

## Quickstart

1. **Authenticate with Modal** (any of these sources is detected automatically):
   - `~/.modal.toml` (via `modal token set`)
   - Environment variables: `MODAL_TOKEN_ID` and `MODAL_TOKEN_SECRET`
   - macOS Keychain (`service="modalbox"` or `"modal"`)

2. **Initialize local state & `~/.ssh/config` ($0 cost):**
   ```bash
   modalbox init                  # add --forward-agent to enable SSH agent forwarding globally
   modalbox doctor
   ```

3. **Create, bootstrap, snapshot, and connect to a devbox:**
   ```bash
   # Full VM devbox with lazy Docker, persistent Modal Volume, preview ports, git repo & .env
   modalbox up dev1 --profile dev \
     --volume hf-cache:/cache \
     --port 3000,8000 \
     --repo https://github.com/org/app.git \
     --env-file ./.env.local

   # Lightweight gVisor devbox (lowest idle RAM, fastest boot)
   modalbox up fast --profile lite

   # GPU devbox on gVisor (5-10m auto-idle, auto exit-snapshot)
   modalbox up ml --profile gpu --gpu L4

   # Save a reusable snapshot and clone it into a new box (or clone directly from a box / im-...)
   modalbox snapshot dev1 --name base-v1 --note "deps installed"
   modalbox up dev2 --from base-v1

   # Inspect live status, estimated hourly spend, and preview port URLs
   modalbox ls --refresh
   modalbox ports dev1

   # Connect via SSH / SFTP (auto-wakes if paused; -A enables per-session agent forwarding)
   modalbox ssh -A dev1
   modalbox ssh dev1 -- claude
   sftp modalbox-dev1

   # Pause one or all boxes ($0/hr idle) or delete permanently
   modalbox pause dev1
   modalbox pause --all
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

## Fork a Box

`modalbox fork` snapshots one box **once**, creates N clones from that snapshot in parallel, optionally runs the same command in every clone at the same time, saves what each clone changed as a git patch, and then parks the clones at $0. It is built for running several coding agents from the same starting state.

```bash
modalbox fork dev1 -n 5 --collect ./forks --timeout 45m -- claude -p "fix the flaky test in pkg/queue"
```

That snapshots `dev1`, starts `dev1-f1` … `dev1-f5`, and runs Claude Code in each clone's repo checkout. Output streams as it arrives, with every line prefixed by its clone (`[dev1-f3] ...`). When the commands finish it writes `./forks/dev1-f1.patch` … for each clone that changed something, prints a summary table (name, sandbox, status, exit code, duration, patch), and pauses all five clones. Apply the one you like with `git apply forks/dev1-f3.patch`, or open that clone with `modalbox ssh dev1-f3`.

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-n`, `--count N` | `2` | Number of clones (1–16; every clone is a billed sandbox while it runs) |
| `--name BASE` | source box name | Clone name base: `<BASE>-f<i>` |
| `--parallel P` | `4` | Maximum concurrent creates |
| `--collect DIR` | off | Write `DIR/<clone>.patch` with everything the command changed: commits, edits, and new untracked files (ignored files excluded). Uncommitted work the source box already had is left out, so the patch applies on top of the source box as it was when forked. Requires a command. |
| `--after pause\|keep\|rm` | `pause` with a command, `keep` without | What to do with the clones afterwards. `rm` terminates them and deletes them from local state. |
| `--timeout DUR` | none | Per-clone time limit for the command (e.g. `30m`) |
| `--json` | off | Print the summary as JSON on stdout; live output and progress go to stderr |

- **Names:** clones are `<base>-f1`, `<base>-f2`, …. Names that already exist are skipped, so repeated forks never collide.
- **What a clone inherits:** the source's profile, runtime, GPU, idle and session timeouts, preview ports, services, secrets, volumes, and repo URL. Each clone gets its own auth token and your SSH key. The repository is not cloned again; it is already in the snapshot.
- **Paused sources:** a paused GPU box is forked from its pause snapshot without waking it. A paused `dev` or `lite` box must be woken first (`modalbox wake <box>`), because its stored snapshot may be older than its disk.
- **The command** runs as `dev` with `~/.modalbox_env` loaded, in the repo directory under `/home/dev/workspace` (or the workspace itself when the box has no repo). Arguments are passed through exactly as typed. Each clone sees `MODALBOX_FORK_INDEX`, `MODALBOX_FORK_COUNT`, `MODALBOX_FORK_NAME`, and `MODALBOX_FORK_SOURCE`.
- **Ctrl-C** stops waiting, still applies `--after`, and prints a `modalbox rm --force` line for any clone that may still be running.
- **Exit status** is 0 only if every clone was created, every command exited 0, and collection and `--after` succeeded.

Without a command, `fork` behaves like N × `modalbox up --from <box>` and leaves the clones running.

---

## Connecting Clients

Configure local AI & editor clients automatically with one command (preview with `--dry-run`, remove with `--uninstall`):

```bash
modalbox setup claude-desktop   # writes Claude Desktop MCP server entry
modalbox setup claude-code      # registers MCP server with Claude Code CLI
modalbox setup codex            # configures Codex MCP + SSH block
modalbox setup cursor           # ensures Cursor Remote-SSH ~/.ssh/config block
modalbox setup all              # configures all supported clients at once
```

Run `modalbox pair <name>` at any time for copy-paste snippets and preview port URLs for every client below.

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

Once connected, you can ask Claude to list, create, wake, pause, exec, snapshot, or remove boxes (e.g. *"Create a sandbox named `ml` with an L4 GPU and mount volume `hf-cache:/cache`"*), and attach Claude Desktop's **Code tab** via SSH (`Host: modalbox-ml`, `User: dev`, `Workspace: /home/dev/workspace`).

`modalbox_exec` runs commands the way an SSH login does: as user `dev`, with `/home/dev/.modalbox_env` loaded and the same `PATH`, in `/home/dev/workspace` unless you pass an absolute `workdir`. A string `command` runs with `sh -c`; an array is executed as argv, unchanged.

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
modalbox serve --tailscale        # creates, saves, and prints a hub token on first run

# Optional: run automatically at login via macOS LaunchAgent
modalbox serve --tailscale --install-launchd

# On a secondary Mac/Windows laptop (no Modal credentials needed):
modalbox init --hub https://<mac-mini>.<tailnet>.ts.net --hub-token "<hub-token>"
modalbox ls
modalbox ssh web
```

---

## Remote Access & Authentication

`modalbox serve` adds each box's own bearer token when it forwards to the box's main port, so anyone who can reach the proxy can use your boxes. It therefore treats requests from this machine differently from everyone else.

A request is **local** only if all of these hold:

- it comes from a loopback address (`127.0.0.1`, `::1`);
- it carries no forwarding header (`X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, `Forwarded`, `X-Real-Ip`, or any `Tailscale-*` header);
- its `Host` is `localhost`, `*.localhost`, or a loopback IP.

Everything else is **remote**. That covers traffic arriving through Tailscale Serve, which connects from loopback but always adds forwarding headers, and web pages on other domains that resolve to 127.0.0.1 (DNS rebinding).

| Request | Box URLs | `/api/v1/*` |
| :--- | :--- | :--- |
| Local | No credentials needed | Hub token only if one is configured |
| Remote | Hub token required | Hub token required (`GET /api/v1/health` stays open) |
| Remote, no hub token configured | `403` | `403` |

### The hub token

When serve can be reached from other machines (`--tailscale`, or an `--addr` that is not loopback) and no token is configured, `modalbox serve` creates one, saves it as `hub_token` in `~/.modalbox/config.toml`, and prints it once. `--install-launchd` does the same at install time; the LaunchAgent reads the token from `config.toml` and it is never written into the plist.

To use your own token, pass `--hub-token`, set `hub_token` in `config.toml`, or set `MODALBOX_HUB_TOKEN`. To rotate it, change it and restart `modalbox serve`; that signs out every browser.

### How clients send it

- **Another machine's `modalbox` CLI:** `modalbox init --hub <url> --hub-token <token>`. The CLI and `ssh` through the hub then send `Authorization: Bearer <token>`.
- **Browsers:** opening a box URL from another machine shows a login page at `/__modalbox/login`. Paste the hub token. modalbox sets a `modalbox_session` cookie (HttpOnly, SameSite=Lax, 30 days, Secure over HTTPS) and returns you to the page you asked for. The cookie is derived from the token and does not contain it. It works for box URLs only, never for `/api/v1/*`, and you log in once per hostname.
- **Editors, apps, and scripts** (T3 Code, curl, ...): send the token in a header on every request, including WebSocket upgrades. Use `X-Modalbox-Auth` when the app on a preview port needs its own `Authorization` header.

```bash
curl -H "Authorization: Bearer $HUB_TOKEN" https://<hub>.<tailnet>.ts.net/api/v1/boxes
curl -H "X-Modalbox-Auth: $HUB_TOKEN"      https://<hub>.<tailnet>.ts.net/m/web:3000/
```

The hub credential never reaches a box: `X-Modalbox-Auth` and the session cookie are removed (your app's other cookies are kept), `Authorization` is replaced by the box's own token on the main port, and on other ports an `Authorization` header is passed through unless it carries the hub token.

### Failed attempts

Each remote client gets 10 failed hub-token attempts per minute, counted together across the login page, the `Authorization: Bearer` / `X-Modalbox-Auth` headers, and the `modalbox_session` cookie. After that, every request from that client that presents a credential gets `429 Too Many Requests` with a `Retry-After` header until the minute is up. The credential is not checked during that time, so a correct token is refused too.

Clients are told apart by IP address: the address that Tailscale Serve (or another reverse proxy on the hub machine) reports in `X-Forwarded-For`, or the connecting address when serve listens on a non-loopback `--addr`. IPv6 clients are grouped by /64. Local requests are never limited, and requests that present no credential are not counted. A browser whose session cookie is no longer valid (for example after you rotate the token) has the cookie cleared and is sent back to the login page.

> **Do not forward the serve port at the TCP level.** `ssh -L`, `socat`, and `tailscale serve --tcp` deliver connections from loopback with no forwarding headers, so they look local and skip the token check. Use `--tailscale` or `--addr` instead.

---

## CLI Commands

| Command | Description |
| :--- | :--- |
| `modalbox init [--hub URL] [--hub-token TOK] [--forward-agent]` | Initialize `~/.modalbox`, SSH keypair, and `~/.ssh/config` block |
| `modalbox setup <claude-desktop\|claude-code\|codex\|cursor\|all> [--dry-run] [--uninstall]` | Auto-configure local AI/editor MCP and SSH integrations |
| `modalbox up <name> [--profile dev\|lite\|gpu] [--gpu TYPE] [--idle DUR] [--t3] [--secret NAME] [--volume NAME:/PATH] [--port P,...] [--from BOX\|SNAP\|im-...] [--repo URL] [--env-file PATH]` | Create or clone a devbox |
| `modalbox fork <box> [-n N] [--name BASE] [--parallel P] [--collect DIR] [--after pause\|keep\|rm] [--timeout DUR] [--json] [-- cmd...]` | Snapshot a box once, fan out N clones in parallel, optionally run a command in each and collect per-clone patches |
| `modalbox ls [--refresh] [--json]` | List boxes with `EST. RATE` spend visibility and optional live Modal refresh |
| `modalbox status <name> [--json]` | Live status refresh from Modal, volumes/ports/repo metadata, and recent events |
| `modalbox ports <name> [--json]` | Show primary & extra preview ports with proxy and direct Modal tunnel URLs |
| `modalbox snapshot <box> [--name LABEL] [--note TEXT]` / `snapshot ls [box]` / `snapshot rm <id>` | Take, list, or delete saved filesystem snapshot records |
| `modalbox ssh [-A] <name> [-- cmd...]` | Open interactive SSH (with optional `-A` agent forwarding) or run a remote command |
| `modalbox ssh-proxy <host>` | Internal OpenSSH `ProxyCommand` transport (raw stdout only) |
| `modalbox wake <name>` / `pause <name\|--all>` / `rm <name> [--force]` | Lifecycle management (`pause --all` pauses every running box to `$0/hr`) |
| `modalbox serve [--addr HOST:PORT] [--tailscale] [--install-launchd] [--hub-token TOK]` | Single-port HTTP/WSS reverse proxy (with `<box>-<port>` previews) + Hub API; remote requests need the hub token |
| `modalbox pair <name>` | Print client connection snippets and preview URLs |
| `modalbox mcp` | Run stdio JSON-RPC 2.0 MCP server (`list`, `create`, `wake`, `pause`, `exec`, `status`, `snapshot`, `rm`) |
| `modalbox doctor` | Read-only environment, auth, SSH/SFTP, and hub health check |
| `modalbox bench [--profile dev\|lite\|gpu] [--gpu TYPE] [--runs N] [--size SIZE] [--idle DUR] [--warmup] [--json]` | Time create, SSH connect, wake-on-connect, round trips, SFTP throughput, pause, and terminate on throwaway boxes |

---

## Benchmarking

`modalbox bench` measures how long the things you wait on actually take, against real Modal sandboxes. Each run creates a fresh `bench-<hex>` box, measures it, and removes it.

```bash
modalbox bench                                   # 3 runs on a lite box, 8 MiB SFTP payload
modalbox bench --profile dev --runs 5 --warmup   # VM profile; --warmup keeps a cold image build out of the first create
modalbox bench --json > bench.json               # machine-readable report (schema_version 1)
```

| Phase | What it times |
| :--- | :--- |
| `auth` | First Modal RPC, including connection setup |
| `create` | Creating the sandbox, as `modalbox up` does |
| `ssh.first` | First SSH connection to the new box |
| `ssh.connect` | A fresh, non-multiplexed SSH connection to a running box |
| `ssh.exec` | One command over an already-open ControlMaster connection |
| `ssh.rtt` | One line echoed through an open session (interactive latency) |
| `sftp.upload` / `sftp.download` | SFTP transfer of a random payload, with MiB/s; the download is SHA-256 verified |
| `pause` | `modalbox pause` |
| `wake.ssh` | A fresh SSH connection to the paused box: the wait between `ssh` and a shell after the box went idle |
| `terminate` | `modalbox rm` |

An excerpt from one default run (lite profile, on a workspace without native persistent sandboxes). It shows the shape of the output; the numbers are from one machine on one day, not a reference:

```text
  profile:      lite
  runtime:      gvisor
  sandbox:      snapshot-backed (pause snapshots, wake recreates)
  runs:         3/3 completed
  payload:      8 MiB
  multiplexing: yes (ssh ControlMaster)

PHASE                         N   MEDIAN  P90    MIN    MAX    MIB/S
create                        3   678ms   827ms  592ms  865ms
  create.persistent_rejected  3   328ms   400ms  222ms  418ms
  create.sandbox              3   369ms   431ms  350ms  447ms
ssh.first                     3   1.67s   1.76s  1.60s  1.78s
ssh.connect                   9   1.26s   1.31s  1.11s  1.32s
ssh.exec                      30  112ms   170ms  62ms   197ms
ssh.rtt                       60  32ms    36ms   16ms   122ms
sftp.upload                   3   10.2s   10.4s  6.14s  10.5s  0.79
sftp.download                 3   1.13s   1.17s  839ms  1.18s  7.06
pause                         3   2.53s   2.72s  2.45s  2.77s
wake.ssh                      3   2.00s   2.35s  1.89s  2.43s
  proxy.init                  3   30ms    30ms   30ms   30ms
  proxy.wake                  3   662ms   699ms  629ms  708ms
    ensure.poll               3   112ms   151ms  105ms  161ms
    ensure.exit_snapshot      3   48ms    52ms   47ms   53ms
    ensure.recreate           3   280ms   296ms  216ms  300ms
  proxy.exec_start            3   785ms   824ms  656ms  834ms
  proxy.first_byte            3   83ms    97ms   53ms   100ms
  ssh.session                 3   490ms   823ms  330ms  906ms
terminate                     3   984ms   1.09s  647ms  1.12s
```

Indented rows break a phase down. `proxy.*` are the steps inside `modalbox ssh-proxy` (`proxy.wake` is the wake itself, with its `ensure.*` Modal calls; `proxy.exec_start` starts `sshd` in the box), and `ssh.session` is the rest of the connection: key exchange, auth, the command, and teardown. `create.persistent_rejected` is time spent on a native persistent sandbox that Modal refused before modalbox fell back to a snapshot-backed one.

- **Cost:** the boxes are real, billed sandboxes. They are terminated and removed when the benchmark ends, fails, or is interrupted with Ctrl-C, and they carry a 5-minute idle timeout (`--idle`) as a backstop. An interrupt that lands while a box is waking waits for that wake to finish (up to 30 seconds), so the sandbox the wake starts is on record and can be removed. While a run is in progress its box is listed by `modalbox ls`, so `modalbox rm <name> --force` works if anything is ever left behind.
- **Isolation:** the benchmark uses its own SSH config, key, and `known_hosts` in a temporary directory. `~/.ssh` is not read or written.
- **Variance:** results depend on Modal's region and load at that moment, so compare medians from several runs rather than single samples.
- **Where it runs:** on the machine that holds the Modal credentials and `state.db`, not on a secondary hub client.

To trace the same `proxy.*` and `ensure.*` phases for any connection, set `MODALBOX_TIMINGS_FILE`; each `ssh-proxy` invocation appends one JSON line to that file:

```bash
MODALBOX_TIMINGS_FILE=/tmp/modalbox-trace.jsonl ssh modalbox-dev1 true
```

---

## Development & Verification

```bash
make check       # gofmt + go vet + go test -race + bash -n on all scripts
make build       # static stripped ./bin/modalbox
make build-all   # cross-compile all 6 OS/arch targets into ./dist/
make smoke       # live end-to-end Modal verification (creates, SSH, SFTP, pause, auto-resume, force-rm cleanup)
make bench       # live timing run against Modal (see Benchmarking above)
```

[CI](.github/workflows/ci.yml) runs `make check` on Linux and macOS and cross-compiles all six targets on every push and pull request.

See [NOTES.md](NOTES.md) for Modal Go SDK (`v0.12.0`) internals and architecture notes.

### Releasing

Pushing a `v*` tag runs the [release workflow](.github/workflows/release.yml), which builds all six binaries and publishes them with `checksums.txt` as a GitHub release. The install scripts download from the latest release.

```bash
git tag v0.1.0
git push origin v0.1.0
```

## License

[MIT](LICENSE)
