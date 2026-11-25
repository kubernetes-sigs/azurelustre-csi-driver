#!/bin/bash

# Copyright 2022 The Kubernetes Authors.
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

#
# Shell script to install Lustre client kernel modules and launch CSI driver
#   $1 is the path to the CSI driver.
#

set -o xtrace
set -o errexit
set -o pipefail
set -o nounset

startup_helpers="$(dirname -- "${BASH_SOURCE[0]}")/startupState.sh"
if [[ ! -f "${startup_helpers}" ]]; then
  # A ConfigMap override lives in a different directory from image helpers.
  startup_helpers="/app/startupState.sh"
fi
# shellcheck source=pkg/azurelustreplugin/startupState.sh
source "${startup_helpers}"
unset startup_helpers

# add_net_interfaces discovers the host ethernet interfaces and adds any that
# are missing from the LNet tcp network. Pass "quiet" to suppress the per-cycle
# diagnostics (route table, per-interface decisions, "already added") for the
# steady-state reconcile loop; it still logs when it actually adds an interface
# or cannot find one. load_lnet calls it verbosely at startup.
#
# Returns non-zero when no ethernet interface is found; it must not exit. The
# reconcile loop calls it every cycle and tolerates a transient failure, so an
# exit here would take the whole sidecar down. The startup callers invoke it
# bare, so errexit still aborts the container there.
function add_net_interfaces() {
  local quiet="${1:-}"
  [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Determining ethernet interfaces."
  [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Route table is:"
  [[ "${quiet}" == "quiet" ]] || ip route list
  interface_list=$(ip route show | sed -n 's/.*\s\+dev\s\+\([^ ]\+\).*/\1/p' | sort -u)
  ethernet_interfaces=()
  for interface in ${interface_list}; do
    interface_info=$(ip link show "${interface}")
    if [[ "${interface_info}" =~ 'SLAVE' ]]; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Not adding slave interface: ${interface}"
    elif [[ "${interface_info}" =~ 'link-netns' ]]; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Not adding namespaced interface: ${interface}"
    elif [[ "${interface_info}" =~ 'UNKNOWN' ]]; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Not adding state unknown interface: ${interface}"
    elif [[ "${interface_info}" =~ 'link/ether' ]]; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Including ethernet interface: ${interface}"
      ethernet_interfaces+=("${interface}")
    else
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Skipping non-ethernet interface: ${interface}"
    fi
  done
  [[ "${quiet}" == "quiet" ]] || echo "$(date -u) List of found ethernet interfaces is: ${ethernet_interfaces[*]}"

  if [[ "${#ethernet_interfaces[@]}" -eq 0 ]]; then
    echo "$(date -u) Cannot find any ethernet network interface"
    return 1
  fi

  local tcp_net_show
  for interface in "${ethernet_interfaces[@]}"; do
    # timeout bounds a wedged lnetctl so it cannot defer the termination trap
    # past the pod's grace period. Capture then match;
    # "lnetctl ... | grep -q" can SIGPIPE the producer under
    # set -o pipefail and falsely report the interface absent.
    tcp_net_show=$(timeout 10 lnetctl net show --net tcp 2>/dev/null || true)
    if grep -qw "${interface}" <<<"${tcp_net_show}"; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Interface already added, skipping: ${interface}"
    else
      echo "$(date -u) Adding interface: ${interface}"
      timeout 10 lnetctl net add --net tcp --if "${interface}"
    fi
  done
}

# load_lnet loads the LNet/Lustre client kernel modules and configures the LNet
# tcp network. It is idempotent and safe to call repeatedly. Because it issues
# modprobe, it runs once at loader startup and can load missing modules after a
# livenessProbe-driven restart. Already loaded modules remain resident; modprobe
# does not replace them. It is NOT called from the steady-state reconcile loop.
function load_lnet() {
  local init_lnet="true"

  if [[ -d /sys/module/lnet ]]; then
    local tcp_net_show all_net_show
    tcp_net_show=$(timeout 10 lnetctl net show --net tcp 2>/dev/null || true)
    if grep -q interfaces <<<"${tcp_net_show}"; then
      echo "$(date -u) LNet is loaded skip the load"
      echo "$(date -u) Adding missing interfaces"
      add_net_interfaces
      init_lnet="false"
    else
      all_net_show=$(timeout 10 lnetctl net show 2>/dev/null || true)
      if grep -q "net type: tcp" <<<"${all_net_show}"; then
        # There may be a default configuration with no interface.
        # This is configured by an old version CSI.
        timeout 10 lnetctl net del --net tcp
      fi
    fi
  fi

  if [[ "${init_lnet}" == "true" ]]; then
    echo "$(date -u) Loading the LNet."
    modprobe -v lnet
    modprobe -v ksocklnd skip_mr_route_setup=1
    timeout 10 lnetctl lnet configure

    add_net_interfaces

    echo "$(date -u) Done"
  fi

  echo "$(date -u) Enabling Lustre client kernel modules."
  modprobe -v mgc
  modprobe -v lustre

  echo "$(date -u) Enabled Lustre client kernel modules."
}

# reconcile_lnet re-applies LNet *configuration* (tcp net + ethernet
# interfaces) if it has drifted while the node is running. It deliberately
# does NOT modprobe or reload kernel modules: reloading is owned by load_lnet
# at startup and by the kubelet restarting this sidecar when its livenessProbe
# fails.
function reconcile_lnet() {
  echo "$(date -u) Reconciling LNet interfaces."
  if [[ ! -d /sys/module/lnet ]]; then
    # The module is gone entirely; in-process config repair cannot help.
    # Leave recovery to the sidecar livenessProbe -> kubelet restart -> load_lnet.
    echo "$(date -u) LNet module not loaded; deferring recovery to sidecar restart."
    return 0
  fi

  local tcp_net_show
  tcp_net_show=$(timeout 10 lnetctl net show --net tcp 2>/dev/null || true)
  local rc=0
  if ! grep -q interfaces <<<"${tcp_net_show}"; then
    echo "$(date -u) LNet tcp network missing interfaces; reconfiguring."
    timeout 10 lnetctl lnet configure || rc=$?
  fi

  # Re-add any ethernet interfaces that have dropped out of the LNet config.
  # "quiet" keeps the steady-state loop to one line unless it actually repairs.
  add_net_interfaces quiet || rc=$?
  # A failing cycle is tolerated -- the loop retries -- but it must not look
  # like a success, so report it to the caller.
  return "${rc}"
}

# ---- OS / environment helpers ----

# detect_os_family sets osFamily ("azurelinux" or "ubuntu") from the container's
# /etc/os-release, or exits if the OS is unsupported.
function detect_os_family() {
  local osID=""
  osFamily=""
  if [[ -f /etc/os-release ]]; then
    # shellcheck disable=SC1091 # /etc/os-release is a runtime file
    osID=$(. /etc/os-release; echo "${ID:-}")
    if [[ "${osID}" == "azurelinux" || "${osID}" == "mariner" ]]; then
      osFamily="azurelinux"
    elif [[ "${osID}" == "ubuntu" || "${osID}" == "debian" ]]; then
      osFamily="ubuntu"
    fi
  fi
  if [[ -z "${osFamily}" ]]; then
    echo "$(date -u) Error: Unsupported container OS: ${osID:-unknown}. Supported: ubuntu, debian, azurelinux, mariner."
    exit 1
  fi
  echo "$(date -u) Detected OS family: ${osFamily}"
}

# update_ca_trust refreshes the CA store so outbound HTTPS works for every role
# (package installs from packages.microsoft.com and the controller's Azure calls).
function update_ca_trust() {
  if [[ "${osFamily}" == "azurelinux" ]]; then
    update-ca-trust
  else
    update-ca-certificates
  fi
}

# validate_client_version requires LUSTRE_VERSION and CLIENT_SHA_SUFFIX and sets
# the OS-appropriate pkgVersion and pkgName used to build package specs.
function validate_client_version() {
  if [[ -z "${LUSTRE_VERSION:-}" ]]; then
    echo "LUSTRE_VERSION environment variable is not set"
    exit 1
  fi
  echo "requiredLustreVersion: ${LUSTRE_VERSION}"

  if [[ -z "${CLIENT_SHA_SUFFIX:-}" ]]; then
    echo "CLIENT_SHA_SUFFIX environment variable is not set"
    exit 1
  fi
  echo "requiredClientSha: ${CLIENT_SHA_SUFFIX}"

  if [[ "${osFamily}" == "azurelinux" ]]; then
    # Azure Linux RPM versions are underscore-separated and identical to the
    # kernel module's own version string: 2.16.1_21_g153e389
    pkgVersion="$(wanted_module_version)"
  else
    # Ubuntu deb packages use dashes: 2.15.7-33-g79ddf99
    pkgVersion="${LUSTRE_VERSION}-${CLIENT_SHA_SUFFIX}"
  fi
  echo "pkgVersion: ${pkgVersion}"

  pkgName="amlfs-lustre-client-${pkgVersion}"
  echo "pkgName: ${pkgName}"
}

# wanted_module_version prints the version the loaded lustre module is expected
# to report. /sys/module/lustre/version is underscore-separated on every flavor,
# including Ubuntu, whose *package* version uses dashes.
function wanted_module_version() {
  echo "${LUSTRE_VERSION}_${CLIENT_SHA_SUFFIX//-/_}"
}

# loaded_lustre_version prints the running lustre module's version, or nothing
# when no module is loaded. sysfs is the only source available before the client
# package (and therefore lctl) is installed.
function loaded_lustre_version() {
  if [[ -r /sys/module/lustre/version ]]; then
    cat /sys/module/lustre/version
  fi
}

# A partial stack or unreadable version is still resident runtime.
function lustre_modules_loaded() {
  [[ -d /sys/module/lustre || -d /sys/module/lnet || -d /sys/module/libcfs ]]
}

# check_loaded_module_version warns when the running kernel module is not the
# version this container installed, which means mounts on this node use the
# resident module rather than the one just installed.
function check_loaded_module_version() {
  local loaded wanted
  loaded="$(loaded_lustre_version)"
  wanted="$(wanted_module_version)"
  if [[ -z "${loaded}" ]]; then
    echo "$(date -u) WARNING: cannot read /sys/module/lustre/version, so the running Lustre client version cannot be confirmed."
  elif [[ "${loaded}" != "${wanted}" ]]; then
    echo "$(date -u) WARNING: the Lustre client upgrade did not take effect on this node. The running kernel module is ${loaded}, but this driver installed ${wanted}. Routine loader termination preserves resident modules, so a pod restart alone does not guarantee client activation. Mounts on this node continue to use ${loaded}."
  else
    echo "$(date -u) Running Lustre kernel module version ${loaded} matches the installed client."
  fi
}

# ---- package-repo setup (per OS) ----

# setup_pmc_repo validates host/container OS compatibility and adds the Microsoft
# package repository for the detected OS family.
function setup_pmc_repo() {
  if [[ "${osFamily}" == "azurelinux" ]]; then
    setup_pmc_repo_azurelinux
  else
    setup_pmc_repo_ubuntu
  fi
}

function setup_pmc_repo_azurelinux() {
  local containerVersionID hostID hostVersionID
  # shellcheck disable=SC1091 # /etc/os-release is a runtime file
  containerVersionID=$(. /etc/os-release; echo "${VERSION_ID:-}")
  # shellcheck disable=SC1091 # /etc/host-os-release is mounted at runtime
  # shellcheck disable=SC2031 # intentional: read ID in a subshell to avoid polluting the current scope
  hostID=$(. /etc/host-os-release; echo "${ID:-}")
  # shellcheck disable=SC1091 # /etc/host-os-release is mounted at runtime
  # shellcheck disable=SC2031 # intentional: read VERSION_ID in a subshell to avoid polluting the current scope
  hostVersionID=$(. /etc/host-os-release; echo "${VERSION_ID:-}")
  if [[ -z "${containerVersionID}" ]]; then
    echo "Could not determine container OS VERSION_ID from /etc/os-release"
    exit 1
  fi
  if [[ -z "${hostVersionID}" ]]; then
    echo "Could not determine host OS VERSION_ID from /etc/host-os-release"
    exit 1
  fi
  if [[ "${hostID}" != "azurelinux" && "${hostID}" != "mariner" ]]; then
    echo "Incompatible host OS detected: ${hostID}, expected: azurelinux"
    exit 1
  fi
  # Compare major version (e.g., "3" from "3.0" or "3.0.20260517")
  if [[ "${hostVersionID%%.*}" != "${containerVersionID%%.*}" ]]; then
    echo "Incompatible host OS version: ${hostVersionID}, expected major version: ${containerVersionID%%.*}"
    exit 1
  fi

  echo "$(date -u) Adding Microsoft package repository for Lustre client modules."
  rpm --import https://packages.microsoft.com/keys/microsoft.asc
  cat > /etc/yum.repos.d/amlfs.repo <<REPOEOF
[amlfs]
name=Azure Lustre Packages
baseurl=https://packages.microsoft.com/yumrepos/amlfs-al${containerVersionID%%.*}
enabled=1
gpgcheck=1
gpgkey=https://packages.microsoft.com/keys/microsoft.asc
REPOEOF
}

function setup_pmc_repo_ubuntu() {
  local osReleaseCodeName hostCodeName ARCH
  # shellcheck disable=SC1091,SC2154 # /etc/os-release sets VERSION_CODENAME
  osReleaseCodeName=$(. /etc/os-release; echo "${VERSION_CODENAME}")
  if [[ -z "${osReleaseCodeName}" ]]; then
    echo "Could not determine OS release codename"
    exit 1
  fi

  # shellcheck disable=SC1091 # /etc/host-os-release exists only at runtime inside the container
  if ! grep -q -R "${osReleaseCodeName}" /etc/host-os-release; then
    # shellcheck disable=SC2031 # intentional: read VERSION_CODENAME in a subshell to avoid polluting the current scope
    hostCodeName=$(. /etc/host-os-release; echo "${VERSION_CODENAME}")
    if [[ "${hostCodeName}" == "focal" && "${osReleaseCodeName}" == "jammy" ]]; then
      echo "Allowing jammy container on focal host, this usage is deprecated and will be removed in future"
    else
      echo "Incompatible host OS detected: ${hostCodeName}, expected: ${osReleaseCodeName}"
      exit 1
    fi
  fi

  ARCH=$(uname -m)
  if [[ "${ARCH}" != "x86_64" && "${ARCH}" != "aarch64" ]]; then
    echo "$(date -u) Error: Unsupported architecture: ${ARCH}"
    exit 1
  fi
  if [[ "${ARCH}" == "x86_64" ]]; then
    ARCH="amd64"
  else
    ARCH="arm64"
  fi

  # Prefer the Ubuntu CDN; keep the Azure mirror as a lower-priority apt fallback.
  /app/useAzureAptMirror.sh

  echo "$(date -u) Adding Microsoft package repository for Lustre client modules, architecture=${ARCH}."
  curl -sL https://packages.microsoft.com/keys/microsoft.asc | gpg --dearmor | tee /etc/apt/trusted.gpg.d/microsoft.gpg > /dev/null
  echo "deb [arch=${ARCH}] https://packages.microsoft.com/repos/amlfs-${osReleaseCodeName}/ ${osReleaseCodeName} main" | tee /etc/apt/sources.list.d/amlfs.list
  apt-get update
}

# ---- package install (per OS) ----

# full_package_spec prints the kernel-pinned metapackage (kmod + kernel + utils)
# that the loader installs.
function full_package_spec() {
  local kernelVersion
  kernelVersion=$(uname -r)
  if [[ "${osFamily}" == "azurelinux" ]]; then
    # Transform kernel version for RPM package name:
    # e.g. 6.6.139.1-1.azl3.x86_64 -> 6.6.139.1.1.azl3
    local kernelPkgVersion
    kernelPkgVersion=$(echo "${kernelVersion}" | sed -e "s/\.$(uname -m)$//" | sed -re 's/[-_]/\./g')
    echo "${pkgName}-${kernelPkgVersion}"
  else
    echo "${pkgName}=${kernelVersion}"
  fi
}

# utils_package_spec prints the kernel-agnostic userspace utils package(s) that
# the driver installs. On Ubuntu the deb does not declare its libnl/libyaml
# runtime deps (needed by lnetctl), so they are named explicitly.
function utils_package_spec() {
  if [[ "${osFamily}" == "azurelinux" ]]; then
    echo "lustre-client-${pkgVersion}"
  else
    echo "lustre-client-${pkgVersion} libnl-3-200 libnl-genl-3-200 libyaml-0-2"
  fi
}

# prepare_depmod_stub creates the module dir and the index files the Ubuntu
# lustre-client deb's postinst `depmod -a` expects. The driver container ships no
# kernel package, so without the dir depmod exits non-zero and fails the
# postinst; without the index files it succeeds but warns on every install. Empty
# files are accurate for this container, which has no kernel modules.
function prepare_depmod_stub() {
  if [[ "${osFamily}" == "ubuntu" ]]; then
    local moddir
    moddir="/lib/modules/$(uname -r)"
    mkdir -p "${moddir}"
    touch "${moddir}/modules.order" "${moddir}/modules.builtin" "${moddir}/modules.builtin.modinfo"
  fi
}

function repair_dpkg_journal() {
  if compgen -G '/var/lib/dpkg/updates/[0-9]*' >/dev/null; then
    if ! DEBIAN_FRONTEND=noninteractive dpkg --force-confdef --force-confold --configure -a; then
      echo "$(date -u) dpkg recovery left pending configuration; allowing APT to resolve the requested packages and dependencies."
    fi
  fi
}

# install_pkg runs the OS-native package installer for the given package(s).
function install_pkg() {
  if [[ "${osFamily}" == "azurelinux" ]]; then
    tdnf install -y --disablerepo="*" --enablerepo="amlfs" --enablerepo="azurelinux-official-base" "$@"
  else
    local -a supervised_options=(-o DPkg::Use-Pty=0)
    if [[ "${AZURELUSTRE_CSI_ROLE:-}" == driver-utils || "${AZURELUSTRE_CSI_ROLE:-}" == loader-bootstrap ]]; then
      # APT's PTY child starts a new session, escaping the worker's group kill.
      # A killed transaction leaves a journal that APT will refuse to open.
      repair_dpkg_journal
    fi
    # grub issue
    # https://stackoverflow.com/questions/40748363/virtual-machine-apt-get-grub-issue/40751712
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -o DPkg::options::="--force-confdef" -o DPkg::options::="--force-confold" "${supervised_options[@]}" "$@"
  fi
}

# remove_installed_lustre_packages removes the loader container's existing
# Lustre packages after evict_old_lustre has proved that no resident module
# depends on them.
function remove_installed_lustre_packages() {
  local -a existing_pkgs=()
  local existing_versions=""

  if [[ "${osFamily}" == "azurelinux" ]]; then
    mapfile -t existing_pkgs < <(rpm -qa '*lustre-client*' 2>/dev/null || true)
    if [[ ${#existing_pkgs[@]} -gt 0 ]]; then
      echo "$(date -u) The following existing versions of the Lustre client are installed and will be removed: ${existing_pkgs[*]}"
      echo "$(date -u) Uninstalling existing Lustre client versions."
      tdnf remove -y "${existing_pkgs[@]}"
    fi
  else
    if existing_versions=$(dpkg-query --showformat=' ${Package}=${Version}' --show '*lustre-client*' 2>/dev/null); then
      echo  "$(date -u) The following existing versions of the Lustre client are installed and will be removed:${existing_versions}"
    fi
    echo "$(date -u) Uninstalling existing Lustre client versions."
    apt-get remove --purge -y '*lustre-client*'
  fi
}

# evict_old_lustre is the loader's on-failure hook. It removes existing Lustre
# packages only when no resident Lustre/LNet modules remain. Even an idle,
# non-current client may be serving the driver's supported-runtime contract;
# a failed package install is not authority to replace that runtime.
#
# Returns non-zero when eviction is intentionally refused. retry_install treats
# that as a safety decision and continues its remaining non-destructive retries.
function evict_old_lustre() {
  if lustre_modules_loaded; then
    local loaded
    loaded="$(loaded_lustre_version)"
    echo "$(date -u) WARNING: preserving resident Lustre/LNet modules and packages (client ${loaded:-unknown}); package recovery must not activate a different client."
    return 1
  fi

  echo "$(date -u) No Lustre/LNet modules are loaded; removing existing packages before retrying installation."
  remove_installed_lustre_packages
}

# retry_install runs an install command with bounded retries and exponential
# backoff. Before each retry it invokes the named on-failure hook (if any).
# Refusal or failure by the hook leaves the resident client intact and does not
# prevent the remaining non-destructive install attempts. The hook is never run
# after the final failure because there is no subsequent attempt to repair.
# Returns non-zero if all attempts fail.
#   $1     - name of on-failure hook function, or "" for none
#   $2...  - install command and arguments
function retry_install() {
  local on_failure="$1"
  shift
  local tries=3
  local sleep_before_retry=15
  while [[ tries -gt 0 ]]; do
    if "$@"; then
      return 0
    fi
    tries=$((tries - 1))
    echo "$(date -u) Error installing Lustre client packages. Tries left: ${tries}."
    if [[ tries -gt 0 ]]; then
      if [[ -n "${on_failure}" ]] && ! "${on_failure}"; then
        echo "$(date -u) Existing Lustre client eviction did not complete; retrying installation without further removal."
      fi
      sleep "${sleep_before_retry}"
      sleep_before_retry=$((sleep_before_retry * 2))
    fi
  done
  return 1
}

# install_lustre_client installs the package set for the role and logs the
# outcome. Call it bare so errexit preserves failures from repository setup too.
# Normally failure aborts the container. Cleanup-capable startup instead runs
# the utils installer as a driver-owned child and gates new mounts separately.
#   $1 - "full" (loader: kmod+kernel+utils) or "utils" (driver: userspace only)
function install_lustre_client() {
  local kind="$1"
  validate_client_version
  setup_pmc_repo

  local -a spec
  local on_failure=""
  if [[ "${kind}" == "full" ]]; then
    read -r -a spec <<<"$(full_package_spec)"
    on_failure="evict_old_lustre"
  else
    prepare_depmod_stub
    read -r -a spec <<<"$(utils_package_spec)"
  fi

  echo "$(date -u) Installing Lustre client packages for OS=${osFamily}, kernel=$(uname -r): ${spec[*]}"
  if ! retry_install "${on_failure}" install_pkg "${spec[@]}"; then
    echo "$(date -u) Error: Could not install necessary Lustre packages for: ${spec[*]}"
    echo "$(date -u) Note: the package manager cannot distinguish an unavailable package version from an unreachable package repository -- a 'package not found' above can mean either. Check connectivity to packages.microsoft.com before concluding the version is wrong."
    return 1
  fi
  echo "$(date -u) Installed Lustre client packages for: ${spec[*]}"
}

# ---- offline client package replacement ----

function client_package_cache() {
  local identity="$1" kernel base="${AZURELUSTRE_NODE_STARTUP_DIR:-}"
  [[ "${base}" == /* && "${base}" != / && -d "${base}" ]] || return 1
  kernel=$(uname -r) || return 1
  [[ "${identity}" =~ ^[0-9][a-zA-Z0-9._+-]*$ && "${identity}" == *_* ]] || return 1
  [[ "${kernel}" =~ ^[a-zA-Z0-9._+-]+$ ]] || return 1
  printf '%s/packages/%s/%s' "${base}" "${identity}" "${kernel}"
}

function select_client_identity() {
  local identity="$1"
  LUSTRE_VERSION="${identity%%_*}"
  CLIENT_SHA_SUFFIX="${identity#*_}"
  CLIENT_SHA_SUFFIX="${CLIENT_SHA_SUFFIX//_/-}"
  validate_client_version || return 1
  [[ "$(wanted_module_version)" == "${identity}" ]]
}

function verify_client_package_cache() (
  local cache recorded actual
  cache=$(client_package_cache "$1") || return 1
  [[ -d "${cache}" ]] || return 1
  cd "${cache}" || return 1
  [[ -s SHA256SUMS ]] || return 1
  recorded=$(cat SHA256SUMS) || return 1
  if [[ "${osFamily}" == ubuntu ]]; then
    actual=$(sha256sum -- ./*.deb) || return 1
  else
    actual=$(sha256sum -- ./*.rpm ./gpg-pubkey-*.asc) || return 1
  fi
  # Installation uses every cached RPM; unrecorded additions must fail too.
  [[ "${recorded}" == "${actual}" ]]
)

function prepare_client_packages() (
  local identity="$1" cache
  cache=$(client_package_cache "${identity}") || return 1
  select_client_identity "${identity}" || return 1
  if verify_client_package_cache "${identity}"; then
    return
  fi
  mkdir -p "${cache}" || return 1
  local -a packages=()
  if [[ "${osFamily}" == ubuntu ]]; then
    local -a utils=()
    read -r -a utils <<<"$(utils_package_spec)"
    # Resolve against an empty installed set: A and B have different names and
    # conflicting userspace packages. Preparation must not remove installed A.
    apt-get -y --download-only --no-install-recommends \
      -o Dir::State::status=/dev/null -o "Dir::Cache::archives=${cache}" \
      install "$(full_package_spec)" "${utils[@]}" || return 1
    mapfile -t packages < <(find "${cache}" -maxdepth 1 -type f -name '*.deb' | sort)
    [[ ${#packages[@]} -gt 0 ]] || return 1
    local package found=false
    for package in "${packages[@]}"; do
      if [[ "$(dpkg-deb -f "${package}" Package)" == "${pkgName}" ]]; then
        [[ "$(dpkg-deb -f "${package}" Version)" == "$(uname -r)" ]] || return 1
        found=true
      fi
    done
    [[ "${found}" == true ]] || return 1
  else
    mkdir -p "${cache}/resolve" || return 1
    tdnf --installroot="${cache}/resolve" --setopt=reposdir=/etc/yum.repos.d \
      --releasever=3.0 --downloadonly --downloaddir="${cache}" \
      --disablerepo='*' --enablerepo=amlfs --enablerepo=azurelinux-official-base \
      install -y "$(full_package_spec)" || return 1
    mapfile -t packages < <(find "${cache}" -maxdepth 1 -type f -name '*.rpm' | sort)
    [[ ${#packages[@]} -gt 0 ]] || return 1
    local package signature found=false
    for package in "${packages[@]}"; do
      signature=$(LC_ALL=C rpm --checksig "${package}") || return 1
      [[ "${signature}" == *"digests signatures OK" ]] || return 1
      if [[ "$(rpm -qp --queryformat '%{NAME}' "${package}")" == "${pkgName}" ]]; then
        found=true
      fi
    done
    [[ "${found}" == true ]] || return 1
    local keys key
    keys=$(rpm -qa --queryformat '%{NAME}-%{VERSION}-%{RELEASE}\n' 'gpg-pubkey*') || return 1
    [[ -n "${keys}" ]] || return 1
    # Export only public keys from the trusted RPM database after every
    # archive's signature passed. A restarted container loses that database.
    for key in "${cache}"/gpg-pubkey-*.asc; do
      if [[ -f "${key}" ]]; then
        rm -- "${key}" || return 1
      fi
    done
    while IFS= read -r key; do
      [[ "${key}" =~ ^gpg-pubkey-[[:xdigit:]]+-[[:xdigit:]]+$ ]] || return 1
      rpm -q --queryformat '%{DESCRIPTION}\n' "${key}" > "${cache}/${key}.asc" || return 1
    done <<<"${keys}"
  fi
  cd "${cache}" || return 1
  if [[ "${osFamily}" == ubuntu ]]; then
    sha256sum -- ./*.deb > SHA256SUMS.tmp || return 1
  else
    sha256sum -- ./*.rpm ./gpg-pubkey-*.asc > SHA256SUMS.tmp || return 1
  fi
  mv SHA256SUMS.tmp SHA256SUMS
)

function restore_cached_client_keys() {
  [[ "${osFamily}" == azurelinux ]] || return 0
  local cache
  cache=$(client_package_cache "$1") || return 1
  verify_client_package_cache "$1" || return 1
  rpm --import "${cache}"/gpg-pubkey-*.asc
}

function installed_client_packages() {
  local state package
  if [[ "${osFamily}" == ubuntu ]]; then
    dpkg-query -W -f='${db:Status-Status} ${binary:Package}\n' |
      while read -r state package; do
        if [[ "${state}" != not-installed && "${package}" =~ ^(amlfs-lustre-client-|kmod-lustre-client-|lustre-client-)[0-9] ]]; then
          printf '%s\n' "${package}"
        fi
      done
  else
    rpm -qa --queryformat '%{NAME}\n' |
      while read -r package; do
        if [[ "${package}" =~ ^(amlfs-lustre-client-|kmod-lustre-client-|lustre-client-)[0-9] ]]; then
          printf '%s\n' "${package}"
        fi
      done
  fi
}

function check_client_package_removal() {
  local installed
  installed=$(installed_client_packages) || return 1
  [[ -n "${installed}" ]] || return 0
  local -a packages=()
  mapfile -t packages <<<"${installed}"
  if [[ "${osFamily}" == ubuntu ]]; then
    dpkg --no-act --purge "${packages[@]}"
  else
    rpm -e --test "${packages[@]}"
  fi
}

function install_prepared_client() (
  local identity="$1" cache installed
  if lustre_modules_loaded; then
    echo "Refusing package replacement while Lustre/LNet modules are resident." >&2
    return 1
  fi
  cache=$(client_package_cache "${identity}") || return 1
  verify_client_package_cache "${identity}" || return 1
  select_client_identity "${identity}" || return 1
  restore_cached_client_keys "${identity}" || return 1
  if [[ "${osFamily}" == ubuntu ]]; then
    repair_dpkg_journal
  fi
  check_client_package_removal || return 1
  installed=$(installed_client_packages) || return 1
  local -a old=()
  if [[ -n "${installed}" ]]; then
    mapfile -t old <<<"${installed}"
    if [[ "${osFamily}" == ubuntu ]]; then
      # The low-level tools refuse reverse dependencies instead of removing
      # unrelated packages to satisfy a package-manager removal transaction.
      DEBIAN_FRONTEND=noninteractive dpkg --purge "${old[@]}" || return 1
    else
      rpm -e "${old[@]}" || return 1
    fi
  fi
  install_client_archives "${cache}" "${identity}"
)

function install_client_archives() {
  local cache="$1" identity="$2" vermagic
  local -a packages=()
  if [[ "${osFamily}" == ubuntu ]]; then
    repair_dpkg_journal
    mapfile -t packages < <(find "${cache}" -maxdepth 1 -type f -name '*.deb' | sort)
    DEBIAN_FRONTEND=noninteractive apt-get -y --no-download --no-remove --no-install-recommends \
      -o DPkg::Use-Pty=0 -o DPkg::options::=--force-confdef -o DPkg::options::=--force-confold \
      -o "Dir::Cache::archives=${cache}" install "${packages[@]}" || return 1
  else
    mapfile -t packages < <(find "${cache}" -maxdepth 1 -type f -name '*.rpm' | sort)
    tdnf --disablerepo='*' install -y "${packages[@]}" || return 1
  fi
  [[ "$(modinfo -F version lustre)" == "${identity}" ]] || return 1
  vermagic=$(modinfo -F vermagic lustre) || return 1
  [[ "${vermagic%% *}" == "$(uname -r)" ]]
}

# Only the Go loader's identity/artifact-checked bootstrap resume invokes this.
# Restore the container filesystem without purging packages or touching modules.
function restore_bootstrap_client() (
  local identity="$1" cache installed package archive name
  cache=$(client_package_cache "${identity}") || return 1
  verify_client_package_cache "${identity}" || return 1
  select_client_identity "${identity}" || return 1
  restore_cached_client_keys "${identity}" || return 1
  installed=$(installed_client_packages) || return 1
  local -a archives=() names=()
  if [[ "${osFamily}" == ubuntu ]]; then
    mapfile -t archives < <(find "${cache}" -maxdepth 1 -type f -name '*.deb' | sort)
  else
    mapfile -t archives < <(find "${cache}" -maxdepth 1 -type f -name '*.rpm' | sort)
  fi
  [[ ${#archives[@]} -gt 0 ]] || return 1
  for archive in "${archives[@]}"; do
    if [[ "${osFamily}" == ubuntu ]]; then
      name=$(dpkg-deb -f "${archive}" Package) || return 1
    else
      name=$(rpm -qp --queryformat '%{NAME}' "${archive}") || return 1
    fi
    names+=("${name}")
  done
  while IFS= read -r package; do
    [[ -z "${package}" ]] && continue
    if [[ " ${names[*]} " != *" ${package} "* ]]; then
      echo "Refusing bootstrap restoration over unrelated client package ${package}." >&2
      return 1
    fi
  done <<<"${installed}"
  install_client_archives "${cache}" "${identity}"
)

function install_cached_client_utils() (
  local cache archive name
  cache=$(client_package_cache "$1") || return 1
  verify_client_package_cache "$1" || return 1
  restore_cached_client_keys "$1" || return 1
  local -a archives=() utils=()
  if [[ "${osFamily}" == ubuntu ]]; then
    mapfile -t archives < <(find "${cache}" -maxdepth 1 -type f -name '*.deb' | sort)
  else
    mapfile -t archives < <(find "${cache}" -maxdepth 1 -type f -name '*.rpm' | sort)
  fi
  for archive in "${archives[@]}"; do
    if [[ "${osFamily}" == ubuntu ]]; then
      name=$(dpkg-deb -f "${archive}" Package) || return 1
    else
      name=$(rpm -qp --queryformat '%{NAME}' "${archive}") || return 1
    fi
    case "${name}" in
      amlfs-lustre-client-*|kmod-lustre-client-*|linux-image-*|linux-modules-*|linux-headers-*|kernel|kernel-*) continue ;;
      *) utils+=("${archive}") ;;
    esac
  done
  [[ ${#utils[@]} -gt 0 ]] || return 1
  if [[ "${osFamily}" == ubuntu ]]; then
    prepare_depmod_stub
    DEBIAN_FRONTEND=noninteractive apt-get -y --no-download --no-install-recommends \
      -o DPkg::Use-Pty=0 -o "Dir::Cache::archives=${cache}" install "${utils[@]}"
  else
    tdnf --disablerepo='*' install -y "${utils[@]}"
  fi
)

function prepare_loader_activation_packages() {
  local target source="${AZURELUSTRE_ACTIVATION_CLIENT:-}" installed tool tools_client
  target=$(wanted_module_version)
  tools_client="${target}"
  if ! verify_client_package_cache "${target}"; then
    if [[ "${role}" == loader-resume ]]; then
      verify_client_package_cache "${source}" || return 1
      tools_client="${source}"
    else
      validate_client_version
      setup_pmc_repo
      prepare_client_packages "${target}"
    fi
  fi
  for tool in lnetctl lustre_rmmod mount.lustre; do
    if ! command -v "${tool}" >/dev/null; then
      installed=$(installed_client_packages)
      [[ -z "${installed}" ]] || {
        echo "Existing client packages lack activation tools; preserving them." >&2
        return 1
      }
      install_cached_client_utils "${tools_client}"
      break
    fi
  done
  # Interrupted attempts use only existing artifacts, even if a repository
  # could supply a missing fallback.
  if [[ "${role}" != loader-resume && -n "${source}" && "${source}" != "${target}" ]] && ! verify_client_package_cache "${source}"; then
    if ! prepare_client_packages "${source}"; then
      echo "Previous client ${source} could not be cached; local recovery may be unavailable." >&2
    fi
  fi
}

# ---- per-role flows ----

# exec_csi_driver replaces the shell with the CSI driver binary passed as "$@".
function exec_csi_driver() {
  echo "$(date -u) Entering Lustre CSI driver"
  if [[ $# -eq 0 ]]; then
    echo "$(date -u) Error: No command provided to execute. Usage: entrypoint.sh <csi-driver-binary> [args...]"
    exit 1
  fi
  echo "Executing: $*"
  exec "$@"
}

# run_loader installs the full client, loads the kernel modules + LNet, then
# reconciles LNet configuration for the life of the pod. It never execs the
# CSI driver.
function run_loader() {
  if [[ -n "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]]; then
    run_coordinated_loader
    return
  fi
  install_lustre_client "full"

  load_lnet
  check_loaded_module_version
  finish_loader_startup
  echo "$(date -u) Loader ready; entering LNet reconcile loop (interval ${RECONCILE_INTERVAL_SECONDS}s)."
  # Quiet xtrace for the steady-state loop; reconcile_lnet logs one line per
  # cycle and full detail only when it actually repairs.
  set +o xtrace
  while true; do
    # Background the sleep and wait on it: bash defers a trap until the current
    # foreground command returns, so a bare "sleep" would delay exit by up to
    # one interval. A signal interrupts "wait"
    # immediately, runs the trap, and exits in well under a second.
    sleep "${RECONCILE_INTERVAL_SECONDS}" &
    wait $! || true
    reconcile_lnet || echo "$(date -u) LNet reconciliation did not complete this cycle; will retry in ${RECONCILE_INTERVAL_SECONDS}s."
  done
  # Not reached.
}

function run_coordinated_loader() {
  exec /app/azurelustreplugin --node-client-loader
}

# run_driver normally installs userspace utils after the loader's startup gate.
# In cleanup-capable mode the Go driver owns installation and mount admission.
function run_driver() {
  if [[ -n "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]]; then
    rm -f "${AZURELUSTRE_NODE_STARTUP_DIR}/driver-ready"
  else
    install_lustre_client "utils"
  fi
  exec_csi_driver "$@"
}

# run_controller does no kernel-module work; it just execs the CSI driver.
function run_controller() {
  exec_csi_driver "$@"
}

function run_status_controller() {
  exec_csi_driver "$@"
}

# main configures process-level behavior and dispatches the selected container
# role. Keeping dispatch behind a source guard allows focused shell tests to
# exercise the safety functions without performing host setup.
function main() {
  # A container termination is not proof of node retirement. Preserve host
  # modules even when idle.
  # As PID 1 the shell gets no default SIGTERM action.
  trap 'echo "$(date -u) Termination signal received; exiting without unloading resident Lustre/LNet modules."; exit 0' TERM INT

  role="${AZURELUSTRE_CSI_ROLE:-}"
  if [[ "${role}" == loader-runtime ]]; then
    set +o xtrace
    case "${AZURELUSTRE_ACTIVATION_CLIENT:-}" in
      load) load_lnet ;;
      reconcile) reconcile_lnet ;;
      *) return 1 ;;
    esac
    return
  fi
  if [[ "${role}" == loader && -n "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]]; then
    begin_loader_startup
    trap 'clear_loader_startup' EXIT
  fi
  detect_os_family
  case "${role}" in
    loader-install|loader-verify|loader-prepare|loader-resume|loader-bootstrap-restore) ;;
    *) update_ca_trust ;;
  esac

  # RECONCILE_INTERVAL_SECONDS controls how often the loader sidecar re-checks
  # and re-applies LNet configuration. Overridable via env for testing.
  RECONCILE_INTERVAL_SECONDS="${AZURELUSTRE_CSI_LNET_RECONCILE_INTERVAL:-30}"

  # Role is REQUIRED; an unset or unknown value is a deployment error, not a
  # silent no-op. See the per-role functions above.
  echo "role: ${role:-<unset>}"
  echo "$(date -u) Command line arguments: $*"
  case "${role}" in
    loader)     run_loader ;;
    loader-bootstrap) install_lustre_client "full"; load_lnet ;;
    loader-bootstrap-prepare)
      validate_client_version
      setup_pmc_repo
      prepare_client_packages "$(wanted_module_version)"
      install_prepared_client "$(wanted_module_version)"
      ;;
    loader-bootstrap-restore) restore_bootstrap_client "${AZURELUSTRE_ACTIVATION_CLIENT:?}" ;;
    loader-prepare|loader-resume) prepare_loader_activation_packages ;;
    loader-verify)
      verify_client_package_cache "${AZURELUSTRE_ACTIVATION_CLIENT:?}"
      restore_cached_client_keys "${AZURELUSTRE_ACTIVATION_CLIENT}"
      check_client_package_removal
      ;;
    loader-install) install_prepared_client "${AZURELUSTRE_ACTIVATION_CLIENT:?}" ;;
    driver)     run_driver "$@" ;;
    driver-utils) install_lustre_client "utils" ;;
    controller) run_controller "$@" ;;
    status-controller) run_status_controller "$@" ;;
    *)
      echo "$(date -u) Error: Unknown AZURELUSTRE_CSI_ROLE '${role}'."
      exit 1
      ;;
  esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
