#!/usr/bin/env bash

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

set -euo pipefail
if (($# == 0)); then
  echo "Usage: $0 LOCAL_UBUNTU_DRIVER_IMAGE..." >&2
  exit 1
fi

for image in "$@"; do
  echo "Checking Ubuntu mirror handling in ${image}"
  docker run --rm -i --pull=never --network=none --security-opt=no-new-privileges \
    --entrypoint /bin/bash "${image}" -euo pipefail -s <<'CHECK'
    # Refuse HTTP probes on loopback so DNS cannot consume the test budgets.
    export http_proxy=http://127.0.0.1:9 LC_ALL=C
    unset no_proxy NO_PROXY
    source /etc/os-release
    source /app/useAzureAptMirror.sh
    suite=$VERSION_CODENAME
    if [[ "$(dpkg --print-architecture)" == arm64 ]]; then
      azure=http://azure.ports.ubuntu.com/ubuntu-ports/
      archive=http://ports.ubuntu.com/ubuntu-ports/
      security=$archive
    else
      azure=http://azure.archive.ubuntu.com/ubuntu/
      archive=http://archive.ubuntu.com/ubuntu/
      security=http://security.ubuntu.com/ubuntu/
    fi

    echo 'deb https://extra.invalid/repo stable main' >> /etc/apt/sources.list
    echo 'deb https://other.invalid/apt stable main' > /etc/apt/sources.list.d/other.list
    check_uris() {
      apt-get --print-uris update | cut -d"'" -f2 | grep '/InRelease$' | sort > /tmp/actual
      printf '%s\n' "${1}dists/${suite}/InRelease" "${1}dists/${suite}-updates/InRelease" \
        "${1}dists/${suite}-backports/InRelease" "${2}dists/${suite}-security/InRelease" \
        https://extra.invalid/repo/dists/stable/InRelease https://other.invalid/apt/dists/stable/InRelease \
        | sort | diff -u - /tmp/actual
    }

    apt-get --print-uris update > /tmp/original-uris
    build_mirror=http://build.invalid/ubuntu/
    configure_build_mirror "$build_mirror" /tmp/build-apt > /tmp/build-apt.conf
    APT_CONFIG=/tmp/build-apt.conf check_uris "$build_mirror" "$build_mirror"
    apt-get --print-uris update | diff -u /tmp/original-uris -

    # With networking disabled, neither probe passes and APT gets the Azure URLs.
    /app/useAzureAptMirror.sh
    check_uris "$azure" "$azure"

    # Print the normal source URLs at each update, but resolve packages using
    # only the installed dpkg database so neither case needs a repository.
    mkdir /tmp/empty-sources
    cat > /tmp/offline-apt.conf <<'APT'
Dir::Etc::sourcelist "/dev/null";
Dir::Etc::sourceparts "/tmp/empty-sources";
APT::Update::Pre-Invoke {
  "env -u APT_CONFIG apt-get --print-uris update";
  "if test -f /tmp/fail-next-update; then rm /tmp/fail-next-update; exit 1; fi";
};
APT
    run_download() {
      # An independent watchdog makes an endless retry fail the test.
      APT_CONFIG=/tmp/offline-apt.conf timeout --kill-after=2s 20s \
        /app/useAzureAptMirror.sh --download "$@" > /tmp/download.log 2>&1
    }
    fail_download_check() {
      echo "FAIL ($suite): $*" >&2
      tail -n 25 /tmp/download.log >&2
      exit 1
    }

    echo "A failed index update must switch mirrors, then process both requested packages."
    touch /tmp/fail-next-update
    run_download 8 bash coreutils || fail_download_check "expected the retry to succeed"
    [[ ! -e /tmp/fail-next-update ]] || fail_download_check "APT did not run the update hook"
    check_uris "$archive" "$security"
    for package in bash coreutils; do
      grep -Fq "$package is already the newest version" /tmp/download.log ||
        fail_download_check "APT did not process the installed package $package"
    done

    echo "An unavailable second package must trigger failover and exhaust the download budget."
    status=0
    run_download 3 bash mirror-test-missing || status=$?
    [[ $status == 1 ]] || fail_download_check "expected exit 1 for the missing package, got $status"
    grep -Fq 'Unable to locate package mirror-test-missing' /tmp/download.log ||
      fail_download_check "APT did not report the missing second package"
    for mirror in "$azure" "$archive"; do
      grep -Fq "'${mirror}dists/${suite}/InRelease'" /tmp/download.log ||
        fail_download_check "no APT update ran with $mirror configured"
    done
    grep -Eq 'exhausted .*budget' /tmp/download.log ||
      fail_download_check "the helper exited without reporting budget exhaustion"
CHECK
done
