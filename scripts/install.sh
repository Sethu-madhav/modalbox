#!/usr/bin/env bash
# Build and install the modalbox CLI binary for macOS or Linux.
#
# Usage:
#   ./scripts/install.sh                     # installs to ~/.local/bin/modalbox
#   ./scripts/install.sh -d /opt/homebrew/bin
#   ./scripts/install.sh --init              # also runs `modalbox init`
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
INSTALL_DIR="${MODALBOX_INSTALL_DIR:-${HOME}/.local/bin}"
RUN_INIT=0

while [ "$#" -gt 0 ]; do
    case "$1" in
        -d|--dir)
            if [ "$#" -lt 2 ]; then
                echo "error: $1 requires a directory argument" >&2
                exit 2
            fi
            INSTALL_DIR="$2"
            shift 2
            ;;
        --init)
            RUN_INIT=1
            shift
            ;;
        -h|--help)
            sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "error: unknown argument: $1" >&2
            exit 2
            ;;
    esac
done

VERSION="$(git -C "${REPO_ROOT}" describe --tags --always --dirty 2>/dev/null || echo dev)"
TMP_BIN="$(mktemp "${TMPDIR:-/tmp}/modalbox.XXXXXX")"
trap 'rm -f "${TMP_BIN}"' EXIT

if command -v go >/dev/null 2>&1; then
    echo "==> Building modalbox (${VERSION}) with Go..."
    (cd "${REPO_ROOT}" && CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=${VERSION}" -o "${TMP_BIN}" ./cmd/modalbox)
elif [ -x "${REPO_ROOT}/bin/modalbox" ]; then
    echo "==> Copying prebuilt ${REPO_ROOT}/bin/modalbox..."
    cp "${REPO_ROOT}/bin/modalbox" "${TMP_BIN}"
else
    echo "error: Go toolchain not found on PATH and no prebuilt bin/modalbox exists" >&2
    exit 1
fi

mkdir -p "${INSTALL_DIR}"
install -m 0755 "${TMP_BIN}" "${INSTALL_DIR}/modalbox"

TARGET="${INSTALL_DIR}/modalbox"
echo "==> Installed: ${TARGET}"
"${TARGET}" --version

case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
        echo ""
        echo "Note: ${INSTALL_DIR} is not currently in your PATH. Add it to your shell profile:"
        echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
        ;;
esac

if [ "${RUN_INIT}" -eq 1 ]; then
    echo ""
    echo "==> Running modalbox init..."
    "${TARGET}" init
fi
