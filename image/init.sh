#!/usr/bin/env bash
# Fast, idempotent entrypoint & bootstrap script for Modalbox sandboxes.
#
# Runs in two modes:
#   1. Bootstrap mode (`modalbox-init --bootstrap`):
#      Persists env configuration to /etc/modalbox/config.env, installs SSH
#      authorized keys, starts optional enabled services, and exits 0.
#   2. Entrypoint mode (`modalbox-init`):
#      Loads persisted /etc/modalbox/config.env (for Persistent Sandbox resumes
#      where env vars are not re-injected), ensures SSH runtime dirs/keys and
#      optional services are up, then waits cleanly for SIGTERM/SIGINT.
#      With --box-id=ID, a configuration saved for another box starts no services:
#      it came with the snapshot, and this box's own is about to be bootstrapped.
#
# Neither dockerd nor an idle sshd daemon is started eagerly; both are strictly
# on-demand (docker via /usr/local/bin/docker, ssh via `sshd -i -e`).
set -euo pipefail

CONFIG_DIR="/etc/modalbox"
CONFIG_ENV="${CONFIG_DIR}/config.env"
RUN_DIR="/run/modalbox"
# Recipe services: MODALBOX_SERVICES names a service, and
# ${SERVICE_DIR}/<name>.sh (written by `modalbox up --recipe` once setup has
# succeeded) is the script that runs it as the dev user in a login shell.
SERVICE_DIR="/usr/local/lib/modalbox/services"
SERVICE_LOG_DIR="/var/log"
DEV_USER="dev"
DEV_HOME="/home/dev"
BOOTSTRAP_MODE=0
BOX_ID=""

for arg in "$@"; do
    case "$arg" in
        --bootstrap)
            BOOTSTRAP_MODE=1
            ;;
        --box-id=*)
            BOX_ID="${arg#--box-id=}"
            ;;
    esac
done

shell_quote() {
    printf "'%s'" "${1//\'/\'\\\'\'}"
}

# Capture any explicitly provided env overrides before loading persisted config.
ENV_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN:-}"
# An empty MODALBOX_SERVICES means "no services", also if the filesystem this
# sandbox started from has one on record; only an unset one leaves the record alone.
ENV_SERVICES="${MODALBOX_SERVICES:-}"
ENV_SERVICES_SET="${MODALBOX_SERVICES+1}"
ENV_PORT="${MODALBOX_PORT:-}"
ENV_RUNTIME="${MODALBOX_RUNTIME:-}"
ENV_BOX_ID="${MODALBOX_BOX_ID:-}"
ENV_SSH_PUBKEY="${MODALBOX_SSH_PUBKEY:-}"
ENV_USER_ENV_B64="${MODALBOX_USER_ENV_B64:-}"

load_config() {
    if [ -f "$CONFIG_ENV" ]; then
        # shellcheck disable=SC1090
        source "$CONFIG_ENV"
    fi

    MODALBOX_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN:-}"
    MODALBOX_SERVICES="${MODALBOX_SERVICES:-}"
    MODALBOX_PORT="${MODALBOX_PORT:-}" # only kept on record, for older versions
    MODALBOX_RUNTIME="${MODALBOX_RUNTIME:-}"
    MODALBOX_BOX_ID="${MODALBOX_BOX_ID:-}"
}

load_config

[ -n "$ENV_AUTH_TOKEN" ] && MODALBOX_AUTH_TOKEN="$ENV_AUTH_TOKEN"
[ -n "$ENV_SERVICES_SET" ] && MODALBOX_SERVICES="$ENV_SERVICES"
[ -n "$ENV_PORT" ] && MODALBOX_PORT="$ENV_PORT"
[ -n "$ENV_RUNTIME" ] && MODALBOX_RUNTIME="$ENV_RUNTIME"
[ -n "$ENV_BOX_ID" ] && MODALBOX_BOX_ID="$ENV_BOX_ID"

persist_config() {
    mkdir -p "$CONFIG_DIR"
    chmod 0700 "$CONFIG_DIR"
    local tmp="${CONFIG_ENV}.tmp.$$"
    {
        echo "# Persisted modalbox sandbox configuration (managed by modalbox-init)"
        echo "MODALBOX_AUTH_TOKEN=$(shell_quote "$MODALBOX_AUTH_TOKEN")"
        echo "MODALBOX_SERVICES=$(shell_quote "$MODALBOX_SERVICES")"
        echo "MODALBOX_PORT=$(shell_quote "$MODALBOX_PORT")"
        echo "MODALBOX_RUNTIME=$(shell_quote "$MODALBOX_RUNTIME")"
        echo "MODALBOX_BOX_ID=$(shell_quote "$MODALBOX_BOX_ID")"
    } >"$tmp"
    chmod 0600 "$tmp"
    mv -f "$tmp" "$CONFIG_ENV"
}

if [ -n "$ENV_AUTH_TOKEN" ] || [ -n "$ENV_SERVICES_SET" ] || [ -n "$ENV_PORT" ] || [ -n "$ENV_RUNTIME" ] || [ -n "$ENV_BOX_ID" ] \
    || { [ ! -f "$CONFIG_ENV" ] && [ -n "$MODALBOX_AUTH_TOKEN$MODALBOX_SERVICES" ]; }; then
    persist_config
fi

# Images have no SSH host keys, so that boxes do not share them. On its first boot
# a box makes its own; a snapshot, and what is created from it, keeps them.
#
# PID 1 and a --bootstrap can get here at the same time, and an `sshd -i` can start
# at any moment. So the key is made under another name and then linked into place,
# which only one of them can do: nobody sees half a key or a key that is replaced.
ensure_host_key() {
    local key="/etc/ssh/ssh_host_ed25519_key"
    [ ! -f "$key" ] && command -v ssh-keygen >/dev/null 2>&1 || return 0
    local tmp="${key}.new.$$"
    rm -f "$tmp" "${tmp}.pub"
    if ssh-keygen -q -t ed25519 -N "" -f "$tmp" </dev/null >/dev/null; then
        if ln "$tmp" "$key" 2>/dev/null; then
            mv -f "${tmp}.pub" "${key}.pub"
        elif [ ! -f "$key" ]; then # no hard links here
            mv -f "${tmp}.pub" "${key}.pub"
            mv -f "$tmp" "$key"
        fi
    else
        echo "modalbox-init: could not create an SSH host key" >&2
    fi
    rm -f "$tmp" "${tmp}.pub"
}

# Makes the host keys of the other types, for clients without ed25519. An RSA key
# can take seconds, which nothing should wait for, so PID 1 does this last. Only
# PID 1 does it: two `ssh-keygen -A` at once can replace each other's keys.
ensure_other_host_keys() {
    if [ -f /etc/ssh/ssh_host_rsa_key ] && [ -f /etc/ssh/ssh_host_ecdsa_key ]; then
        return 0
    fi
    command -v ssh-keygen >/dev/null 2>&1 || return 0
    ssh-keygen -A >/dev/null 2>&1 || true
}

setup_ssh() {
    mkdir -p /run/sshd
    chmod 0755 /run/sshd

    ensure_host_key

    if [ -n "$ENV_SSH_PUBKEY" ] && id -u "$DEV_USER" >/dev/null 2>&1; then
        local ssh_dir="${DEV_HOME}/.ssh"
        local auth_keys="${ssh_dir}/authorized_keys"
        mkdir -p "$ssh_dir"
        chmod 0700 "$ssh_dir"
        touch "$auth_keys"
        chmod 0600 "$auth_keys"

        local line
        while IFS= read -r line; do
            line="${line#"${line%%[![:space:]]*}"}"
            line="${line%"${line##*[![:space:]]}"}"
            [ -z "$line" ] && continue
            if ! grep -qxF "$line" "$auth_keys" 2>/dev/null; then
                printf '%s\n' "$line" >>"$auth_keys"
            fi
        done <<<"$ENV_SSH_PUBKEY"

        chown -R "${DEV_USER}:${DEV_USER}" "$ssh_dir"
    fi
}

ensure_workspace_dirs() {
    # /var/lock is a link to /run/lock, which is missing on a VM: /run is empty
    # each time one starts.
    mkdir -p -m 1777 /run/lock
    mkdir -p /var/lock/modalbox
    chmod 0775 /var/lock/modalbox
    if id -u "$DEV_USER" >/dev/null 2>&1 && getent group docker >/dev/null 2>&1; then
        chown "${DEV_USER}:docker" /var/lock/modalbox
    elif id -u "$DEV_USER" >/dev/null 2>&1; then
        chown "${DEV_USER}:${DEV_USER}" /var/lock/modalbox
    fi

    if ! id -u "$DEV_USER" >/dev/null 2>&1; then
        return 0
    fi
    local dir
    for dir in "${DEV_HOME}/workspace" "${DEV_HOME}/.claude" "${DEV_HOME}/.codex"; do
        if [ ! -d "$dir" ]; then
            mkdir -p "$dir"
            chown "${DEV_USER}:${DEV_USER}" "$dir"
        fi
    done
}

setup_user_env() {
    if [ -z "$ENV_USER_ENV_B64" ]; then
        return 0
    fi
    local env_file="${DEV_HOME}/.modalbox_env"
    local tmp_file="${env_file}.tmp.$$"
    mkdir -p "$DEV_HOME"
    if ! ( umask 077 && printf '%s' "$ENV_USER_ENV_B64" | base64 -d >"$tmp_file" ); then
        rm -f "$tmp_file"
        echo "modalbox-init: failed to decode MODALBOX_USER_ENV_B64" >&2
        return 1
    fi
    chmod 0600 "$tmp_file"
    if id -u "$DEV_USER" >/dev/null 2>&1; then
        chown "${DEV_USER}:${DEV_USER}" "$tmp_file"
    fi
    mv -f "$tmp_file" "$env_file"

    local env_hook='[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env'
    local bashrc="${DEV_HOME}/.bashrc"
    if [ -f "$bashrc" ]; then
        if ! grep -qF '.modalbox_env' "$bashrc" 2>/dev/null; then
            local tmp_rc="${bashrc}.tmp.$$"
            { printf '%s\n' "$env_hook"; cat "$bashrc"; } >"$tmp_rc"
            if id -u "$DEV_USER" >/dev/null 2>&1; then
                chown "${DEV_USER}:${DEV_USER}" "$tmp_rc"
            fi
            mv -f "$tmp_rc" "$bashrc"
        fi
    elif [ -d "$DEV_HOME" ]; then
        printf '%s\n' "$env_hook" >"$bashrc"
        if id -u "$DEV_USER" >/dev/null 2>&1; then
            chown "${DEV_USER}:${DEV_USER}" "$bashrc"
        fi
    fi
    if [ -d /etc/profile.d ] && [ -w /etc/profile.d ]; then
        local prof="/etc/profile.d/modalbox.sh"
        if [ ! -f "$prof" ] || ! grep -qF '.modalbox_env' "$prof" 2>/dev/null; then
            printf '%s\n' "$env_hook" >>"$prof"
            chmod 0644 "$prof" 2>/dev/null || true
        fi
    fi

    unset ENV_USER_ENV_B64 MODALBOX_USER_ENV_B64
}

service_enabled() {
    local target="$1"
    local raw="${MODALBOX_SERVICES}"
    [ -z "$raw" ] && return 1

    local target_lc item item_lc
    target_lc="$(printf '%s' "$target" | tr '[:upper:]' '[:lower:]')"
    IFS=',' read -ra items <<<"$raw"
    for item in "${items[@]}"; do
        item="${item#"${item%%[![:space:]]*}"}"
        item="${item%"${item##*[![:space:]]}"}"
        item_lc="$(printf '%s' "$item" | tr '[:upper:]' '[:lower:]')"
        if [ "$item_lc" = "$target_lc" ]; then
            return 0
        fi
    done
    return 1
}

pid_alive() {
    local pid_file="$1"
    [ -f "$pid_file" ] || return 1
    local pid
    pid="$(cat "$pid_file" 2>/dev/null || true)"
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

start_recipe_service() {
    local name="$1"
    case "$name" in
        "" | *[!a-z0-9-]*) return 0 ;;
    esac
    local script="${SERVICE_DIR}/${name}.sh"
    [ -f "$script" ] || return 0
    mkdir -p "$RUN_DIR"
    local pid_file="${RUN_DIR}/svc-${name}.pid"
    if pid_alive "$pid_file"; then
        return 0
    fi
    if ! id -u "$DEV_USER" >/dev/null 2>&1 || ! command -v su >/dev/null 2>&1; then
        echo "modalbox-init: cannot start service ${name}: no ${DEV_USER} user or su" >&2
        return 0
    fi
    # A login shell, so the service sees the same environment as an SSH login
    # (/etc/profile.d, including the image ENV and ~/.modalbox_env).
    nohup su -l -s /bin/bash -c "exec /bin/bash $(shell_quote "$script")" "$DEV_USER" \
        </dev/null >>"${SERVICE_LOG_DIR}/modalbox-svc-${name}.log" 2>&1 &
    echo $! >"$pid_file"
}

start_enabled_services() {
    if [ -n "${BOX_ID:-}" ] && [ "$BOX_ID" != "$MODALBOX_BOX_ID" ]; then
        return 0
    fi
    local raw="${MODALBOX_SERVICES}" item
    [ -z "$raw" ] && return 0
    local -a names
    IFS=',' read -ra names <<<"$raw"
    for item in "${names[@]}"; do
        item="${item#"${item%%[![:space:]]*}"}"
        item="${item%"${item##*[![:space:]]}"}"
        item="$(printf '%s' "$item" | tr '[:upper:]' '[:lower:]')"
        # A name without a script is skipped. Filesystems from v0.2.0 and older can
        # have "t3" on record, a service that this script used to run itself.
        start_recipe_service "$item"
    done
}

# Prints pid $1 and the pids of everything it started, directly or not. Halts each
# one before listing its children, so that it cannot start another afterwards that
# nobody would stop.
process_tree() {
    local child
    kill -STOP "$1" 2>/dev/null || true
    echo "$1"
    for child in $(pgrep -P "$1" 2>/dev/null || true); do
        process_tree "$child"
    done
}

# Stops the services with the given pid files and everything they have started,
# and waits until that is gone, so that a new one can take over their port.
stop_services() {
    local pid_file pid child _i
    local pids=()
    for pid_file in "$@"; do
        pid_alive "$pid_file" || continue
        for pid in $(process_tree "$(cat "$pid_file")"); do
            pids+=("$pid")
        done
        rm -f "$pid_file"
    done
    [ "${#pids[@]}" -eq 0 ] && return 0

    kill -TERM "${pids[@]}" 2>/dev/null || true
    for _i in 1 2 3 4 5 6 7 8 9 10; do
        # process_tree has halted them. Every time, because su halts itself when it
        # sees that its child is.
        kill -CONT "${pids[@]}" 2>/dev/null || break
        sleep 0.2
    done
    # TERM did not end what is left. It can have started more since, and a service
    # that was only just starting can have missed the signal.
    local left=()
    for pid in "${pids[@]}"; do
        kill -0 "$pid" 2>/dev/null || continue
        for child in $(process_tree "$pid"); do
            left+=("$child")
        done
    done
    [ "${#left[@]}" -eq 0 ] && return 0
    kill -KILL "${left[@]}" 2>/dev/null || true
    for _i in 1 2 3 4 5; do
        kill -0 "${left[@]}" 2>/dev/null || break
        sleep 0.1
    done
}

# Stops services that run but are not enabled any more. A persistent sandbox gets
# its configuration only after PID 1 has started. Without a --box-id, PID 1 has by
# then started the services on record in the snapshot it was created from.
stop_disabled_services() {
    local pid_file name
    local unwanted=()
    for pid_file in "${RUN_DIR}"/svc-*.pid; do
        [ -f "$pid_file" ] || continue
        name="${pid_file##*/svc-}"
        name="${name%.pid}"
        service_enabled "$name" || unwanted+=("$pid_file")
    done
    [ "${#unwanted[@]}" -eq 0 ] || stop_services "${unwanted[@]}"
}

setup_ssh
ensure_workspace_dirs
setup_user_env

if [ "$BOOTSTRAP_MODE" -eq 1 ]; then
    init_pid=""
    if [ -f "${RUN_DIR}/init.pid" ]; then
        init_pid="$(cat "${RUN_DIR}/init.pid" 2>/dev/null || true)"
    fi
    if [ -n "$init_pid" ] && [ "$init_pid" != "$$" ] && kill -0 "$init_pid" 2>/dev/null; then
        kill -USR1 "$init_pid" 2>/dev/null || true
    else
        start_enabled_services
    fi
    exit 0
fi

mkdir -p "$RUN_DIR"
# PID 1 has just started, so no service from this boot is running yet. Pid
# files here are left over from the filesystem this sandbox was created from
# (a GPU wake recreates the box from a snapshot); their pids could now belong
# to unrelated processes and make pid_alive skip a service.
rm -f "${RUN_DIR}"/*.pid "${RUN_DIR}"/*.conf

SLEEP_PID=""
SHOULD_EXIT=0

# A SIGUSR1 can arrive while services are being started or stopped. Handling it
# there and then could leave a process that no pid file knows, so it is handled
# right after.
BUSY=1
RELOAD_PENDING=0

handle_reload() {
    RELOAD_PENDING=1
    [ "$BUSY" -eq 0 ] || return 0
    while [ "$RELOAD_PENDING" -eq 1 ]; do
        BUSY=1
        RELOAD_PENDING=0
        MODALBOX_AUTH_TOKEN=""
        MODALBOX_SERVICES=""
        MODALBOX_PORT=""
        MODALBOX_RUNTIME=""
        MODALBOX_BOX_ID=""
        load_config
        stop_disabled_services || true
        start_enabled_services || true
        BUSY=0
    done
}

handle_term() {
    SHOULD_EXIT=1
    local pid_file pid
    local pids=()
    if [ -d "$RUN_DIR" ]; then
        for pid_file in "${RUN_DIR}"/*.pid; do
            [ -f "$pid_file" ] || continue
            [ "$pid_file" = "${RUN_DIR}/init.pid" ] && continue
            pid="$(cat "$pid_file" 2>/dev/null || true)"
            if [ -n "$pid" ] && [ "$pid" != "$$" ] && kill -0 "$pid" 2>/dev/null; then
                kill -TERM "$pid" 2>/dev/null || true
                pids+=("$pid")
            fi
        done
    fi
    if [ "${#pids[@]}" -gt 0 ]; then
        local _i still_alive
        for _i in 1 2 3 4 5; do
            still_alive=0
            for pid in "${pids[@]}"; do
                if kill -0 "$pid" 2>/dev/null; then
                    still_alive=1
                    break
                fi
            done
            [ "$still_alive" -eq 0 ] && break
            sleep 0.2
        done
    fi
    if [ -n "$SLEEP_PID" ] && kill -0 "$SLEEP_PID" 2>/dev/null; then
        kill -TERM "$SLEEP_PID" 2>/dev/null || true
    fi
    rm -f "${RUN_DIR}/init.pid" 2>/dev/null || true
    sync || true
    exit 0
}

trap 'handle_reload' SIGUSR1
trap 'handle_term' SIGTERM SIGINT

echo $$ >"${RUN_DIR}/init.pid"

load_config
start_enabled_services
ensure_other_host_keys
BUSY=0
if [ "$RELOAD_PENDING" -eq 1 ]; then
    handle_reload
fi

while [ "$SHOULD_EXIT" -eq 0 ]; do
    if [ -z "$SLEEP_PID" ] || ! kill -0 "$SLEEP_PID" 2>/dev/null; then
        sleep infinity &
        SLEEP_PID=$!
    fi
    wait "$SLEEP_PID" || true
done
