# modalbox

[![CI](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml/badge.svg)](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**modalbox** is a single-binary CLI for running parallel GPU jobs and managing pause-on-idle devboxes on [Modal](https://modal.com) Sandboxes.

Set up an environment once (over SSH or from a TOML recipe), snapshot its disk, fan the same environment out to up to 16 GPU sandboxes, copy the results back to your machine, and automatically clean everything up:

```bash
modalbox up ml --gpu L4        # 1. Start a GPU box
modalbox ssh ml                # 2. Install packages, test your script, exit
modalbox pause ml              # 3. Snapshot its disk and stop billing ($0/hr)

# 4. Run across 4 GPU sandboxes and collect outputs locally
modalbox run --from ml --gpu L4 -n 4 --collect ./out -- \
  sh -c 'python3 job.py --shard "$MODALBOX_RUN_INDEX" --of "$MODALBOX_RUN_COUNT" --out "$MODALBOX_OUTPUT"'
```

Each sandbox writes to `$MODALBOX_OUTPUT`, files arrive in `./out/<run id>/<sandbox>/`, every run's logs are saved locally, and unfinished or interrupted runs can be resumed with `modalbox run --resume <run id>`.

> **Verification status:** Core workflows (`up`, SSH/SFTP, `pause`, `wake`, `run`, `fork --collect`, `cost`, `reap` listing) have been tried on Modal with one or a few small sandboxes. **The built-in recipes and several newer features have only been tested with fakes.** See [What is verified and unverified](#what-is-verified-and-unverified).

## Contents

- [Why modalbox?](#why-modalbox)
- [How it works](#how-it-works)
- [Installation and setup](#installation-and-setup)
- [Quick start](#quick-start)
- [Batch GPU jobs](#batch-gpu-jobs)
- [Recipes](#recipes)
- [Interactive devboxes](#interactive-devboxes)
- [Snapshots](#snapshots)
- [MCP server](#mcp-server)
- [Multi-machine hub](#multi-machine-hub)
- [Command reference](#command-reference)
- [What is verified and unverified](#what-is-verified-and-unverified)
- [Benchmarks and upload speed](#benchmarks-and-upload-speed)
- [Development](#development)

---

## Why modalbox?

If your workload is a pure, stateless Python function that needs high scale or unattended execution, use [Modal Functions](https://modal.com/docs/guide) — Modal queues inputs, scales, and retries on its side even when your laptop is closed. In `modalbox run`, your local process coordinates the queue and runs up to 16 sandboxes at once.

**modalbox** is built for the cases where Sandboxes shine:

- **Interactive-first environments:** Compiling CUDA extensions, configuring ComfyUI custom nodes, or experimenting with tools that are easier to set up over SSH than to encode in a Dockerfile upfront.
- **Same box for dev and batch:** Develop interactively over SSH, VS Code/Cursor, or a coding agent, then fan out that exact disk state as a parallel batch job.
- **Existing shell commands:** Run `blender`, `ffmpeg`, Python scripts, or coding agents without wrapping them in a Modal Python app.
- **Inspectable failures:** Keep or pause a failing sandbox (`--after keep` or `--after pause`) and `modalbox ssh` right into it.

---

## How it works

### 1. Batch fan-out (`modalbox run`)

```text
  Source (--from box | snapshot | im-... | --recipe)
                        │
                        ▼  snapshot once (reused across workers)
        ┌───────────────┼───────────────┐
        ▼               ▼               ▼
   Sandbox 0       Sandbox 1       Sandbox N-1     (up to 16 parallel GPUs)
  copy --input    copy --input    copy --input
   run command     run command     run command     (sharded by index OR shared --items queue)
        │               │               │
        ▼               ▼               ▼
   Copy $MODALBOX_OUTPUT ──▶ ./out/<run id>/<sandbox or item>/
   Save logs & status    ──▶ ~/.modalbox/runs/<run id>/  +  state.db
   Remove sandbox        ──▶ (or pause it if output copy failed so nothing is lost)
```

- **Local coordination, Modal compute:** Your local `modalbox` process creates sandboxes, uploads inputs, streams command output to local log files, copies `$MODALBOX_OUTPUT` back, and removes each sandbox as soon as its work ends.
- **Nothing is silently lost:** If Modal preempts a sandbox, modalbox replaces it (up to twice per slot). If an output copy fails, modalbox pauses that sandbox instead of deleting it. If a run fails or gets interrupted, `modalbox run --resume <run id>` runs only what did not finish.
- **Hard billing safety net:** Every sandbox gets a `--max-runtime` timeout (default `1h`) enforced on Modal's side, so sandboxes stop even if your machine crashes or loses network.

### 2. Zero-open-port SSH, SFTP, and tunnels

```text
  ssh modalbox-dev1  (or VS Code / Cursor / sftp / modalbox tunnel)
          │
          ▼  ~/.ssh/config ProxyCommand
  modalbox ssh-proxy dev1
          │  1. Wakes the box automatically if paused
          │  2. Opens a Modal exec stream (no open SSH port on the sandbox)
          ▼
  sshd -i  inside the Modal sandbox (as user `dev`)
```

`modalbox init` writes a managed `Host modalbox-*` block into `~/.ssh/config`. Any OpenSSH client (terminal, `sftp`, VS Code Remote-SSH, Cursor) connects to `modalbox-<box>` seamlessly without exposing port 22. To reach web UIs or dev servers privately, forward them over SSH with `modalbox tunnel <box> <port>`.

### 3. Pausing and snapshots ($0/hr idle)

Boxes stop billing compute when paused and resume automatically when you connect:

- **`dev` and `lite` boxes** use Modal persistent sandboxes (`sx-`) where the workspace supports them: they pause in place and resume quickly. Where a workspace does not support persistent sandboxes, modalbox falls back to disk snapshots automatically.
- **`gpu` boxes** pause by taking a Modal filesystem snapshot (`im-...`) and terminating the sandbox. Waking starts a fresh GPU sandbox from that snapshot.

### 4. Local state (`~/.modalbox`)

Everything modalbox tracks lives on your machine under `~/.modalbox` (override with `MODALBOX_DIR`):

- `state.db` — SQLite database of boxes, snapshots, prepared recipes, and run history
- `config.toml` — settings and optional hub connection
- `id_ed25519` / `id_ed25519.pub` — SSH keypair managed by modalbox
- `runs/<run id>/` — saved progress logs and per-item/per-sandbox command output (`0700`/`0600`)

State belongs to one machine unless other machines connect through a [multi-machine hub](#multi-machine-hub).

---

## Installation and setup

### Prerequisites

- A [Modal](https://modal.com) account with API credentials
- An OpenSSH client (`ssh` and `sftp`, built into macOS, Linux, and modern Windows)

### 1. Install `modalbox`

**macOS & Linux** (downloads the latest [GitHub release](https://github.com/Sethu-madhav/modalbox/releases) and verifies its SHA-256 checksum):

```bash
curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | bash
```

**Windows (PowerShell):**

```powershell
irm https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.ps1 | iex
```

Binaries install to `~/.local/bin/modalbox` on macOS/Linux and `%LOCALAPPDATA%\modalbox\bin\modalbox.exe` on Windows. Add that directory to your `PATH` if the installer notes it is missing.

<details>
<summary>Other install options (custom directory, pinned version, Go install, build from source)</summary>

**Custom install directory or specific version (macOS/Linux):**

```bash
curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | \
  bash -s -- --dir /usr/local/bin --version v0.4.0
```

**Install with Go (requires Go 1.27.5+):**

```bash
go install github.com/Sethu-madhav/modalbox/cmd/modalbox@latest
```

**Build from a local checkout:**

```bash
git clone https://github.com/Sethu-madhav/modalbox.git && cd modalbox
./scripts/install.sh          # uses Go to build from source; -d DIR installs elsewhere
# Windows PowerShell:
.\scripts\install.ps1
```

</details>

> **Upgrading:** After updating `modalbox`, restart `modalbox serve` and any AI/editor clients running `modalbox mcp`. Older processes do not participate in all of the locking that keeps concurrent `modalbox` commands from modifying the same box at once.

### 2. Configure Modal credentials

modalbox automatically looks for Modal credentials in three places:

1. Environment variables: `MODAL_TOKEN_ID` and `MODAL_TOKEN_SECRET`
2. `~/.modal.toml` (created by running `modal token set` from the [Modal CLI](https://modal.com/docs/guide))
3. macOS Keychain (service `modalbox` or `modal`)

### 3. Initialize and verify

Run `init` once, then verify with `doctor`:

```bash
modalbox init    # creates ~/.modalbox, generates an SSH keypair, updates ~/.ssh/config
modalbox doctor  # checks credentials, SSH/SFTP, and local state (creates no sandboxes)
```

---

## Quick start

Here is the core workflow from start to finish:

```bash
# 1. Spin up a single GPU box and set up your environment interactively
modalbox up ml --gpu L4
modalbox ssh ml
# ... inside the box (in /home/dev/workspace): install packages, put your job.py there, test it, then exit

# 2. Pause the box to snapshot its disk and stop GPU billing ($0/hr)
modalbox pause ml

# 3. Fan out that exact environment to 4 L4 sandboxes and collect outputs locally
modalbox run --from ml --gpu L4 -n 4 --collect ./out -- \
  sh -c 'python3 job.py --shard "$MODALBOX_RUN_INDEX" --of "$MODALBOX_RUN_COUNT" --out "$MODALBOX_OUTPUT"'

# 4. Inspect past runs, logs, or resume if anything failed
modalbox run ls
modalbox run show <run id> --logs
modalbox run --resume <run id>
```

---

## Batch GPU jobs

`modalbox run` supports two ways to divide work across sandboxes: **sharding by index** or **pulling from a shared item queue**.

### Mode 1: Sharded by sandbox index

Without `--items` or `--item`, your command runs once in each of the `-n` sandboxes. Use `MODALBOX_RUN_INDEX` (`0` to `N-1`) and `MODALBOX_RUN_COUNT` (`N`) to split work:

```bash
modalbox snapshot ml --name render-base

modalbox run --from render-base --gpu L4 -n 4 --collect ./renders -- \
  sh -c 'blender -b scene.blend -o "$MODALBOX_OUTPUT/f_####" \
    -s $((MODALBOX_RUN_INDEX*25+1)) -e $((MODALBOX_RUN_INDEX*25+25)) -a'
```

### Mode 2: Shared work queue (`--items` / `--item`)

Pass a file with one item per line (`--items FILE`, skipping blank lines and `#` comments) or repeat `--item X`. Sandboxes pull items from a shared queue; `{}` in your command arguments is replaced with the current item:

```bash
modalbox run --from ml --gpu L4,A10G,A100 -n 3 \
  --items images.txt --retries 1 \
  --input ./images:/home/dev/images \
  --collect ./meshes -- \
  python3 gen.py --image {} --out /home/dev/outputs
```

With `--retries K` (0–10), a failed item is re-queued up to `K` times, preferably onto a different sandbox.

### Environment variables available to your command

Commands run as user `dev` in `/home/dev/workspace` (override with `--workdir`).

| Variable | Meaning |
| :--- | :--- |
| `MODALBOX_RUN_ID` | Unique ID for this run |
| `MODALBOX_RUN_INDEX` | Zero-based sandbox slot index (`0` to `N-1`) |
| `MODALBOX_RUN_COUNT` | Total sandbox slots (`N`) |
| `MODALBOX_RUN_NAME` | Sandbox name (e.g. `run-<id>-0`) |
| `MODALBOX_INPUT` | Input directory inside the sandbox (default `/home/dev/inputs`, or recipe's `batch.input_dir`) |
| `MODALBOX_OUTPUT` | Output directory inside the sandbox (default `/home/dev/outputs`, or `--output`) |
| `MODALBOX_ITEM` | Current queue item (when using `--items` / `--item`) |
| `MODALBOX_ITEM_INDEX` | Zero-based index of the current item in the queue |

### Sources, GPUs, inputs, and outputs

- **Source (`--from`):** Accepts an existing box name, a saved snapshot name/ID, or a Modal image ID (`im-...`). A running box is snapshotted once and keeps running; a paused GPU box is used directly from its pause snapshot without waking it.
- **GPU selection (`--gpu`):** Accepts a single GPU (`L4`), a count (`A100:2`), or a comma-separated preference list (`L4,A10G,A100`) that Modal picks from by availability. Supported types include `T4`, `L4`, `A10`, `A10G`, `L40S`, `A100`, `A100-40GB`, `A100-80GB`, `RTX-PRO-6000`, `H100`, `H100!`, `H200`, `B200`, `B200+`, and `B300` (see `modalbox run --help` for upgrade/CUDA notes).
- **Inputs (`--input` vs `--volume`):**
  - `--input LOCAL[:REMOTE]` copies a local file or directory into every sandbox before work starts, compressed automatically if the image has a working `gzip` (default destination: `$MODALBOX_INPUT/<name>`). It streams over the exec channel, which is still slow for large or already-compressed files (see [Upload speed](#benchmarks-and-upload-speed)).
  - If the connection drops for too long while copying (about 30 to 60 seconds), that sandbox fails with an error and `--after` applies. While Modal cannot be reached, removing or pausing it is retried for up to 2 minutes.
  - **Put model weights and large datasets on a Modal Volume** with `--volume NAME:/abs/path`.
  - Input and output directories cannot overlap.
- **Outputs (`--collect` & `--output`):**
  - Write results to `$MODALBOX_OUTPUT` (`/home/dev/outputs` by default).
  - `--collect DIR` copies outputs to `DIR/<run id>/<sandbox>/` (or one directory per item). Failed commands are collected too; interrupted ones are not.
  - modalbox empties `$MODALBOX_OUTPUT` before work starts and before each item, so it **cannot be on a Volume**.
  - **Without `--collect`, all outputs are deleted when the sandbox is removed.**
- **Limits & scripting:** Use `--timeout 30m` to cap each command/item (in whole seconds). Exit status is `0` only if every item/sandbox succeeded. Pass `--json` to print the summary as JSON on stdout (live progress goes to stderr).

### Past runs and saved logs

Every run — whether started via `modalbox run` or through MCP — is recorded in `~/.modalbox/state.db`, with full command output saved under `~/.modalbox/runs/<run id>/`:

```bash
modalbox run ls                        # newest first (--limit 0 for all, --json)
modalbox run show <run id>             # settings, sandboxes, items, problems, cost estimate
modalbox run show <run id> --logs      # progress lines + output of every command
modalbox run show <run id> --item 3    # one item across all attempts (--sandbox NAME without items)
```

- Both `run ls` and `run show` read local state and need no Modal credentials.
- Runs are recorded before sandboxes are created, and each item is saved as it finishes — so even if `modalbox` is killed mid-run, `run show` shows how far it got and lists any sandboxes still in `modalbox ls`.
- Logs are created with `0700`/`0600` permissions and are never deleted automatically (you may delete any `~/.modalbox/runs/<run id>` directory yourself; `run show` still works without `--logs`).
- **Secrets warning:** Commands, items, and stdout/stderr are saved verbatim. Avoid passing secrets directly on the command line or printing them; for `--env-file`, only the file path is recorded.

### Resuming a run

`--resume` starts a new run that executes **only what an earlier run did not finish** — whether items failed, the run was interrupted with Ctrl-C, or the process was killed:

```bash
modalbox run --resume <run id>
modalbox run --resume <run id> --gpu A100 --retries 2
```

- **With items:** Runs items that failed, never ran, failed to copy output, or whose output is missing from `--collect`. Each item keeps its original `MODALBOX_ITEM_INDEX`, and new output replaces what a failed attempt left behind.
- **Without items:** Restarts only the sandboxes that did not succeed, keeping their original `MODALBOX_RUN_INDEX` and `MODALBOX_RUN_COUNT`. (If `modalbox` was hard-killed in non-item mode, sandbox outcomes are unknown so that run cannot be resumed.)
- **Settings & overrides:** Settings, items, and the starting snapshot come from the earlier run (do not prune that snapshot beforehand). Local `--input`, `--env-file`, and recipe files are re-read from disk as they are now. You may override `-n` (with items), `--parallel`, `--retries`, `--gpu`, `--after`, `--timeout`, `--max-runtime`, `--idle`, `--name`, and `--json`.
- **Chaining resumes:** Each resumed run carries forward completed results from earlier runs. Always resume the **newest** run ID in the chain (modalbox refuses older ones and names the latest). If nothing remains to do, no sandboxes are created and exit status is `0` (`run_id` is empty in `--json`).
- A currently running run cannot be resumed, and sandboxes left behind by an earlier run are not reused (`--resume` lists them so you can remove them).

### Preemption, failed copies, interrupts, and cleanup

modalbox is designed around two rules: **never lose finished output**, and **never leave sandboxes billing unnoticed**.

1. **Preemption & lost sandboxes:** If Modal takes a sandbox away (preemption, platform error, or host out of memory), modalbox creates a replacement (`<name>-r1`, up to `-r2`), re-uploads `--input`, and re-runs the interrupted item (without consuming a retry) or the full command with the same `MODALBOX_RUN_INDEX`.
   - **Each replacement is billed and gets a fresh `--max-runtime` of its own.**
   - If an *item* hits container OOM, that item counts as failed and remaining items continue on a replacement sandbox.
   - Sandboxes that hit `--max-runtime`, a spend limit, or idle timeout are **not** replaced, nor are persistent `sx-` sandboxes (Modal reports no termination reason for them).
   - The summary, `run show`, and `--json` (`termination_reason`, `replaced_by`) show why any sandbox ended.
2. **Failed output copies:** Broken transfers are retried up to 3 times. If output still cannot be copied, that sandbox is **paused** (`$0/hr`) instead of removed and takes no more items. The summary prints the command to copy its output later (note: waking it to copy resumes billing until you pause or remove it).
3. **Early sandbox shutdown, Ctrl-C, and terminal hangups:** Each sandbox is removed as soon as its work ends (except any sandbox holding finished, uncopied output, which is paused). With `--items` and `--retries`, only as many idle sandboxes stay up as there are retries left on still-running items, so a failed item still finds another sandbox. Ctrl-C, closing the terminal, or breaking a pipe stops running commands and removes sandboxes — except any sandbox holding finished, uncopied output, which is paused. Pausing can take several minutes; press Ctrl-C a second time to see what is still in progress, and a third time to exit immediately. Start with `nohup` if a run should survive closing the terminal.
4. **Hard lifetime (`--max-runtime`):** Default `1h` (`1m`–`24h`), enforced by Modal even if your machine goes offline. Non-persistent/GPU sandboxes terminate; persistent `sx-` sandboxes (`dev`/`lite`) pause.
5. **Cleaning up stragglers:**
   - If a sandbox could not be terminated, it stays in `modalbox ls` so you can retry `modalbox rm <box>` (`--yes` skips confirmation in scripts while keeping the local record if termination fails). Only use `modalbox rm --force` if you intentionally want to drop the local record even when termination failed — it warns that the sandbox may still be billing.
   - Run `modalbox reap` to find running modalbox sandboxes that no local record points to, and `modalbox reap --yes` to terminate orphans created by this host, up to 8 at a time. After Ctrl-C it starts no more and names each sandbox that was not terminated or may or may not have ended. It skips sandboxes currently being created or woken on this machine. Be careful with `--all-hosts` (it cannot see creates in progress on other machines), and note that untagged `sx-` sandboxes do not appear in `reap`.

### Tracking costs

Every run summary prints a list-price estimate (rates read on `2026-12-13`, including any replacement sandboxes, excluding CPU/memory usage above the profile floor) along with the command to query what Modal actually billed:

```bash
modalbox cost --filter modalbox_run=<run id>   # billed cost for one run
modalbox cost --since 72h                      # per box (up to 168h back)
modalbox cost --by tag team                    # grouped by a --tag team=... value
```

*(Modal does not document how quickly usage appears in sandbox stats, so a run that just ended may not show up immediately. Persistent `sx-` sandboxes are untagged and appear under `(untagged)`.)*

---

## Recipes

A **recipe** is a TOML file describing a complete workload: GPU preferences, container image layers, one-time setup commands, Volumes, Secrets, environment variables, an optional service, and a default batch command.

```bash
modalbox recipe ls
modalbox run --recipe blender -n 4 --input ./scene.blend --collect ./renders
modalbox up studio --recipe comfyui    # launch the same recipe as an interactive devbox
```

### How recipe preparation works

The first time you `modalbox run --recipe ...` on a machine, modalbox:
1. Prints the recipe's licence summary and maximum setup cost.
2. Starts one extra billed sandbox, runs the recipe's setup commands, snapshots the result, and removes the setup sandbox.
3. Reuses that snapshot on all future runs until you change something that shapes it (image, setup, `env`, Volumes, or Secrets) or pass `--rebuild`.

You can also run only the preparation step with `modalbox recipe prepare <name|path>`. If another process on the same machine is already preparing the same recipe, the second process stops with an error instead of paying twice. During `run`, a recipe's interactive service is not started and only ports explicitly passed with `--port` are opened.

Ctrl-C during `recipe prepare` removes the setup sandbox; during `up --recipe` it pauses the box (just like a failed setup) so you can inspect it.

### Built-in recipes

> **All four built-in recipes are currently `untested`:** they were written from upstream documentation and have not yet been brought up on Modal.

| Recipe | GPU preference | Notes, security, and licence caveats |
| :--- | :--- | :--- |
| `blender` | `L4, T4` | Blender 5.2.5 LTS with Cycles on CUDA. With `-n N`, each sandbox renders every Nth frame. |
| `comfyui` | `L4, A100` | **No web UI authentication:** anyone with the Modal tunnel URL for port `8188` can use it — do not share the URL (use `modalbox tunnel` for private access without exposing a port). Setup downloads ~17 GB of FLUX.1 [schnell] weights to a Volume. |
| `trellis` | `A100, H100` | **Non-commercial dependencies:** TRELLIS.2 itself is MIT, but loads nvdiffrast, nvdiffrec, and RMBG-2.0 (non-commercial). Requires a Modal secret `huggingface-secret` containing an `HF_TOKEN` with access to gated DINOv3 and RMBG-2.0 models. |
| `hunyuan3d` | `A100, H100` | **Geographic & commercial restrictions:** Tencent's licence does not apply in the EU, UK, or South Korea (unlicensed there), requires a separate licence above 1M MAU, and forbids using outputs to improve other AI models. |

Run `modalbox recipe ls` to read each recipe's full `licence` summary, and always verify upstream licences yourself.

### Writing your own recipe

```bash
modalbox recipe show blender > ./my-job.toml   # start from an existing recipe
# edit ./my-job.toml (custom recipes don't need description, status, status_note, or licence)
modalbox recipe check ./my-job.toml            # validate offline without contacting Modal
modalbox run --recipe ./my-job.toml -n 2 --input ./data --collect ./out
```

In your custom recipe's `[batch]` command, read inputs from `$MODALBOX_INPUT` and write results to `$MODALBOX_OUTPUT`.

---

## Interactive devboxes

The same boxes double as persistent cloud devboxes that pause automatically when idle and wake when you connect:

```bash
modalbox up dev1 --volume hf-cache:/cache --repo https://github.com/org/app.git --env-file ./.env.local
modalbox ssh dev1                       # interactive shell (auto-wakes if paused)
modalbox ssh -A dev1 -- claude          # forward SSH agent and run a command
modalbox tunnel dev1 3000               # forward port 3000 privately to 127.0.0.1:3000
sftp modalbox-dev1                      # transfer files over SFTP
modalbox ls --refresh                   # live status and estimated hourly burn rate
modalbox status dev1                    # SSH host, exposed port URLs, recent events
modalbox pause --all                    # stop billing on all running boxes
```

### Profiles and pre-installed tools

| Profile | Runtime | CPU / memory floor | Idle timeout | Pause mechanism | Pre-installed tools |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `dev` *(default)* | VM | 0.5 CPU, 512 MiB | 30m | Persistent sandbox (`sx-`) | Ubuntu 24.04, Python 3, `git`, `claude`, `codex`, Go, Node.js 22, `gh`, C compiler, `ripgrep`, `fd`, `tmux`, lazy-started Docker |
| `lite` | gVisor | 0.25 CPU, 256 MiB | 30m | Persistent sandbox (`sx-`) | Ubuntu 24.04, Python 3, `git` (small image) |
| `gpu` *(implied by `--gpu`)* | gVisor | none | 10m (5m–10m) | Disk snapshot (`im-...`) | Ubuntu 24.04, Python 3, `git` (small image) |

- Where a Modal workspace does not support persistent sandboxes, `dev` and `lite` boxes automatically fall back to disk snapshots like `gpu`.
- On `lite` and `gpu` boxes, install system dependencies with `sudo apt-get install` (e.g. `build-essential python3-dev` for compiled Python packages) and Python packages in a `venv`.
- **Offline behaviour:** `ls` shows what this machine has on record. `ls --refresh` and `status` ask Modal first; if they cannot connect within 6 seconds (or every server refuses), they print a warning and show the local record (which may be out of date), while `doctor` reports a failure. Commands that start, change, or remove a box try for a minute. Ctrl-C ends the wait immediately.
- **Pausing all boxes:** `modalbox pause --all` pauses up to 8 boxes at once, reporting results in `modalbox ls` order and printing every 30 seconds what it is waiting for during large snapshots. If one box fails to pause, the others still finish; the command names every box that may still be running and exits non-zero. After Ctrl-C it starts no new pauses, leaves unfinished snapshots running, and completes any box whose snapshot already finished.

### Connecting editors and SSH tools

Because `modalbox init` registers `Host modalbox-*` in `~/.ssh/config`, any OpenSSH tool connects as user `dev`:

```bash
cursor --remote ssh-remote+modalbox-dev1 /home/dev/workspace
code   --remote ssh-remote+modalbox-dev1 /home/dev/workspace
ssh modalbox-dev1 -- codex app-server
```

### Private vs. public ports

A box opens **no ports** by default.

- **Private access (recommended):** Leave out `--port` and forward ports over SSH:
  ```bash
  modalbox tunnel dev1 3000                # http://127.0.0.1:3000 -> box:3000
  modalbox tunnel dev1 3000:8080 6006      # custom local:remote mapping, multiple ports
  modalbox ssh -L 8188:127.0.0.1:8188 ml   # forward while opening a shell
  ```
- **Public URL (`--port`):** Passing `--port 3000` exposes a **public Modal tunnel URL** with **no login in front of it**. Anyone with the URL can reach that service. Run `modalbox status <box>` to see exposed ports and URLs.

### Waking a GPU box on a different GPU

If a paused GPU box's original GPU type is out of capacity on Modal, you can wake it on another type or a preference list:

```bash
modalbox wake ml --gpu L4,A10G,A100
```

Your disk and files stay identical, the hourly price matches the granted GPU, and the box remembers the new GPU list for future wakes (including auto-wakes via `ssh`).

### Forking a box for parallel coding agents

`modalbox fork` snapshots a box once, spins up up to 16 clones (`dev1-f1` .. `dev1-fN`), runs a command in each clone's git repo, and collects each clone's changes as a patch file:

```bash
modalbox fork dev1 -n 5 --collect ./forks --timeout 45m -- \
  claude -p "fix the flaky test in pkg/queue"
```

- Each clone's commits, edits, and new untracked files (excluding ignored files and pre-existing dirty changes) are saved to `./forks/<run id>/<clone>.patch`. Apply a winning patch with `git apply`, or inspect a clone with `modalbox ssh dev1-f3`.
- `--after pause|keep|rm` controls what happens to each clone as soon as it finishes (default: `pause` with a command, `keep` without one). Existing patches are never overwritten; if a patch cannot be copied (including when the workdir is not a git repo), that clone is paused even with `--after rm`.
- Clones inherit profile, GPU, exposed ports, secrets, Volumes, and tags. Commands see `MODALBOX_FORK_INDEX` (`1`..`N`), `MODALBOX_FORK_COUNT`, `MODALBOX_FORK_NAME`, and `MODALBOX_FORK_SOURCE`.
- Wake a paused persistent `dev`/`lite` box before forking it.

---

## Snapshots

Save reusable disk states and share them across boxes or batch runs:

```bash
modalbox snapshot ml --name base-v1        # kept until deleted (--ttl 14d to auto-expire)
modalbox up ml2 --gpu L4 --from base-v1    # boot a new box from the snapshot
modalbox snapshot ls                       # list saved snapshots
modalbox snapshot rm base-v1               # permanently deletes the image on Modal
modalbox snapshot prune                    # preview unused images (--delete removes them on Modal)
```

- **Permanent deletion:** `snapshot rm` and `snapshot prune --delete` permanently delete images on Modal based only on this machine's local state. Check the list first if another machine or script uses an image ID. Pass `snapshot rm --keep-image` to remove only the local record.
- **Pruning:** Pausing GPU boxes, `fork`, `run --from <box>`, and `up --from <box>` create non-expiring snapshots on Modal. Run `modalbox snapshot prune` periodically to clean up ones nothing references anymore.
- **Exit snapshots:** When a GPU box stops on its own (idle or session timeout), Modal keeps its exit snapshot for 30 days. `ls`, `status`, and `doctor` warn in the last 7 days. If Modal cannot confirm whether that exit snapshot exists, `wake` fails safely so you can retry rather than silently rolling back; pass `modalbox wake <box> --accept-older-snapshot` only if you want to discard changes since the previous snapshot.

---

## MCP server

`modalbox mcp` exposes box management and batch runs over stdio JSON-RPC 2.0 (Model Context Protocol) for AI coding agents and desktop clients.

### Automatic client setup

```bash
modalbox setup claude-code --allow-dir ~/renders   # targets: claude-code, claude-desktop, codex, cursor, all
modalbox setup all --dry-run                       # preview changes without writing anything
modalbox setup claude-code --uninstall             # remove registration
```

- `setup` updates only modalbox's entry (mode `0600`, following symlinks including `~/.ssh/config`) and preserves custom `env` blocks/arguments — except for Claude Code (when `claude` CLI is installed) and Codex (when `codex` CLI is installed), whose `mcp add` commands cannot carry over custom `env`/extra settings; `setup` warns before replacing them. If `codex` is not on `PATH` (or `--config` is given), `setup codex` updates `~/.ssh/config` and prints a copy-pasteable TOML snippet.

### Available MCP tools

- **Box tools:** `modalbox_list`, `modalbox_create` (setting `gpu` implies `gpu` profile), `modalbox_wake`, `modalbox_pause`, `modalbox_exec` (if the connection breaks and part of a command's output is lost, it returns an error with the exit code and partial output instead of succeeding silently), `modalbox_status`, `modalbox_snapshot`, `modalbox_rm`
- **Run tools:** `modalbox_recipes`, `modalbox_run` (supports `dry_run` to preview the plan first), `modalbox_run_status` (reports uncopied outputs as `unsaved_output`), `modalbox_run_cancel`
- **Overlapping calls:** Commands in up to 16 different boxes run concurrently when a client sends calls without waiting for each answer; calls in the same box keep their order. `modalbox_list` and `modalbox_recipes` run meanwhile, while calls that create or modify boxes run exclusively in order. Not every client sends overlapping calls: Claude Code's documentation promises them only for read-only tools, so `modalbox_exec` calls in one conversation may still arrive one by one, and Codex has a per-server `supports_parallel_tool_calls` setting (off by default).
- Unknown arguments are rejected so typos never fail silently; expiring snapshots and similar issues are surfaced in `warnings`.

### Security and lifecycle

- **Directory allowlist (`--allow-dir`):** **An agent can upload any file inside an allowed directory to a sandbox with network access.** Only allow directories you are comfortable sharing. Repeat `--allow-dir` to allow multiple directories. Re-running `setup` without `--allow-dir` keeps previously registered directories; passing `--allow-dir` replaces them. If none are configured, runs may only access the server's working directory — or no local files at all if that directory is (or contains) your home directory.
- **Limits & disconnect cleanup:** One MCP server allows up to 3 active runs and 16 sandboxes at once. Runs belong to the server session: when the client disconnects, sandboxes are removed (or paused if they hold finished, uncopied output). If the server is hard-killed before pausing completes, sandboxes remain in `modalbox ls` until their `max_runtime_secs` unless you pause or remove them. Use CLI `modalbox run` for jobs that should outlive your client.

---

## Multi-machine hub

`modalbox serve` exposes a control REST API (`/api/v1/*`) and SSH WebSocket bridge (`/api/v1/boxes/{name}/ssh`) so secondary machines (like a laptop) can use your boxes without holding Modal credentials.

```bash
# On the host machine that holds your Modal credentials
modalbox serve --addr 0.0.0.0:4321            # generates and prints a hub token the first time

# On a secondary machine (no Modal credentials needed)
modalbox init --hub http://<hub-host>:4321 --hub-token "<token>"
modalbox ls
modalbox ssh web
modalbox tunnel web 3000                      # private port forwarding works through the hub too
```

By default, `modalbox serve` listens on `127.0.0.1:4321`. You can also keep it on loopback behind an HTTP reverse proxy such as Tailscale Serve, Caddy, or nginx.

- **What works from a hub client:** `ls`, `status`, `wake` (without `--gpu` or `--accept-older-snapshot`), `pause` (completes on the hub even if the client disconnects), `ssh`, and `tunnel`.
- **What must run on the hub host:** `up`, `run` (including `run ls` and `run show`), `recipe prepare`, `fork`, `rm`, `snapshot`, `reap`, `cost`, and benchmarks.

### Hub authentication

Whoever can reach the hub API can inspect, wake, pause, and SSH into your boxes.

| Request origin | `GET /api/v1/health` | All other `/api/v1/*` |
| :--- | :--- | :--- |
| Local (loopback, no forwarding headers, localhost/loopback `Host`) | Open | Hub token (if configured) |
| Remote (non-loopback, or via reverse proxy headers) | Open | Hub token required |
| Remote, no hub token configured | Open | `403 Forbidden` |

- **Token setup:** Binding to a non-loopback `--addr` automatically generates and saves `hub_token` in `~/.modalbox/config.toml`. You can also set `--hub-token` or `MODALBOX_HUB_TOKEN` (required when exposing a loopback `serve` behind an HTTP reverse proxy). To rotate the token, update it and restart `serve`.
- **Client headers:** Send `Authorization: Bearer <token>` or `X-Modalbox-Auth: <token>`.
- **Rate limiting:** Remote clients are limited to 10 failed auth attempts per minute; after that, all credentialed requests get `429` until the minute resets.

> **Warning — do not TCP-forward `serve` without a hub token:** Tools like `ssh -L`, `socat`, and `tailscale serve --tcp` deliver traffic from loopback with no HTTP forwarding headers, making remote traffic look local and skipping auth if `hub_token` is unset. Always configure a hub token or use an HTTP reverse proxy / non-loopback `--addr`.

---

## Command reference

Run `modalbox <command> --help` for every flag and default.

| Category | Commands | Purpose |
| :--- | :--- | :--- |
| **Setup** | `init`, `doctor`, `setup <client>` | Initialize `~/.modalbox` & SSH config, check health, register MCP clients |
| **Batch runs** | `run [flags] -- cmd...` | Fan out N sandboxes, run command or `--items` queue, collect outputs, clean up |
| | `run --resume <run id>` | Continue unfinished work from an earlier run |
| | `run ls`, `run show <run id>` | Inspect past runs and saved logs offline |
| **Recipes** | `recipe ls`, `show`, `check`, `prepare` | Discover, inspect, validate, and pre-build workload recipes |
| **Devboxes** | `up <box>`, `wake`, `pause`, `rm` | Create, wake (including `--gpu`), pause (`$0/hr`), and terminate boxes |
| | `ls`, `status <box>` | List boxes with burn-rate estimates; view SSH host, exposed ports, events |
| | `ssh [flags] <box> [-- cmd...]` | Interactive shell, `-A` agent forwarding, `-L` port forwarding, remote exec |
| | `tunnel <box> <port...>` | Forward box ports privately to localhost over SSH |
| | `fork <box> [-- cmd...]` | Snapshot a box once, run N parallel clones, collect git patches |
| **Snapshots** | `snapshot <box>`, `ls`, `rm`, `prune` | Create, list, delete, and clean up unused Modal disk snapshots |
| **Billing & ops** | `cost`, `reap` | Query Modal billed usage; find and clean up orphaned sandboxes |
| **Servers** | `mcp`, `serve` | Run the stdio MCP server; run the multi-machine hub API & SSH bridge |

---

## What is verified and unverified

On **2026-12-24**, the `lite`, `dev` (VM and gVisor), and `gpu` (T4) images were built and started on Modal, and `up`, SSH, SFTP, `pause`, `wake`, `run`, `fork --collect`, `cost`, `reap` (listing), and idle/session limits worked — each exercised once or a few times.

The following have unit tests with fakes, **not** live Modal runs:

- **Built-in recipes** (`blender`, `comfyui`, `trellis`, `hunyuan3d`) and the images they build.
- **`reap --yes`, `snapshot prune --delete`, `wake --gpu`, MCP run tools, and runs with many sandboxes.**
- **Preemption, OOM kills, and automatic replacement:** Termination reason parsing comes from Modal's Go SDK source and has not yet been observed during a real preemption on Modal.
- **Idle timeout during long commands:** Modal's docs state a sandbox stays active while an `exec` command runs. One T4 sandbox with a 5-minute idle timeout ran a silent 7.5-minute command to completion; `dev` and `lite` boxes were not tested, and background processes left behind after an exec ends do not count as activity.
- **Large disk snapshots:** modalbox allows up to 20 minutes for a snapshot; multi-gigabyte disk snapshot times have not been measured (keep weights on Volumes).
- **Expired images:** How Modal reports an expired snapshot versus a deleted one has not been observed.
- **Upload batching and input compression speedups:** Implemented and verified against local fakes, not yet benchmarked on Modal.

---

## Benchmarks and upload speed

### Upload speed

In Modal's Go SDK (`v0.12.1`), each write to an exec's stdin is a synchronous unary RPC (`TaskExecStdinWrite`). Because SFTP writes 32 KiB chunks, a ~35 ms round trip caps single-write uploads around 0.9 MiB/s (measured at 0.79 MiB/s up vs. 7.06 MiB/s down below).

modalbox now pipelines one write in flight and coalesces arriving data up to 256 KiB while still sending single keystrokes immediately. **The speedup has not been measured on Modal yet.** To compare from a checkout:

```bash
MODALBOX_EXEC_STDIN_CHUNK=off make bench   # unbatched (one RPC per read)
make bench                                 # batched (or set e.g. MODALBOX_EXEC_STDIN_CHUNK=1M)
```

`modalbox run --input` also compresses what it sends if the image has a working `gzip` (falling back to plain tar otherwise, with no configuration needed). This helps significantly for text such as source trees (a Go source tree shrank to roughly a quarter), while already-compressed files such as JPEGs take the same time as before. File counts and sizes printed by modalbox reflect the original uncompressed files. This has not been measured on Modal yet.

### Benchmark (`make bench`)

`make bench` (in a git checkout) builds and runs `cmd/modalbox-bench`, which times user-perceived latency on real, billed `bench-<hex>` boxes and removes them afterwards (defaults: 3 runs, `lite` profile, 8 MiB payload).

Sample run on one machine in a workspace without persistent sandboxes (**predates upload batching**; no GPU sandbox measured):

```text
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
terminate                     3   984ms   1.09s  647ms  1.12s
```

Run `./bin/modalbox-bench` directly to customize `--profile`, `--gpu`, `--runs`, `--size`, `--warmup`, or `--json`. To log phase timings for regular SSH sessions, set `MODALBOX_TIMINGS_FILE=/path/trace.jsonl`.

---

## Development

```bash
make check                 # gofmt, go vet, go test -race, bash -n on shell scripts
make build                 # build ./bin/modalbox
make build-all             # cross-compile all 6 release targets into ./dist
GOOS=windows go vet ./...  # verify Windows build
make smoke                 # end-to-end Modal smoke test (creates billed sandboxes!)
make bench                 # run cmd/modalbox-bench on Modal (creates billed sandboxes!)
```

- [CI](.github/workflows/ci.yml) runs `make check` on Linux and macOS and cross-compiles all 6 release targets (`darwin`/`linux`/`windows` × `amd64`/`arm64`).
- Pushing a `v*` tag triggers the [release workflow](.github/workflows/release.yml), publishing binaries and `checksums.txt`.
- Read [NOTES.md](NOTES.md) for Modal Go SDK behaviour, locking rules, and architecture notes before modifying core packages.

## License

[MIT](LICENSE)
