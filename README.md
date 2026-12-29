# modalbox

[![CI](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml/badge.svg)](https://github.com/Sethu-madhav/modalbox/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

modalbox is a command-line tool for running short GPU jobs on [Modal](https://modal.com) Sandboxes. You set a GPU box up once, over SSH or from a recipe file. modalbox snapshots its disk, starts the same environment in up to 16 sandboxes, runs your command in each, copies the results back, and removes the sandboxes.

```bash
modalbox up ml --gpu L4        # one GPU box
modalbox ssh ml                # install what the job needs, try it, exit
modalbox pause ml              # save its disk as a snapshot and stop the box

modalbox run --from ml --gpu L4 -n 4 --collect ./out -- \
  sh -c 'python3 job.py --shard "$MODALBOX_RUN_INDEX" --of "$MODALBOX_RUN_COUNT" --out "$MODALBOX_OUTPUT"'
```

`job.py` stands for your own script, left in `/home/dev/workspace` on the box. Each sandbox writes to its own `$MODALBOX_OUTPUT`, and the files arrive in `./out/<run id>/<sandbox>/`.

`run` and GPU preference lists have been tried on Modal with one or two small sandboxes. **The built-in recipes have not run there.** See [What is unverified](#what-is-unverified).

## When to use this, and when to use Modal Functions

If the work is only a batch function, use [Modal Functions](https://modal.com/docs/guide). They queue inputs, scale, and retry on Modal's side, and nothing depends on your machine staying connected. In `modalbox run` the local process holds the queue and does the retries, and a run has at most 16 sandboxes at a time.

Sandboxes are useful when:

- the environment is easier to build by hand than to write as an image: compiled CUDA extensions, ComfyUI custom nodes, a tool you are still trying out;
- you want to work in the same environment interactively, over SSH or from an editor or coding agent, and then run it as a batch;
- the job is an existing shell command and you don't want to write a Modal app around it;
- you want to open a failed sandbox and look around (`--after keep` or `--after pause`, then `modalbox ssh`).

## Install

The one-line installers download the latest [release](https://github.com/Sethu-madhav/modalbox/releases) for your system and check its SHA-256:

```bash
curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | bash   # macOS, Linux
irm https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.ps1 | iex          # Windows PowerShell
```

They install to `~/.local/bin/modalbox`, or `%LOCALAPPDATA%\modalbox\bin` on Windows. With Go 1.27.5 or newer you can also run `go install github.com/Sethu-madhav/modalbox/cmd/modalbox@latest`, or build from a checkout:

```bash
git clone https://github.com/Sethu-madhav/modalbox.git && cd modalbox
./scripts/install.sh           # -d DIR installs elsewhere; on Windows: .\scripts\install.ps1
```

After an update, restart `modalbox serve` and the clients that run `modalbox mcp`. Processes of an older version don't take part in all of the locking that keeps two modalbox processes from changing the same box at once.

modalbox finds Modal credentials in `MODAL_TOKEN_ID` and `MODAL_TOKEN_SECRET`, in `~/.modal.toml` (written by `modal token set`), or in the macOS Keychain (service `modalbox` or `modal`). Then:

```bash
modalbox init                  # creates ~/.modalbox, an SSH key, and a Host block in ~/.ssh/config
modalbox doctor                # checks credentials, SSH and local state; creates no sandbox
```

## Batch runs

Without items, the command runs once in each sandbox, and you split the work by index:

```bash
modalbox snapshot ml --name render-base
modalbox run --from render-base --gpu L4 -n 4 --collect ./renders -- \
  sh -c 'blender -b scene.blend -o "$MODALBOX_OUTPUT/f_####" -s $((MODALBOX_RUN_INDEX*25+1)) -e $((MODALBOX_RUN_INDEX*25+25)) -a'
```

With `--items FILE` or `--item X`, the sandboxes take items from one queue. The command runs once per item, and `{}` in its arguments is replaced by the item:

```bash
modalbox run --from ml --gpu L4,A10G,A100 -n 3 --items images.txt --retries 1 \
  --input ./images:/home/dev/images --collect ./meshes -- \
  python3 gen.py --image {} --out /home/dev/outputs
```

- **Source.** `--from` takes a box, a saved snapshot, or a Modal image ID (`im-...`). A running box is snapshotted once and keeps running. A paused GPU box is used from its pause snapshot without waking it.
- **GPU.** `--gpu` takes one type or a list in order of preference, which Modal chooses from by availability. Counts work too (`A100:2`). `modalbox run --help` lists the types.
- **Command.** It runs as user `dev` in `/home/dev/workspace` (`--workdir`). It sees `MODALBOX_RUN_ID`, `_INDEX`, `_COUNT` and `_NAME`, `MODALBOX_INPUT`, `MODALBOX_OUTPUT`, and with items `MODALBOX_ITEM` and `MODALBOX_ITEM_INDEX`. `--timeout 30m` limits each command, in whole seconds.
- **Outputs.** `--collect DIR` copies `/home/dev/outputs` (`--output`) to `DIR/<run id>/<sandbox>/`, or to one directory per item. Failed commands are collected too; interrupted ones are not. modalbox empties the output directory before the work and before each item, so it can't be on a Volume. **Without `--collect`, outputs are deleted with the sandbox.**
- **Output that can't be copied.** A broken transfer is tried up to three times. If the output still can't be copied, the sandbox is paused instead of removed and takes no more items. The summary lists it with the command that copies its output. That command wakes the sandbox, which is billed until you pause or remove it. The same happens when a run is interrupted: if a command had finished but its output wasn't completely copied, its sandbox is paused. Output of commands that were still running is lost, unless you chose `--after pause` or `keep`.
- **Sandboxes that end early.** If Modal takes a sandbox away (preemption, a platform error, a host short of memory), modalbox creates another one, copies the inputs again and runs the interrupted work again from the start: the item, without using a retry, or the whole command with the same `MODALBOX_RUN_INDEX`. This happens at most twice per sandbox. **Each replacement is billed and has a full `--max-runtime` of its own**, and it is called `<name>-r1` or `-r2`. An item that runs out of memory counts as failed, and only the other items go on in a new sandbox. A sandbox that hits `--max-runtime`, a spend limit or its idle timeout is not replaced. The summary and `--json` (`termination_reason`, `replaced_by`) say why a sandbox ended. Modal gives no reason for persistent `sx-` sandboxes, so those are never replaced.
- **Inputs.** `--input LOCAL[:REMOTE]` copies a file or directory into every sandbox over the exec channel, compressed if the image has `gzip`. That is still [slow for large data](#upload-speed). Without `REMOTE` it goes to `/home/dev/inputs/<name>`, or into the recipe's `batch.input_dir`; the command finds that directory in `MODALBOX_INPUT`. The input and output directories can't overlap, because the output directory is emptied. Put model weights and big datasets on a Modal Volume (`--volume NAME:/path`). If the connection drops for too long while copying, about 30 to 60 seconds, that sandbox fails with an error and `--after` applies. While Modal can't be reached, removing or pausing it is tried again for up to 2 minutes.
- **Result.** The exit status is 0 only if everything succeeded. `--json` prints the summary as JSON.

### Past runs

modalbox records every run and saves the output of its commands, whether you started it with `run` or an agent did through MCP:

```bash
modalbox run ls                              # newest first; --limit 0 for all, --json
modalbox run show <run id>                   # settings, sandboxes, items, problems, cost estimate
modalbox run show <run id> --logs            # progress lines, then the output of every command
modalbox run show <run id> --item 3          # one item, all attempts; --sandbox NAME in runs without items
```

Both commands read local state and need no Modal credentials. A run is on record from the moment its sandboxes are about to be created, and each item is saved as it finishes, so the history also shows how far an interrupted run got. If modalbox was killed, its run stays `running`, and `run show` lists the sandboxes that are still in `modalbox ls`, replacements included. If a sandbox was lost, `run show` says why and what replaced it, and the log of its command ends with the reason. An item whose output couldn't be copied counts as failed.

The logs are in `~/.modalbox/runs/<run id>/`, readable only by you. **Commands, items and output are saved as they are, so a secret in one of them is saved too.** Of `--env-file`, only the path is recorded. modalbox never deletes logs; you can remove a run's directory yourself, and `run show` then works without `--logs`.

### Resuming a run

`--resume` starts a new run that does only what an earlier one didn't finish, whether that failed or was interrupted, or modalbox was killed:

```bash
modalbox run --resume <run id>
modalbox run --resume <run id> --gpu A100 --retries 2
```

- **With items**, it runs those that failed or never ran, and those whose output wasn't completely copied or is no longer in the `--collect` directory. Each keeps its `MODALBOX_ITEM_INDEX`.
- **Without items**, it starts only the sandboxes that didn't succeed, with their `MODALBOX_RUN_INDEX` and the same `MODALBOX_RUN_COUNT`. If modalbox was killed, nothing tells how the sandboxes ended, and such a run can't be resumed.
- **Outputs** go to the directory of the earlier run. The new output of an item replaces what a failed attempt left there. A sandbox has a new name, so its output gets a new directory next to the old one.
- **Settings**, items and the snapshot come from the earlier run. Only `-n` (with items), `--parallel`, `--retries`, `--gpu`, `--after`, `--timeout`, `--max-runtime`, `--idle`, `--name` and `--json` can be changed. The files of `--input`, `--env-file` and a recipe file are read again as they are now. The snapshot has to exist still, so don't prune it before.
- **Results.** The new run lists the finished work of the earlier one too, so you can resume it again. Always resume the newest run of such a series; modalbox refuses the others and names it. If nothing is left to do, no sandbox is created, the exit status is 0, and `run_id` is empty in the `--json` output.

A run that is still going on can't be resumed. Sandboxes that the earlier run left behind are not used again; `--resume` lists them so that you can remove them.

### How sandboxes get shut down

1. Each sandbox is removed as soon as its own work ends, whether it succeeded, failed or timed out. The exception is one that still [holds output](#batch-runs), which is paused. With `--items` and `--retries`, a few idle ones stay as well: one for each retry that the items still running have left, so that a failed item finds another sandbox. Ctrl-C, closing the terminal, or ending the program that the output is piped to stops the commands and removes the sandboxes, except those with finished output that isn't copied yet, which are paused. Pausing can take many minutes; press Ctrl-C again to see what is left, and once more to exit without waiting. Start the run with `nohup` if it should survive a closed terminal.
2. `--max-runtime` (default 1 hour) is set as the sandbox's timeout on Modal, so a sandbox ends even if your machine disappears. A persistent `sx-` sandbox, which only non-GPU profiles use, is paused instead: the command stops, and the box stays until you remove it.
3. If a sandbox can't be terminated, its box stays in `modalbox ls`, and `modalbox rm <box>` tries again. Pass `--yes` (`-y`) to skip the confirmation prompt in scripts while still keeping the local record if termination fails. `rm --force` (`-f`) skips confirmation and drops the record even if termination fails, warning that the sandbox may still be billed.
4. `modalbox reap` lists running modalbox sandboxes that no local box refers to, and `modalbox reap --yes` terminates those created on this machine, up to 8 at a time. After Ctrl-C it starts no more, and names each sandbox that it did not terminate or that may or may not have ended. It skips boxes that this machine is still creating or waking. It can't see `sx-` sandboxes, which carry no tags, or creates in progress on other machines, so be careful with `--all-hosts`.

### What it costs

The summary ends with an estimate from list prices (read on 2026-12-13) and the command that shows what Modal billed for that run:

```bash
modalbox cost --filter modalbox_run=<run id>
modalbox cost --since 72h                    # per box; at most 168h back
modalbox cost --by tag team                  # per value of a tag set with --tag team=...
```

The estimate covers sandboxes that were lost and their replacements. It leaves out CPU and memory used above the profile's floor. How soon usage appears in Modal's stats is not documented, so a run that just ended may be missing.

## Recipes

A recipe is a TOML file that describes a workload: GPU preferences, image layers, setup commands, Volumes, an optional service, and a batch command.

```bash
modalbox recipe ls
modalbox run --recipe blender -n 4 --input ./scene.blend --collect ./renders
modalbox up studio --recipe comfyui          # the same kind of recipe as an interactive box
```

The first `run` of a recipe on a machine creates one extra billed sandbox, runs the setup in it, saves a snapshot and removes it. It prints the licence and the maximum cost of the setup time first. Later runs start from the snapshot until you change something that shapes it: the image, setup, `env`, Volumes or Secrets. A run doesn't start the recipe's service and opens only the ports you give with `--port`. `modalbox recipe prepare` does only this step. If another process on the machine is already preparing the same recipe, the second one stops with an error instead of paying for it again.

**All four built-in recipes are `untested`:** they were written from upstream documentation and have not been brought up on Modal.

| Recipe | GPU preference | Before you use it |
| :--- | :--- | :--- |
| `blender` | L4, T4 | Blender 5.2.5 LTS, Cycles on CUDA. With `-n N`, each sandbox renders every Nth frame. |
| `comfyui` | L4, A100 | **The web UI has no authentication. Anyone with the Modal tunnel URL for port 8188 can use it**, so don't share the URL (use `modalbox tunnel` for private access without exposing a port). Setup downloads about 17 GB of FLUX.1 [schnell] weights to a Volume. |
| `trellis` | A100, H100 | **Treat as non-commercial.** The TRELLIS.2 code and weights are MIT, but it loads nvdiffrast, nvdiffrec and RMBG-2.0, which are non-commercial. Needs a Modal secret `huggingface-secret` with an `HF_TOKEN` that has been granted access to two gated models (DINOv3 and RMBG-2.0). |
| `hunyuan3d` | A100, H100 | **Tencent's licence does not apply in the EU, the UK or South Korea, so use there is unlicensed.** It also requires a separate licence above 1 million monthly active users and forbids using outputs to improve other AI models. |

`modalbox recipe ls` prints each recipe's `licence` field in full. It is a summary, so read the upstream licences before you rely on it. To write your own recipe, save the output of `modalbox recipe show NAME` as `./name.toml`, edit it, and run `modalbox recipe check ./name.toml`. Your own recipes don't need a `description`, `status`, `status_note` or `licence`. Its batch command should read `$MODALBOX_INPUT` and write to `$MODALBOX_OUTPUT`.

Ctrl-C during `recipe prepare` removes the sandbox. During `up --recipe` it pauses the box, as a failed setup does. In both, press Ctrl-C again to see what is left, and once more to exit without waiting.

## Snapshots

```bash
modalbox snapshot ml --name base-v1          # kept until you delete it; --ttl 14d lets it expire
modalbox up ml2 --gpu L4 --from base-v1
modalbox snapshot ls
modalbox snapshot rm base-v1                 # deletes the image on Modal, permanently
modalbox snapshot prune                      # lists images nothing here uses; --delete deletes them
```

- `snapshot rm` and `snapshot prune --delete` **permanently delete images on Modal**. They check only this machine's state, so look through the list first if you gave an image ID to another machine or script. `snapshot rm --keep-image` removes only the local record.
- Pausing a GPU box, `fork`, `run --from <box>` and `up --from <box>` each leave an image that **does not expire**. These accumulate, and Modal's SDK has no call to list them, so run `prune` now and then.
- When a GPU box stops by itself, its last state is in an exit snapshot, which Modal keeps for 30 days. `ls`, `status` and `doctor` warn in the last 7 days.
- If Modal can't say whether that exit snapshot exists, `wake` fails rather than continue from an older snapshot, and you can try again. `modalbox wake ml --accept-older-snapshot` continues from the older one and loses what changed after it.
- A GPU box wakes on the GPU type it was created with, and can't start while Modal has none free. `modalbox wake ml --gpu L4,A10G,A100` accepts other types, in order of preference, and the box keeps that list for later wakes. Its files stay the same, but the hourly price is that of the GPU it gets.

## Upload speed

In Modal's Go SDK v0.12.1, each write to an exec's stdin is one unary RPC that the caller waits for (`cpStdin.Write` calls `TaskExecStdinWrite`). SFTP hands modalbox 32 KiB at a time. At about 35 ms per round trip that allows roughly 0.9 MiB/s, and the benchmark below measured 0.79 MiB/s up against 7.06 MiB/s down.

modalbox now keeps one write in flight and sends whatever arrived meanwhile as the next one, up to 256 KiB. A single keystroke is still sent at once. **The effect has not been measured on Modal.** To compare, in a checkout:

```bash
MODALBOX_EXEC_STDIN_CHUNK=off make bench    # one RPC per read, as before
make bench                                  # batched; the variable also takes a size, such as 1M
```

`modalbox run --input` also compresses what it sends, if the image has a working `gzip`; without one the files go as they are, and nothing needs to be set. This helps with text: a Go source tree shrank to about a quarter. Images such as JPEGs, and other files that are compressed already, don't get smaller, so copying them takes as long as before. The file counts and sizes that modalbox prints are those of your files, not of what was sent. This has not been measured on Modal either.

## Benchmark

`make bench`, in a checkout, builds and runs `cmd/modalbox-bench`, a separate program that is not part of the release. It times what a user waits for, on real, billed `bench-<hex>` boxes that it removes afterwards. If you interrupt it while a box is waking, it lets the wake finish first (up to 30 seconds), so that the new sandbox can be removed too. The defaults are 3 runs, the `lite` profile and an 8 MiB payload. This is an excerpt from one such run, on one machine on one day, in a workspace without persistent sandboxes. **It predates the upload batching described above.**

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

`ssh.connect` is a new connection to a running box, `ssh.exec` is a command over an open one, and `wake.ssh` is a connection to a paused box, including the wake. `create.persistent_rejected` is the time until Modal refused a persistent sandbox and modalbox fell back to an ordinary one. No GPU sandbox was measured.

For other settings, run `./bin/modalbox-bench` yourself: `--profile`, `--gpu`, `--runs` and `--size` change the setup, `--warmup` keeps a cold image build out of the first create, and `--json` prints the full report. With `MODALBOX_TIMINGS_FILE=/path/trace.jsonl`, every SSH connection through modalbox appends its own phase timings to that file.

## What is unverified

On 2026-12-24 the `lite`, `dev` (VM and gVisor) and `gpu` (T4) images were built and started on Modal, and create, SSH, SFTP, pause, wake, `run`, `fork --collect`, `cost`, listing with `reap`, and idle and session limits worked, each tried once or a few times. This is still open:

- **The built-in recipes** and the images they build.
- **`reap --yes`, `snapshot prune --delete`, the MCP run tools, and runs with many sandboxes** have unit tests with fakes but have not run against Modal.
- **Idle timeout during a long command.** GPU boxes have an idle timeout of 5 to 10 minutes. [Modal's documentation](https://modal.com/docs/guide/sandbox-lifecycle) says a sandbox is active while a command started with `exec` runs, which is how modalbox starts yours. One T4 sandbox with a 5-minute timeout did run a silent 7.5-minute command to its end. Work that you leave in the background after the command has ended does not count. `dev` and `lite` boxes were not tested.
- **Snapshots of large disks.** modalbox allows 20 minutes for a snapshot. How long a box with many gigabytes installed takes has not been measured. Keep model weights on a Volume.
- **Replacing lost sandboxes.** That Modal reports why a sandbox ended comes from the source of its SDK. No preemption, out-of-memory kill or replacement has been seen on Modal yet.
- **Expired images.** How Modal reports a snapshot that has expired, as opposed to one that was deleted, has not been observed.

## Devboxes

The same boxes work as longer-lived development machines. A box pauses when it is idle, and connecting to it wakes it.

```bash
modalbox up dev1 --volume hf-cache:/cache --port 3000,8000 \
  --repo https://github.com/org/app.git --env-file ./.env.local
modalbox ssh dev1 -- claude                  # -A forwards your SSH agent; -L forwards ports
modalbox tunnel dev1 3000                    # private localhost forwarding over SSH
sftp modalbox-dev1
modalbox ls --refresh                        # status and estimated hourly rate
modalbox pause --all
```

SSH and SFTP run over Modal's exec stream into an on-demand `sshd -i`, so no SSH port is open. A box has no open ports at all unless you ask for them with `--port` or use a recipe that lists some.

`ls` shows what this machine has on record. `ls --refresh` and `status` ask Modal first. If they can't connect within 6 seconds, or every server refuses, they print a warning and show the record, which can be out of date; `doctor` reports a failure. Commands that start, change or remove a box try for a minute. Ctrl-C ends the wait at once.

**A port you expose is public.** `--port 3000` gives the box a Modal tunnel URL for that port, and anyone who has the URL can use whatever listens there. modalbox puts no login in front of it. To reach a port privately, leave out `--port` and forward it over SSH: `modalbox tunnel dev1 3000` (binds `127.0.0.1` by default; `<local>:<remote>` and multiple ports work too, or pass `-L` to `modalbox ssh`). `modalbox status <box>` lists the exposed ports and who can reach them.

Every box has Ubuntu 24.04, Python 3 and `git`. `dev` boxes also have `claude`, `codex`, Go, Node.js 22, `gh`, a C compiler, `ripgrep`, `fd` and `tmux`, and Docker, which starts on first use. `lite` and `gpu` boxes leave these out so that their image stays small; install what a job needs with `sudo apt-get install` (`build-essential python3-dev` for Python packages that compile), and Python packages in a virtual environment (`python3 -m venv`).

| Profile | Runtime | CPU / memory floor | Idle timeout | How it pauses |
| :--- | :--- | :--- | :--- | :--- |
| `dev` (default) | VM | 0.5 CPU, 512 MiB | 30m | Persistent sandbox (`sx-`) |
| `lite` | gVisor | 0.25 CPU, 256 MiB | 30m | Persistent sandbox (`sx-`) |
| `gpu` (implied by `--gpu`) | gVisor | none | 10m (5m to 10m) | Snapshot, then a new sandbox on wake |

Persistent sandboxes are not available in every workspace. Where Modal refuses them, `dev` and `lite` boxes are snapshot-backed like `gpu` ones.

`modalbox pause --all` pauses up to 8 boxes at the same time, because each is billed until its own pause is done. It reports them in the order of `modalbox ls`, and while a large disk is being saved it says every 30 seconds what it is waiting for. If a box can't be paused, the others still are; the command names every box that may still be running and exits with an error. After Ctrl-C it starts no more pauses. A box whose snapshot wasn't finished keeps running, and one whose snapshot exists is still paused.

### Editors and SSH clients

`modalbox init` writes a `Host modalbox-*` block, so any OpenSSH client can connect to `modalbox-<box>` as user `dev`:

```bash
cursor --remote ssh-remote+modalbox-dev1 /home/dev/workspace
code   --remote ssh-remote+modalbox-dev1 /home/dev/workspace
ssh modalbox-dev1 -- codex app-server
```

`modalbox status <box>` prints the SSH host and the URLs of exposed ports.

### Fork a box for coding agents

```bash
modalbox fork dev1 -n 5 --collect ./forks --timeout 45m -- claude -p "fix the flaky test in pkg/queue"
```

This snapshots `dev1` once, starts `dev1-f1` to `dev1-f5` from it, and runs the command in each clone's repo checkout. Each clone's changes are saved as `./forks/<run id>/<clone>.patch`, and the clone is paused as soon as that is done, without waiting for the others. Apply one with `git apply`, or open the clone with `modalbox ssh dev1-f3`.

- The patch holds commits, edits and new untracked files made by the command. Ignored files, and uncommitted work that `dev1` already had, are left out. An existing patch is never replaced. If a patch can't be copied, its clone is paused even with `--after rm`. That includes a clone whose working directory isn't in a git repository, because there is no patch to make from it. The summary says why, and how to copy the files or discard them, and `fork` exits with an error.
- `--after pause|keep|rm` decides what happens to the clones. The default is `pause` with a command and `keep` without one. `-n` is 1 to 16, default 2.
- Clones inherit the source's profile, GPU, exposed ports, secrets, Volumes and tags. The command sees `MODALBOX_FORK_INDEX` (1 to `_COUNT`, whatever the number in the clone's name), `_COUNT`, `_NAME` and `_SOURCE`.
- Wake a paused persistent `dev` or `lite` box before you fork it.

## MCP server

`modalbox mcp` lets an MCP client manage boxes and start batch runs. `setup` registers it:

```bash
modalbox setup claude-code --allow-dir ~/renders     # or claude-desktop, codex, cursor, all
modalbox setup all --dry-run                         # preview; --uninstall removes it
```

- **Box tools:** `modalbox_list`, `_create`, `_wake`, `_pause`, `_exec`, `_status`, `_snapshot`, `_rm`. For `_create`, giving a `gpu` implies the `gpu` profile. If the connection breaks and part of a command's output is lost, `_exec` returns an error with the exit code and the output that did arrive.
- **Run tools:** `modalbox_recipes`, `modalbox_run` (with `dry_run` to see the plan first), `modalbox_run_status`, `modalbox_run_cancel`.
- All tools refuse arguments they don't know, so a misspelled one has no silent effect.
- **Overlapping calls.** Commands in up to 16 different boxes run at the same time, if the client sends the calls without waiting for each answer. Those in the same box run one after another. `_list` and `modalbox_recipes` are answered meanwhile, but calls that create or change boxes wait for everything before them, and later calls wait for those. Not every client sends overlapping calls: Claude Code's documentation promises them only for tools that change nothing, so `_exec` calls of one conversation may still come one by one, and Codex has a setting for it, `supports_parallel_tool_calls`, which is off by default.

**An agent can upload any file in an allowed directory** to a sandbox with network access, so allow only directories you would share. `--allow-dir` can be repeated, and `setup` writes it into the client's registration. Running `setup` again without it keeps the registered directories; with it, they are replaced. If none are registered, runs may use the directory the server was started in, or no local files at all if that is, or contains, your home directory.

`setup` changes only modalbox's own entry in a client's config and keeps an `env` block and arguments you added to it. The exceptions are Claude Code (with `claude` installed) and Codex (with `codex` installed), which register through the client's own `mcp add` command: if an existing entry has to be replaced, `env` and other settings in it are lost. `setup` names them first, and `--dry-run` shows this without changing anything. When `codex` is not on `PATH` (or `--config` is given), `setup codex` still updates `~/.ssh/config` and prints a copy-pasteable TOML snippet for `config.toml` instead of editing it directly. Config files are written with mode 0600, and symlinks, including `~/.ssh/config`, are followed rather than replaced.

One server allows 3 active runs and 16 sandboxes at a time. Its runs end when the client disconnects: their sandboxes are removed, or paused if they hold finished output that isn't copied yet. If the client kills the server before such a pause is done, the sandbox stays in `modalbox ls` and is billed until its [maximum runtime](#how-sandboxes-get-shut-down) unless you pause or remove it. Use `modalbox run` for work that must outlive the client. Tools report problems such as an expiring snapshot in `warnings`, and `modalbox_run_status` shows output that couldn't be copied as `unsaved_output`.

## Hub server

`modalbox serve` runs the hub control REST API (`/api/v1/*`) and SSH WebSocket bridge (`/api/v1/boxes/{name}/ssh`) so other machines can list, wake, pause and connect to your boxes without holding Modal credentials. By default it listens on `127.0.0.1:4321`; pass `--addr` to bind another address, or put a reverse proxy (such as Tailscale Serve, Caddy or nginx) in front of it.

```bash
# On the machine that holds the Modal credentials
modalbox serve --addr 0.0.0.0:4321           # creates and prints a hub token the first time

# On another machine, without Modal credentials
modalbox init --hub http://<hub-host>:4321 --hub-token "<token>"
modalbox ssh web
modalbox tunnel web 3000                     # private port forwarding works through the hub too
```

A hub client can list, wake, pause, SSH into and tunnel ports to boxes. The hub finishes a pause even if the client disconnects. `up`, `run` (also `run ls` and `run show`), `recipe prepare`, `fork`, `rm`, `snapshot`, `reap` and `cost` must run on the hub machine, and so must the benchmark.

### Authentication

Whoever can reach the hub API can inspect, wake, pause and open SSH sessions to your boxes. It tells requests apart as follows.

| Request | `GET /api/v1/health` | Other `/api/v1/*` |
| :--- | :--- | :--- |
| Local | Open | Hub token, if one is configured |
| Remote | Open | Hub token |
| Remote, no hub token configured | Open | `403` |

A request is local only if it comes from a loopback address, has no forwarding header (`X-Forwarded-*`, `Forwarded`, `X-Real-Ip`, `Tailscale-*`), and its `Host` is `localhost`, `*.localhost` or a loopback IP. Traffic through reverse proxies such as Tailscale Serve, Caddy or nginx is therefore remote, and so are web pages that use DNS rebinding.

> **Don't forward the serve port at the TCP level without a hub token.** `ssh -L`, `socat` and `tailscale serve --tcp` deliver connections from loopback without forwarding headers, so they look local and skip the token check if no `hub_token` is configured. Set `--hub-token` / `hub_token` or use an HTTP reverse proxy or non-loopback `--addr`.

- **Token.** `serve` creates one automatically when `--addr` is non-loopback and none is set, and saves it as `hub_token` in `~/.modalbox/config.toml`. `--hub-token` or `MODALBOX_HUB_TOKEN` sets your own (also required if you expose loopback `serve` behind an HTTP reverse proxy). To rotate it, change it and restart `serve`.
- **Clients** send `Authorization: Bearer <token>` (or `X-Modalbox-Auth: <token>`).
- **Failed attempts** are limited to 10 per minute for each remote client. After that, every request with a credential gets `429` until the minute is over, even with the right token.

## Command reference

`modalbox <command> --help` has every flag.

| Command | Purpose |
| :--- | :--- |
| `run [flags] -- cmd...` | Start N short-lived sandboxes, run a command in each, collect outputs, remove them |
| `run --resume <run id>` | Do what an earlier run did not finish |
| `run ls`, `run show <run id>` | List past runs; show one, or its saved logs |
| `recipe ls`, `show`, `check`, `prepare` | List, print, validate and prepare recipes |
| `snapshot <box>`, `snapshot ls`, `rm`, `prune` | Take, list and delete snapshots |
| `cost`, `reap` | Show what Modal billed; find sandboxes left running |
| `up <box>`, `wake`, `pause`, `rm` | Create a box and manage its lifecycle |
| `fork <box> [-- cmd...]` | Clone a box N times, optionally run a command in each |
| `ls`, `status <box>` | Inspect boxes, their ports and how to connect |
| `ssh [flags] <box> [-- cmd...]` | Open a shell, forward ports (`-L`), or run a command |
| `tunnel <box> <port...>` | Forward local ports to a box over SSH (loopback by default) |
| `serve`, `mcp`, `setup <client>` | Hub control API and SSH bridge, MCP server, client registration |
| `init`, `doctor` | Set up and check |

State is in `~/.modalbox` (`MODALBOX_DIR` changes this) and belongs to one machine: another machine does not see your boxes, snapshots, prepared recipes or past runs unless it connects through the hub.

## Development

```bash
make check       # gofmt, go vet, go test -race, bash -n on the scripts
make build       # ./bin/modalbox
make build-all   # macOS, Linux and Windows on arm64 and amd64, into ./dist
make smoke       # end-to-end test on Modal; creates billed sandboxes
make bench       # cmd/modalbox-bench on Modal; creates billed sandboxes
```

[CI](.github/workflows/ci.yml) runs `make check` on Linux and macOS and cross-compiles all targets. Pushing a `v*` tag runs the [release workflow](.github/workflows/release.yml), which publishes the binaries and `checksums.txt`. [NOTES.md](NOTES.md) records what we learned about the Modal Go SDK and how the code is organised.

## License

[MIT](LICENSE)
