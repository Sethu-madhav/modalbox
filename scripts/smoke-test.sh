#!/usr/bin/env bash
# Live end-to-end verification for modalbox against Modal.
#
# Gated on Modal credentials being present (MODAL_TOKEN_ID + MODAL_TOKEN_SECRET
# or ~/.modal.toml). Runs in an isolated temp state directory and SSH config by
# default (set MODALBOX_SMOKE_USE_HOME=1 to test against ~/.modalbox and
# ~/.ssh/config directly). Always terminates the temporary sandbox on EXIT
# (including on failure or Ctrl-C) so no billed sandbox is ever left running.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
MODALBOX_BIN="${MODALBOX_BIN:-${REPO_ROOT}/bin/modalbox}"
BOX_NAME="${MODALBOX_SMOKE_NAME:-smoke}"
SSH_HOST="modalbox-${BOX_NAME}"
MODAL_CONFIG="${MODAL_CONFIG_PATH:-${HOME}/.modal.toml}"

has_modal_creds() {
    if [ -n "${MODAL_TOKEN_ID:-}" ] && [ -n "${MODAL_TOKEN_SECRET:-}" ]; then
        return 0
    fi
    if [ -f "${MODAL_CONFIG}" ] && grep -q "token_id" "${MODAL_CONFIG}" 2>/dev/null; then
        return 0
    fi
    return 1
}

if ! has_modal_creds; then
    echo "SKIP: Modal credentials not found (set MODAL_TOKEN_ID + MODAL_TOKEN_SECRET or configure ${MODAL_CONFIG})."
    exit 0
fi

if [ ! -x "${MODALBOX_BIN}" ]; then
    echo "==> Building ${MODALBOX_BIN}..."
    (cd "${REPO_ROOT}" && CGO_ENABLED=0 go build -ldflags="-s -w" -o "${MODALBOX_BIN}" ./cmd/modalbox)
fi

SMOKE_TMP=""
SSH_CFG_ARGS=()
if [ "${MODALBOX_SMOKE_USE_HOME:-0}" != "1" ]; then
    # Use /tmp so ControlPath stays well under macOS's 104-byte Unix socket limit.
    SMOKE_TMP="$(mktemp -d /tmp/mb-smoke.XXXXXX)"
    export MODALBOX_DIR="${SMOKE_TMP}"
    SMOKE_SSH_CFG="${SMOKE_TMP}/ssh_config"
    SSH_CFG_ARGS=(-F "${SMOKE_SSH_CFG}")
fi

CREATED=0
cleanup() {
    local exit_code=$?
    if [ "${CREATED}" -eq 1 ]; then
        echo "==> Cleaning up sandbox '${BOX_NAME}' (ensuring \$0 ongoing cost)..."
        ssh "${SSH_CFG_ARGS[@]}" -O exit "${SSH_HOST}" >/dev/null 2>&1 || true
        if ! "${MODALBOX_BIN}" rm "${BOX_NAME}" --yes; then
            # The state directory has the only record of the sandbox: keep it.
            echo "FAIL: sandbox '${BOX_NAME}' was not removed and may still be billed. Try again with:" >&2
            echo "  ${SMOKE_TMP:+MODALBOX_DIR=${SMOKE_TMP} }${MODALBOX_BIN} rm ${BOX_NAME}" >&2
            SMOKE_TMP=""
            [ "${exit_code}" -ne 0 ] || exit_code=1
        fi
    fi
    if [ -n "${SMOKE_TMP}" ] && [ -d "${SMOKE_TMP}" ]; then
        rm -rf "${SMOKE_TMP}"
    fi
    exit "${exit_code}"
}
trap cleanup EXIT INT TERM

echo "==> 0. Initializing modalbox & running doctor"
if [ -n "${SMOKE_TMP}" ]; then
    "${MODALBOX_BIN}" init --ssh-config "${SMOKE_SSH_CFG}"
elif [ ! -f "${HOME}/.ssh/config" ] || ! grep -q "# BEGIN modalbox" "${HOME}/.ssh/config" 2>/dev/null; then
    "${MODALBOX_BIN}" init
fi
"${MODALBOX_BIN}" doctor

echo "==> 1. Creating persistent lite sandbox '${BOX_NAME}'..."
"${MODALBOX_BIN}" up "${BOX_NAME}" --profile lite
CREATED=1

echo "==> 2. Testing SSH + agent CLIs (claude, codex)..."
SSH_OUT="$(ssh "${SSH_CFG_ARGS[@]}" -o BatchMode=yes -o ConnectTimeout=60 "${SSH_HOST}" 'echo ssh-ok && which claude codex')"
echo "${SSH_OUT}"
echo "${SSH_OUT}" | grep -q "ssh-ok"

echo "==> 3. Testing SFTP subsystem (Claude Desktop & Codex Desktop requirement)..."
sftp "${SSH_CFG_ARGS[@]}" -o BatchMode=yes -b - "${SSH_HOST}" <<< 'ls'

echo "==> 4. Pausing sandbox '${BOX_NAME}' (\$0/hr idle)..."
if [ -n "${SMOKE_TMP}" ]; then
    ssh "${SSH_CFG_ARGS[@]}" -O exit "${SSH_HOST}" >/dev/null 2>&1 || true
fi
"${MODALBOX_BIN}" pause "${BOX_NAME}"

echo "==> 5. Verifying transparent wake-on-SSH..."
RESUME_OUT="$(ssh "${SSH_CFG_ARGS[@]}" -o BatchMode=yes -o ConnectTimeout=90 "${SSH_HOST}" 'echo auto-resumed')"
echo "${RESUME_OUT}"
echo "${RESUME_OUT}" | grep -q "auto-resumed"

echo "==> 6. Terminating and removing sandbox '${BOX_NAME}'..."
if [ -n "${SMOKE_TMP}" ]; then
    ssh "${SSH_CFG_ARGS[@]}" -O exit "${SSH_HOST}" >/dev/null 2>&1 || true
fi
"${MODALBOX_BIN}" rm "${BOX_NAME}" --yes
CREATED=0

echo "PASS: modalbox live end-to-end smoke test succeeded!"
