#!/usr/bin/env bash
# Live end-to-end verification for modalbox against Modal.
#
# Gated on Modal credentials being present (MODAL_TOKEN_ID + MODAL_TOKEN_SECRET
# or ~/.modal.toml). Always terminates the temporary "smoke" sandbox on EXIT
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
    (cd "${REPO_ROOT}" && go build -o "${MODALBOX_BIN}" ./cmd/modalbox)
fi

CREATED=0
cleanup() {
    local exit_code=$?
    if [ "${CREATED}" -eq 1 ]; then
        echo "==> Cleaning up sandbox '${BOX_NAME}' (ensuring \$0 ongoing cost)..."
        "${MODALBOX_BIN}" rm "${BOX_NAME}" --force || true
    fi
    exit "${exit_code}"
}
trap cleanup EXIT INT TERM

echo "==> 0. Ensuring modalbox init & doctor"
if [ ! -f "${HOME}/.ssh/config" ] || ! grep -q "# BEGIN modalbox" "${HOME}/.ssh/config" 2>/dev/null; then
    "${MODALBOX_BIN}" init
fi
"${MODALBOX_BIN}" doctor

echo "==> 1. Creating persistent lite sandbox '${BOX_NAME}'..."
"${MODALBOX_BIN}" up "${BOX_NAME}" --profile lite
CREATED=1

echo "==> 2. Testing SSH + agent CLIs (claude, codex)..."
SSH_OUT="$(ssh -o BatchMode=yes -o ConnectTimeout=60 "${SSH_HOST}" 'echo ssh-ok && which claude codex')"
echo "${SSH_OUT}"
echo "${SSH_OUT}" | grep -q "ssh-ok"

echo "==> 3. Testing SFTP subsystem (Claude Desktop & Codex Desktop requirement)..."
sftp -o BatchMode=yes -b - "${SSH_HOST}" <<< 'ls'

echo "==> 4. Pausing sandbox '${BOX_NAME}' (\$0/hr idle)..."
"${MODALBOX_BIN}" pause "${BOX_NAME}"

echo "==> 5. Verifying transparent wake-on-SSH..."
RESUME_OUT="$(ssh -o BatchMode=yes -o ConnectTimeout=90 "${SSH_HOST}" 'echo auto-resumed')"
echo "${RESUME_OUT}"
echo "${RESUME_OUT}" | grep -q "auto-resumed"

echo "==> 6. Terminating and removing sandbox '${BOX_NAME}'..."
"${MODALBOX_BIN}" rm "${BOX_NAME}" --force
CREATED=0

echo "PASS: modalbox live end-to-end smoke test succeeded!"
