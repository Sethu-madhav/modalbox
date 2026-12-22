# Notes on the Modal Go SDK and modalbox internals

For people working on the code. SDK statements are about `github.com/modal-labs/modal-client/go` v0.12.0; check them again when you upgrade.

Each platform statement has one of these sources:

- **Observed:** seen in a real call to Modal.
- **SDK:** read in the SDK's source, doc comments or changelog, not tried.
- **Docs:** from Modal's documentation, not tried.
- **Unknown:** we could not find out.

## 1. Client

- The module path is also the package path: `github.com/modal-labs/modal-client/go`, package `modal`. There is no `/modal` subpackage.
- Create a client with `modal.NewClient()` or `modal.NewClientWithOptions(&modal.ClientParams{TokenID, TokenSecret, Environment})`.

## 2. Persistent sandboxes (`sx-`)

`dev` and `lite` boxes ask for a persistent sandbox (`ExperimentalPersistent: true`) and are paused and resumed with `ExperimentalPause` and `ExperimentalResume`.

**Fallback.** A workspace without access gets `PermissionDenied: Persistent Sandboxes are not available for this workspace yet.` (observed). `Create` then makes an ordinary V1 sandbox (`sb-`) with `enable_exit_snapshot`, and the box follows the snapshot lifecycle in section 4. Code outside `internal/core` should not depend on which kind it got.

**What `createSandboxPersistent` rejects (SDK).** Non-zero `Timeout` and `IdleTimeout`, `Env`, `Tags`, `Name`, PTY, GPUs, memory snapshots, and ephemeral secrets (`Secret.FromMap`). Named secrets work. `SetTags` is rejected too.

**Session limits.** The SDK always puts a 60-minute session timeout and a 5-minute idle timeout in the definition (SDK). modalbox asks for its own limits through the experimental options `persistent_sandbox_session_idle_timeout` and `persistent_sandbox_session_timeout`. The SDK forwards them without interpreting them, so a successful create does **not** show that Modal applies them (unknown). If Modal rejects the options, the create is retried without them, and the box records the SDK's limits (300 s and 3600 s) and a warning event.

**Draining.** `drain_timeout_secs` must be an `int` from 1 to 600 and defaults to 60 (SDK). modalbox sends 30. Other experimental options must be `bool` or `string`.

**Tunnels.** URLs belong to the `sx-` object, so they stay the same across a pause and can be read without waking it (SDK).

**Bootstrap.** `Env` is rejected at create, so `Create` runs `modalbox-init --bootstrap` through `Exec`, which does accept `Env`. It writes `/home/dev/.ssh/authorized_keys` and `/etc/modalbox/config.env`, then sends `SIGUSR1` to PID 1 (`/run/modalbox/init.pid`). PID 1 starts the services, so they don't belong to the exec's process group. On each resume, `modalbox-init` reads `config.env` again.

## 3. Paused or running

For an `sx-` sandbox, `Poll` returns `(nil, nil)` both when it is running and when it is paused; it returns an exit code only after termination. `WaitUntilReady` returns `modal.SandboxPaused` when it is paused. So:

- `RefreshStatus` uses `Poll` to detect termination, then a short `WaitUntilReady`.
- `EnsureRunning` calls `WaitUntilReady` first and resumes only if the sandbox is paused. An expired caller context returns without resuming.

Pausing is not an exit. Only termination produces an exit snapshot (SDK).

## 4. Snapshot-backed boxes

These are all GPU boxes, and `dev` and `lite` boxes after the fallback. The SDK creates GPU sandboxes on the V1 backend only. `gpu` with `runtime=vm` is rejected in profile validation.

**Image lifetime.** `SnapshotFilesystem` with nil params or a zero `TTL` gives an image with a hard 30-day cutoff. `modal.NoExpiryTTL` (-1) keeps it (SDK; the default changed for `SnapshotFilesystem` in an earlier SDK release). The backend wrapper turns a zero TTL into `NoExpiryTTL`. Go through it rather than calling the SDK directly.

**Time limit.** `SnapshotFilesystem` gives up after 55 seconds unless `Timeout` is set (SDK). modalbox does not set it. Whether that is enough for a disk with many gigabytes of setup is unknown.

**Pause** takes a snapshot with `NoExpiryTTL`, records it, and then terminates the sandbox.

**Exit snapshots.** With `enable_exit_snapshot`, Modal also saves the disk whenever the sandbox exits. We can't choose the lifetime of that image; it is 30 days (docs). If Modal rejects the option, the box is created without it and gets `ExitSnapshotRejected`, because its files are then lost if it stops by itself.

**Which snapshot a wake uses:**

1. If `pause` stopped the box, the pause snapshot (`Box.SnapshotIsFinal`). The exit snapshot of the same sandbox is only a fallback for when the pause image is gone, because it expires.
2. If the sandbox stopped by itself, for example at its idle timeout, the exit snapshot, which is newer than anything on record.

**Looking up an exit snapshot has three outcomes** (`findExitSnapshot`). Keep them apart:

| Outcome | SDK result | What modalbox does |
| :--- | :--- | :--- |
| Found | An image ID | Uses it |
| Certainly none | `SnapshotCreationError`, `InvalidError`, `NotFoundError` | Continues from the older snapshot and warns |
| Unknown | `TimeoutError`, internal and transport errors | Returns `types.ErrExitSnapshotUnknown`; the wake fails |

In the unknown case the box keeps its sandbox ID, which is the only way to ask again. `wake --accept-older-snapshot` is the user's decision to give up the newer state. Don't add a silent fallback here.

**Expired images.** `isImageGoneError` needs the image ID in the error text, because a missing secret, Volume or app is also a `NotFoundError`. How Modal reports an expired image is unknown.

### Snapshot images on record

The SDK has no call to list snapshots or to read an image's expiry. The `snapshot_images` table in `state.db` is therefore the only index, and it covers only what this machine took. The first record of an image wins. `snapshot prune` works from this table.

**Code that starts a sandbox from an image must call `noteImageUse(ctx, imageID)` before the create call.** Until the box is saved, nothing else shows that the image is in use, and a `snapshot prune --delete` in another process could delete it. `Create` and the wake path already do this.

## 5. Locking

Desktop clients often start several `modalbox ssh-proxy` processes at once. `ModalClient.lockBox` takes an in-process mutex and then a file lock on `<state dir>/locks/<box>.lock` (`flock` on Unix, `LockFileEx` on Windows), and rereads the box from SQLite. This keeps two processes from waking, and paying for, the same box twice.

## 6. Exec, stdin and SSH

SSH runs `/usr/sbin/sshd -i -e` through `Sandbox.Exec` with `modal.Pipe` for stdout and stderr, so no `sshd` daemon runs in the box. Execs go through the Task Command Router.

**Stdin is not a stream.** Each `cpStdin.Write` is one unary `TaskExecStdinWrite` RPC with a byte offset, and the call returns only after the response (SDK). `Close` sends EOF. Throughput is therefore at most the write size divided by the round-trip time. With 32 KiB writes and about 35 ms that is 0.9 MiB/s; the benchmark measured 0.79 MiB/s (observed).

**Batching.** `stream.WrapExecStdin` keeps one write in flight, sends at once when none is, and collects what arrives meanwhile into the next write, up to 256 KiB. A full buffer blocks the writer. The SSH proxy, the hub's SSH bridge and `run --input` use it, and new code that sends bulk data to stdin should too. `MODALBOX_EXEC_STDIN_CHUNK` sets the size (4 KiB to 3 MiB) or turns batching off (`0` or `off`). The effect on Modal is not measured. The router's size limit for this RPC is undocumented; 256 KiB is the SDK's own `streamingStdinChunkSize`.

**The streaming alternative.** The SDK has a client-streaming `TaskExecStdinWriteStream`, but reaches it only through `Sandbox.Filesystem` writes, which need an `io.ReadSeeker`. That rules it out for SSH. It could suit `run --input`, which does not use it today.

**Running as `dev`.** `core.DevArgv` wraps a command so that it runs as an SSH login would: user, `PATH`, `~/.modalbox_env` and working directory. Arguments are passed as argv and never joined into a string. Exit code 127 with a `modalbox:` message means that the directory could not be entered.

**SSH through the hub.** Without local credentials, `ssh-proxy` opens a WebSocket to `/api/v1/boxes/{name}/ssh` on the hub, which wakes the box and bridges the exec. The hub checks the bearer token and the `Origin`. `auth-proxy.js` in `image/init.sh` has a similar handler at `/__modalbox/ssh` on port 3773.

## 7. Tags, listing and cost

**Tags.** Every V1 or V2 sandbox gets the tags in `internal/core/tags.go`; `run`, `fork` and `recipe prepare` add `modalbox_run`, and recipes `modalbox_recipe`. If Modal rejects the tags, the sandbox is created without them and the box gets `TagsRejected`. `reap` can't find such a sandbox, or any `sx-` one, and `cost` counts them as "(untagged)".

**Listing** (SDK). `Sandboxes.List` asks a single backend: V2 by default since SDK 0.11.0, or V1 when the client was created with `MODAL_SANDBOX_V2=0`. GPU sandboxes are always V1, so a V2 listing may leave them out. `ListSandboxes` therefore lists through two clients and merges by ID. We inferred this from the source and have not confirmed that one listing would miss them. The list gives only IDs, so there is one `GetTags` call per sandbox, and `modalbox_created` holds the creation time.

**Cost** (SDK). `App.Sandboxes.Stats` covers at most 7 days. The start must be on a UTC hour, so modalbox rounds it down. Amounts are decimal strings; add them with `math/big`, not as floats. How soon usage appears is unknown.

## 8. GPUs

- One type is sent as `SandboxCreateParams.GPU` and a preference list as `GPUs`. The SDK doesn't allow both.
- The SDK drops the control plane's `TaskInfo.gpu_type`, so the granted GPU is not exposed. For preference lists, modalbox runs `nvidia-smi` in the sandbox with a 20-second limit. If that fails, the type stays unknown and the cost estimate is an upper bound.
- Prices in `internal/types` were copied from modal.com/pricing on 2026-12-13.
- Whether a running exec counts as activity for a sandbox's idle timeout is unknown. The SDK's documentation doesn't say.

## 9. Images

The default image is `ubuntu:24.04` plus `DefaultImageCommands`, built on Modal. No local Docker is needed. Keep `internal/core/image.go`, `image/Dockerfile`, `image/init.sh` and `image/docker-lazy.sh` in step.

A recipe image is built in this order:

1. **The recipe's base**, which must be Ubuntu 22.04 or 24.04; the first step checks this and fails the build otherwise.
2. **The portable modalbox layer.** It clears `ENTRYPOINT`, because Modal replaces only `CMD` and an entrypoint in the base would wrap `modalbox-init`. It keeps the base image's `PATH` and picks the Docker apt suite from `/etc/os-release`.
3. **The recipe's commands**, one `DockerfileCommands` call each, so that each is cached as its own layer. Only `RUN`, `ENV` and `WORKDIR` are allowed. Modal ignores `USER` and builds as root.
4. **Environment capture** into `/etc/profile.d/00-modalbox-image-env.sh`. SSH logins and `sudo` don't inherit the container's `ENV`, so without this a CUDA image's `PATH` and `LD_LIBRARY_PATH` would be missing.
