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

# Run only inside a disposable Podman container with the repository at /src.
# This replaces that container's package sources and installs synthetic packages.
set -euo pipefail
[[ "${AZURELUSTRE_DISPOSABLE_PACKAGE_TEST:-}" == yes && -f /run/.containerenv && -d /src ]] || {
  echo "This test requires an explicitly disposable package-test container." >&2
  exit 1
}
# shellcheck source=pkg/azurelustreplugin/entrypoint.sh
source /src/pkg/azurelustreplugin/entrypoint.sh
set +o xtrace
detect_os_family
mkdir -p /fixture/repo /fixture/state
AZURELUSTRE_NODE_STARTUP_DIR=/fixture/state
previous=2.16.1_1_gaaaaaaa
target=2.16.1_2_gbbbbbbb
unavailable=2.16.1_3_gccccccc
broken_client=2.16.1_4_gddddddd
fixture_kernel=6.8.0-1-fixture

function uname() {
  if [[ "$*" == -r ]]; then
    echo "${fixture_kernel}"
  else
    command uname "$@"
  fi
}

function modinfo() {
  case "$*" in
    "-F version lustre") cat /fixture/kmod-version ;;
    "-F vermagic lustre") echo "${fixture_kernel} SMP" ;;
    *) return 1 ;;
  esac
}

function make_deb() {
  local name="$1" version="$2" dependency="$3" contents="$4"
  local dir="/fixture/build/${name}"
  mkdir -p "${dir}/DEBIAN"
  printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: Fixture <test@example.invalid>\nDescription: Activation test fixture\n' \
    "${name}" "${version}" > "${dir}/DEBIAN/control"
  if [[ -n "${dependency}" ]]; then
    printf 'Depends: %s\n' "${dependency}" >> "${dir}/DEBIAN/control"
  fi
  if [[ "${name}" == lustre-client-* ]]; then
    printf 'Provides: lustre-client\nConflicts: lustre-client\nReplaces: lustre-client\n' >> "${dir}/DEBIAN/control"
  fi
  if [[ -n "${contents}" ]]; then
    mkdir -p "${dir}/fixture"
    echo "${contents}" > "${dir}/fixture/kmod-version"
  fi
  if [[ "${contents}" == "${broken_client}" ]]; then
    printf '#!/bin/sh\nexit 1\n' > "${dir}/DEBIAN/postinst"
    chmod +x "${dir}/DEBIAN/postinst"
  fi
  dpkg-deb --build "${dir}" "/fixture/repo/${name}.deb" >/dev/null
}

function make_rpm() {
  local name="$1" version="$2" dependency="$3" contents="$4"
  local specfile="/fixture/${name}.spec"
  printf 'Name: %s\nVersion: %s\nRelease: 1\nSummary: Activation fixture\nLicense: MIT\nBuildArch: noarch\n' \
    "${name}" "${version}" > "${specfile}"
  if [[ -n "${dependency}" ]]; then
    printf 'Requires: %s\n' "${dependency}" >> "${specfile}"
  fi
  if [[ "${name}" == lustre-client-* ]]; then
    printf 'Provides: lustre-client\nConflicts: lustre-client\n' >> "${specfile}"
  fi
  if [[ "${name}" == fixture-shell ]]; then
    printf 'Provides: /bin/sh\n' >> "${specfile}"
  fi
  printf '%%description\nSynthetic activation fixture\n%%install\nmkdir -p %%{buildroot}/fixture\n' >> "${specfile}"
  if [[ -n "${contents}" ]]; then
    printf 'echo %s > %%{buildroot}/fixture/kmod-version\n%%files\n/fixture/kmod-version\n' "${contents}" >> "${specfile}"
  else
    printf '%%files\n' >> "${specfile}"
  fi
  if [[ "${contents}" == "${broken_client}" ]]; then
    printf '%%pre\nexit 1\n' >> "${specfile}"
  fi
  rpmbuild -bb --define '_topdir /fixture/rpmbuild' --define '_build_id_links none' "${specfile}" >/dev/null 2>&1
  cp /fixture/rpmbuild/RPMS/noarch/"${name}"-*.rpm /fixture/repo/
}

if [[ "${osFamily}" == ubuntu ]]; then
  make_deb "linux-image-${fixture_kernel}" 1 "" ""
  for library in libnl-3-200 libnl-genl-3-200 libyaml-0-2; do
    make_deb "${library}" 1 "" ""
  done
  for identity in "${previous}" "${target}" "${broken_client}"; do
    version="${identity//_/-}"
    make_deb "lustre-client-${version}" 1 "" ""
    make_deb "kmod-lustre-client-${fixture_kernel}-${version}" 1 "" "${identity}"
    make_deb "amlfs-lustre-client-${version}" "${fixture_kernel}" \
      "lustre-client-${version}, kmod-lustre-client-${fixture_kernel}-${version}, linux-image-${fixture_kernel}" ""
  done
  make_deb fixture-unrelated 1 "amlfs-lustre-client-${previous//_/-}" ""
  make_deb "amlfs-lustre-client-${unavailable//_/-}" "${fixture_kernel}" missing-fixture-dependency ""
  for archive in /fixture/repo/*.deb; do
    dpkg-deb -f "${archive}"
    printf 'Filename: %s\nSize: %s\nSHA256: %s\n\n' \
      "$(basename "${archive}")" "$(stat -c %s "${archive}")" "$(sha256sum "${archive}" | cut -d ' ' -f 1)"
  done > /fixture/repo/Packages
  mkdir -p /fixture/sources
  python3 -m http.server 18080 --bind 127.0.0.1 --directory /fixture/repo >/fixture/http.log 2>&1 &
  http_pid=$!
  trap 'kill "${http_pid}" 2>/dev/null || true; wait "${http_pid}" 2>/dev/null || true' EXIT
  python3 -c '
import time, urllib.request
for attempt in range(50):
    try:
        urllib.request.urlopen("http://127.0.0.1:18080/Packages", timeout=1).close()
        break
    except OSError:
        time.sleep(0.1)
else:
    raise SystemExit("Fixture HTTP server did not start")
'
  echo 'deb [trusted=yes] http://127.0.0.1:18080 ./' > /fixture/sources/fixture.list
  function apt-get() {
    command apt-get -o Dir::Etc::sourcelist=/fixture/sources/fixture.list \
      -o Dir::Etc::sourceparts=- "$@"
  }
  apt-get update >/dev/null
else
  kernel_version="${fixture_kernel//-/.}"
  make_rpm kernel "${kernel_version}" "" ""
  make_rpm fixture-shell 1 "" ""
  for identity in "${previous}" "${target}" "${broken_client}"; do
    make_rpm "lustre-client-${identity}" 1 "" ""
    make_rpm "kmod-lustre-client-${kernel_version}-${identity}" 1 "" "${identity}"
    make_rpm "amlfs-lustre-client-${identity}" "${kernel_version}" \
      "lustre-client-${identity}, kmod-lustre-client-${kernel_version}-${identity}, kernel = ${kernel_version}" ""
  done
  make_rpm fixture-unrelated 1 "amlfs-lustre-client-${previous}" ""
  make_rpm "amlfs-lustre-client-${unavailable}" "${kernel_version}" missing-fixture-dependency ""
  export GNUPGHOME=/fixture/gnupg
  mkdir -m 700 "${GNUPGHOME}"
  gpg --batch --passphrase '' --quick-generate-key 'Activation fixture' rsa2048 sign 0 >/dev/null 2>&1
  gpg --batch --export --armor 'Activation fixture' > /fixture/public.asc
  rpm --import /fixture/public.asc
  rpmsign --define '_gpg_name Activation fixture' --define '__gpg /usr/bin/gpg' \
    --addsign /fixture/repo/*.rpm >/dev/null
  createrepo_c /fixture/repo >/dev/null
  mkdir -p /fixture/repos
  printf '[amlfs]\nname=Fixture\nbaseurl=file:///fixture/repo\nenabled=1\ngpgcheck=1\ngpgkey=file:///fixture/public.asc\n' > /fixture/repos/fixture.repo
  printf '[azurelinux-official-base]\nname=Fixture base\nbaseurl=file:///fixture/repo\nenabled=0\ngpgcheck=1\ngpgkey=file:///fixture/public.asc\n' >> /fixture/repos/fixture.repo
  function tdnf() {
    # Override the production repo path even for the empty-root resolver.
    local argument
    local -a arguments=()
    for argument in "$@"; do
      [[ "${argument}" == --setopt=reposdir=* ]] || arguments+=("${argument}")
    done
    command tdnf --setopt=reposdir=/fixture/repos "${arguments[@]}"
  }
fi

prepare_client_packages "${previous}"
install_prepared_client "${previous}"
[[ "$(cat /fixture/kmod-version)" == "${previous}" ]]
before=$(installed_client_packages | sort)

if prepare_client_packages "${unavailable}"; then
  echo "Missing target dependency was accepted" >&2
  exit 1
fi
[[ "$(installed_client_packages | sort)" == "${before}" ]]
prepare_client_packages "${target}"
prepare_client_packages "${broken_client}"
[[ "$(installed_client_packages | sort)" == "${before}" ]]

cache_dir=$(client_package_cache "${target}")
if [[ "${osFamily}" == ubuntu ]]; then
  archives=("${cache_dir}"/*.deb)
  apt-get install -y fixture-unrelated >/dev/null
else
  archives=("${cache_dir}"/*.rpm)
  tdnf install -y fixture-unrelated >/dev/null
fi
if check_client_package_removal; then
  echo "Removal would break an unrelated package's dependency" >&2
  exit 1
fi
[[ "$(installed_client_packages | sort)" == "${before}" ]]
if [[ "${osFamily}" == ubuntu ]]; then
  dpkg --purge fixture-unrelated >/dev/null
else
  rpm -e fixture-unrelated
fi

cp "${archives[0]}" "${archives[0]}.backup"
printf 'corrupt\n' >> "${archives[0]}"
if install_prepared_client "${target}"; then
  echo "A corrupt cache authorized package replacement" >&2
  exit 1
fi
[[ "$(installed_client_packages | sort)" == "${before}" ]]
mv "${archives[0]}.backup" "${archives[0]}"
cp "${archives[0]}" "${archives[0]%.*}.unexpected.${archives[0]##*.}"
if install_prepared_client "${target}"; then
  echo "An unrecorded package authorized replacement" >&2
  exit 1
fi
[[ "$(installed_client_packages | sort)" == "${before}" ]]
rm "${archives[0]%.*}.unexpected.${archives[0]##*.}"

if [[ "${osFamily}" == azurelinux ]]; then
  keys=("${cache_dir}"/gpg-pubkey-*.asc)
  cp "${keys[0]}" "${keys[0]}.backup"
  printf 'corrupt\n' >> "${keys[0]}"
  if install_prepared_client "${target}"; then
    echo "A corrupt cached signing key authorized replacement" >&2
    exit 1
  fi
  [[ "$(installed_client_packages | sort)" == "${before}" ]]
  mv "${keys[0]}.backup" "${keys[0]}"
  cp "${keys[0]}" "${cache_dir}/gpg-pubkey-00000000-00000000.asc"
  if install_prepared_client "${target}"; then
    echo "An unrecorded signing key authorized replacement" >&2
    exit 1
  fi
  [[ "$(installed_client_packages | sort)" == "${before}" ]]
  rm "${cache_dir}/gpg-pubkey-00000000-00000000.asc"
fi

# Neither forward installation nor recovery may depend on repository access.
mv /fixture/repo /fixture/offline-repo
if [[ "${osFamily}" == ubuntu ]]; then
  kill "${http_pid}"
  wait "${http_pid}" 2>/dev/null || true
  trap - EXIT
  mv /var/lib/apt/lists /var/lib/apt/offline-lists
  mkdir /var/lib/apt/lists
else
  mapfile -t keys < <(rpm -qa 'gpg-pubkey*')
  rpm -e "${keys[@]}"
  mv /fixture/public.asc /fixture/offline-public.asc
fi
install_prepared_client "${target}"
[[ "$(cat /fixture/kmod-version)" == "${target}" ]]
install_prepared_client "${previous}"
[[ "$(cat /fixture/kmod-version)" == "${previous}" ]]
if install_prepared_client "${broken_client}"; then
  echo "A failed package transaction was accepted" >&2
  exit 1
fi
install_prepared_client "${previous}"
[[ "$(cat /fixture/kmod-version)" == "${previous}" ]]
# A restarted loader has the shared archives but no installed client packages
# or repository indexes. Bootstrap tools alone without installing a kmod.
mapfile -t installed < <(installed_client_packages)
if [[ "${osFamily}" == ubuntu ]]; then
  dpkg --purge "${installed[@]}"
else
  rpm -e "${installed[@]}"
  mapfile -t keys < <(rpm -qa 'gpg-pubkey*')
  rpm -e "${keys[@]}"
fi
install_cached_client_utils "${target}"
[[ ! -e /fixture/kmod-version ]]
if installed_client_packages | grep -Eq '^(kmod|amlfs)-'; then
  echo "Tool bootstrap installed kernel-module packages" >&2
  exit 1
fi
install_prepared_client "${previous}"
[[ "$(cat /fixture/kmod-version)" == "${previous}" ]]
if [[ "${osFamily}" == ubuntu ]]; then
  dpkg-query -W "linux-image-${fixture_kernel}" >/dev/null
else
  rpm -q kernel >/dev/null
fi
echo "PASS: ${osFamily} offline A -> B -> A and partial-install recovery; preflight failures preserve A; kernel preserved"
