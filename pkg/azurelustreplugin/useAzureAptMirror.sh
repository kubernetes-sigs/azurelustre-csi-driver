#!/bin/bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

function write_ubuntu_sources() {
  local suite="$1" archive="$2" security="$3" apt_dir="${4:-/etc/apt}"
  cat > "${apt_dir}/sources.list.d/ubuntu.sources" <<EOF
Types: deb
URIs: ${archive}
Suites: ${suite} ${suite}-updates ${suite}-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: ${security}
Suites: ${suite}-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
EOF
  # Jammy also ships these Ubuntu repos in sources.list. Leave other entries alone.
  if [[ "${suite}" == jammy && -f "${apt_dir}/sources.list" ]]; then
    sed -i -e '\|^deb http://archive\.ubuntu\.com/ubuntu/ jammy|d' \
      -e '\|^deb http://security\.ubuntu\.com/ubuntu/ jammy-security |d' "${apt_dir}/sources.list"
  fi
}

# Point build-time APT at a private copy of the sources, not the image's runtime configuration.
function configure_build_mirror() {
  local mirror="$1" dir="$2"
  if [[ ! "${mirror}" =~ ^https?://[^/[:space:]]+(/[^[:space:]]*)?$ ]]; then
    echo "Error: UBUNTU_BUILD_MIRROR must be a single HTTP or HTTPS repository URL." >&2
    return 1
  fi
  # shellcheck disable=SC1091 # The base image supplies its Ubuntu release codename.
  source /etc/os-release
  mkdir -p "${dir}"
  cp -a /etc/apt/sources.list* "${dir}/"
  write_ubuntu_sources "${VERSION_CODENAME:?}" "${mirror}" "${mirror}" "${dir}"
  printf 'Dir::Etc::sourcelist "%s/sources.list";\nDir::Etc::sourceparts "%s/sources.list.d";\n' "${dir}" "${dir}"
  echo 'APT::Update::Error-Mode "any";'
}

function run_with_timeout() {
  local deadline="$1" limit="$2"
  shift 2
  local remaining=$((deadline - SECONDS))
  if ((remaining <= 0)); then
    echo "Error: Ubuntu package acquisition exhausted its time budget." >&2
    return 1
  fi
  ((limit <= remaining)) || limit="${remaining}"
  local -a timeout_options=()
  if [[ "${AZURELUSTRE_CSI_ROLE:-}" == driver-utils ]]; then
    # Keep acquisition children inside the Go driver's cancellable process group.
    timeout_options=(--foreground)
  fi
  timeout "${timeout_options[@]}" --kill-after=5s "${limit}s" "$@"
}

# Probe in preference order, skipping the last host that failed acquisition.
function select_mirror() {
  local resource="$1" deadline="$2" mirror_to_skip="$3" mirror first_eligible_mirror="" result
  shift 3
  for mirror in "$@"; do
    [[ "${mirror}" != "${mirror_to_skip}" ]] || continue
    ((SECONDS < deadline)) || break
    first_eligible_mirror="${first_eligible_mirror:-${mirror}}"
    # A complete 1 MiB range in eight seconds averages at least 128 KiB/s.
    if result=$(run_with_timeout "${deadline}" 8 curl -fsS --connect-timeout 3 --max-time 8 \
        --range 0-1048575 --max-filesize 1048576 --speed-limit 131072 --speed-time 3 \
        -o /dev/null -w '%{http_code} %{size_download}' "${mirror}${resource}") && [[ "${result}" == '206 1048576' ]]; then
      echo "Selected Ubuntu mirror ${mirror} for ${resource}" >&2
      printf '%s\n' "${mirror}"
      return 0
    fi
    echo "WARNING: Ubuntu mirror ${mirror} failed its transfer probe for ${resource}." >&2
  done
  if ((SECONDS >= deadline)); then
    echo "Error: Ubuntu mirror selection exhausted the acquisition time budget." >&2
    return 1
  fi
  echo "WARNING: No fast Ubuntu mirror for ${resource}; trying ${first_eligible_mirror} with APT." >&2
  printf '%s\n' "${first_eligible_mirror}"
}

function main() {
  set -euo pipefail
  local budget=480 suite arch
  if (($#)); then
    if [[ "$1" != "--download" || $# -lt 3 || ! "$2" =~ ^[1-9][0-9]*$ ]]; then
      echo "Usage: $0 [--download BUDGET_SECONDS PACKAGE...]" >&2
      return 1
    fi
    budget="$2"
    shift 2
  fi
  # shellcheck disable=SC1091,SC2154 # The Ubuntu image supplies VERSION_CODENAME.
  suite=$(. /etc/os-release && printf '%s\n' "${VERSION_CODENAME:?Ubuntu release codename is missing}")
  arch=$(dpkg --print-architecture)
  local preferred fallback archive="" security="" index="main/binary-${arch}/Packages.xz"
  case "${arch}" in
    amd64) preferred=http://azure.archive.ubuntu.com/ubuntu/; fallback=http://archive.ubuntu.com/ubuntu/ ;;
    arm64) preferred=http://azure.ports.ubuntu.com/ubuntu-ports/; fallback=http://ports.ubuntu.com/ubuntu-ports/ ;;
    *) echo "Error: Unsupported Ubuntu architecture: ${arch}." >&2; return 1 ;;
  esac

  local deadline=$((SECONDS + budget))
  local -a apt_options=(-o Acquire::http::Timeout=10 -o Acquire::https::Timeout=10 -o Acquire::Retries=0)
  while ((SECONDS < deadline)); do
    archive=$(select_mirror "dists/${suite}/${index}" "${deadline}" "${archive}" "${preferred}" "${fallback}") || return
    if [[ "${arch}" == amd64 ]]; then
      security=$(select_mirror "dists/${suite}-security/${index}" "${deadline}" "${security}" "${preferred}" http://security.ubuntu.com/ubuntu/) || return
    else
      security="${archive}"
    fi
    write_ubuntu_sources "${suite}" "${archive}" "${security}"
    (($#)) || return 0  # Legacy custom entrypoints run APT themselves.

    if run_with_timeout "${deadline}" 60 apt-get "${apt_options[@]}" -o APT::Update::Error-Mode=any update &&
        run_with_timeout "${deadline}" 150 apt-get "${apt_options[@]}" install -y --download-only --no-install-recommends "$@"; then
      return 0
    fi
    echo "WARNING: APT acquisition failed; switching Ubuntu mirrors if time remains." >&2
  done
  echo "Error: Ubuntu package acquisition exhausted its time budget while downloading: $*" >&2
  return 1
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
