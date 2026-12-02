#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VERSION="$(tr -d '[:space:]' < "${ROOT}/VERSION")"
GO="${GO:-go}"
PYTHON="${PYTHON:-python3}"
BUILD_DIR="${ROOT}/build"
ARCHS="amd64 arm64"

usage() {
    cat <<EOF
Usage: bash scripts/build.sh [options]

Options:
  --arch amd64|arm64   Build only one architecture (default: both)
  --version VERSION    Override version from VERSION file
  -h, --help           Show this help
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        --arch)
            case "${2:-}" in
                amd64|arm64) ARCHS="$2" ;;
                *) echo "unsupported arch: ${2:-}" >&2; exit 1 ;;
            esac
            shift 2
            ;;
        --version)
            if [ $# -lt 2 ] || [ -z "$2" ]; then echo "--version requires a value" >&2; usage >&2; exit 1; fi
            VERSION="$2"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "unknown option: $1" >&2; usage >&2; exit 1 ;;
    esac
done

mkdir -p "${BUILD_DIR}"

for arch in ${ARCHS}; do
    binary="${BUILD_DIR}/tianyi-mount-linux-${arch}"
    echo "[build] linux/${arch}"
    (
        cd "${ROOT}"
        GOOS=linux GOARCH="${arch}" CGO_ENABLED=0 \
            "$GO" build -trimpath \
            -ldflags "-s -w -X main.version=${VERSION}" \
            -o "${binary}" .
    )
    "$PYTHON" "${ROOT}/scripts/build-fpk.py" \
        --arch "${arch}" --version "${VERSION}" --binary "${binary}"
done

echo "[build] done: ${BUILD_DIR}"
