#!/usr/bin/env bash
# Lazy Docker CLI wrapper for Modalbox sandboxes.
# Installed at /usr/local/bin/docker; delegates to /usr/local/bin/docker.real
# after ensuring dockerd is running on demand (0 MB idle RAM until first use).
set -euo pipefail

DOCKER_REAL="/usr/local/bin/docker.real"
DOCKER_SOCK="/var/run/docker.sock"
DOCKERD_BIN="/usr/bin/dockerd"
DOCKERD_LOG="/var/log/dockerd.log"
LOCK_DIR="/var/lock/modalbox"
LOCK_FILE="/var/lock/modalbox/dockerd.lock"
CONFIG_ENV="/etc/modalbox/config.env"
WAIT_ATTEMPTS=40 # 40 * 0.5s = 20s

if [ ! -x "$DOCKER_REAL" ]; then
    # Fallback for images where /usr/bin/docker was not moved to docker.real
    # (e.g. Modal DockerfileCommands installing docker.io alongside /usr/local/bin/docker).
    SELF_REAL="$(readlink -f "$0" 2>/dev/null || echo "$0")"
    USR_DOCKER_REAL="$(readlink -f /usr/bin/docker 2>/dev/null || echo /usr/bin/docker)"
    if [ -x /usr/bin/docker ] && [ "$USR_DOCKER_REAL" != "$SELF_REAL" ]; then
        DOCKER_REAL="/usr/bin/docker"
    else
        echo "modalbox: real docker binary not found at $DOCKER_REAL" >&2
        exit 127
    fi
fi

docker_ready() {
    [ -S "$DOCKER_SOCK" ] && "$DOCKER_REAL" info >/dev/null 2>&1
}

is_gvisor_runtime() {
    # Respect runtime marker persisted by modalbox-init if present.
    local rt_lc
    rt_lc="$(printf '%s' "${MODALBOX_RUNTIME:-}" | tr '[:upper:]' '[:lower:]')"
    if [ "$rt_lc" = "gvisor" ]; then
        return 0
    fi
    if [ -r "$CONFIG_ENV" ]; then
        if grep -Eqi "^MODALBOX_RUNTIME=['\"]?gvisor['\"]?$" "$CONFIG_ENV" 2>/dev/null; then
            return 0
        fi
    elif command -v sudo >/dev/null 2>&1; then
        if sudo -n grep -Eqi "^MODALBOX_RUNTIME=['\"]?gvisor['\"]?$" "$CONFIG_ENV" 2>/dev/null; then
            return 0
        fi
    fi

    # Detect gVisor kernel signatures from /proc/version or uname.
    if [ -r /proc/version ]; then
        if grep -qi 'gvisor' /proc/version 2>/dev/null \
            || grep -q 'Sun Jan 10 15:06:54 PST 2016' /proc/version 2>/dev/null; then
            return 0
        fi
    fi
    if uname -a 2>/dev/null | grep -qi 'gvisor'; then
        return 0
    fi

    return 1
}

resolve_lock_file() {
    if [ -d "$LOCK_DIR" ] || mkdir -p "$LOCK_DIR" 2>/dev/null; then
        if [ -w "$LOCK_DIR" ] && { [ ! -e "$LOCK_FILE" ] || [ -w "$LOCK_FILE" ]; }; then
            printf '%s\n' "$LOCK_FILE"
            return 0
        fi
    fi
    printf '/tmp/modalbox-dockerd-%s.lock\n' "$(id -u)"
}

ensure_dockerd() {
    if docker_ready; then
        return 0
    fi

    if is_gvisor_runtime; then
        echo "dockerd requires the 'dev' (vm) profile; recreate with: modalbox up <name> --profile dev" >&2
        exit 1
    fi

    if [ ! -x "$DOCKERD_BIN" ]; then
        echo "modalbox: dockerd not installed at $DOCKERD_BIN" >&2
        exit 1
    fi

    local lock_file
    lock_file="$(resolve_lock_file)"

    # Serialize concurrent docker invocations so only one dockerd daemon starts.
    (
        flock -x 9

        if [ "$lock_file" = "$LOCK_FILE" ] && [ "$(id -u)" -eq 0 ]; then
            chmod 0664 "$lock_file" 2>/dev/null || true
            chgrp docker "$lock_file" 2>/dev/null || true
        fi

        if docker_ready; then
            exit 0
        fi

        if [ "$(id -u)" -eq 0 ]; then
            nohup "$DOCKERD_BIN" >"$DOCKERD_LOG" 2>&1 </dev/null 9>&- &
        else
            sudo -n sh -c "nohup '$DOCKERD_BIN' >'$DOCKERD_LOG' 2>&1 </dev/null &" 9>&-
        fi

        for _ in $(seq 1 "$WAIT_ATTEMPTS"); do
            if docker_ready; then
                exit 0
            fi
            sleep 0.5
        done

        echo "modalbox: timed out waiting for dockerd (see $DOCKERD_LOG)" >&2
        if [ -r "$DOCKERD_LOG" ]; then
            tail -n 20 "$DOCKERD_LOG" >&2 || true
        elif sudo -n test -r "$DOCKERD_LOG" 2>/dev/null; then
            sudo -n tail -n 20 "$DOCKERD_LOG" >&2 || true
        fi
        echo "hint: dockerd requires the 'dev' (vm) profile; recreate with: modalbox up <name> --profile dev" >&2
        exit 1
    ) 9>"$lock_file"
}

if [ "$#" -eq 0 ]; then
    exec "$DOCKER_REAL"
fi
case "${1:-}" in
    -h|--help|help|-v|--version)
        exec "$DOCKER_REAL" "$@"
        ;;
esac
if [ "$#" -eq 2 ]; then
    case "$2" in
        -h|--help)
            exec "$DOCKER_REAL" "$@"
            ;;
    esac
fi

ensure_dockerd
exec "$DOCKER_REAL" "$@"
