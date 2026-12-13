#!/usr/bin/env bash
# Install the modalbox CLI on macOS or Linux.
#
# Without a checkout (downloads the latest release binary; no Go needed):
#   curl -fsSL https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.sh | bash
#   curl -fsSL .../install.sh | bash -s -- --dir /opt/homebrew/bin
#
# From a checkout (builds from source when Go is on PATH):
#   ./scripts/install.sh
set -euo pipefail

REPO="Sethu-madhav/modalbox"
INSTALL_DIR="${MODALBOX_INSTALL_DIR:-${HOME}/.local/bin}"
RELEASE_TAG="${MODALBOX_VERSION:-}"
MODE="auto" # auto | release | source
RUN_INIT=0

usage() {
    cat <<'EOF'
Install the modalbox CLI on macOS or Linux.

Usage:
  install.sh [options]

Options:
  -d, --dir DIR     Install directory (default: ~/.local/bin, or $MODALBOX_INSTALL_DIR)
  --version TAG     Install a specific release tag, e.g. v0.1.0 (default: latest release)
  --release         Download a release binary even when run from a checkout
  --from-source     Build from the surrounding checkout (requires Go)
  --init            Run `modalbox init` after installing
  -h, --help        Show this help

Environment:
  MODALBOX_INSTALL_DIR       Default install directory
  MODALBOX_VERSION           Default release tag
  MODALBOX_RELEASE_BASE_URL  Download release assets from this URL prefix
                             instead of GitHub (for mirrors)

Run from a checkout with Go on PATH, it builds from source. Otherwise it
downloads the binary for this OS and CPU from the GitHub release and verifies
its SHA-256 against the release's checksums.txt.
EOF
}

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
        --version)
            if [ "$#" -lt 2 ]; then
                echo "error: $1 requires a release tag argument" >&2
                exit 2
            fi
            RELEASE_TAG="$2"
            shift 2
            ;;
        --release)
            MODE="release"
            shift
            ;;
        --from-source)
            MODE="source"
            shift
            ;;
        --init)
            RUN_INIT=1
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "error: unknown argument: $1" >&2
            exit 2
            ;;
    esac
done

# Locate the surrounding checkout, if any. BASH_SOURCE is empty when the script
# is piped into bash, which is how the curl one-liner runs it.
REPO_ROOT=""
SCRIPT_PATH="${BASH_SOURCE[0]:-}"
if [ -n "${SCRIPT_PATH}" ] && [ -f "${SCRIPT_PATH}" ]; then
    CANDIDATE="$(cd "$(dirname "${SCRIPT_PATH}")/.." && pwd)"
    if [ -f "${CANDIDATE}/go.mod" ] && [ -d "${CANDIDATE}/cmd/modalbox" ]; then
        REPO_ROOT="${CANDIDATE}"
    fi
fi

if [ "${MODE}" = "auto" ]; then
    if [ -n "${RELEASE_TAG}" ]; then
        MODE="release"
    elif [ -n "${REPO_ROOT}" ] && command -v go >/dev/null 2>&1; then
        MODE="source"
    elif [ -n "${REPO_ROOT}" ] && [ -x "${REPO_ROOT}/bin/modalbox" ]; then
        MODE="prebuilt"
    else
        MODE="release"
    fi
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/modalbox-install.XXXXXX")"
trap 'rm -rf "${TMP_DIR}"' EXIT
TMP_BIN="${TMP_DIR}/modalbox"

fetch() {
    # fetch <url> <destination>
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 -o "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$2" "$1"
    else
        echo "error: curl or wget is required to download a release" >&2
        return 1
    fi
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        echo "error: sha256sum or shasum is required to verify the download" >&2
        return 1
    fi
}

install_from_source() {
    if [ -z "${REPO_ROOT}" ]; then
        echo "error: --from-source must be run from a modalbox checkout (./scripts/install.sh)" >&2
        exit 1
    fi
    if ! command -v go >/dev/null 2>&1; then
        echo "error: Go toolchain not found on PATH (the required version is in go.mod)" >&2
        exit 1
    fi
    local version
    version="$(git -C "${REPO_ROOT}" describe --tags --always --dirty 2>/dev/null || echo dev)"
    echo "==> Building modalbox (${version}) with Go..."
    (cd "${REPO_ROOT}" && CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=${version}" -o "${TMP_BIN}" ./cmd/modalbox)
}

install_from_release() {
    local os arch asset base expected actual
    case "$(uname -s)" in
        Darwin) os="darwin" ;;
        Linux) os="linux" ;;
        *)
            echo "error: unsupported OS $(uname -s); on Windows use scripts/install.ps1" >&2
            exit 1
            ;;
    esac
    case "$(uname -m)" in
        arm64|aarch64) arch="arm64" ;;
        x86_64|amd64) arch="amd64" ;;
        *)
            echo "error: unsupported CPU architecture $(uname -m)" >&2
            exit 1
            ;;
    esac
    asset="modalbox-${os}-${arch}"
    if [ -n "${MODALBOX_RELEASE_BASE_URL:-}" ]; then
        # Mirror or local directory of release assets (also used to test this script).
        base="${MODALBOX_RELEASE_BASE_URL%/}"
    elif [ -n "${RELEASE_TAG}" ]; then
        base="https://github.com/${REPO}/releases/download/${RELEASE_TAG}"
    else
        base="https://github.com/${REPO}/releases/latest/download"
    fi

    echo "==> Downloading ${asset} (${RELEASE_TAG:-latest release})..."
    if ! fetch "${base}/${asset}" "${TMP_BIN}"; then
        echo "error: could not download ${base}/${asset}" >&2
        echo "       If no release has been published yet, build from source instead:" >&2
        echo "         git clone https://github.com/${REPO}.git && cd modalbox && ./scripts/install.sh" >&2
        exit 1
    fi
    if ! fetch "${base}/checksums.txt" "${TMP_DIR}/checksums.txt"; then
        echo "error: could not download ${base}/checksums.txt; refusing to install an unverified binary" >&2
        exit 1
    fi

    expected="$(awk -v f="${asset}" '$2 == f || $2 == "*" f { print $1; exit }' "${TMP_DIR}/checksums.txt")"
    if [ -z "${expected}" ]; then
        echo "error: ${asset} is not listed in checksums.txt; refusing to install" >&2
        exit 1
    fi
    actual="$(sha256_of "${TMP_BIN}")"
    if [ "${expected}" != "${actual}" ]; then
        echo "error: SHA-256 mismatch for ${asset}" >&2
        echo "       expected ${expected}" >&2
        echo "       got      ${actual}" >&2
        exit 1
    fi
    echo "==> Checksum verified."
}

case "${MODE}" in
    source)
        install_from_source
        ;;
    prebuilt)
        echo "==> Copying prebuilt ${REPO_ROOT}/bin/modalbox..."
        cp "${REPO_ROOT}/bin/modalbox" "${TMP_BIN}"
        ;;
    release)
        install_from_release
        ;;
esac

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
