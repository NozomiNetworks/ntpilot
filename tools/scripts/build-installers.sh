#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MCP_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
PROJECT_ROOT="$(cd "${MCP_ROOT}/.." && pwd)"

GO_BIN="${GO:-go}"
BUILD_DIR="${BUILD_DIR:-${MCP_ROOT}/build}"
STAGING_DIR="${BUILD_DIR}/staging"
NOTMYFAULT_URL="https://live.sysinternals.com/notmyfaultc64.exe"
USBIP_WIN_URL="https://github.com/vadimgrn/usbip-win2/releases/download/v.0.9.7.7/USBip-0.9.7.7-x64.exe"

require_tool() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "error: required tool '$1' is not installed or not on PATH" >&2
        exit 1
    fi
}

build_windows_binary() {
    local output_name="$1"
    local package_path="$2"

    echo "Building ${output_name}..."
    GOOS=windows GOARCH=amd64 "${GO_BIN}" build -buildvcs=false -o "${BUILD_DIR}/${output_name}" "${package_path}"
}

build_dbgeng_rest() {
    local cmake_build_dir="${BUILD_DIR}/dbgeng-rest-win"

    echo "Building dbgeng-rest.exe..."
    cmake -S "${MCP_ROOT}/native/dbgeng-rest" -B "${cmake_build_dir}" \
        -DCMAKE_SYSTEM_NAME=Windows \
        -DCMAKE_CXX_COMPILER=x86_64-w64-mingw32-g++-posix
    cmake --build "${cmake_build_dir}" -j
    cp "${cmake_build_dir}/dbgeng-rest.exe" "${BUILD_DIR}/dbgeng-rest.exe"
}

download_file() {
    local url="$1"
    local output_name="$2"

    echo "Downloading ${output_name}..."
    curl -fsSL -o "${BUILD_DIR}/${output_name}" "${url}"
}

stage_package() {
    local package_name="$1"
    local install_script="$2"
    shift 2

    local package_dir="${STAGING_DIR}/${package_name}"
    local archive_path="${BUILD_DIR}/${package_name}.zip"

    rm -rf "${package_dir}" "${archive_path}"
    mkdir -p "${package_dir}"

    cp "${install_script}" "${package_dir}/"
    for binary_name in "$@"; do
        cp "${BUILD_DIR}/${binary_name}" "${package_dir}/"
    done

    echo "Creating $(basename "${archive_path}")..."
    python3 - "${package_dir}" "${archive_path}" <<'PY'
import os
import sys
import zipfile

root, archive = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED) as zf:
    for dirpath, _, filenames in os.walk(root):
        for filename in filenames:
            path = os.path.join(dirpath, filename)
            zf.write(path, os.path.relpath(path, root))
PY
}

main() {
    require_tool "${GO_BIN}"
    require_tool cmake
    require_tool x86_64-w64-mingw32-g++-posix
    require_tool curl
    require_tool python3

    mkdir -p "${BUILD_DIR}" "${STAGING_DIR}"
    cd "${MCP_ROOT}"

    build_windows_binary "winexecutor.exe" "./cmd/winexecutor"
    build_windows_binary "windbgremote.exe" "./cmd/windbgremote"
    build_windows_binary "watchdog.exe" "./cmd/watchdog"
    build_dbgeng_rest
    download_file "${NOTMYFAULT_URL}" "notmyfaultc64.exe"
    download_file "${USBIP_WIN_URL}" "USBip-0.9.7.7-x64.exe"

    stage_package \
        "debugger-installer" \
        "${PROJECT_ROOT}/tools/scripts/installers/install-debugger.bat" \
        "winexecutor.exe" \
        "windbgremote.exe" \
        "dbgeng-rest.exe" \
        "watchdog.exe"

    stage_package \
        "debuggee-installer" \
        "${PROJECT_ROOT}/tools/scripts/installers/install-debuggee.bat" \
        "winexecutor.exe" \
        "watchdog.exe" \
        "notmyfaultc64.exe" \
        "USBip-0.9.7.7-x64.exe"

    echo "Created archives:"
    echo "  ${BUILD_DIR}/debugger-installer.zip"
    echo "  ${BUILD_DIR}/debuggee-installer.zip"
}

main "$@"
