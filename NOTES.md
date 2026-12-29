# Notes on the Modal Go SDK and modalbox internals

For people working on the code. SDK statements are about `github.com/modal-labs/modal-client/go` v0.12.1; check them again when you upgrade.

Each platform statement has one of these sources:

- **Observed:** seen in a real call to Modal.
- **SDK:** read in the SDK's source, doc comments or changelog, not tried.
- **Docs:** from Modal's documentation, not tried.
- **Unknown:** we could not find out.

## 1. Client

- The module path is also the package path: `github.com/modal-labs/modal-client/go`, package `modal`. There is no `/modal` subpackage.
- Create a client with `modal.NewClient()` or `modal.NewClientWithOptions(&modal.ClientParams{TokenID, TokenSecret, Environment})`.

### Connecting

**The SDK's constructor can block for 60 seconds** (SDK; also measured with local addresses that refuse or drop connections, not with Modal's servers). It has two servers by default. With more than one it returns only when one is connected or after 60 seconds, even if every attempt fails at once, and it takes no context. It also reads its settings from the environment, so `newSDKClient` holds `sdkEnvMu` and its overrides until the constructor returns. With one server it returns immediately, and the first request connects.

`connectSDKClient` in `internal/core/sdk_connect.go` therefore creates one client per server and chooses between them by the SDK's rules: the next server starts when the one before it has failed, or after 3 seconds. No constructor blocks, and nothing is left running when the caller gives up. The SDK exposes neither its list of servers nor a client's connection. `sdkServers` reads an unexported field, and `sdkConn` finds the connection with a request that an interceptor stops. After an SDK upgrade, `TestSDKServers` fails if the field is gone; compare `dialWithFallbacks` by hand.

- **Two kinds of patience.** `RefreshStatus` and `CheckAuth` are `brief`: they fail with `types.ErrModalUnreachable` after 6 seconds, or as soon as every server has failed once. gRPC reports that only after it has tried all addresses of a server, IPv4 and IPv6, or the proxy from `HTTPS_PROXY`. A separate test connection would not know about the proxy. Everything else is `patient`, and tries for 60 seconds as the SDK does. Only the connection has these limits, never the requests that follow.
- **Callers that wait at the same time share one attempt** and its result, per kind of patience. A failure is not kept, because `mcp` and `serve` run for a long time: the next caller tries again. A loop over boxes should stop at the first `ErrModalUnreachable`, as `ls --refresh` does.
- A caller that shows the local record after a failed check has to say so.

## 2. Persistent sandboxes (`sx-`)

`dev` and `lite` boxes ask for a persistent sandbox (`ExperimentalPersistent: true`) and are paused and resumed with `ExperimentalPause` and `ExperimentalResume`.

**Fallback.** A workspace without access gets `PermissionDenied: Persistent Sandboxes are not available for this workspace yet.` (observed). `Create` then makes an ordinary V1 sandbox (`sb-`) with `enable_exit_snapshot`, and the box follows the snapshot lifecycle in section 4. Code outside `internal/core` should not depend on which kind it got.

**What `createSandboxPersistent` rejects (SDK).** Non-zero `Timeout` and `IdleTimeout`, `Env`, PTY, GPUs, memory snapshots, and ephemeral secrets (`Secret.FromMap`). Named secrets work. Since v0.12.1 it accepts `Tags` and `Name`, which modalbox doesn't send yet. `SetTags` is rejected.

**Create waits for the first session.** Modal answers a create before the sandbox runs. Up to v0.12.0 the SDK returned at that point, and an exec in the next few seconds failed with `SandboxPaused` (observed 2026-12-24: 5 of 6 sandboxes; all accepted one 4 s later). Every modalbox up to v0.2.0 therefore fails to create a persistent box with "bootstrap persistent sandbox". v0.12.1 waits. If that wait fails or is interrupted, `Sandboxes.Create` returns no handle for a sandbox that may be running, so `noteCreatedSandbox` records its ID from the RPC and `CreateSandbox` terminates it.

**Only a wake may resume.** By default, v0.12.1 resumes a paused sandbox on every exec, snapshot and `WaitUntilReady`, so `modalbox ls` would wake every paused box. `newSDKClient` turns this off with `MODAL_SANDBOX_EXPLICIT_RESUME`, the only way besides the user's `.modal.toml` (SDK). Create clients only through `connectSDKClient`, which calls it.

**Pause has to wait.** `ExperimentalPause` returns when Modal has accepted the request, unless `Wait` is set. Only the wait reports that the state could not be saved (SDK).

**Session limits.** The options `persistent_sandbox_session_idle_timeout` and `persistent_sandbox_session_timeout` take an `int` of seconds, which goes into the sandbox definition (SDK, since v0.12.1). Without them it is 5 minutes idle and 60 minutes per session. Before v0.12.1 the SDK always sent those two and passed the options on without interpreting them. If they are rejected, the create is retried without them, and the box records the defaults (300 s and 3600 s) and a warning event. Modal applies both (observed 2026-12-24): two boxes with 90 s idle were paused when next looked at, 3 and 8 minutes later, and a command in a sandbox with a 60 s session ended after 58 s with exit code 137.

**Draining.** `drain_timeout_secs` must be an `int` from 1 to 600 and defaults to 60 (SDK). modalbox sends 30. A pause can't set another value. Other experimental options must be `bool` or `string`.

**Tunnels.** URLs belong to the `sx-` object, so they stay the same across a pause and can be read without waking it (SDK).

**Bootstrap.** `Env` is rejected at create, so `Create` runs `modalbox-init --bootstrap` through `Exec`, which does accept `Env`. It writes `/home/dev/.ssh/authorized_keys` and `/etc/modalbox/config.env`, then sends `SIGUSR1` to PID 1 (`/run/modalbox/init.pid`). PID 1 stops services that are no longer enabled and starts the enabled ones, so they don't belong to the exec's process group. On each resume, `modalbox-init` reads `config.env` again.

**`/run` is empty on a VM** at every start (observed 2026-12-24), whatever the image has there. `/var/lock` is a link to `/run/lock`, so `init.sh` creates that first. In v0.2.0 and older it doesn't, and exits, so `dev` boxes on the VM runtime can't start as persistent sandboxes. `lite` boxes on gVisor were not affected.

**Whose configuration is it?** A clone starts with the `config.env` of its source and runs with it until its own bootstrap. If PID 1 started services in that time, the clone would run what only its source should. With the `init.sh` of v0.2.0 and older, the source's token would also open T3 and SSH in the clone. So `Create` puts a random `--box-id` into the sandbox's command and sends the same value to the bootstrap as `MODALBOX_BOX_ID`, which saves it in `config.env`. While the two differ, PID 1 starts no services. Without `--box-id` it starts them.

- A resumed sandbox gets the same command again (observed 2026-12-24).
- `init.sh` is part of the snapshot, so a clone runs its source's version. Versions without `--box-id` have already started what was on record when the bootstrap arrives. The one in v0.1.0 also leaves a running auth proxy alone, so the clone keeps accepting the source's token and rejects its own.

**Ports.** A box asks for tunnels only for the ports in `ExtraPorts`, and a tunnel URL is public: modalbox sets no `InboundCIDRAllowlist`, and an empty list allows every address (SDK). For private access without exposing a port, users forward over SSH with `modalbox tunnel` or `modalbox ssh -L`. Versions up to v0.2.0 also gave every box port 3773 (`Box.EncryptedPort`), where the auth proxy in `init.sh` answered if the `t3` service was enabled. Such boxes keep the port:

- A wake requests it again and sends `MODALBOX_PORT` and the box's token, which the older `init.sh` in their snapshot or on their disk needs. Without a primary port, `MODALBOX_PORT` is left out.
- `EncryptedPort` is 0 for new boxes. Older binaries read 0 as 3773, so don't go back to one with the same `state.db`.

**`MODALBOX_SERVICES`** has three meanings for `image/init.sh`, on every kind of sandbox:

- Unset: keep the services on record in the filesystem. `buildBootstrapEnv` leaves it out when a box has no services.
- Empty: no services, and clear the record. Init scripts in images and snapshots from older versions ignore an empty value.
- `,`: enables nothing, and works with the older scripts too. `CreateOpts.NoServices` sends it. `run` uses this so that, for example, ComfyUI from the source box doesn't hold GPU memory.

## 3. Paused or running

For an `sx-` sandbox, `Poll` returns `(nil, nil)` both when it is running and when it is paused; it returns an exit code only after termination. `WaitUntilReady` returns `modal.SandboxPaused` when it is paused. So:

- `RefreshStatus` uses `Poll` to detect termination, then a short `WaitUntilReady`.
- `EnsureRunning` calls `WaitUntilReady` first and resumes only if the sandbox is paused. An expired caller context returns without resuming.

Pausing is not an exit. Only termination produces an exit snapshot (SDK).

### Why a sandbox ended

`Sandbox.Status` returns a state, and for a sandbox that is ending or has ended a `TerminationReason` such as `preempted`, `memory_limit` or `timeout`, with an exit code and a message if there are any (SDK, all of this section unless marked otherwise). `core.ModalClient.InspectTermination` turns it into a `types.TerminationInfo`. We have not seen any of these reasons on Modal yet.

- **Persistent (`sx-`) sandboxes have no status.** The call returns `InvalidError: Status isn't supported for persistent Sandboxes yet.` `InspectTermination` returns nil for them without asking, and nil means "not known", not "running". V1 (all GPU boxes) and V2 sandboxes have one.
- **Go by the state, not by `IsRunning`.** `IsRunning` is still true while a sandbox is `terminating`, when the reason is already there, and it is false for one that is not scheduled yet.
- `TerminationReason` is the closest reason that the SDK knows, and `TerminationReasonName` what the server said. A reason that we don't know is `unknown` and never leads to a replacement.
- `memory_contention` is both an out-of-memory error and the platform's doing: the sandbox used more than it had requested while its host was short of memory.
- **An exec in a sandbox whose host is gone may never return.** `ContainerProcess.Wait` retries `Unavailable` for ever if the command has no time limit. Whether that happens after a preemption is unknown. `runner.watch` in `internal/batch/ended.go` therefore asks for the status every 30 seconds while a sandbox works, and gives up on the exec one interval after Modal has said that the sandbox is ending.

## 4. Snapshot-backed boxes

These are all GPU boxes, and `dev` and `lite` boxes after the fallback. The SDK creates GPU sandboxes on the V1 backend only. `gpu` with `runtime=vm` is rejected in profile validation.

**Image lifetime.** `SnapshotFilesystem` with nil params or a zero `TTL` gives an image with a hard 30-day cutoff. `modal.NoExpiryTTL` (-1) keeps it (SDK; the default changed for `SnapshotFilesystem` in an earlier SDK release). `snapshotParams` turns a zero TTL into `NoExpiryTTL`. Go through the backend wrapper rather than calling the SDK directly.

**Time limit.** `SnapshotFilesystem` gives up after 55 seconds unless `Timeout` is set (SDK). `snapshotParams` sets `types.SnapshotTimeout`, 20 minutes. An earlier deadline on the context still applies, so give anything that pauses a box at least `types.PauseTimeout`. How long a very large disk takes is unknown.

**Pause** takes a snapshot with `NoExpiryTTL`, records it, and then terminates the sandbox. Once the snapshot exists, the rest ignores cancellation and has `types.SandboxCleanupTimeout`. If the sandbox can't be terminated, the box stays recorded as running and gets the image as an `ImageKindSaved` one: as a pause image it would count as the box's last state, and the next wake would lose what the sandbox did afterwards.

**Pausing all boxes.** `pauseAllBoxes` in `cmd/modalbox` runs up to 8 pauses at once with one client and one store. How many snapshots or pauses Modal handles at the same time for a workspace is unknown, and so is whether they slow each other down; 8 is a guess. Keep these properties:

- Each box has its own time limit, `pauseAllBoxTimeout`, which starts with its own pause and not while it waits for a free place. It is longer than `types.PauseTimeout` because the box may first wait for the lock while another process takes a snapshot. A limit is needed: for a persistent sandbox the SDK waits without one until the session has stopped (SDK).
- After a cancellation no pause begins, but the command waits for those under way, because one that has its snapshot still ends its sandbox and saves the box.
- Only one goroutine prints, in the order of the list. A slow box therefore holds back the lines of those after it, which is why there are status lines.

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

What counts as a use is decided in one place, `snapshotImageUsers`, for all images at once. Deleting can't be undone, so `prune --delete` asks again right before each delete (`stillUnused`), with fresh data for that image. It reads the image's own record last. A create notes the use there first and saves the box much later, so in the other order a use noted during the check would be missed. The deletes go one at a time on purpose: with several at once, images that are past their check would be deleted even if another process claims them while an earlier delete is under way.

## 5. Processes, names and cleanup

### Locks

Several modalbox processes often run at once; desktop clients start one `ssh-proxy` per connection. They coordinate through file locks in `<state dir>/locks` (`flock` on Unix, `LockFileEx` on Windows). The system releases a lock when its process ends, even if it is killed. Box names contain no `_`, so the prefixes below can't collide with a box.

| Lock | Kind | Purpose |
| :--- | :--- | :--- |
| `<box>` | Exclusive; shared to check a running box | `lockBox`: one wake, pause, snapshot or removal at a time. Waiting ends with the caller's context, because a snapshot can hold the lock for minutes. `runningShared`: any number of wakes can find out together that the box runs and needs nothing. |
| `want_<box>` | Exclusive; checked with a shared lock | Held by one that waits for `<box>` exclusively, until it has it. No new shared check begins meanwhile. |
| `snapshot_<box>` | Exclusive; checked with a shared lock | `markSnapshotting`: the holder of `<box>` is only taking a snapshot of a running sandbox. A wake that finds the sandbox running then returns without `<box>`, so new connections don't wait. A pause doesn't take it. |
| `create_<box>` | Shared | `markCreating`: tells `reap` that a sandbox may exist before its record does. `Create` holds it until 2 minutes after it returns, so save the box within that time. |
| `reserve_<box>` | Exclusive | `core.ReserveName`: claims a name before a long create. `recipe prepare` uses it so that two processes don't pay for the same setup. |
| `run_<run id>` | Exclusive, never waits | `core.LockRun`: `batch.Run` holds it for its own run and, with `--resume`, for the run that it continues. So a held lock means that the run is active or being resumed. |

- **A wake of a running box** (`lockToWake`) connects to Modal before it takes a lock, and then asks under the shared lock whether the sandbox runs. It saves only the activity time, with `UpdateBoxStatus`. If the box needs anything else, the wake releases the shared lock, takes the exclusive one and reads the state again. Never change a shared lock into an exclusive one in place: `flock` may let another process in between, and two processes that both try block each other. Of many wakes of a paused box, one gets the exclusive lock and resumes it, and the others go back to the shared check.
- **Why there is `want_<box>`.** Checks that overlap would otherwise keep `<box>` shared all the time, and a `pause` or `rm`, which tries every 50 ms, might never get it. With it they wait at most for the checks that have already begun. Versions from before it exclude the shared checks correctly, because they take `<box>` exclusively, but don't announce that they wait, so a steady stream of new connections can delay their `pause`.
- After you get a reservation, look at local state again: the previous holder may just have finished.
- The age of a sandbox doesn't tell `reap` whether its create is over, because the creation tag is set before the image build and the wait for a GPU. Call `BoxInProgress` first and read local state after it, not the other way round. Neither covers other machines.
- `BoxInProgress` takes the locks of a box for a moment. Two calls for the same name at the same time would each take the other one for a wake. `reap --yes` therefore checks one sandbox at a time, right before it terminates it, and only the calls to Modal overlap.
- **Removing.** `boxops.Remove` and `ForceRemove` delete the record while `<box>` is still locked, through the optional interface `types.BoxRemover`. A wake that gets the lock afterwards finds no record and fails, instead of starting a sandbox that nothing points at.
- **Who saves a box.** `core.ModalClient` saves a wake, pause or snapshot itself, while it holds `<box>`, or returns an error. Callers must not write the record again, because by then another process may have woken the box, and its new sandbox would drop out of the record. Use `boxops.SaveWoken` after `EnsureRunning` and `boxops.SavePaused` after `Pause`. They ask `types.PersistsTo` and write the whole record only for clients that don't save, such as the fakes in tests. `internal/ssh/proxy.go` does the same by hand, because `boxops` imports `ssh`.
- **The hub** finishes a pause when the client that asked for it disconnects. On shutdown it cancels pauses that still wait for their snapshot, which leaves those boxes running, and waits for the others to end their sandbox and save the box (`pauseTracker`). A service manager that sends `SIGKILL` before the timeout can cut that short.
- **Wrapping a client.** A struct that embeds `types.LifecycleClient` hides the optional interfaces of the client inside, such as `BoxRemover` and `BoxStatePersister`, and callers silently take the fallback. Implement them on the wrapper and pass the call on, as `terminateObserver` in `internal/mcp/runs.go` does. Without `SandboxStatusInspector`, for example, a run would no longer notice that a sandbox was preempted. A function that holds on to the client inside goes past the wrapper as well. That is why `newBatchDeps` leaves `batch.Deps.Pause` and `Remove` unset and closes the SSH connection in `BeforeTeardown`: otherwise the MCP server would report a sandbox as billed that was terminated but whose record could not be deleted.

### Revisions

`UpdateBox` replaces a record only if its `revision` is the one that was read, and advances it. Otherwise it fails with `types.ErrBoxConflict`. This catches a write without the lock that would undo a newer one.

- **`UpdateBoxStatus` checks the revision but doesn't advance it.** `ls --refresh` and `status` call it without the lock. A pause that has just terminated its sandbox would otherwise fail to save, and lose the snapshot ID, because someone listed the boxes. If only the activity time is new, it checks the sandbox and the status instead of the revision, so that a snapshot saved meanwhile doesn't matter.
- **The holder of the lock wins.** `saveBox` in `internal/core` reads the new revision after a conflict and tries again, since what it did on Modal is newer. The exception is a record that names a sandbox other than the one it started from. That can only happen if the lock doesn't work, and overwriting it could drop the only trace of a running sandbox. A wake then discards its new sandbox, and a pause or snapshot returns an error with the image ID.
- modalbox versions from before this column neither check nor advance the revision, so they can still overwrite a newer record.
- Several processes can migrate a database at once. `addColumn` accepts that another one was faster.

### A name is not an identity

Another process can take a box name, or remove a box and reuse its name. Use `Box.SameBox` before you act on a record found by name. It compares the sandbox ID, then the auth token, which is random per create and survives a wake, and the creation time only if a token is missing. Don't change the token of an existing box.

`refreshLatestBox` returns `errNameReused` when the name now belongs to another box. Wake, pause and snapshot then refuse. `Terminate` acts on the sandbox it was given, and `boxops.Forget` keeps the other box's record. `Forget` fails if the same box has a new sandbox since it was read.

### Sandboxes that must not be left behind

- A sandbox that was created but can't be used goes through `discardSandbox`, and one that can't be recorded through `boxops.PersistCreated`. Both use a context that ignores cancellation. If terminating fails, the error wraps `types.ErrSandboxLeftRunning` and names the sandbox. Don't swallow it.
- Recommend `modalbox rm`, not `rm --force`, in messages. The record can be the only way to find an `sx-` sandbox, and `--force` drops it.
- **Hangup.** Closing the terminal (`SIGHUP`) or the output pipe (`SIGPIPE`) ends a Go program at once by default. `stopOwnersOnHangup` in `cmd/modalbox/hangup.go` turns both into a cancelled context for the commands in `sandboxOwners`. **Add a new command that creates sandboxes to that list**, and write through `cmd.OutOrStdout()` and `cmd.ErrOrStderr()`, because the closed pipe is noticed there. `mcp` handles both signals itself.
- Under `nohup`, `SIGHUP` is already ignored, and the command keeps going. `SIGPIPE` is caught with `signal.Notify`, not ignored, because child processes would inherit that.

### MCP server

- **The end of `ServeStdio` ends its runs**, so only a client that is gone may end it. Messages are lines, as the MCP stdio transport says; there is no `Content-Length` framing. A message over 16 MiB is skipped without being kept in memory and answered with an error. The error has no `id`, because that can be anywhere in the part that was skipped.
- On every way out, `ServeStdio` first stops the runs and waits for their sandboxes, then waits for the calls in progress, and then up to 5 seconds for answers that are still being written. The order matters: neither a long `modalbox_exec` nor a client that no longer reads may delay the first part. The calls in progress have no time limit, because an exec can be waking a box, and its new sandbox may not be on record yet. An answer that is finished after the server was told to stop is still sent, because it can name a new sandbox.
- After the end of stdin, the requests before it are still answered, however long that takes. After a failed write or a cancelled context nothing more is started.
- **Order of calls.** `callLane` sorts requests into lanes, and `callQueue` decides which may start. One lane runs one call at a time. Each box has a lane for `modalbox_exec` and `modalbox_status`, and calls that only read local state share one. Everything else is exclusive: it waits for all earlier calls, and all later ones wait for it. A new tool is exclusive until someone adds it to `callLane`. `status` is in the lane of its box because it saves the state it finds.
- `ping`, `modalbox_run_status` and `modalbox_run_cancel` skip the queue and have 16 slots of their own, so that a run can be stopped while 16 commands are running. But once 64 requests wait, the server stops reading, and doesn't notice any of these, or the end of stdin, until one of the 64 starts.
- **Memory.** A call keeps its lane until its answer is written. So at most 16 execs hold output, up to 2 × 4 MiB each: 128 MiB together, where it was 8 MiB when they ran one at a time. Copies and the JSON encoding come on top: with 4 MiB of log text from each of 16 fake execs, the heap peaked at about 410 MiB, where it was 42 MiB.
- **Which clients gain.** Claude Code runs MCP calls in parallel only for tools with `readOnlyHint` (docs). `modalbox_exec` changes things and must never have that hint. Tool annotations don't exist in protocol version 2024-11-05, which this server speaks (docs), so the tools that only read don't have it either. Codex sends parallel calls to a server with `supports_parallel_tool_calls = true` in its configuration, default `false` (docs); `setup` doesn't set it. No client has been observed sending overlapping calls to this server.
- **Allowed directories.** `within` decides what `--allow-dir` covers and asks the file system (`os.SameFile`) whether two names are the same directory. Ignoring case instead would also allow a different directory on a case-sensitive macOS volume, and would miss other Unicode forms of a name. `mayBeWithin`, which keeps the home directory closed, additionally ignores case on macOS and Windows, since refusing too much does no harm there.

## 6. Exec, stdin and SSH

SSH runs `/usr/sbin/sshd -i -e` through `Sandbox.Exec` with `modal.Pipe` for stdout and stderr, so no `sshd` daemon runs in the box. Execs go through the Task Command Router.

**Stdin is not a stream.** Each `cpStdin.Write` is one unary `TaskExecStdinWrite` RPC with a byte offset, and the call returns only after the response (SDK). `Close` sends EOF. Throughput is therefore at most the write size divided by the round-trip time. With 32 KiB writes and about 35 ms that is 0.9 MiB/s; the benchmark measured 0.79 MiB/s (observed).

**A command without input** gets its EOF in the background, while its output is already being read. Nothing else writes to that stdin. With input, `feedStdin` sends the EOF after the last write and reports both, as before.

**Input that is lost.** The SDK gives up a write or an EOF after 10 retries, about 10 seconds (SDK). If both are lost in an outage, the remote command waits for input that will not come, while `ExecWait` is retried without a limit. An upload then hung until its limit of 30 minutes (seen with a local fake).

- With input, `waitDrained` gives the command 10 more seconds to exit after any failure and then returns the error of the write. It can't stop the remote command, for which the SDK has no call. A refusal by the router counts too: mostly the command has exited, but if the answer to a write was lost, the router might also refuse the next one, and the command would still be waiting. How it answers then is unknown.
- **A write may also never return.** The SDK sends stdin without a time limit (SDK). A silent connection ends only when gRPC's keepalive notices, after about 40 seconds, and a router that keeps the connection but doesn't answer would hold up a write for ever. `watchedStdin` therefore ends the wait when nothing was accepted for 60 seconds (`inputStallLimit`), failed tries included. After the EOF is accepted there is no such limit.
- `CoalescingWriter` reports a failed write only at the next one. `feedStdin` watches `Done` too, and closes its source, so that neither it nor the archiver waits for the other.
- `inputRefused` tells an answer (the command has closed its stdin, as `head -1` does, or has exited) from a lost write, for the error text and for `CloseStdin`. Which code the router uses for that is unknown. The codes that the SDK itself retries, `Internal` and `Unknown` among them, count as lost.
- Without input, only the EOF can get lost, and most commands don't need it. `CloseStdin` therefore never fails the command, but sends the EOF again until it has exited.
- **The outage may not be over yet** when the upload is given up. `Fleet` therefore repeats a pause or removal for up to 2 minutes while Modal can't be reached (`whileUnreachable`). Otherwise the sandbox would stay billed, although reported.
- `make test-outage` runs `batch.Run` with the real SDK against local servers and takes the network away for 40 seconds or for good. After such an upload, `run` ends within about 40 seconds if connections are refused, and 60 if they are silent (seen with local fakes, not on Modal).

**Batching.** `stream.WrapExecStdin` keeps one write in flight, sends at once when none is, and collects what arrives meanwhile into the next write, up to 256 KiB. A full buffer blocks the writer. The SSH proxy, the hub's SSH bridge and `run --input` use it, and new code that sends bulk data to stdin should too. `MODALBOX_EXEC_STDIN_CHUNK` sets the size (4 KiB to 3 MiB) or turns batching off (`0` or `off`). Both ways never call `Write` and `Close` of the SDK's stdin at the same time, because it counts the byte offset without a lock (SDK). An `Abort` therefore returns at once, but the EOF follows only after the write in flight, so limit how long you wait for `Done`. The effect on Modal is not measured. The router's size limit for this RPC is undocumented; 256 KiB is the SDK's own `streamingStdinChunkSize`.

**Compressed inputs.** `run --input` sends its tar through gzip at the fastest level if the box can unpack it. The exec that empties the output directory has `gzip` unpack a few bytes and answers on stderr, so this costs no round trip, and a lost answer only means a plain tar. A `gzip` that unpacks them but exits with a warning counts as none, because `pipefail` would fail every upload. The box runs `gzip -dc | tar -x` with `pipefail`, not `tar -z`, which some builds of tar lack. A stream that was cut anywhere, also between two files or in the checksum, then fails in the box too. A plain tar that was cut between two files looks complete there, and only the send error on this side shows it. There is no list of file types to skip: JPEGs cost about 0.5 ms of CPU per MiB, and copying them took as long as before, also to 16 boxes from one throttled core at 1 Gbit/s. Each sandbox compresses for itself, which costs 3 to 4 ms of CPU per MiB of text and about 2 MiB of memory. Sharing that would need a temporary file as large as the compressed input, since sandboxes start at different times. It would help only a slow machine on a very fast link: from one throttled core at 1 Gbit/s and 5 ms, 5 MiB of text to 16 boxes took 2.2 s instead of 1.4 s; at 35 ms both took the same (all measured against a local fake, not on Modal). If a file can't be read, `upload` reports that and not what the box says about the short stream.

**The streaming alternative.** The SDK has a client-streaming `TaskExecStdinWriteStream`, but reaches it only through `Sandbox.Filesystem` writes, which need an `io.ReadSeeker`. That rules it out for SSH. It could suit `run --input`, which does not use it today.

**One connection for several commands.** An SDK handle looks up the sandbox's task and its access to the command router, and connects to the router, all at its first exec (SDK). With a new handle per command that was about five of the eight round trips of a short one. `execHandles` in `internal/core/exec_reuse.go` therefore lends the handle of the last command to the next one in the same sandbox. Only `Exec` uses it; everything that asks for a state makes a new handle.

- **Not for `sx-` sandboxes.** Such a handle remembers that its session has ended and goes on returning `SandboxPaused`, even after another process has resumed the sandbox (SDK). The task of an `sb-` sandbox stays the same for as long as a handle lives (SDK: it is never looked up again), and a wake gives a new ID.
- **One command at a time has a handle.** Its commands would share a token refresh, which fails for all of them if the one that started it is cancelled (SDK).
- **Only for 30 seconds after a command**, which is also when the SDK closes an idle connection. So a sandbox that has reached its idle timeout, or a computer that was asleep, gets a new handle.
- A handle is given up after any error, after an exit code below 0 or of 128 or more, and when this process terminates the sandbox. It is offered once per command, however often the exit code is asked for. If another process ends it within the 30 seconds, the next exec gets the router's error instead of the control plane's, and up to 10 retries of the SDK (about 10 seconds) come first if the router can't be reached. What the router answers for a task that is gone is unknown.
- A connection that has gone silent without being closed within those 30 seconds holds up the next command until the SDK's keepalive notices, after about 40 seconds. The command then runs once (seen with a local fake).
- **Never repeat a failed exec with a new handle.** The command may have started. The SDK's own retries are safe, because they send the same exec ID (SDK).
- Don't `Detach` a handle to get rid of it: the output of its last command could then not be read to the end (SDK). Its connection closes by itself.

**Running as `dev`.** `core.DevArgv` wraps a command so that it runs as an SSH login would: user, `PATH`, `~/.modalbox_env` and working directory. Arguments are passed as argv and never joined into a string. Exit code 127 with a `modalbox:` message means that the directory could not be entered.

**Command time limits** must be whole seconds; the SDK refuses to start an exec otherwise. `fanout.CheckTimeout` checks this before any sandbox is created.

**SSH through the hub.** Without local credentials, `ssh-proxy` opens a WebSocket to `/api/v1/boxes/{name}/ssh` on the hub, which wakes the box and bridges the exec. The hub checks the bearer token and the `Origin`. The connection itself carries only SSH bytes, so a warning about the wake, such as lost files, travels in the handshake response as `X-Modalbox-Warning` (`ssh.EncodeWarning`), and the client prints it to stderr. Older clients ignore it. If the hub refuses the handshake, the client shows the `error` from its JSON body. A client that has credentials of its own, but whose exec fails, for example because they are for another workspace, tries the hub next.

### Copying results out

`--after rm` deletes the originals, so an incomplete copy must never count as success. Exit code 0 doesn't prove that the output arrived.

- The SDK gives up reading an exec's stdout or stderr after 10 failed tries in a row, but `Wait` tries for ever (SDK). After an outage, a command can therefore have exit code 0 and incomplete output. Never ignore an error from reading `ExecPipes`, unless nobody needs that stream.
- `ExecCapture` and `ExecWithStdin` fail if stdout broke off, unless the writer is `io.Discard`. `StreamCommand`, which is for live output, only prints a note if stdout or stderr did. `modalbox_exec` returns an error with the exit code, followed by the output that did arrive.
- `ExtractTar` requires the archive's end marker and returns `ErrTruncated` without it. Go's `tar.Reader` alone returns the same `io.EOF` for a stream that ends between two entries.
- `ExtractTar` keeps the directory of the last entry open (`openParent`), so that a file deep in a tree doesn't cost a check of its whole path. It remembers no other directory: opening a remembered path again would follow a symlink that another process put there. Once it is done with a directory it looks for the last entry under its name, and fails if that is gone, because files written through an open directory follow it wherever it is moved. This compares names, not inode numbers, which not every file system keeps stable. Links and special entries still get the full check. `TestExtractTarMatchesSlowVersion` compares the results with those of the version that checked every parent each time.
- `run` and `fork` both copy through a `Collector` in `internal/batch/collect.go`, into `<dir>/<run id>`. A patch gets its final name with a hard link, not a rename, because a rename replaces an existing file without an error, on Windows too. On a disk without links it is copied into a file that must be new.
- A fork patch ends with the line `modalbox-patch-complete`, which `cutPatchEnd` checks and removes. The answer of fork's prepare step ends with `done=1`.
- A clone whose working directory isn't in a git repository has no patch. With `--collect` and `--after rm` it counts as a failed copy, so it is paused.
- `RetryTransfer` tries three times. Wrap an error in `fanout.Permanent` if another try can't help, such as a full local disk.
- The `--collect` directory is created before anything is billed, so that a wrong path costs nothing. It is removed again if the run or fork ends before its sandboxes.
- The output directory is emptied before each item, so it must not overlap `MODALBOX_INPUT` or contain an input. `Options.normalizePaths` and the recipe's validation check this.
- If the copy still fails, set `Unsaved` on the sandbox. `AfterUnsaved` then turns `rm` into `pause`, and the sandbox takes no more items, because the next one would empty the output directory. If there is no output directory, `Unsaved` stays unset and `--after` applies as usual.

### Sandboxes that end during a run

`internal/batch/ended.go` finds out why (section 3) and replaces some of them. If Modal gives no reason, it only checks whether the sandbox can still run `true`, and gives up one that can't.

| Reason | With items | One command per sandbox |
| :--- | :--- | :--- |
| `preempted`, `platform_error`, `memory_contention` | The item goes back to the queue without using a retry; replaced if items are waiting | Replaced; the command runs again from the start with the same index and count |
| `memory_limit`, `memory_thrashing` | The attempt counts; replaced if items are waiting | Not replaced: it would run out of memory again |
| Anything else, or no reason | Not replaced. If the command had started, the attempt counts | Not replaced |

- **`timeout` and `spend_limit` must never lead to a replacement.** They are the user's limits on the cost.
- **The cap ends the loop.** An item that was released can be tried again without limit, so what stops a run whose sandboxes are always lost is `MaxReplacementsPerSlot` (2). A replacement has a full `--max-runtime` of its own.
- The lost sandbox is torn down before the next one is created. `Fleet.AddReplacement` puts the new one through the same limit, grace period and record as the others, and adds it to `Members`, from which the cost, `--after` and the leftover report are made.
- A replacement is called `<base>-<run id>-<index>-r<n>`. `replacementName` shortens the base if that would be too long.
- **Output.** A command that had finished is not run again. If its output was not copied, `Unsaved` is set as usual, and the pause adopts the exit snapshot. The same goes for what a command had written when it hit a limit. If Modal certainly has no exit snapshot (`types.ErrSandboxStopped`), `Fleet` removes the record and reports the output as lost. What a command had written before a preemption is dropped if the command runs again.
- `Member.Lost` marks a sandbox that ended by itself. It counts as ended for the cost estimate, and `--after keep` pauses it, because it can't be kept running.
- `StreamCommand` calls `Hold` when a killed command exits. Call `Live.Release` before tearing such a sandbox down, or the MCP server refuses to remove it.
- Idle workers don't wait for an item whose command has started just because a preemption can release it: they would be billed until the last command ends.

### Idle workers and `--retries`

An idle worker's sandbox is billed until Modal stops it for being idle, which for the `gpu` profile takes 5 to 10 minutes (`--idle`; observed and docs, see section 8). `Queue.dismissSpare` therefore lets it go before the last item ends, unless a retry can need it.

- **One worker stays for each retry that can still happen**, added up over all items in progress, and it must not have tried the item. So every failure finds a fresh sandbox if it would have found one with all of them waiting, and no retry waits longer. With `--retries 1`, that is one idle sandbox per item in progress.
- **The one that has been idle for the shortest time stays**, because the others reach their idle timeout before it.
- Nobody leaves before every command has started. Until then, a broken sandbox can hand its item back.
- **A sandbox can end while it waits.** Nobody replaces it then, because its work may never come. If the item does come back, the worker takes it, finds out, releases it, and is replaced if the reason allows that. Meanwhile the worker where the item failed may run it again itself.
- **One lost sandbox never strands an item, but two can:** if the sandbox that runs the item and the one that waits for it both end for a reason that forbids a replacement, the item ends as "not run", although others were healthy when they left. It is reported, and `--resume` runs it.

### Interrupts

The first Ctrl-C cancels the context. The output of a command that was still running isn't copied, but one that had finished counts as above: if its output isn't completely copied, `Unsaved` is set.

- `fanout.Live` knows at any moment what each sandbox is doing and, from the exit of a command until its output is copied, that it has the only copy (`Hold`, `Release`).
- `finishOrQuit` in `cmd/modalbox/interrupt.go` handles further Ctrl-Cs in `run`, `fork`, `recipe prepare` and `up`. The second lists what is still going on. The third exits with status 130, leaves the rest as it is, and prints how to save or remove each sandbox. It is ignored within a second of the list, so that pressing the keys several times in a row doesn't leave sandboxes behind.
- When the MCP server stops, its client may kill it within seconds. `beginStop` therefore removes the sandboxes at once, except those with the only copy of an output, which are paused. `pauseToKeep` sets `keep` on a sandbox before it pauses it, and the mark stays even if the pause fails. `removeOnce` refuses a sandbox that is marked or held in `Live`; both are checked under one lock. The server waits up to 5 minutes, and `types.PauseTimeout` longer for such a pause. Right after it has told the runs to stop, it logs these sandboxes, in case it is killed. A pause that is already done by then is logged too (`keptSince`). The log comes after the stop because writing it can block.

### Run history

`batch.Run` keeps a record of the run in `runs` and `run_items` (through the optional interface `types.RunStore`), and logs in `Deps.RunsDir`. Fork and `recipe prepare` have neither.

- **It never fails a run.** What can't be written is reported once, and `history.finish` tries again. If the run can't be recorded at the start, it has no history at all. Log files swallow write errors for the same reason: `StreamCommand` would otherwise stop reading the command's output.
- The record starts right before the sandboxes are created. A run that ends earlier, such as one whose recipe can't be prepared, leaves no record, and its log directory is deleted.
- An item is saved as `collecting`, not `done`, between its last attempt and the end of the copy. If modalbox is killed in between, the output is lost with the sandbox, so nothing may take the item for finished. `done` with a `collect_error` isn't a success either; `batch.CountItems` is the one place that decides.
- Another worker can take a failed item as soon as `Queue.Finish` has put it back. `history` therefore reads items only through `Queue.Snapshot`, and holds its own lock from there until the row is written, so that an older state can't replace a newer one.
- **Replacements** (see "Sandboxes that end during a run") are not in `sandboxes_count`, which is what the user asked for. `batch.SandboxNames` takes their names from the saved result. A killed run has none, so `run show` looks up every name that the run can have used (`PossibleSandboxNames`), because such a sandbox may still be billed.
- A command's log is closed only after `checkEnded`, so that its last line can say why the sandbox ended, but before `Queue.Release`: from then on another worker may add to the same item's file.
- `items_done` and `items_failed` in `runs` are written at the end only, because `UpdateRun` writes the whole spec, items included. Before that, count the rows of `run_items`.
- A run is marked `interrupted` at the first Ctrl-C, not after the teardown, which the user may not wait for. One that is killed stays `running`, so don't present that status as proof that it is alive. The lock `run_<run id>` tells, but a run that a version without this lock started doesn't hold it.
- `RunSpec` holds what the user asked for, not what the recipe added, so that the recipe can be applied to it again. `Image` is the exception: it is what the sandboxes started from. Relative paths are below `LocalDir`. **Never put values from `EnvVars` into it.**

### Resuming a run

`run --resume` is `batch.Run` with `Options.Resume`. `internal/batch/resume.go` loads the parent run, decides what is complete, and builds the options from its `RunSpec`.

- **Order.** Lock the parent, then read its record: whoever had the lock may only just have finished. All of this, the options and the input files are checked before a sandbox is created.
- **Complete** means succeeded, copied, and still on disk if it was to be collected. When in doubt, the work is done again. An item without `output` counts only if `collect_note` says that there was none.
- **The new run has the results of both.** Finished items are rows of the new run too, written at its start, and `Queue` skips them (`ContinueQueue`). Finished sandboxes are in the new `Result`, with `FromRun` set. Their saved logs are linked into the new log directory. This is why a run can be resumed again, and why `--resume` refuses a run that another one has continued: its record doesn't know what the later run did, so it would do that again and replace the output.
- **Without items**, the outcome of each sandbox is only in `ResultJSON`, so a killed run can't be resumed. Such a run doesn't block its parent either. `RunSpec.Count` stays the number that divides the work; `RunSpec.Indexes` has the sandboxes that the run creates itself, and `sandboxes_count` and `Result.Count` count only those.
- **Lost sandboxes.** One that was lost and its replacements have the same index, and the work is complete if one of them succeeded; only that one is taken over. In the new run each sandbox can be replaced `MaxReplacementsPerSlot` times again. So `Result.Sandboxes` has more entries than `Count` for two reasons: `Replaces` marks replacements, and `FromRun` what another run did.
- **Image.** If `RunSpec.Image` is set, the new run starts from it, without `From` and without the recipe's setup, because both can have changed. The rest of the recipe is applied again as it is now. `snapshot prune` doesn't know that a run on record may need its image.
- **Output** goes to the parent's `CollectDir`. For items, `CollectRequest.Replace` lets the collector replace what an earlier attempt left, but only once the new copy is complete. Sandboxes have new names, so there is nothing to replace.
- If nothing is left to do, there is no new run: `run_id` in the result is empty.

## 7. Tags, listing and cost

**Tags.** Every V1 or V2 sandbox gets the tags in `internal/core/tags.go`; `run`, `fork` and `recipe prepare` add `modalbox_run`, and recipes `modalbox_recipe`. If Modal rejects the tags, the sandbox is created without them and the box gets `TagsRejected`. `reap` can't find such a sandbox, or any `sx-` one, and `cost` counts them as "(untagged)".

**Listing** (SDK). `Sandboxes.List` asks a single backend: V2 by default since SDK 0.11.0, or V1 when the client was created with `MODAL_SANDBOX_V2=0`. GPU sandboxes are always V1, so a V2 listing may leave them out. `ListSandboxes` therefore lists through two clients and merges by ID. We inferred this from the source and have not confirmed that one listing would miss them. The list gives only IDs, so there is one `GetTags` call per sandbox, and `modalbox_created` holds the creation time.

**Many sandboxes at once.** `core.InParallel` reads tags, and terminates for `reap --yes`, for `ParallelCalls` (8) sandboxes at a time. Modal's rate limits are unknown. The SDK repeats a call that failed with `ResourceExhausted` only if the server attached a retry policy, and then for as long as the server says so (SDK). Without one, `InParallel` pauses for a second, repeats the refused calls and does the rest one at a time, so that a limit doesn't make calls fail that a loop would have got through.

**What an interrupted terminate did.** An error of `TerminateSandbox` contains `ErrEndUnknown` if it came after modalbox had begun to ask Modal to terminate the sandbox. The sandbox may then have ended. After any other error it was not terminated.

**Cost** (SDK). `App.Sandboxes.Stats` covers at most 7 days. The start must be on a UTC hour, so modalbox rounds it down. Amounts are decimal strings; add them with `math/big`, not as floats. How soon usage appears is unknown.

## 8. GPUs

- One type is sent as `SandboxCreateParams.GPU` and a preference list as `GPUs`. The SDK doesn't allow both.
- The SDK drops the control plane's `TaskInfo.gpu_type`, so the granted GPU is not exposed. For preference lists, modalbox runs `nvidia-smi` in the sandbox with a 20-second limit. If that fails, the type stays unknown and the cost estimate is an upper bound.
- When no GPU of the requested types is free, the create fails with `ResourceExhaustedError: Insufficient capacity to create sandbox.` (observed 2026-12-24 for L4, on a wake). It can take long: that wake was logged as failed about 20 minutes after a script first tried it. `WakeOpts.GPU` lets a wake ask for other types. The box takes them over only once its new sandbox exists, so a failed wake doesn't change what the next one asks for.
- Prices in `internal/types` were copied from modal.com/pricing on 2026-12-13.
- A sandbox is active while a command started with `exec` runs, while its stdin is written to, or while a TCP connection to one of its tunnels is open (docs, "Idle Timeouts" in the sandbox lifecycle guide). `run`, `fork` and SSH all go through `exec`; a process that outlives its exec doesn't count. Seen for V1 (`sb-`): with 5 minutes, a T4 sandbox running one silent `sleep 450` finished it, and one without an exec or connection was stopped within 5m48s of its last connection closing (observed once each, 2026-12-24). Not tested for `sx-` sandboxes.

## 9. Images

The default image is `ubuntu:24.04` plus `DefaultImageLayers`, built on Modal. No local Docker is needed. Keep `internal/core/image.go`, `image/Dockerfile`, `image/init.sh` and `image/docker-lazy.sh` in step; a test compares the packages, the Go version and the `sshd` settings of the first two. `image.go` installs the embedded scripts unless it is given others.

| Box | Layers |
| :--- | :--- |
| `lite`, `gpu` | Slim base, scripts |
| `dev` on gVisor | Slim base, developer tools, scripts |
| Any box on the VM runtime | Slim base, developer tools with Docker, scripts |

Docker is left out on gVisor because `dockerd` doesn't work there. **The scripts, `init.sh` and `docker-lazy.sh`, are always the last layer.** Each `DockerfileCommands` call is cached as a layer of its own, so an edit to a script doesn't rebuild the packages or a recipe's CUDA extensions. Don't put anything after them.

`/usr/bin/docker` is a link to the wrapper at `/usr/local/bin/docker`; the real CLI is `docker.real`. A wrapper that runs `/usr/bin/docker` runs itself for ever.

A recipe image is built in this order:

1. **The recipe's base**, which must be Ubuntu 22.04 or 24.04; the first step checks this and fails the build otherwise.
2. **The slim base in its portable form.** It clears `ENTRYPOINT`, because Modal replaces only `CMD` and an entrypoint in the base would wrap `modalbox-init`, and it keeps the base image's `PATH`. It has no compiler and no Node.js, so a recipe installs what it needs.
3. **The recipe's commands**, one `DockerfileCommands` call each, so that each is cached as its own layer. Only `RUN`, `ENV` and `WORKDIR` are allowed. Modal ignores `USER` and builds as root.
4. **Environment capture** into `/etc/profile.d/00-modalbox-image-env.sh`. SSH logins and `sudo` don't inherit the container's `ENV`, so without this a CUDA image's `PATH` and `LD_LIBRARY_PATH` would be missing.
5. **`init.sh`.**

**SSH host keys** are not in the image, because every box built from it would share them. `init.sh` makes them on the first start. PID 1 and `--bootstrap` can do that at the same time, so the ed25519 key is made under another name and hard-linked into place, which only one of them can do. PID 1 alone makes the other types, last, because an RSA key can take seconds.

- A snapshot keeps the keys, so a woken box, a clone and a box made with `--from` have the key of their source. `known_hosts` has one entry per box name, so that causes no warning.
- A new box under an old name has a new key, and `accept-new` refuses a changed one. `boxops.PersistCreated` and `Forget` therefore drop the name from `known_hosts`. That reaches only this machine: a hub client that connected to the earlier box has to remove the entry itself.

**Older versions of `init.sh`** are in snapshots and on the disks of persistent boxes, and never get replaced. `image/testdata/init-v0.2.0.sh` is the last one with the auth proxy. `image/compat_test.go` runs it with what this version sends, and runs the current script on a filesystem that it left behind.

## 10. Client setup (`internal/setup`)

- **Codex CLI (`codex mcp add` / `remove`).** When `codex` is on `PATH` and `--config` is not set, `setup codex` delegates to `codex mcp add modalbox -- <bin> mcp ...` and `codex mcp remove modalbox` rather than patching `config.toml` directly.
  - **Config path (Docs):** `~/.codex/config.toml` (`%USERPROFILE%\.codex\config.toml` on Windows), or `$CODEX_HOME/config.toml` when `CODEX_HOME` is set.
  - **Overwrite behaviour (Docs / upstream issues, not observed locally):** `codex mcp add` parses and rewrites `[mcp_servers.*]` in `config.toml`; re-adding an existing name replaces `[mcp_servers.modalbox]` and drops extra fields such as `env`, `startup_timeout_sec`, `tool_timeout_sec`, or `enabled_tools`, as well as surrounding TOML comments/unknown keys. `setup` therefore inspects `config.toml` read-only first, skips the command when the entry already matches, and warns via `Warn` before replacing custom fields (never printing values). It also falls back to `codex mcp remove` + `add` if a Codex version rejects duplicate names.
  - **Without `codex` on `PATH` (or with `--config`):** `setup codex` updates `~/.ssh/config` and returns `skipped` with a copy-pasteable TOML snippet so `setup all` succeeds cleanly.
