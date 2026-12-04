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
  interface_list=$(ip route show | sed -n 's/.*\s\+dev\s\+\([^ ]\+\).*/\1/p' | sort -u) || return 1
  ethernet_interfaces=()
  for interface in ${interface_list}; do
    interface_info=$(ip link show "${interface}") || return 1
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
    # Bound a wedged lnetctl below the pod's termination grace period. Capture then
    # match; "lnetctl ... | grep -q" can SIGPIPE the producer under
    # set -o pipefail and falsely report the interface absent.
    tcp_net_show=$(timeout 10 lnetctl net show --net tcp 2>/dev/null || true)
    if grep -qw "${interface}" <<<"${tcp_net_show}"; then
      [[ "${quiet}" == "quiet" ]] || echo "$(date -u) Interface already added, skipping: ${interface}"
    else
      echo "$(date -u) Adding interface: ${interface}"
      timeout 10 lnetctl net add --net tcp --if "${interface}" || return 1
    fi
  done
}

# A warm loader can configure resident modules without their files in its container.
function load_missing_module() {
  local root="$1"
  shift
  local -a args=()
  if [[ -n "${root}" ]]; then args=(-d "${root}"); fi
  [[ -d "${module_dir}/$1" ]] || modprobe -v "${args[@]}" "$@"
}

# load_lnet loads the LNet/Lustre client kernel modules and configures the LNet
# tcp network. The loader calls it under the exclusive client lock.
function load_lnet() {
  local init_lnet="true" root="${1:-}"

  if [[ -d /sys/module/lnet ]]; then
    local tcp_net_show all_net_show
    tcp_net_show=$(timeout 10 lnetctl net show --net tcp 2>/dev/null || true)
    if grep -q interfaces <<<"${tcp_net_show}"; then
      echo "$(date -u) LNet is loaded skip the load"
      echo "$(date -u) Adding missing interfaces"
      add_net_interfaces || return 1
      init_lnet="false"
    else
      all_net_show=$(timeout 10 lnetctl net show 2>/dev/null || true)
      if grep -q "net type: tcp" <<<"${all_net_show}"; then
        # There may be a default configuration with no interface.
        # This is configured by an old version CSI.
        timeout 10 lnetctl net del --net tcp || return 1
      fi
    fi
  fi

  if [[ "${init_lnet}" == "true" ]]; then
    echo "$(date -u) Loading the LNet."
    load_missing_module "${root}" lnet || return 1
    load_missing_module "${root}" ksocklnd skip_mr_route_setup=1 || return 1
    timeout 10 lnetctl lnet configure || return 1

    add_net_interfaces || return 1

    echo "$(date -u) Done"
  fi

  echo "$(date -u) Enabling Lustre client kernel modules."
  load_missing_module "${root}" mgc || return 1
  load_missing_module "${root}" lustre || return 1

  echo "$(date -u) Enabled Lustre client kernel modules."
}

# reconcile_lnet re-applies LNet *configuration* (tcp net + ethernet
# interfaces) if it has drifted while the node is running. It deliberately
# does NOT modprobe or reload kernel modules: reloading is owned by load_lnet
# at startup and by the kubelet restarting this sidecar when its livenessProbe
# fails. Module replacement is exclusively owned by an activation transaction.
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

client_dir=/run/azurelustre-csi
module_dir=/sys/module
client_probe=/app/readinessProbe.sh
loader_startup_record=/run/azurelustre-loader-started-at
fallback_root=""
fallback_version=""
# Bump only when this driver can no longer use or unpublish the old mounts.
readonly mount_state_generation=1

# Close the file description when the operation (including its child processes)
# finishes. Never unlink the shared lock file, even after a successful unload.
function try_client_lock() (
  local mode="$1"
  shift
  flock "${mode}" -n -E 75 9 || return $?
  "$@"
) 9>>"${client_dir}/lustre-client.lock"

# Credit each observed transition step once. A stuck exclusive owner, or a
# marker left by a previous pod, must not keep an absent LNet alive forever.
function check_loader_liveness() {
  [[ ! -d "${module_dir}/lnet" ]] || return 0
  local started age
  if [[ -f "${loader_startup_record}" ]]; then
    IFS= read -r started <"${loader_startup_record}" || return 1
    [[ "${started}" =~ ^[0-9]{10}$ ]] || return 1
    age=$(( $(date +%s) - started ))
    # Preserve the former twenty-minute startup allowance after cleanup opens.
    if (( age >= 0 && age < 1200 )); then return 0; fi
  fi
  local marker="${client_dir}/activation-incomplete" rc=0 progress previous=""
  local sample="${loader_liveness_sample:-/run/azurelustre-loader-liveness}"
  if [[ -f "${marker}" ]]; then
    try_client_lock -s : || rc=$?
    if [[ "${rc}" == 75 ]]; then
      progress=$(stat -c '%y' -- "${marker}") || return 1
      if [[ -f "${sample}" ]]; then IFS= read -r previous <"${sample}" || return 1; fi
      if [[ "${progress}" != "${previous}" ]]; then
        printf '%s\n' "${progress}" >"${sample}" || return 1
        return 0
      fi
    elif [[ "${rc}" != 0 ]]; then
      echo "Could not inspect the Lustre client lock for liveness (exit ${rc})." >&2
      return 1
    fi
  fi
  echo "LNet is absent and no new module replacement step was observed." >&2
  return 1
}

function reconcile_running_client() {
  [[ ! -e "${client_dir}/activation-incomplete" ]] || return 0
  client_supported "$(loaded_lustre_version)" || return 0
  reconcile_lnet
}

function stack_loaded() {
  local module
  for module in lustre mgc ptlrpc obdclass ksocklnd lnet libcfs; do
    [[ ! -d "${module_dir}/${module}" ]] || return 0
  done
  return 1
}

function write_switch_request() {
  printf '%s\n' "$1" >"${client_dir}/switch-request.tmp" &&
    mv -fT -- "${client_dir}/switch-request.tmp" "${client_dir}/switch-request"
}

function switch_reply_matches() {
  [[ -f "${client_dir}/switch-reply" && "$(<"${client_dir}/switch-reply")" == "$1" ]]
}

# Called under the local client lock. The node driver, not the privileged
# loader, uses its existing Kubernetes credentials to acknowledge this request.
function request_switch_slot() {
  local request="" boot id
  boot=$(</proc/sys/kernel/random/boot_id) || return 1
  if [[ -f "${client_dir}/switch-request" ]]; then request=$(<"${client_dir}/switch-request"); fi
  case "${request}" in
    "claim ${boot} "*) ;;
    "done ${boot} "*) switch_reply_matches "${request}" || return 75; request="" ;;
    "") ;;
    *) echo "Unexpected or previous-boot Lustre switch request: ${request}" >&2; return 1 ;;
  esac
  if [[ -z "${request}" ]]; then
    id=$(</proc/sys/kernel/random/uuid) || return 1
    request="claim ${boot} ${id}"
    write_switch_request "${request}" || return 1
  fi
  if ! switch_reply_matches "${request}"; then
    echo "Waiting for the node driver to acquire the client upgrade Lease."
    return 75
  fi
}

function finish_switch_slot() {
  local request
  [[ -f "${client_dir}/switch-request" ]] || return 0
  request=$(<"${client_dir}/switch-request")
  if [[ "${request}" == "claim "* ]] && switch_reply_matches "${request}"; then
    write_switch_request "done ${request#claim }"
  fi
}

function release_unused_slot() {
  [[ -f "${client_dir}/switch-request" && ! -e "${client_dir}/activation-incomplete" ]] || return 0
  local request
  request=$(<"${client_dir}/switch-request")
  if [[ "${request}" == "done "* ]]; then
    if switch_reply_matches "${request}"; then rm -f -- "${client_dir}/switch-request" "${client_dir}/switch-reply"; fi
    return
  fi
  if client_loaded || ! target_prepared || ! client_idle; then finish_switch_slot; fi
}

function initialize_switch_slot() {
  local action previous id boot
  if [[ -f "${client_dir}/switch-request" ]]; then
    read -r action previous id <"${client_dir}/switch-request" || return 1
    boot=$(</proc/sys/kernel/random/boot_id) || return 1
    if [[ ! "${action}" =~ ^(claim|done)$ || ! "${previous}" =~ ^[[:xdigit:]-]{36}$ || ! "${id}" =~ ^[[:xdigit:]-]{36}$ ]]; then
      echo "Invalid local Lustre switch request; refusing to discard it." >&2
      return 1
    fi
    if [[ "${previous}" != "${boot}" ]]; then rm -f -- "${client_dir}/switch-request" "${client_dir}/switch-reply" || return 1; fi
  fi
  if [[ ! -e "${client_dir}/activation-incomplete" ]]; then rm -f -- "${client_dir}/switch-reply"; fi
}

# The loader's mount table is not the node's. Use kernel references and Lustre
# devices: even after the last unmount returns they can remain busy for seconds.
# Return 1 for observed use, 2 when the observation itself failed.
function client_idle() {
  local refs devices
  [[ -r "${module_dir}" && -x "${module_dir}" ]] || return 2
  if [[ -d "${module_dir}/lustre" ]]; then
    refs=$(lustre_module_refcnt) && [[ "${refs}" =~ ^[0-9]+$ ]] || return 2
    [[ "${refs}" == 0 ]] || return 1
  fi
  if [[ -d "${module_dir}/obdclass" ]]; then
    devices=$(timeout -k 1 2 lctl dl) || { echo "Cannot confirm Lustre devices are idle." >&2; return 2; }
    [[ -z "${devices//[[:space:]]/}" ]] || return 1
  fi
  return 0
}

function recorded_mount_generation() {
  local stamp="${client_dir}/mount-state-generation"
  if [[ -L "${stamp}" || ( -e "${stamp}" && ! -f "${stamp}" ) ]]; then
    echo "Invalid Lustre mount-state generation file: ${stamp}" >&2
    return 1
  fi
  if [[ -f "${stamp}" ]]; then cat -- "${stamp}"; else echo unrecorded; fi
}

# Called under the exclusive lock, before activation.
function claim_mount_generation() {
  local recorded stamp="${client_dir}/mount-state-generation"
  recorded=$(recorded_mount_generation) || return 1
  [[ "${recorded}" != "${mount_state_generation}" ]] || return 0
  if [[ ! -r "${module_dir}" || ! -x "${module_dir}" ]] || ! client_idle; then
    echo "Lustre node startup blocked: mount-state generation ${recorded}, driver requires ${mount_state_generation}; cannot confirm the client is idle. Use the original node driver to finish unmounting on this node. Do not remove the generation file." >&2
    return 1
  fi
  # A healthy but incompatible idle module must not pass the startup probe
  # between claiming the node and verifying the target build.
  : >"${client_dir}/activation-incomplete" || return 1
  printf '%s\n' "${mount_state_generation}" >"${stamp}.tmp" && mv -fT -- "${stamp}.tmp" "${stamp}"
}

function check_mount_generation() {
  local recorded
  recorded=$(recorded_mount_generation) || return 1
  if [[ "${recorded}" != "${mount_state_generation}" ]]; then
    echo "Waiting for Lustre mount-state generation ${mount_state_generation} (recorded: ${recorded}); see lustre-loader logs."
    return 1
  fi
}

function target_prepared() {
  local version vermagic module
  version=$(modinfo -F version lustre) && [[ "${version}" == "$(wanted_module_version)" ]] || return 1
  vermagic=$(modinfo -F vermagic lustre) && [[ "${vermagic}" == "$(uname -r) "* ]] || return 1
  for module in lnet ksocklnd mgc lustre; do
    modprobe --show-depends "${module}" >/dev/null || return 1
  done
}

function client_loaded() {
  local module
  [[ "$(loaded_lustre_version)" == "${1:-$(wanted_module_version)}" ]] || return 1
  for module in lnet ksocklnd mgc lustre; do
    [[ -d "${module_dir}/${module}" ]] || return 1
  done
}

function activation_backoff() {
  local wanted restored until extra
  [[ -f "${client_dir}/activation-backoff" ]] || return 1
  read -r wanted restored until extra <"${client_dir}/activation-backoff" || return 1
  [[ -z "${extra}" && "${wanted}" == "$(wanted_module_version)" &&
     "${restored}" == "$(loaded_lustre_version)" && "${until}" =~ ^[0-9]{10}$ ]] || return 1
  (( $(date +%s) < until ))
}

function record_activation_backoff() {
  printf '%s %s %s\n' "$(wanted_module_version)" "${fallback_version}" "$(( $(date +%s) + 300 ))" \
    >"${client_dir}/activation-backoff.tmp" &&
    mv -fT -- "${client_dir}/activation-backoff.tmp" "${client_dir}/activation-backoff"
}

# Inspect only: do not create the lock, install packages, or run network repair.
function report_client_status() (
  local loaded wanted recorded state rc
  wanted=$(wanted_module_version)
  exec 9<"${client_dir}/lustre-client.lock" || return 1
  flock -sn -E 75 9 || {
    rc=$?
    [[ "${rc}" == 75 ]] || return "${rc}"
    printf 'unknown\t%s\tchanging\n' "${wanted}"; return 0
  }
  recorded=$(recorded_mount_generation) || return 1
  loaded=$(loaded_lustre_version) || return 1
  if [[ "${recorded}" != "${mount_state_generation}" ]]; then
    state="generation-mismatch(${recorded}/${mount_state_generation})"
  elif [[ -e "${client_dir}/activation-incomplete" ]]; then
    if client_loaded; then state=awaiting-verification; else state=activation-incomplete; fi
  elif [[ -n "${loaded}" ]] && ! client_supported "${loaded}"; then
    state=unsupported-resident-client
  elif [[ -n "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]] && ! "${client_probe}" --driver >/dev/null 2>&1; then
    state=userspace-or-runtime-not-ready
  elif activation_backoff; then
    state="restored-awaiting-retry"
  elif client_loaded; then
    state=current
  elif ! target_prepared; then
    state=target-not-prepared
  elif client_idle; then
    if [[ -f "${client_dir}/switch-request" ]] && ! switch_reply_matches "$(<"${client_dir}/switch-request")"; then
      state=waiting-for-lease
    else
      state=ready-to-activate
    fi
  else
    rc=$?
    if [[ "${rc}" == 1 ]]; then state=waiting-for-idle; else state=usage-unknown; fi
  fi
  printf '%s\t%s\t%s\n' "${loaded:-none}" "${wanted}" "${state}"
)

# Called under a shared lock, both immediately after loading and after a restart.
function verify_activation() {
  local expected="${1:-$(wanted_module_version)}"
  check_mount_generation || return 1
  client_supported "${expected}" || return 1
  if [[ ! -e "${client_dir}/activation-incomplete" ]] || ! client_loaded "${expected}"; then
    echo "Lustre activation state changed before verifying ${expected}; the loader will retry."
    return 1
  fi
  # The parent owns the lock; a probe subprocess must not keep it alive.
  timeout -k 1s 10s "${client_probe}" --locked 9>&- || {
    echo "Lustre ${expected} health check failed (exit $?, 10s timeout); the loader will retry."
    return 1
  }
  if [[ "${expected}" != "$(wanted_module_version)" ]]; then
    record_activation_backoff || return 1
  fi
  rm -f -- "${client_dir}/activation-incomplete" || return 1
  finish_switch_slot || return 1
  echo "$(date -u) Activated and verified Lustre client ${expected}."
}

function unload_client() {
  : >"${client_dir}/activation-incomplete" || return 1
  timeout -k 1 "$1" lustre_rmmod && ! stack_loaded
}

function load_and_verify_client() {
  local expected="$1" root="${2:-}"
  load_lnet "${root}" || { echo "Could not load and configure Lustre ${expected}." >&2; return 1; }
  flock -s -n -E 75 9 || return $?
  verify_activation "${expected}"
}

# After a failed verification the lock is shared. Reacquire exclusive access
# and recheck this exact attempt before touching a partial target stack.
function restore_previous_client() {
  local request="$1" wanted="$2" current
  flock -x -w 2 -E 75 9 || return $?
  [[ -e "${client_dir}/activation-incomplete" && "$(<"${client_dir}/switch-request")" == "${request}" ]] &&
    switch_reply_matches "${request}" && check_mount_generation && client_idle || return 1
  current=$(loaded_lustre_version) || return 1
  [[ -z "${current}" || "${current}" == "${wanted}" || "${current}" == "${fallback_version}" ]] || return 1
  if stack_loaded; then unload_client 15 || return 1; fi
  load_and_verify_client "${fallback_version}" "${fallback_root}"
}

function activate_client() {
  local loaded wanted rollback_request="" rc
  check_mount_generation || return 1
  loaded=$(loaded_lustre_version) || return 1
  wanted=$(wanted_module_version)
  if [[ ! -e "${client_dir}/activation-incomplete" ]] && client_loaded; then
    if [[ "$1" == startup ]]; then load_lnet || return 1; fi
    finish_switch_slot
    return $?
  fi
  if [[ ! -e "${client_dir}/activation-incomplete" ]] && activation_backoff; then
    finish_switch_slot || return 1
    return 75
  fi
  if [[ "${loaded}" != "${wanted}" ]] && stack_loaded && ! client_idle; then
    if [[ ! -e "${client_dir}/activation-incomplete" ]]; then finish_switch_slot || return 1; fi
    return 75
  fi
  if ! client_loaded && ! target_prepared; then
    echo "Target Lustre modules for ${wanted} are not ready; leaving the running stack alone."
    return 1
  fi
  if [[ "${loaded}" != "${wanted}" ]] && stack_loaded; then
    if [[ -n "${loaded}" && ! -e "${client_dir}/activation-incomplete" ]]; then
      if ! timeout -k 1s 10s "${client_probe}" --locked 9>&-; then
        finish_switch_slot || return 1
        echo "Resident client is not healthy; not reserving the upgrade Lease." >&2
        return 1
      fi
      request_switch_slot || return $?
      if [[ -n "${fallback_root}" && "${loaded}" == "${fallback_version}" ]]; then
        rollback_request=$(<"${client_dir}/switch-request")
      fi
    fi
    unload_client 15 || { echo "Could not finish unloading Lustre; the loader will retry."; return 1; }
  fi
  : >"${client_dir}/activation-incomplete" || return 1
  if load_and_verify_client "${wanted}"; then return 0; else rc=$?; fi
  if [[ -n "${rollback_request}" && "${rc}" != 75 ]]; then
    echo "Target ${wanted} failed; attempting to restore the previous running client ${fallback_version}." >&2
    if restore_previous_client "${rollback_request}" "${wanted}"; then
      echo "Restored and verified ${fallback_version}; the desired client is still ${wanted}." >&2
      return 76
    fi
    echo "Could not verify restoration of ${fallback_version}; keeping the upgrade slot for recovery." >&2
  fi
  return "${rc}"
}

function stop_loader() {
  trap '' TERM INT
  echo "$(date -u) Loader stopping; preserving resident modules and any incomplete activation for recovery."
  exit 0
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

function client_supported() {
  local loaded="$1" client
  local -a compatible=()
  [[ "${loaded}" != "" ]] || return 1
  [[ "${loaded}" != "$(wanted_module_version)" ]] || return 0
  read -r -a compatible <<<"${AZURELUSTRE_COMPATIBLE_CLIENTS:-}"
  for client in "${compatible[@]}"; do
    [[ "${loaded}" != "${client}" ]] || return 0
  done
  echo "Resident Lustre client ${loaded} is not qualified for this driver/userspace; new mounts require a qualified client or maintenance." >&2
  return 1
}

# loaded_lustre_version prints the running lustre module's version, or nothing
# when no module is loaded. sysfs is the only source available before the client
# package (and therefore lctl) is installed.
function loaded_lustre_version() {
  if [[ -d "${module_dir}/lustre" ]]; then
    cat "${module_dir}/lustre/version"
  fi
}

# lustre_module_refcnt prints the running lustre module's reference count, or
# "unknown". Non-zero is why the kernel refuses to unload the module.
function lustre_module_refcnt() {
  if [[ -r "${module_dir}/lustre/refcnt" ]]; then
    cat "${module_dir}/lustre/refcnt"
  else
    echo "unknown"
  fi
}

# Report the resident version even when the target package is not yet available.
function check_loaded_module_version() {
  local loaded wanted
  loaded="$(loaded_lustre_version)"
  wanted="$(wanted_module_version)"
  if [[ -z "${loaded}" ]]; then
    echo "$(date -u) WARNING: cannot read /sys/module/lustre/version, so the running Lustre client version cannot be confirmed."
  elif [[ "${loaded}" != "${wanted}" ]]; then
    echo "$(date -u) WARNING: Lustre update pending: loaded ${loaded}, target ${wanted}. Existing mounts keep using ${loaded}; new mounts require qualified compatibility. Use --client-status before relocating workloads."
  else
    echo "$(date -u) Running Lustre kernel module version ${loaded} matches the target."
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

  echo "$(date -u) Adding Microsoft package repository for Lustre client modules, architecture=${ARCH}."
  curl -fsSL --connect-timeout 5 --max-time 30 https://packages.microsoft.com/keys/microsoft.asc | gpg --dearmor | tee /etc/apt/trusted.gpg.d/microsoft.gpg > /dev/null
  echo "deb [arch=${ARCH}] https://packages.microsoft.com/repos/amlfs-${osReleaseCodeName}/ ${osReleaseCodeName} main" | tee /etc/apt/sources.list.d/amlfs.list
}

# ---- package install (per OS) ----

function rpm_kernel_suffix() {
  local kernel="$1" arch
  arch=$(uname -m) || return 1
  kernel=${kernel%."${arch}"}
  printf '%s\n' "${kernel//[-_]/.}"
}

# full_package_spec prints the kernel-pinned metapackage (kmod + kernel + utils)
# that the loader installs.
function full_package_spec() {
  local kernelVersion
  kernelVersion=$(uname -r)
  if [[ "${osFamily}" == "azurelinux" ]]; then
    # Transform kernel version for RPM package name:
    # e.g. 6.6.139.1-1.azl3.x86_64 -> 6.6.139.1.1.azl3
    local kernelPkgVersion
    kernelPkgVersion=$(rpm_kernel_suffix "${kernelVersion}") || return 1
    echo "${pkgName}-${kernelPkgVersion}"
  else
    echo "${pkgName}=${kernelVersion}"
  fi
}

# utils_package_spec prints the kernel-agnostic userspace packages. On Ubuntu
# the deb does not declare its libnl/libyaml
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

# install_pkg runs the OS-native package installer for the given package(s).
function install_pkg() {
  if [[ "${osFamily}" == "azurelinux" ]]; then
    tdnf install -y --disablerepo="*" --enablerepo="amlfs" --enablerepo="azurelinux-official-base" "$@"
  else
    # grub issue
    # https://stackoverflow.com/questions/40748363/virtual-machine-apt-get-grub-issue/40751712
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-download --no-install-recommends -o DPkg::options::="--force-confdef" -o DPkg::options::="--force-confold" "$@"
  fi
}

# Package recovery must not initiate an unprepared module switch.
function evict_old_lustre() {
  local -a existing_pkgs=()
  local existing_versions=""
  if stack_loaded; then
    echo "$(date -u) Preserving the resident Lustre stack and its packages during installation retries."
    return 0
  fi
  if [[ "${osFamily}" == "azurelinux" ]]; then
    mapfile -t existing_pkgs < <(rpm -qa '*lustre-client*' 2>/dev/null || true)
    if [[ ${#existing_pkgs[@]} -gt 0 ]]; then
      echo "$(date -u) The following existing versions of the Lustre client are installed and will be removed: ${existing_pkgs[*]}"
      echo "$(date -u) Uninstalling existing Lustre client versions."
      tdnf remove -y "${existing_pkgs[@]}" || true
    fi
  else
    if existing_versions=$(dpkg-query --showformat=' ${Package}=${Version}' --show '*lustre-client*'); then
      echo  "$(date -u) The following existing versions of the Lustre client are installed and will be removed:${existing_versions}"
    fi
    echo "$(date -u) Uninstalling existing Lustre client versions."
    apt-get remove --purge -y '*lustre-client*' || true
  fi
}

# retry_install downloads Ubuntu packages before entering dpkg. Network failures
# must not invoke the module-removal hook; only installation failures do.
#   $1     - name of on-failure hook function, or "" for none
#   $2...  - packages to install
function retry_install() {
  local on_failure="$1"
  shift
  local tries=3
  local sleep_before_retry=15
  local acquisition_deadline=$((SECONDS + 480)) remaining
  while [[ tries -gt 0 ]]; do
    if [[ "${osFamily}" == "ubuntu" ]]; then
      remaining=$((acquisition_deadline - SECONDS))
      if ((remaining <= 0)); then
        echo "$(date -u) Error: Ubuntu package acquisition exhausted its time budget."
        return 1
      fi
      if ! /app/useAzureAptMirror.sh --download "${remaining}" "$@"; then
        echo "$(date -u) Error downloading Lustre client packages; leaving installed packages and loaded modules unchanged."
        return 1
      fi
    fi
    if install_pkg "$@"; then
      return 0
    fi
    tries=$((tries - 1))
    echo "$(date -u) Error installing Lustre client packages. Tries left: ${tries}."
    if [[ tries -gt 0 ]]; then
      if [[ -n "${on_failure}" ]]; then
        "${on_failure}"
      fi
      sleep "${sleep_before_retry}"
      sleep_before_retry=$((sleep_before_retry * 2))
    fi
  done
  return 1
}

# Install the full kernel-pinned package on cold start, or just userspace to
# work with a resident client. Both roles require their own userspace tools.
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
  if ! retry_install "${on_failure}" "${spec[@]}"; then
    echo "$(date -u) Error: Could not install necessary Lustre packages for: ${spec[*]}"
    echo "$(date -u) Note: the package manager cannot distinguish an unavailable package version from an unreachable package repository -- a 'package not found' above can mean either. Check connectivity to packages.microsoft.com before concluding the version is wrong."
    return 1
  fi
  echo "$(date -u) Installed Lustre client packages for: ${spec[*]}"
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

function reconcile_and_wait() {
  local rc
  if [[ -f "${client_dir}/switch-request" ]]; then
    try_client_lock -x release_unused_slot || {
      rc=$?
      if [[ "${rc}" != 75 ]]; then echo "Could not release the unused client upgrade slot (exit ${rc})." >&2; fi
    }
  fi
  if try_client_lock -s reconcile_running_client; then :; else
    rc=$?
    if [[ "${rc}" != 75 ]]; then echo "$(date -u) LNet reconciliation did not complete this cycle; will retry."; fi
  fi
  # wait is interrupted by TERM; a foreground sleep would delay shutdown.
  sleep "${RECONCILE_INTERVAL_SECONDS}" &
  wait $! || true
}

function fetch_kernel_package() {
  local kernel_package
  kernel_package=$(full_package_spec)
  while true; do
    if [[ "${osFamily}" == "ubuntu" ]]; then
      # Refresh and download before the cache-only install, without evicting the resident client.
      if retry_install "" "${kernel_package}"; then return 0; fi
    elif install_pkg "${kernel_package}"; then
      return 0
    fi
    echo "$(date -u) WARNING: Could not install ${kernel_package}. A healthy compatible client can still serve mounts; retrying the kernel package."
    reconcile_and_wait
    if [[ "${osFamily}" == "azurelinux" ]]; then
      tdnf --refresh --disablerepo="*" --enablerepo="amlfs" --enablerepo="azurelinux-official-base" makecache ||
        echo "$(date -u) Could not refresh RPM metadata; retrying with the available cache."
    fi
  done
}

function unpack_previous_kmod() (
  local source="$1" root="$2" kernel pkg arch signature tree info module path
  local -a archives
  kernel=$(uname -r) || return 1
  mkdir -- "${root}/archives" && cd "${root}/archives" || return 1
  if [[ "${osFamily}" == ubuntu ]]; then
    pkg="kmod-lustre-client-${kernel}-${source//_/-}"
    arch=$(dpkg --print-architecture) || return 1
    timeout -k 2 60 apt-get download "${pkg}:${arch}" || return 1
    archives=(./*.deb)
    [[ "${#archives[@]}" == 1 && -f "${archives[0]}" &&
       "$(dpkg-deb -f "${archives[0]}" Package)" == "${pkg}" &&
       "$(dpkg-deb -f "${archives[0]}" Architecture)" == "${arch}" ]] || return 1
    dpkg-deb -x "${archives[0]}" "${root}" || return 1
  else
    arch=$(uname -m) || return 1
    pkg="kmod-lustre-client-$(rpm_kernel_suffix "${kernel}")-${source}"
    timeout -k 2 60 tdnf -y --downloadonly --downloaddir="${PWD}" --disablerepo='*' \
      --enablerepo=amlfs install "${pkg}" || return 1
    archives=(./"${pkg}"-*.rpm)
    [[ "${#archives[@]}" == 1 && -f "${archives[0]}" &&
       "$(rpm -qp --qf '%{NAME} %{ARCH}' "${archives[0]}")" == "${pkg} ${arch}" ]] || return 1
    signature=$(LC_ALL=C rpmkeys --checksig --verbose "${archives[0]}") &&
      grep -Eq 'Signature.*: OK$' <<<"${signature}" || return 1
    rpm2cpio "${archives[0]}" | bsdtar --no-same-owner -xf - -C "${root}" || return 1
  fi
  cd "${root}" && rm -rf -- "${root}/archives" || return 1

  # Keep the installed target tree untouched. Both merged-/usr layouts must
  # resolve the extracted modules; only stock kernel dependencies are shared.
  if [[ -d usr/lib/modules && ! -e lib ]]; then ln -s usr/lib lib || return 1; fi
  if [[ ! -e usr/lib ]]; then mkdir -p usr && ln -s ../lib usr/lib || return 1; fi
  tree="lib/modules/${kernel}"
  [[ -d "${tree}" ]] || return 1
  if [[ -d "/${tree}/kernel" && ! -e "${tree}/kernel" ]]; then ln -s "/${tree}/kernel" "${tree}/kernel" || return 1; fi
  for info in modules.order modules.builtin modules.builtin.modinfo; do
    if [[ -f "/${tree}/${info}" && ! -e "${tree}/${info}" ]]; then ln -s "/${tree}/${info}" "${tree}/${info}" || return 1; fi
  done
  depmod -b "${root}" "${kernel}" || return 1
  [[ "$(modinfo -b "${root}" -k "${kernel}" -F version lustre)" == "${source}" &&
     "$(modinfo -b "${root}" -k "${kernel}" -F vermagic lustre)" == "${kernel} "* ]] || return 1
  for module in lnet ksocklnd mgc lustre; do
    path=$(modinfo -b "${root}" -k "${kernel}" -n "${module}") && path=$(readlink -f -- "${path}") || return 1
    [[ "${path}" == "${root}/"* ]] && modprobe -d "${root}" -S "${kernel}" --show-depends "${module}" >/dev/null || return 1
  done
)

function discard_previous_kmod() {
  if [[ -n "${fallback_root}" ]]; then rm -rf -- "${fallback_root}" || return 1; fi
  fallback_root=""
  fallback_version=""
}

function prepare_previous_kmod() {
  local source="$1"
  [[ "${source}" =~ ^[0-9][a-zA-Z0-9.+_-]*_[a-zA-Z0-9.+_-]+$ ]] || return 1
  fallback_root=$(mktemp -d -- "${TMPDIR:-/var/tmp}/azurelustre-kmod.XXXXXXXX") || return 1
  if ! unpack_previous_kmod "${source}" "${fallback_root}"; then
    discard_previous_kmod || return 1
    return 1
  fi
  fallback_version="${source}"
}

function run_loader() {
  local phase=startup rc have_kernel_package=false previous
  date +%s >"${loader_startup_record}"
  # Never coordinate against a private container file with the same name.
  mountpoint -q "${client_dir}" || { echo "Missing node client state volume at ${client_dir}."; return 1; }
  until try_client_lock -x initialize_switch_slot; do sleep "${RECONCILE_INTERVAL_SECONDS}"; done
  # A recognized layout can serve cleanup before package setup finishes.
  if ! try_client_lock -s check_mount_generation && ! try_client_lock -x claim_mount_generation; then
    echo "Cleanup startup awaits mount-state ownership; installing inspection utilities before retrying."
  fi
  trap stop_loader TERM INT
  trap discard_previous_kmod EXIT
  if [[ -d "${module_dir}/lustre" ]]; then
    install_lustre_client "utils"
  else
    install_lustre_client "full"
    have_kernel_package=true
  fi
  until try_client_lock -s check_mount_generation || try_client_lock -x claim_mount_generation; do sleep "${RECONCILE_INTERVAL_SECONDS}"; done
  set +o xtrace
  if [[ "${have_kernel_package}" == false ]]; then
    check_loaded_module_version
    if [[ -e "${client_dir}/activation-incomplete" ]] && client_loaded; then
      # Verification may have been interrupted after the kernel work was complete.
      if try_client_lock -s verify_activation; then phase=running; fi
    fi
  fi
  while true; do
    if [[ "${have_kernel_package}" == false ]] && ! client_loaded; then
      fetch_kernel_package
      have_kernel_package=true
      previous=$(loaded_lustre_version) || return 1
      if [[ -n "${previous}" && "${previous}" != "$(wanted_module_version)" && ! -e "${client_dir}/activation-incomplete" ]] &&
        client_supported "${previous}"; then
        if ! prepare_previous_kmod "${previous}"; then
          echo "Previous kmod ${previous} could not be prepared; continuing with the target without automatic rollback." >&2
        fi
      fi
    fi
    if [[ "${phase}" == startup || -e "${client_dir}/activation-incomplete" ]] || ! client_loaded; then
      if try_client_lock -x activate_client "${phase}"; then
        phase=running
        if client_loaded; then discard_previous_kmod || return 1; fi
      else
        rc=$?
        case "${rc}" in
          75) ;;
          76) phase=running; echo "Continuing on ${fallback_version}; next target attempt in at least five minutes." ;;
          *) echo "$(date -u) Lustre activation failed (${rc}); will retry." ;;
        esac
      fi
    fi
    if [[ "${phase}" == running ]]; then rm -f -- "${loader_startup_record}"; fi
    reconcile_and_wait
  done
}

# Current manifests delegate userspace setup to the cleanup-capable CSI server.
# Preserve synchronous setup for older manifests without the private state volume.
function run_driver() {
  if [[ -z "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]]; then install_lustre_client "utils"; fi
  exec_csi_driver "$@"
}

# run_controller does no kernel-module work; it just execs the CSI driver.
function run_controller() {
  exec_csi_driver "$@"
}

function main() {
  set -o errexit
  set -o pipefail
  set -o nounset

  if [[ "${1:-}" == --check-mount-generation ]]; then
    # The kubelet probe already holds the shared lock.
    check_mount_generation
    return
  fi
  if [[ "${1:-}" == --client-status ]]; then
    report_client_status
    return
  fi
  if [[ "${1:-}" == --check-client-compatibility ]]; then
    client_supported "$(loaded_lustre_version)"
    return
  fi

  if [[ "${AZURELUSTRE_CSI_ROLE:-}" == driver && -n "${AZURELUSTRE_NODE_STARTUP_DIR:-}" ]]; then
    run_driver "$@"
    return
  fi

  set -o xtrace
  if [[ "${1:-}" == --loader-live ]]; then
    check_loader_liveness
    return
  fi

  trap stop_loader TERM INT

  detect_os_family
  update_ca_trust

  # RECONCILE_INTERVAL_SECONDS controls how often the loader sidecar re-checks
  # and re-applies LNet configuration. Overridable via env for testing.
  RECONCILE_INTERVAL_SECONDS="${AZURELUSTRE_CSI_LNET_RECONCILE_INTERVAL:-30}"

  # Role is REQUIRED; an unset or unknown value is a deployment error, not a silent
  # no-op. See run_loader / run_driver / run_controller for what each one does.
  role="${AZURELUSTRE_CSI_ROLE:-}"
  echo "role: ${role:-<unset>}"
  echo "$(date -u) Command line arguments: $*"
  case "${role}" in
    loader)     run_loader ;;
    driver)     run_driver "$@" ;;
    driver-utils) install_lustre_client "utils" ;;
    controller) run_controller "$@" ;;
    *)
      echo "$(date -u) Error: AZURELUSTRE_CSI_ROLE must be one of loader, driver, driver-utils, controller (got '${role}')."
      exit 1
      ;;
  esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
