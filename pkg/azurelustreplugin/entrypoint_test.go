/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Run the actual lock and lifecycle functions, but never execute a host module
// or package-management command. All observations and changes are fixture files.
func loaderFixture(t *testing.T) func(string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	for _, sub := range []string{"bin", "state", "sys/lustre", "sys/lnet", "sys/ksocklnd", "sys/mgc", "sys/obdclass"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, sub), 0o700))
	}
	for _, name := range []string{"flock", "timeout", "cat", "rm", "rmdir", "mkdir", "mktemp", "mv", "date", "sleep", "stat", "touch"} {
		p, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(p, filepath.Join(bin, name)))
	}
	for name, stub := range map[string]string{
		"lctl": `[[ "$1" == dl ]]; cat "$ROOT/devices"`,
		"modinfo": `if [[ "$1 $2" == "-F vermagic" ]]; then
  if [[ -f "$ROOT/wrong-kernel" ]]; then echo "other-kernel SMP"; else echo "test-kernel SMP"; fi
else cat "$ROOT/package"; fi`,
		"modprobe": `[[ "$1" == --show-depends ]]`,
		"lustre_rmmod": `[[ -f "$ROOT/state/activation-incomplete" ]]
echo unload >>"$ROOT/actions"
rm -f -- "$ROOT/sys/lustre/refcnt" "$ROOT/sys/lustre/version"
for m in lustre mgc obdclass ksocklnd lnet; do
  if [[ "$m" == lnet && -e "$ROOT/leave-lnet" ]]; then continue; fi
  [[ ! -d "$ROOT/sys/$m" ]] || rmdir -- "$ROOT/sys/$m"
done`,
		"probe": `[[ "$1" == --locked ]]
if [[ ! -f "$ROOT/state/activation-incomplete" ]]; then exit 0; fi
echo health >>"$ROOT/actions"
[[ ! -e "$ROOT/fail-health" ]]`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\nset -eu\n"+stub+"\n"), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
	}
	for name, value := range map[string]string{"sys/lustre/version": "old\n", "sys/lustre/refcnt": "0\n", "state/mount-state-generation": "1\n", "devices": "", "actions": "", "package": "2.17.0_28_gnew\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(value), 0o600))
	}
	return func(scenario string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "bash", "-eu", "-o", "pipefail", "-c", `source ./entrypoint.sh
client_dir=$ROOT/state
module_dir=$ROOT/sys
client_probe=$ROOT/bin/probe
loader_startup_record=$ROOT/loader-started-at
LUSTRE_VERSION=2.17.0
CLIENT_SHA_SUFFIX=28-gnew
uname() { [[ "$1" == -r ]] && echo test-kernel; }
# Simulate the credentialed node driver acknowledging a committed request.
mv() {
  command mv "$@" || return 1
  if [[ "${*: -1}" == "$client_dir/switch-request" && ! -e "$ROOT/lease-busy" ]]; then
    cat "$client_dir/switch-request" >"$client_dir/switch-reply"
  fi
}
load_lnet() {
  if flock -sn "$client_dir/lustre-client.lock" cat /dev/null; then
    echo "module loading did not hold the exclusive lock" >&2
    return 1
  fi
  echo load >>"$ROOT/actions"
  mkdir -p "$module_dir/lustre" "$module_dir/lnet" "$module_dir/ksocklnd" "$module_dir/mgc" "$module_dir/obdclass"
  wanted_module_version >"$module_dir/lustre/version"
  echo 0 >"$module_dir/lustre/refcnt"
}
`+scenario) // #nosec G204 -- constant test scenarios using only fixture paths and tools
		cmd.Env = []string{"PATH=" + bin, "ROOT=" + root, "AZURELUSTRE_COMPATIBLE_CLIENTS=old 2.17.0_24_gf517bc4 2.17.0_28_gnew"}
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
}

func TestLoaderLivenessDuringModuleReplacement(t *testing.T) {
	loaderFixture(t)(`
loader_liveness_sample="$ROOT/last-observed-step"
expect_not_live() {
  if check_loader_liveness; then echo "Unexpected liveness: $1" >&2; return 1; fi
}
check_loader_liveness
rmdir "$module_dir/lnet"
touch -t 202601010000.01 "$client_dir/activation-incomplete"
expect_not_live "abandoned marker"
probe_under_lock() {
  check_loader_liveness
  for _ in {1..4}; do expect_not_live "same unload step"; done
  touch -t 202601010000.02 "$client_dir/activation-incomplete"
  check_loader_liveness
  for _ in {1..5}; do expect_not_live "stalled load"; done
}
try_client_lock -x probe_under_lock
touch -t 202601010000.03 "$client_dir/activation-incomplete"
expect_not_live "no switch owns the lock"
mkdir "$module_dir/lnet"
check_loader_liveness
`)
}

func TestLoaderLivenessAllowsBoundedColdPreparation(t *testing.T) {
	loaderFixture(t)(`
rm "$module_dir/lustre/refcnt" "$module_dir/lustre/version"
rmdir "$module_dir/lustre" "$module_dir/lnet"
now=1800000000
date() { echo "$now"; }
mountpoint() { return 0; }
initialize_switch_slot() { return 0; }
install_lustre_client() {
  [[ "$1" == full ]]
  check_mount_generation
  now=1800000480
  check_loader_liveness
  now=1800001199
  check_loader_liveness
  now=1800001200
  if check_loader_liveness; then echo "Expired preparation remained live" >&2; exit 1; fi
  now=1799999999
  if check_loader_liveness; then echo "Future startup record remained live" >&2; exit 1; fi
  exit 0
}
run_loader
`)
}

func TestLoaderWaitsForLeaseWithoutBlockingNewMounts(t *testing.T) {
	loaderFixture(t)(`
: >"$ROOT/lease-busy"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -s "$ROOT/actions" && ! -e "$client_dir/activation-incomplete" ]]
request=$(<"$client_dir/switch-request")
[[ "$request" == "claim "* ]]
echo "claim old-boot old-attempt" >"$client_dir/switch-reply"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -s "$ROOT/actions" ]]
# A workload arrived before the driver acknowledged the claim. Give it back
# without unloading the old client or gating publishes.
echo 1 >"$module_dir/lustre/refcnt"
rm "$ROOT/lease-busy"
printf '%s\n' "$request" >"$client_dir/switch-reply"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -s "$ROOT/actions" && "$(<"$client_dir/switch-request")" == "done ${request#claim }" ]]
echo 0 >"$module_dir/lustre/refcnt"
: >"$ROOT/fail-health"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && -e "$client_dir/activation-incomplete" && "$(<"$client_dir/switch-request")" == "claim "* ]]
rm "$ROOT/fail-health"
try_client_lock -x activate_client running
[[ ! -e "$client_dir/activation-incomplete" && "$(<"$client_dir/switch-request")" == "done "* ]]
`)
}

func TestLoaderStartupRefusesForeignBusyMountsEvenWithTheTargetModule(t *testing.T) {
	run := loaderFixture(t)
	run(`
rm -- "$client_dir/mount-state-generation"
wanted_module_version >"$module_dir/lustre/version"
echo 1 >"$module_dir/lustre/refcnt"
RECONCILE_INTERVAL_SECONDS=30
mountpoint() { [[ "$1" == -q && "$2" == "$client_dir" ]]; }
install_lustre_client() { [[ "$1" == utils ]]; }
for previous in unrecorded 2; do
  if [[ "$previous" == 2 ]]; then echo 2 >"$client_dir/mount-state-generation"; fi
  # Stop at the first startup retry. Any activation or LNet repair before it is a failure.
  reconcile_lnet() { echo repair >>"$ROOT/actions"; }
  rc=0; ( sleep() { exit 76; }; run_loader ) || rc=$?
  [[ "$rc" == 76 && "$(recorded_mount_generation)" == "$previous" ]]
  [[ ! -e "$client_dir/activation-incomplete" && ! -s "$ROOT/actions" ]]
  if check_mount_generation; then echo 'foreign generation admitted at startup' >&2; exit 1; fi
done
# The previous driver finishes unpublishing. A zero refcount alone is not enough.
echo 0 >"$module_dir/lustre/refcnt"
echo '1 UP osc still-disconnecting' >"$ROOT/devices"
if try_client_lock -x claim_mount_generation; then exit 1; fi
[[ "$(recorded_mount_generation)" == 2 ]]
rm -- "$ROOT/devices"
if try_client_lock -x claim_mount_generation; then exit 1; fi
[[ "$(recorded_mount_generation)" == 2 && ! -s "$ROOT/actions" ]]
: >"$ROOT/devices"
try_client_lock -x claim_mount_generation
check_mount_generation
[[ -e "$client_dir/activation-incomplete" ]]
try_client_lock -x activate_client startup
[[ ! -e "$client_dir/activation-incomplete" && "$(cat "$ROOT/actions")" == $'load\nhealth' ]]
`)
}

func TestClientStatusDistinguishesPackageUseAndVerification(t *testing.T) {
	loaderFixture(t)(`
detect_os_family() { echo "The status command must not run host setup" >&2; exit 1; }
expect_status() {
  local actual expected
  actual=$(main --client-status)
  printf -v expected '%s\t%s\t%s' "$1" "$(wanted_module_version)" "$2"
  [[ "$actual" == "$expected" ]] || { echo "expected '$expected', received '$actual'" >&2; return 1; }
}
lock="$client_dir/lustre-client.lock"
if (main --client-status); then exit 1; fi
[[ ! -e "$lock" ]]
: >"$lock"
echo 1 >"$module_dir/lustre/refcnt"
rm -- "$ROOT/package"
expect_status old target-not-prepared
wanted_module_version >"$ROOT/package"
expect_status old waiting-for-idle
echo unknown >"$module_dir/lustre/refcnt"
expect_status old usage-unknown
echo 0 >"$module_dir/lustre/refcnt"
echo 'UP osc disconnecting' >"$ROOT/devices"
expect_status old waiting-for-idle
rm -- "$ROOT/devices"
expect_status old usage-unknown
: >"$ROOT/devices"
expect_status old ready-to-activate
: >"$client_dir/activation-incomplete"
expect_status old activation-incomplete
wanted_module_version >"$module_dir/lustre/version"
rm -- "$ROOT/package"
expect_status "$(wanted_module_version)" awaiting-verification
[[ -f "$client_dir/activation-incomplete" ]]
rm -- "$client_dir/activation-incomplete"
expect_status "$(wanted_module_version)" current
rm -- "$client_dir/mount-state-generation"
expect_status "$(wanted_module_version)" 'generation-mismatch(unrecorded/1)'
echo 2 >"$client_dir/mount-state-generation"
expect_status "$(wanted_module_version)" 'generation-mismatch(2/1)'
exec 8<"$lock"; flock -xn 8
expect_status unknown changing
[[ "$(recorded_mount_generation)" == 2 && ! -s "$ROOT/actions" ]]
`)
}

func TestLoaderGenerationSurvivesRestartAndPermitsCompatibleBusyClient(t *testing.T) {
	run := loaderFixture(t)
	run(`
rm -- "$client_dir/mount-state-generation"
rm -r -- "$module_dir/lustre" "$module_dir/lnet" "$module_dir/ksocklnd" "$module_dir/mgc" "$module_dir/obdclass"
try_client_lock -x claim_mount_generation
try_client_lock -x activate_client startup
check_mount_generation
[[ ! -e "$client_dir/activation-incomplete" ]]
`)
	run(`
echo 1 >"$module_dir/lustre/refcnt"
CLIENT_SHA_SUFFIX=29-gnewer
try_client_lock -x claim_mount_generation
check_mount_generation
rc=0; try_client_lock -x activate_client startup || rc=$?
[[ "$rc" == 75 && ! -e "$client_dir/activation-incomplete" ]]
[[ "$(loaded_lustre_version)" == 2.17.0_28_gnew && "$(cat "$ROOT/actions")" == $'load\nhealth' ]]
`)
}

func TestLoaderStartupServesCompatibleClientWhileKernelPackageIsMissing(t *testing.T) {
	run := loaderFixture(t)
	run(`
old=2.17.0_24_gf517bc4
echo "$old" >"$module_dir/lustre/version"
echo 1 >"$client_dir/mount-state-generation"
echo 1 >"$module_dir/lustre/refcnt"
rm -- "$ROOT/package"
osFamily=ubuntu
RECONCILE_INTERVAL_SECONDS=30
mountpoint() { [[ "$1" == -q && "$2" == "$client_dir" ]]; }
setup_pmc_repo() { :; }
prepare_depmod_stub() { :; }
uname() { echo test-kernel; }
sleep() { :; }
prepare_previous_kmod() {
  [[ "$1" == "$old" && -e "$ROOT/package" ]] || exit 1
  flock -xn "$client_dir/lustre-client.lock" cat /dev/null || exit 1
  : >"$ROOT/missing-previous-package"
  return 1
}
function /app/useAzureAptMirror.sh() {
  # A slow repository must not hold off new CSI operations.
  flock -xn "$client_dir/lustre-client.lock" cat /dev/null || { echo "Package download held the client lock"; exit 1; }
  [[ "$1" == --download && "$2" =~ ^[1-9][0-9]*$ ]] || { echo "Unexpected mirror arguments: $*"; exit 1; }
  shift 2
  if [[ "$1" == amlfs-lustre-client-2.17.0-28-gnew=test-kernel ]]; then
    : >"$ROOT/refreshed"
    [[ -e "$ROOT/published" ]] || return 1
  fi
  printf '%s\n' "$*" >"$ROOT/cached"
}
install_pkg() {
  flock -xn "$client_dir/lustre-client.lock" cat /dev/null || { echo "Package install held the client lock"; exit 1; }
  [[ -f "$ROOT/cached" && "$(<"$ROOT/cached")" == "$*" ]] || { echo "Tried to install uncached packages: $*"; exit 1; }
  case "$1" in
    lustre-client-2.17.0-28-gnew) : >"$ROOT/utils";;
    amlfs-lustre-client-2.17.0-28-gnew=test-kernel)
      wanted_module_version >"$ROOT/package";;
    *) echo "Unexpected package: $*"; exit 1;;
  esac
}
cycle=0
reconcile_and_wait() {
  echo "Cycle $cycle: loaded=$(loaded_lustre_version), refs=$(lustre_module_refcnt)"
  check_mount_generation
  [[ -f "$ROOT/utils" && ! -e "$client_dir/activation-incomplete" ]]
  case "$cycle" in
    0) # Busy startup: the resident stack is available to other lock holders.
      [[ "$(loaded_lustre_version)" == "$old" && "$(lustre_module_refcnt)" == 1 && ! -s "$ROOT/actions" ]]
      try_client_lock -s cat "$module_dir/lustre/version"
      echo 0 >"$module_dir/lustre/refcnt";;
    1) # Even when idle, don't discard the working client before its replacement exists.
      [[ "$(loaded_lustre_version)" == "$old" && ! -s "$ROOT/actions" && -e "$ROOT/refreshed" ]]
      echo 1 >"$module_dir/lustre/refcnt"
      : >"$ROOT/published";;
    2) # The package has arrived but a new workload holds the resident module.
      [[ -f "$ROOT/package" && -f "$ROOT/missing-previous-package" && "$(loaded_lustre_version)" == "$old" && ! -s "$ROOT/actions" ]]
      echo 0 >"$module_dir/lustre/refcnt";;
    3)
      [[ "$(loaded_lustre_version)" == "$(wanted_module_version)" && "$(cat "$ROOT/actions")" == $'unload\nload\nhealth' ]]
      exit 0;;
    *) echo "Loader did not activate the available target"; exit 1;;
  esac
  cycle=$((cycle + 1))
}
run_loader
echo "Loader exited before activation"; exit 1
`)
}

func TestLoaderWaitsForLocalCleanupAndAPreparedTarget(t *testing.T) {
	run := loaderFixture(t)
	run(`
echo 1 >"$module_dir/lustre/refcnt"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -s "$ROOT/actions" && ! -e "$client_dir/activation-incomplete" ]]
echo 0 >"$module_dir/lustre/refcnt"
echo '1 UP osc still-disconnecting' >"$ROOT/devices"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -s "$ROOT/actions" && ! -e "$client_dir/activation-incomplete" ]]
: >"$ROOT/devices"
echo wrong-build >"$ROOT/package"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && ! -s "$ROOT/actions" && "$(loaded_lustre_version)" == old && ! -e "$client_dir/activation-incomplete" ]]
wanted_module_version >"$ROOT/package"
try_client_lock -x activate_client running
try_client_lock -x activate_client running
[[ "$(cat "$ROOT/actions")" == $'unload\nload\nhealth' && "$(loaded_lustre_version)" == "$(wanted_module_version)" && ! -e "$client_dir/activation-incomplete" ]]
`)
}

func TestLoaderPreservesClientWhenModuleIdentityOrTargetKernelIsUnknown(t *testing.T) {
	run := loaderFixture(t)
	run(`
: >"$ROOT/wrong-kernel"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && ! -s "$ROOT/actions" && ! -e "$client_dir/activation-incomplete" ]]
rm "$ROOT/wrong-kernel" "$module_dir/lustre/version"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && ! -s "$ROOT/actions" && ! -e "$client_dir/activation-incomplete" ]]
`)
}

func TestPreviousKmodDownloadUsesSourceAndRunningKernel(t *testing.T) {
	for _, tt := range []struct{ os, kernel, expected string }{
		{"ubuntu", "6.8.0-1073-azure", "kmod-lustre-client-6.8.0-1073-azure-2.17.0-24-gf517bc4:amd64"},
		{"azurelinux", "6.6.161.1-1.azl3.x86_64", "kmod-lustre-client-6.6.161.1.1.azl3-2.17.0_24_gf517bc4"},
	} {
		t.Run(tt.os, func(t *testing.T) {
			loaderFixture(t)(`
osFamily=` + tt.os + `
TMPDIR=$ROOT
uname() { if [[ "$1" == -r ]]; then echo ` + tt.kernel + `; else echo x86_64; fi; }
dpkg() { [[ "$1" == --print-architecture ]] && echo amd64; }
timeout() {
  [[ "$1 $2 $3" == "-k 2 60" && "$PWD" == "$ROOT"/azurelustre-kmod.*/archives ]] || exit 1
  shift 3
  case "$1" in
    apt-get) [[ "$2" == download ]] || exit 1;;
    tdnf) [[ "$*" == *--downloadonly* && "${*: -2:1}" == install ]] || exit 1;;
    *) exit 1;;
  esac
  printf '%s\n' "${*: -1}" >"$ROOT/downloaded-name"
  printf '%s\n' "$PWD" >"$ROOT/downloaded-into"
  return 1
}
if prepare_previous_kmod 2.17.0_24_gf517bc4; then exit 1; fi
[[ "$(<"$ROOT/downloaded-name")" == "` + tt.expected + `" && ! -e "$(<"$ROOT/downloaded-into")" ]]
[[ -z "$fallback_version" && -z "$fallback_root" && ! -e "$client_dir/activation-incomplete" ]]
`)
		})
	}
}

func TestLoaderRestoresTheResidentKmodAfterTargetFailure(t *testing.T) {
	tests := []struct{ name, setup, expected string }{
		{
			"target fails to load", `: >"$ROOT/fail-load"`,
			`[[ "$rc" == 76 && "$(loaded_lustre_version)" == "$old" ]]
[[ "$(cat "$ROOT/actions")" == $'unload\ntry-target\ntry-previous' ]]`,
		},
		{
			"target fails verification and is unloaded before recovery", `: >"$ROOT/fail-health"`,
			`[[ "$rc" == 76 && "$(loaded_lustre_version)" == "$old" ]]
[[ "$(cat "$ROOT/actions")" == $'unload\ntry-target\nunload\ntry-previous' ]]`,
		},
		{
			"different source was downloaded", `fallback_version=2.17.0_23_g1234567; : >"$ROOT/fail-load"`,
			`[[ "$rc" != 0 && "$rc" != 76 && ! -d "$module_dir/lustre" && "$(cat "$ROOT/actions")" == $'unload\ntry-target' ]]`,
		},
		{
			"previous client also fails verification", `: >"$ROOT/fail-health"; : >"$ROOT/fail-previous"`,
			`[[ "$rc" != 0 && "$rc" != 76 && "$(cat "$ROOT/actions")" == $'unload\ntry-target\nunload\ntry-previous' ]]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loaderFixture(t)(`
old=2.17.0_24_gf517bc4
echo "$old" >"$module_dir/lustre/version"
fallback_version=$old
fallback_root="$ROOT/previous"
cat >"$client_probe" <<'PROBE'
#!/bin/bash
set -eu
[[ "$1" == --locked ]]
[[ -f "$ROOT/state/activation-incomplete" ]] || exit 0
case "$(<"$ROOT/sys/lustre/version")" in
  2.17.0_24_gf517bc4) [[ ! -e "$ROOT/fail-previous" ]];;
  *) [[ ! -e "$ROOT/fail-health" ]];;
esac
PROBE
load_lnet() {
  local version
  if flock -sn "$client_dir/lustre-client.lock" cat /dev/null; then echo "load was not exclusive" >&2; return 1; fi
  if [[ -z "$1" ]]; then
    echo try-target >>"$ROOT/actions"
    [[ ! -e "$ROOT/fail-load" ]] || return 1
    version=$(wanted_module_version)
  else
    [[ "$1" == "$ROOT/previous" && ! -d "$module_dir/lustre" ]] || return 1
    echo try-previous >>"$ROOT/actions"
    version=$old
  fi
  mkdir -p "$module_dir"/{lustre,mgc,lnet,ksocklnd,obdclass}
  echo "$version" >"$module_dir/lustre/version"
  echo 0 >"$module_dir/lustre/refcnt"
}
` + tt.setup + `
rc=0; try_client_lock -x activate_client running || rc=$?
` + tt.expected + `
if [[ "$rc" == 76 ]]; then
  [[ ! -e "$client_dir/activation-incomplete" && "$(<"$client_dir/switch-request")" == "done "* ]]
  activation_backoff
  before=$(cat "$ROOT/actions")
  rc=0; try_client_lock -x activate_client startup || rc=$?
  [[ "$rc" == 75 && "$(cat "$ROOT/actions")" == "$before" ]]
else
  [[ -e "$client_dir/activation-incomplete" && "$(<"$client_dir/switch-request")" == "claim "* ]]
fi
[[ "$(<"$ROOT/package")" == "$(wanted_module_version)" ]]
`)
		})
	}
}

func TestLoaderRecoversUnverifiedSwitchAfterRestart(t *testing.T) {
	run := loaderFixture(t)
	run(`
: >"$ROOT/fail-health"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && -e "$client_dir/activation-incomplete" ]]
`)
	run(`
rm -- "$ROOT/fail-health" "$ROOT/package"
mountpoint() { [[ "$1" == -q && "$2" == "$client_dir" ]]; }
install_lustre_client() { [[ "$1" == utils ]]; }
fetch_kernel_package() { echo 'A healthy resident target must not wait for the kmod' >&2; exit 1; }
reconcile_and_wait() {
  [[ "$(loaded_lustre_version)" == "$(wanted_module_version)" && ! -e "$client_dir/activation-incomplete" ]]
  [[ "$(cat "$ROOT/actions")" == $'unload\nload\nhealth\nhealth' ]]
  exit 0
}
run_loader
exit 1
`)
}

func TestLoaderWithoutPreviousKmodKeepsFailedActivationGated(t *testing.T) {
	for _, tt := range []struct{ name, setup, loaded, actions string }{
		{
			"target load failed",
			`load_lnet() { echo failed-target >>"$ROOT/actions"; return 1; }`,
			"", "unload\nfailed-target",
		},
		{
			"target verification failed",
			`: >"$ROOT/fail-health"`,
			"2.17.0_28_gnew", "unload\nload\nhealth",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			loaderFixture(t)(tt.setup + `
[[ -z "$fallback_root" && -z "$fallback_version" ]]
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && -e "$client_dir/activation-incomplete" ]]
[[ "$(loaded_lustre_version)" == "` + tt.loaded + `" ]]
[[ "$(cat "$ROOT/actions")" == "` + tt.actions + `" ]]
[[ "$(<"$client_dir/switch-request")" == "claim "* ]]
switch_reply_matches "$(<"$client_dir/switch-request")"
[[ ! -e "$client_dir/activation-backoff" ]]
`)
		})
	}
}

func TestLoaderRecoversAfterPodReplacementLosesPreviousKmod(t *testing.T) {
	run := loaderFixture(t)
	run(`
fallback_version=old
fallback_root="$ROOT/previous"
mkdir "$fallback_root"
load_lnet() { echo interrupted-after-unload >>"$ROOT/actions"; exit 77; }
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 77 && ! -d "$module_dir/lustre" && -e "$client_dir/activation-incomplete" ]]
[[ "$(<"$client_dir/switch-request")" == "claim "* && -d "$fallback_root" ]]
`)
	run(`
# A new container has neither the previous process's variables nor its cache.
[[ -z "$fallback_root" && -z "$fallback_version" ]]
rmdir "$ROOT/previous"
request=$(<"$client_dir/switch-request")
initialize_switch_slot
switch_reply_matches "$request"
echo unavailable >"$ROOT/package"
rc=0; try_client_lock -x activate_client startup || rc=$?
[[ "$rc" == 1 && ! -d "$module_dir/lustre" && -e "$client_dir/activation-incomplete" ]]
[[ "$(<"$client_dir/switch-request")" == "$request" ]]
[[ "$(cat "$ROOT/actions")" == $'unload\ninterrupted-after-unload' ]]
`)
	run(`
wanted_module_version >"$ROOT/package"
initialize_switch_slot
try_client_lock -x activate_client startup
[[ "$(loaded_lustre_version)" == "$(wanted_module_version)" && ! -e "$client_dir/activation-incomplete" ]]
[[ "$(<"$client_dir/switch-request")" == "done "* ]]
[[ "$(cat "$ROOT/actions")" == $'unload\ninterrupted-after-unload\nload\nhealth' ]]
`)
}

func TestLoaderUsesCurrentTargetAfterPendingUpgradeIsSuperseded(t *testing.T) {
	for _, replacement := range []string{"newer target", "rollback to resident"} {
		t.Run(replacement, func(t *testing.T) {
			run := loaderFixture(t)
			run(`
: >"$ROOT/lease-busy"
echo 1 >"$module_dir/lustre/refcnt"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && ! -e "$client_dir/switch-request" && ! -s "$ROOT/actions" ]]
echo 0 >"$module_dir/lustre/refcnt"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 75 && "$(<"$client_dir/switch-request")" == "claim "* && ! -s "$ROOT/actions" ]]
`)
			change := `
CLIENT_SHA_SUFFIX=29-gnewer
echo unavailable >"$ROOT/package"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && "$(loaded_lustre_version)" == old && ! -s "$ROOT/actions" ]]
wanted_module_version >"$ROOT/package"
`
			expected := `[[ "$(loaded_lustre_version)" == 2.17.0_29_gnewer && "$(cat "$ROOT/actions")" == $'unload\nload\nhealth' ]]`
			if replacement == "rollback to resident" {
				change = `wanted_module_version() { echo old; }`
				expected = `[[ "$(loaded_lustre_version)" == old && ! -s "$ROOT/actions" ]]`
			}
			run(`
initialize_switch_slot
request=$(<"$client_dir/switch-request")
` + change + `
# The former deployment's acknowledgement arrives only after replacement.
printf '%s\n' "$request" >"$client_dir/switch-reply"
rm "$ROOT/lease-busy"
try_client_lock -x activate_client running
` + expected + `
[[ ! -e "$client_dir/activation-incomplete" && "$(<"$client_dir/switch-request")" == "done ${request#claim }" ]]
`)
		})
	}
}

func TestLoaderShutdownPreservesIdleAndBusyModules(t *testing.T) {
	run := loaderFixture(t)
	run(`
for refs in 0 1; do
  echo "$refs" >"$module_dir/lustre/refcnt"
  (stop_loader)
  [[ ! -s "$ROOT/actions" && -d "$module_dir/lustre" && ! -e "$client_dir/activation-incomplete" ]]
  flock -xn "$client_dir/lustre-client.lock" cat /dev/null
done
: >"$client_dir/activation-incomplete"
(stop_loader)
[[ -e "$client_dir/activation-incomplete" && ! -s "$ROOT/actions" ]]
`)
}

func TestDriverStartsCleanupBeforeUserspaceSetup(t *testing.T) {
	loaderFixture(t)(`
AZURELUSTRE_CSI_ROLE=driver
AZURELUSTRE_NODE_STARTUP_DIR=$ROOT/startup
detect_os_family() { echo 'Unexpected host setup before CSI startup' >&2; exit 1; }
install_lustre_client() { echo 'Userspace setup must be delegated to the CSI server' >&2; exit 1; }
exec_csi_driver() { [[ "$*" == "fake-driver --nodeid=test" ]] && echo started >>"$ROOT/actions"; }
main fake-driver --nodeid=test
[[ "$(<"$ROOT/actions")" == started ]]
`)
}

func TestClientCompatibilityRequiresAnExactQualifiedBuild(t *testing.T) {
	loaderFixture(t)(`
AZURELUSTRE_COMPATIBLE_CLIENTS="2.17.0_24_gf517bc4 2.17.0_27_gqualified"
client_supported "$(wanted_module_version)"
client_supported 2.17.0_24_gf517bc4
if client_supported 2.17.0_25_gunqualified; then exit 1; fi
if client_supported ''; then exit 1; fi
echo 2.17.0_25_gunqualified >"$module_dir/lustre/version"
: >"$client_dir/lustre-client.lock"
status=$(main --client-status)
[[ "$status" == $'2.17.0_25_gunqualified\t2.17.0_28_gnew\tunsupported-resident-client' ]]
`)
}

func TestLoaderVerificationTimeoutAllowsCleanupAndRetry(t *testing.T) {
	run := loaderFixture(t)
	run(`
cat >"$client_probe" <<'PROBE'
#!/bin/bash
set -eu
[[ -f "$ROOT/state/activation-incomplete" ]] || exit 0
[[ "$1" == --locked && -f "$ROOT/state/activation-incomplete" && ! -e /proc/self/fd/9 ]]
flock -sn "$ROOT/state/lustre-client.lock" cat /dev/null
rc=0; flock -xn -E 75 "$ROOT/state/lustre-client.lock" cat /dev/null || rc=$?
[[ "$rc" == 75 ]]
echo verified-locks >>"$ROOT/actions"
PROBE
# Run the probe and its lock checks in a real child. Inject only the deadline result.
timeout() {
  if [[ "${4:-}" == "$client_probe" && -e "$ROOT/expire-probe" && -e "$client_dir/activation-incomplete" ]]; then
    [[ "$1" == -k && "$2" == 1s && "$3" == 10s ]] || { echo "Unexpected probe deadline: $*" >&2; return 2; }
    shift 3
    "$@" || return $?
    return 124
  fi
  command timeout "$@"
}
: >"$ROOT/expire-probe"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && -e "$client_dir/activation-incomplete" && "$(loaded_lustre_version)" == "$(wanted_module_version)" ]]
rm -- "$ROOT/expire-probe"
try_client_lock -x activate_client running
[[ ! -e "$client_dir/activation-incomplete" && "$(cat "$ROOT/actions")" == $'unload\nload\nverified-locks\nload\nverified-locks' ]]
`)
}

func TestLoaderDoesNotVerifyChangedActivationAfterLockConversion(t *testing.T) {
	for _, change := range []struct{ name, script string }{
		{"marker disappeared", `rm -- "$client_dir/activation-incomplete"`},
		{"loaded version changed", `echo other >"$module_dir/lustre/version"`},
	} {
		t.Run(change.name, func(t *testing.T) {
			loaderFixture(t)(`
flock() {
  command flock "$@" || return $?
  if [[ "$1" == -s ]]; then ` + change.script + `; fi
}
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" != 0 && "$(cat "$ROOT/actions")" == $'unload\nload' ]]
if [[ "$(loaded_lustre_version)" == other ]]; then [[ -e "$client_dir/activation-incomplete" ]]; fi
`)
		})
	}
}

func TestLoaderVerifiesRemovalBeforeLoadingReplacement(t *testing.T) {
	run := loaderFixture(t)
	run(`
: >"$ROOT/leave-lnet"
rc=0; try_client_lock -x activate_client running || rc=$?
[[ "$rc" == 1 && -e "$client_dir/activation-incomplete" && "$(cat "$ROOT/actions")" == unload ]]
rm -- "$ROOT/leave-lnet"
try_client_lock -x activate_client running
[[ ! -e "$client_dir/activation-incomplete" && "$(cat "$ROOT/actions")" == $'unload\nunload\nload\nhealth' ]]
`)
}
