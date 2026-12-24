# Working on modalbox

modalbox is a Go CLI, shipped as one static binary, that runs work on [Modal](https://modal.com) Sandboxes. Its main use is short GPU jobs: start several sandboxes, run something in each, copy the results back, remove them. It also keeps longer-lived devboxes that you reach over SSH, through a hub, or from an MCP client.

- `README.md` is for users: commands, flags and behaviour.
- `NOTES.md` is for people changing the code: how the Modal SDK behaves, and why the locking, snapshot and cleanup code is the way it is. **Read the matching section before you change `internal/core`, `internal/batch`, `internal/fanout`, `internal/mcp`, `internal/ssh` or `image/init.sh`.**

## Commands

```bash
make build      # bin/modalbox
make check      # gofmt, go vet, go test -race, bash -n on the shell scripts
make build-all  # all six release targets, into dist/
GOOS=windows go vet ./...
go test -race -count=1 -run TestName ./internal/core
```

Before you push, run `make check`, `make build-all` and the Windows vet. CI runs the same, with tests on Linux and macOS.

While you work, test the packages you changed (`go test -race ./internal/batch`), and keep the full run for the end.

**A red `check (macos-latest)` without any steps is not a test failure.** GitHub had no macOS runner within 15 minutes; `gh run view <run>` then says "The job was not acquired by Runner". Start it again with `gh run rerun <run> --failed`. The wait for a runner is often 5 to 10 minutes, so don't sit in a loop for it: go on with something else and look again later. Don't merge on a red check without having read why it is red.

**These use a real Modal account and cost money. Ask first, every time:** `make smoke`, `make bench`, `modalbox-bench`, and any `modalbox` command that creates or wakes a sandbox (`up`, `wake`, `run`, `fork`, `recipe prepare`, `ssh`). `make smoke` also exits 0 when it finds no credentials, so read its output before you call it a pass.

## Where things are

| Path | Contents |
| :--- | :--- |
| `cmd/modalbox` | Cobra commands, flags, output, signal handling |
| `cmd/modalbox-bench`, `internal/bench` | The benchmark, a developer tool that is not released |
| `internal/core` | The only package that should call the Modal SDK: create, wake, pause, snapshot, exec, tags, cost |
| `internal/batch`, `internal/fanout` | `run`, `fork` and recipe preparation; parallel sandboxes and copying results |
| `internal/boxops` | Operations that combine a Modal call with the saved record |
| `internal/mcp`, `internal/proxy`, `internal/ssh` | MCP server; hub; SSH transport and `~/.ssh/config` |
| `internal/setup`, `internal/userfile` | Setting up desktop clients; safe edits of files the user owns |
| `internal/store` | SQLite state (`state.db`) |
| `internal/types` | Shared types and interfaces, GPU list, prices |
| `image/` | What runs inside a box: `init.sh` (PID 1, SSH host keys, recipe services), Dockerfile |
| `recipes/` | Built-in workloads as TOML, embedded in the binary |

## Rules that are easy to break

**Never lose the user's output, and never leave a sandbox billing unnoticed.**

- A copy that failed or was cut short is not a success. Pause the sandbox instead of removing it.
- Clean up with a context that ignores cancellation. If a sandbox may still be running, return an error that names it.
- A new command that creates sandboxes goes into `sandboxOwners` in `cmd/modalbox/hangup.go`.
- In messages, suggest `modalbox rm`, not `rm --force`, which can drop the only record of a sandbox.

**Several modalbox processes run at the same time.** Take the lock that `NOTES.md` section 5 names. Check `Box.SameBox` before acting on a record you found by name, because names are reused.

**Files the user owns**, such as `~/.ssh/config` and `~/.codex/config.toml`, go through `internal/userfile`. It follows symlinks and writes them as 0600. Change only modalbox's own part.

**The binary stays portable.** No cgo. Platform code goes in its own file with a `//go:build` line; Go ignores a `_unix` suffix without one.

**Things that must change together:**

- `internal/core/image.go`, `image/Dockerfile`, `image/init.sh` and `image/docker-lazy.sh`.
- A new column in `boxes`: both the `CREATE TABLE` and the `boxColumns` list in `internal/store/sqlite.go`, so that existing databases get it. For `runs` and `run_items` the same in `internal/store/runs.go`.
- Prices in `internal/types/pricing.go` and `PriceTableDate`.
- Behaviour or flags, the command's `--help`, and `README.md`. If the reason isn't obvious from the code, `NOTES.md` too.

`image/init.sh` is saved inside snapshots, so an older version can meet a newer binary. Keep changes to it compatible.

## Tests

- Unit tests never contact Modal. `fakeBackend` in `internal/core/modal_test.go` stands in for the SDK; other packages have fakes of their own.
- Set `MODALBOX_DIR` to a temporary directory in any test that touches state. The default is the user's real `~/.modalbox`.
- For a bug fix, add a test that fails without the fix.
- CI machines are slow. Wait for a condition instead of a fixed time, and don't assert on speed.

## What we claim

Say only what has been seen. Passing tests don't show that something works on Modal. `NOTES.md` marks platform statements as observed, SDK, docs or unknown; keep doing that. A recipe stays `status = "untested"` until it has really run there.

## Git

- `master` is the only long-lived branch, locally and on GitHub. After a merge, delete the branch in both places, remove its worktree and run `git fetch --prune`.
- Don't delete `master` or a branch with unmerged work unless the user asks for exactly that.
- Other sessions may be using this checkout. Run `git status` before you switch branches, and leave changes you didn't make alone. For larger work, use a worktree under `.claude/worktrees/`.
- Commit subjects name the area and then the change: `ssh: do not wait for a snapshot of a running box`. Use the body for the reason.
- The repository is public. Pushing a `v*` tag publishes a release, so do that only when asked.
