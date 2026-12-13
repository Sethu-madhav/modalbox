# Modal Go SDK (`github.com/modal-labs/modal-client/go v0.12.0`) & Architecture Notes

Inspected directly via `go doc` on `github.com/modal-labs/modal-client/go@v0.12.0` during Phase 0 and kept synchronized with the final hardened architecture.

## Key Modal Go SDK Findings

1. **Package Import Path**
   - The active Go module and package import path is `github.com/modal-labs/modal-client/go` (package `modal`), not a `/modal` subpackage.
   - Client construction: `modal.NewClient()` or `modal.NewClientWithOptions(&modal.ClientParams{TokenID, TokenSecret, Environment})`.

2. **Persistent Sandboxes (`ExperimentalPersistent: true`, ID prefix `sx-`) & Workspace Fallback**
   - Supported natively on `v0.12.0` via:
     - `SandboxCreateParams.ExperimentalPersistent = true`
     - `sb.ExperimentalPause(ctx, &modal.SandboxExperimentalPauseParams{DrainTimeout: ...})`
     - `sb.ExperimentalResume(ctx, &modal.SandboxExperimentalResumeParams{})`
     - `client.Sandboxes.FromID(ctx, "sx-...", nil)` automatically instantiates `sandboxImplPersistent`.
   - **Live workspace gate fallback (verified against Modal):** Workspaces without Alpha Persistent Sandbox access return `rpc error: code = PermissionDenied desc = Persistent Sandboxes are not available for this workspace yet.` When this occurs during `Create`, `internal/core` automatically falls back to a V1 sandbox (`sb-*`) with `enable_exit_snapshot: true`, `CPU`/`MemoryMiB` floors, `IdleTimeout`, and `Env`, seamlessly sharing the exact same snapshot-on-pause + auto-idle exit-snapshot recovery lifecycle used for `gpu` profiles without leaking any details into `ssh`, `proxy`, `mcp`, or `cli`. Once Modal enables Persistent Sandboxes on a workspace, new boxes automatically use native `sx-*` sandboxes.
   - `Tunnels(ctx, timeout, nil)` and `CreateConnectToken(ctx, params)` on persistent sandboxes address the persistent `sx-*` object directly — tunnel URLs remain stable across pause/resume sessions and can be queried without waking the sandbox.
   - **SDK v0.12.0 validation rules in `createSandboxPersistent`:**
     - `Timeout` and `IdleTimeout` must be left as `0` on `SandboxCreateParams` (the SDK rejects non-zero values with `InvalidError` because persistent sandboxes manage session timeouts separately; internally v0.12.0 sets 60m session timeout and 5m idle timeout on the definition, and supports `"drain_timeout_secs"` as an `int` in `ExperimentalOptions`).
     - Additional `ExperimentalOptions` values (other than `drain_timeout_secs`) must be `bool` or `string` (encoded into `ExperimentalOptionsV2: map[string]string`). We pass `resume_on_connect: true`, `persistent_sandbox_session_idle_timeout: strconv.Itoa(idleSecs)`, and `persistent_sandbox_session_timeout: strconv.Itoa(sessionSecs)`, with an automatic fallback retry omitting unknown experimental options if the Modal control plane rejects them.
     - `Env`, `Tags`, `Name`, `PTY`, `ExperimentalEnableSnapshot`, and ephemeral `Secret.FromMap(...)` are rejected by `createSandboxPersistent` in v0.12.0.
     - Server-side named secrets (`client.Secrets.FromName(ctx, name, nil)`) **are** supported.
     - **Bootstrap & PID 1 supervision pattern for persistent sandboxes:** Right after `Create` returns, `internal/core` runs a fast idempotent `sb.Exec(ctx, []string{"/usr/local/bin/modalbox-init", "--bootstrap"}, &modal.SandboxExecParams{Env: ...})` (note: `Sandbox.Exec` *does* support `params.Env` via the Task Command Router). The bootstrap writes `/home/dev/.ssh/authorized_keys` (`0600`) and `/etc/modalbox/config.env` (`0600`, holding `MODALBOX_AUTH_TOKEN`, `MODALBOX_SERVICES`, `MODALBOX_PORT`, and `MODALBOX_RUNTIME`) to the persistent root filesystem and signals PID 1 (`/run/modalbox/init.pid`) via `SIGUSR1` so optional services run under PID 1 rather than inside the transient exec process group. On every subsequent resume, `modalbox-init` reads `/etc/modalbox/config.env` automatically.

3. **Paused State Detection on Persistent Sandboxes**
   - `sb.Poll(ctx, nil)` on a persistent sandbox (`sx-*`) returns `(nil, nil)` for *both* running and paused sandboxes (it only returns a non-nil exit code once terminated).
   - `sb.WaitUntilReady(ctx, timeout, nil)` returns `nil` when running and `modal.SandboxPaused` when the session is paused.
   - `RefreshStatus` uses `Poll` (to detect termination) + short `WaitUntilReady` (to distinguish `running` vs `paused`).
   - `EnsureRunning` checks `WaitUntilReady` first (honoring expired caller contexts without resuming) and calls `sb.ExperimentalResume` if `modal.SandboxPaused` is returned (or status is paused).

4. **GPU Profile Fallback & Auto-Idle Exit Snapshot Recovery (`gpu` profile)**
   - In v0.12.0, `createSandboxPersistent` explicitly rejects GPU requests (`"GPUs and PTYs are not supported by persistent Sandboxes yet."`) and `buildSandboxCreateV2RequestProto` routes GPU sandboxes to the V1 backend (`implCreateForParams`).
   - Behind the exact same `types.LifecycleClient` interface, `internal/core` handles the `gpu` profile seamlessly:
     - `Create`: creates a V1 sandbox (`ExperimentalPersistent: false`, `Runtime: modal.SandboxRuntimeGVisor`, `GPU: opts.GPU`, `IdleTimeout: idleSecs`, `Timeout: sessionSecs`, `EncryptedPorts: [3773]`, `Env` including `MODALBOX_RUNTIME`, persisted named `Secrets`, and `ExperimentalOptions: {"enable_exit_snapshot": true}` with automatic fallback retry if rejected).
     - `Pause`: calls `sb.SnapshotFilesystem(ctx, nil)` to capture the entire disk as a Modal Image (`im-...`), stores `SnapshotImageID` on the `Box` record, and terminates the GPU container ($0 idle). Pausing an already-paused or auto-idle-exited GPU box is idempotent and preserves/recovers its snapshot.
     - `EnsureRunning` (including auto-idle recovery): if the GPU sandbox exited due to Modal's 5–10m idle timeout, `internal/core` queries `sb.ExperimentalGetExitSnapshot(ctx, params)` first and prefers that fresh exit snapshot image ID over any older `SnapshotImageID` so GPU work survives unattended idle shutdowns. It then recreates the V1 GPU sandbox from `client.Images.FromID(...)` with `enable_exit_snapshot: true`, re-attaches persisted `Box.Secrets` and `MODALBOX_RUNTIME`, refreshes `SandboxID` and `TunnelURL`, persists to SQLite, and terminates the newly created sandbox cleanly on any tunnel/persistence error to prevent orphan GPU billing.
   - As strictly required, `gpu` + `runtime="vm"` is hard-rejected during profile validation.

5. **Cross-Process Per-Box Locking (`flock` / `LockFileEx`)**
   - Multi-client desktop apps (Claude Desktop, Codex Desktop, Cursor) frequently launch concurrent `modalbox ssh-proxy` OS processes before OpenSSH `ControlMaster` is established.
   - `ModalClient.lockBox` layers an in-process per-box `*sync.Mutex` (`sync.Map`) with a cross-process advisory file lock (`syscall.Flock` on Unix via `flock_unix.go`, `windows.LockFileEx` on Windows via `flock_windows.go`) on `<StateDir>/locks/<box>.lock`, followed by re-reading the latest row from SQLite (`refreshLatestBox`). This strictly serializes concurrent wakes/pauses/terminates across separate OS processes so paused persistent and snapshot-backed boxes never double-wake or double-bill.

6. **Binary-Safe `Exec` Streaming (`sshd -i`) & Hub WebSocket SSH Transport**
   - `sb.Exec(ctx, []string{"/usr/sbin/sshd", "-i", "-e"}, &modal.SandboxExecParams{Stdout: modal.Pipe, Stderr: modal.Pipe})` uses `execViaTcr` (Task Command Router).
   - `cp.Stdin` (`*cpStdin`) streams raw `[]byte` chunks with explicit byte offsets and sends EOF on `Close()` (`eof=true`), supporting full-duplex binary SSH/SFTP traffic and clean half-close without running an idle `sshd` daemon.
   - **Multi-Mac Hub SSH (`GET /api/v1/boxes/{name}/ssh`):** When a secondary Mac points at an always-on hub (`modalbox init --hub <url> --hub-token <tok>`) without local Modal credentials, `modalbox ssh-proxy` dials the hub's authenticated WebSocket SSH endpoint (`wss://<hub>/api/v1/boxes/<name>/ssh`). The hub enforces Bearer auth + strict CSWSH/DNS-rebinding `Origin` validation, auto-wakes the box, runs `ExecStream(..., ["/usr/sbin/sshd", "-i", "-e"], nil)`, and streams binary WebSocket frames with pooled 32KiB buffers and clean half-close — working for every box regardless of `--t3`.
   - **Direct Tunnel Fallback (`/__modalbox/ssh`):** `image/init.sh`'s embedded `auth-proxy.js` also implements an authenticated RFC 6455 binary WebSocket handler on `GET /__modalbox/ssh` spawning `/usr/sbin/sshd -i -e` when port `3773` is active.

7. **Image Building**
   - `client.Images.FromRegistry("ubuntu:24.04", nil).DockerfileCommands(...)` builds and caches the universal devbox image directly on Modal without requiring local Docker or pushing to an external registry, staying in parity with `image/Dockerfile`, `image/init.sh`, and `image/docker-lazy.sh`.
   - Users can also override with a pre-built registry image or Modal image ID (`im-...`) via `--image` or `config.toml`.
