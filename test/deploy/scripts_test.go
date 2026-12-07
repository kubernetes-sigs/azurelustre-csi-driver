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

package deploy

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNamespaceGuards(t *testing.T) {
	tests := []struct {
		name             string
		driver           string
		nameNS           string
		partOfNS         string
		legacyNS         string
		discoveryErr     string
		force            string
		defaultNS        bool
		installErr       string
		uninstallErr     string
		targetVersion    string
		installedVersion string
		installedChart   string
		unlabeledLegacy  bool
	}{
		{name: "fresh cluster"},
		{name: "default namespace upgrade", driver: "present", nameNS: "kube-system", defaultNS: true, installedVersion: "latest"},
		{name: "same namespace upgrade", driver: "present", nameNS: "azurelustre-system", installedVersion: "latest"},
		{name: "partial same namespace install", partOfNS: "azurelustre-system", installErr: "no version label"},
		{name: "existing app label in same namespace", driver: "present", legacyNS: "azurelustre-system", installedVersion: "latest"},
		{name: "node only other namespace", driver: "present", nameNS: "other", installErr: "already installed", uninstallErr: "workloads exist"},
		{name: "part of label only", partOfNS: "other", installErr: "already installed", uninstallErr: "workloads exist"},
		{name: "legacy labels only", legacyNS: "other", installErr: "already installed", uninstallErr: "workloads exist"},
		{name: "multiple namespaces", driver: "present", nameNS: "azurelustre-system\nother", installErr: "already installed", uninstallErr: "workloads exist"},
		{name: "mixed label generations", nameNS: "azurelustre-system", legacyNS: "other", installErr: "already installed", uninstallErr: "workloads exist"},
		{name: "orphan CSIDriver", driver: "present", installErr: "install namespace cannot be determined"},
		{name: "CSIDriver discovery failure", discoveryErr: "driver", installErr: "discovery failed"},
		{name: "name discovery failure", discoveryErr: "name", installErr: "discovery failed", uninstallErr: "discovery failed"},
		{name: "part of discovery failure", discoveryErr: "part-of", installErr: "discovery failed", uninstallErr: "discovery failed"},
		{name: "legacy discovery failure", discoveryErr: "legacy", installErr: "discovery failed", uninstallErr: "discovery failed"},
		{name: "explicit force cleanup", nameNS: "other", force: "1", installErr: "already installed"},
		{name: "force does not hide discovery errors", discoveryErr: "name", force: "1", installErr: "discovery failed", uninstallErr: "discovery failed"},
		{name: "clean install of first major", targetVersion: "v1.0.0"},
		{name: "patch within first major", driver: "present", nameNS: "kube-system", defaultNS: true, installedVersion: "v1.0.0", targetVersion: "v1.0.1"},
		{name: "skipped compatible minors", driver: "present", nameNS: "azurelustre-system", installedVersion: "v1.0.0", targetVersion: "v1.4.2"},
		{name: "major update from pre-v1", driver: "present", nameNS: "kube-system", defaultNS: true, installedVersion: "v0.7.0", targetVersion: "v1.0.0-rc.1", installErr: "clean driver migration"},
		{name: "unlabeled CSIDriver", driver: "present", legacyNS: "kube-system", defaultNS: true, targetVersion: "v1.0.0", installErr: "no version label"},
		{name: "node only install cannot be identified", legacyNS: "kube-system", defaultNS: true, targetVersion: "v1.0.0", installErr: "no version label"},
		{name: "unlabeled daemonset with no CSIDriver or pods", unlabeledLegacy: true, defaultNS: true, targetVersion: "v1.0.0", installErr: "no version label"},
		{name: "skipped major", driver: "present", nameNS: "azurelustre-system", installedVersion: "v1.0.0", targetVersion: "v3.0.0", installErr: "migration instructions for that release pair"},
		{name: "downgrade across majors", driver: "present", nameNS: "azurelustre-system", installedVersion: "v2.0.0", targetVersion: "v1.9.9", installErr: "migration instructions for that release pair"},
		{name: "snapshot is not a compatible release", driver: "present", nameNS: "azurelustre-system", installedVersion: "v1.0.0", targetVersion: "latest", installErr: "Cannot change"},
		{name: "do not adopt Helm installation by image version", driver: "present", nameNS: "azurelustre-system", installedVersion: "v1.0.0", installedChart: "azurelustre-csi-driver-2.0.0", targetVersion: "v1.1.0", installErr: "existing Helm release or AKS extension"},
	}

	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, script := range []string{"install", "uninstall"} {
				t.Run(script, func(t *testing.T) {
					dir := t.TempDir()
					log := filepath.Join(dir, "mutations")
					require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fakeKubectl), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
					t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
					t.Setenv("NAMESPACE", "azurelustre-system")
					namespace := "azurelustre-system"
					if tt.defaultNS {
						t.Setenv("NAMESPACE", "")
						namespace = "kube-system"
					}
					t.Setenv("FORCE", tt.force)
					t.Setenv("TEST_DRIVER", tt.driver)
					t.Setenv("TEST_NAME_NS", tt.nameNS)
					t.Setenv("TEST_PART_OF_NS", tt.partOfNS)
					t.Setenv("TEST_LEGACY_NS", tt.legacyNS)
					t.Setenv("TEST_DISCOVERY_ERROR", tt.discoveryErr)
					t.Setenv("TEST_MUTATIONS", log)
					t.Setenv("TEST_INSTALLED_VERSION", tt.installedVersion)
					t.Setenv("TEST_INSTALLED_CHART", tt.installedChart)
					t.Setenv("TEST_TARGET_VERSION", tt.targetVersion)
					if tt.unlabeledLegacy {
						t.Setenv("TEST_UNLABELED_LEGACY", "daemonset.apps/csi-azurelustre-node")
					} else {
						t.Setenv("TEST_UNLABELED_LEGACY", "")
					}

					args := []string{filepath.Join(root, "deploy", script+"-driver.sh")}
					if script == "install" {
						args = append(args, "local")
					}
					cmd := exec.CommandContext(t.Context(), "bash", args...) // #nosec G204 -- only runs the repository's deployment scripts
					cmd.Dir = root
					output, runErr := cmd.CombinedOutput()
					wantErr := tt.installErr
					if script == "uninstall" {
						wantErr = tt.uninstallErr
					}
					if wantErr != "" {
						require.Error(t, runErr, "%s", output)
						require.Contains(t, string(output), wantErr)
						_, statErr := os.Stat(log)
						require.True(t, os.IsNotExist(statErr), "guard must fail before mutations: %v", statErr)
						return
					}
					require.NoError(t, runErr, "%s", output)
					mutations, readErr := os.ReadFile(log) // #nosec G304 -- log path is inside t.TempDir
					require.NoError(t, readErr)
					require.Contains(t, string(mutations), "namespace: "+namespace)
					if !tt.defaultNS {
						require.NotContains(t, string(mutations), "namespace: kube-system")
					}
					if script == "install" {
						applies := 10
						require.NotContains(t, string(mutations), "delete -n "+namespace+" deployment csi-azurelustre-controller")
						if tt.defaultNS {
							applies = 9
						}
						require.Equal(t, applies, strings.Count(string(mutations), "apply -f -\n"))
					} else {
						require.Equal(t, 9, strings.Count(string(mutations), "delete -f - --ignore-not-found\n"))
					}
				})
			}
		})
	}
}

func TestUpgradeConformanceChecksActualRuntime(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, tt := range []struct {
		name, image, ready, loaded, desired, state string
		pods                                       int
		allowed                                    bool
		adoption                                   bool
	}{
		{name: "expected runtime", image: "candidate", ready: "True", loaded: "old", desired: "new", state: "waiting-for-idle", pods: 1, allowed: true},
		{name: "verified adoption", image: "candidate", ready: "True", loaded: "new", desired: "new", state: "current", pods: 1, allowed: true, adoption: true},
		{name: "unverified adoption", image: "candidate", ready: "True", loaded: "new", desired: "new", state: "awaiting-verification", pods: 1, adoption: true},
		{name: "old image", image: "previous", ready: "True", loaded: "old", desired: "new", state: "waiting-for-idle", pods: 1},
		{name: "unexpected adoption", image: "candidate", ready: "True", loaded: "new", desired: "new", state: "current", pods: 1},
		{name: "old target", image: "candidate", ready: "True", loaded: "old", desired: "old", state: "current", pods: 1},
		{name: "not ready", image: "candidate", ready: "False", loaded: "old", desired: "new", state: "waiting-for-idle", pods: 1},
		{name: "missing node driver", pods: 0},
		{name: "ambiguous node drivers", image: "candidate", ready: "True", loaded: "old", desired: "new", state: "waiting-for-idle", pods: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := `#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  *" get pods "*) printf '%s\n' "$TEST_PODS";;
  *" exec "*) printf '%s\n' "$TEST_STATUS";;
  *) echo "Unexpected kubectl operation: $*" >&2; exit 1;;
esac
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
			pod := `{"metadata":{"name":"node-driver"},"spec":{"containers":[{"name":"azurelustre","image":"` + tt.image +
				`"}]},"status":{"conditions":[{"type":"Ready","status":"` + tt.ready + `"}]}}`
			pods := []string{}
			for range tt.pods {
				pods = append(pods, pod)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TEST_PODS", `{"items":[`+strings.Join(pods, ",")+`]}`)
			t.Setenv("TEST_STATUS", strings.Join([]string{tt.loaded, tt.desired, tt.state}, "\t"))
			t.Setenv("TEST_CONTEXT", "disposable")
			t.Setenv("DRIVER_NAMESPACE", "drivers")
			t.Setenv("TEST_NODE", "test-node")
			expectedLoaded := "old"
			if tt.adoption {
				expectedLoaded = "new"
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-ec",
				`source ./test/long-haul/client-upgrade-test.sh; runtime_matches candidate "$1" new`,
				"fixture", expectedLoaded)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if tt.allowed {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err, "%s", output)
			}
		})
	}
}

func TestUpgradeConformanceIOPreservesChecksumsAcrossConsumers(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "pod.json")
	stub := `#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  *" create -f -"*)
    cat >"$TEST_MANIFEST"
    jq '{metadata: (.metadata + {uid: "fixture-uid"})}' "$TEST_MANIFEST";;
  *" wait "*) ;;
  *" get pod "*) printf fixture-uid;;
  *) echo "Unexpected kubectl operation: $*" >&2; exit 1;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_MANIFEST", manifestPath)
	t.Setenv("TEST_CONTEXT", "disposable")
	t.Setenv("TEST_NAMESPACE", "workloads")
	t.Setenv("TEST_NODE", "test-node")
	t.Setenv("TEST_PVC", "test-claim")
	t.Setenv("INITIALIZE_DATA", "true")
	cmd := exec.CommandContext(t.Context(), "bash", "-ec",
		`source ./test/long-haul/client-upgrade-test.sh; test_pod=test-io; run_id=fixture; start_io`)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	fixture, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fixture.Close()) })
	data, err := fixture.ReadFile("pod.json")
	require.NoError(t, err)
	var pod struct {
		Spec struct {
			Containers []struct {
				Command []string `json:"command"`
			} `json:"containers"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(data, &pod))
	require.Len(t, pod.Spec.Containers, 1)
	require.Len(t, pod.Spec.Containers[0].Command, 3)
	// Execute the rendered workload on fixture files with a bounded loop.
	// Do not run sync against this shared development host.
	script := "sync() { :; }\n" + pod.Spec.Containers[0].Command[2]
	script = strings.ReplaceAll(script, "/mnt/test", dir)
	script = strings.Replace(script, "while true; do", "for iteration in 1 2; do", 1)
	script = strings.ReplaceAll(script, "sleep 1", ":")
	runWriter := func(writer, initialize string) ([]byte, error) {
		io := exec.CommandContext(t.Context(), "sh", "-es")
		io.Env = append(os.Environ(), "RUN_ID=fixture", "WRITER_ID="+writer, "INITIALIZE_DATA="+initialize)
		io.Stdin = strings.NewReader(script)
		return io.CombinedOutput()
	}
	for i, writer := range []string{"original", "fresh-consumer", "after-rollback"} {
		initialize := "false"
		if i == 0 {
			initialize = "true"
		}
		output, err = runWriter(writer, initialize)
		require.NoError(t, err, "%s", output)
	}
	payload := filepath.Join(dir, ".csi-upgrade-fixture", "payload")
	require.NoError(t, os.WriteFile(payload, []byte("corruption must not be accepted as a new baseline"), 0o600))
	output, err = runWriter("corrupt-payload", "false")
	require.Error(t, err, "%s", output)
	require.NoError(t, fixture.Remove(".csi-upgrade-fixture/checksum"))
	output, err = runWriter("missing-checksum", "false")
	require.Error(t, err, "%s", output)
	remaining, err := fixture.ReadFile(".csi-upgrade-fixture/payload")
	require.NoError(t, err)
	require.Equal(t, "corruption must not be accepted as a new baseline", string(remaining))
	require.NoError(t, fixture.RemoveAll(".csi-upgrade-fixture"))
	output, err = runWriter("missing-directory", "false")
	require.Error(t, err, "%s", output)
}

func TestUpgradeConformanceRequiresWriterProgress(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, advancing := range []string{"true", "false"} {
		t.Run(advancing, func(t *testing.T) {
			t.Setenv("TEST_ADVANCING", advancing)
			t.Setenv("TEST_PROGRESS", filepath.Join(t.TempDir(), "sampled"))
			cmd := exec.CommandContext(t.Context(), "bash", "-ec", `
source ./test/long-haul/client-upgrade-test.sh
test_pod=writer
io_uid=writer-uid
io_progress() {
  if [[ "$TEST_ADVANCING" == true && -f "$TEST_PROGRESS" ]]; then echo 2
  else touch "$TEST_PROGRESS"; echo 1; fi
}
sleep() { SECONDS=$((SECONDS + 31)); }
verify_io
`)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if advancing == "true" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err, "%s", output)
				require.Contains(t, string(output), "stopped advancing")
			}
		})
	}
}

func TestUpgradeConformanceChecksFreshConsumers(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, scenario := range []string{"verified", "reverse-mount-failure", "upgrade-fallback", "rollback-fallback"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("TEST_SCENARIO", scenario)
			cmd := exec.CommandContext(t.Context(), "bash", "-ec", `
source ./test/long-haul/client-upgrade-test.sh
TEST_CONTEXT=fixture TEST_NAMESPACE=workloads DRIVER_NAMESPACE=drivers TEST_NODE=node TEST_PVC=pvc
BEFORE_IMAGE=before AFTER_IMAGE=after BEFORE_CLIENT=old AFTER_CLIENT=new
UPGRADE_SCRIPT=/bin/true ROLLBACK_SCRIPT=/bin/true
phase=0
adopted=false
fallback=false
kube() { printf '{"status":{"phase":"Bound"},"spec":{}}'; }
runtime_matches() {
  if [[ "$fallback" == true ]]; then
    echo "Fresh consumer used fallback instead of the adopted client" >&2
    return 1
  fi
}
await_runtime() {
  adopted=false
  if [[ "$2" == "$3" ]]; then adopted=true; fi
}
node_driver() { printf '{"metadata":{"uid":"driver-%s"}}' "$phase"; }
run_hook() { phase=$((phase + 1)); }
start_io() {
  if [[ "$phase" == 2 && "$test_pod" == *-probe && "$TEST_SCENARIO" == reverse-mount-failure ]]; then
    echo "Fresh reverse-skew mount failed" >&2
    return 1
  fi
  io_uid="consumer-$phase"
}
verify_io() {
  if [[ "$adopted" == true &&
    ( ( "$phase" == 1 && "$TEST_SCENARIO" == upgrade-fallback ) ||
      ( "$phase" == 2 && "$TEST_SCENARIO" == rollback-fallback ) ) ]]; then
    fallback=true
  fi
}
stop_io() { :; }
cleanup() { :; }
main
`)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if scenario != "verified" {
				require.Error(t, err, "%s", output)
				if scenario == "reverse-mount-failure" {
					require.Contains(t, string(output), "Fresh reverse-skew mount failed")
				} else {
					require.Contains(t, string(output), "Fresh consumer used fallback instead of the adopted client")
				}
				require.NotContains(t, string(output), "passed with checksum I/O")
			} else {
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), "passed with checksum I/O")
			}
		})
	}
}

func TestUpgradeConformanceCleanupRequiresOwnedUID(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, scenario := range []string{"failed-create", "owned", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TEST_SCENARIO", scenario)
			t.Setenv("TEST_DELETE_OPTIONS", filepath.Join(dir, "delete.json"))
			cmd := exec.CommandContext(t.Context(), "bash", "-ec", `
source ./test/long-haul/client-upgrade-test.sh
TEST_NAMESPACE=workloads TEST_NODE=node TEST_PVC=pvc
run_id=fixture test_pod=primary
kube() {
  case "$1" in
    create) echo AlreadyExists >&2; return 1;;
    delete)
      touch "$TEST_DELETE_OPTIONS"
      [[ "$2 $3 $4 $5" == "--raw /api/v1/namespaces/workloads/pods/primary -f -" ]]
      cat >"$TEST_DELETE_OPTIONS"
      [[ "$TEST_SCENARIO" != replacement ]];;
    get) printf '{"metadata":{"uid":"someone-else"}}';;
    wait|logs) ;;
    *) return 1;;
  esac
}
if [[ "$TEST_SCENARIO" == failed-create ]]; then
  trap cleanup EXIT
  start_io
else
  owned_pods[primary]=our-uid
  stop_io
fi
`)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if scenario == "owned" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err, "%s", output)
			}
			fixture, openErr := os.OpenRoot(dir)
			require.NoError(t, openErr)
			defer func() { require.NoError(t, fixture.Close()) }()
			body, readErr := fixture.ReadFile("delete.json")
			if scenario == "failed-create" {
				require.ErrorIs(t, readErr, os.ErrNotExist, "failed create must never authorize cleanup")
			} else {
				require.NoError(t, readErr)
				var options struct {
					Preconditions struct {
						UID string `json:"uid"`
					} `json:"preconditions"`
				}
				require.NoError(t, json.Unmarshal(body, &options))
				require.Equal(t, "our-uid", options.Preconditions.UID)
			}
		})
	}
}

func TestUpgradeConformanceMonitorsAndStopsHooks(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	for _, scenario := range []string{"healthy", "stalled", "hook-failure"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			hook := `#!/usr/bin/env bash
set -euo pipefail
exec 9>"$TEST_HOOK_LOCK"
flock -x 9
touch "$TEST_HOOK_STARTED"
sleep 0.2
[[ "$TEST_SCENARIO" != hook-failure ]]
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "hook"), []byte(hook), 0o700)) // #nosec G306 -- executable test stub in t.TempDir
			t.Setenv("TEST_HOOK", filepath.Join(dir, "hook"))
			t.Setenv("TEST_HOOK_LOCK", filepath.Join(dir, "lock"))
			t.Setenv("TEST_HOOK_STARTED", filepath.Join(dir, "started"))
			t.Setenv("TEST_HOOK_SAMPLED", filepath.Join(dir, "sampled"))
			t.Setenv("TEST_SCENARIO", scenario)
			cmd := exec.CommandContext(t.Context(), "bash", "-ec", `
source ./test/long-haul/client-upgrade-test.sh
TEST_CONTEXT=fixture DRIVER_NAMESPACE=drivers
verify_io() {
  for _ in {1..100}; do
    [[ ! -f "$TEST_HOOK_STARTED" ]] || break
    sleep 0.01
  done
  [[ -f "$TEST_HOOK_STARTED" ]]
  touch "$TEST_HOOK_SAMPLED"
  [[ "$TEST_SCENARIO" != stalled ]] || return 1
  sleep 0.05
}
run_hook "$TEST_HOOK"
`)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			if scenario == "healthy" {
				require.NoError(t, err, "%s", output)
			} else {
				require.Error(t, err, "%s", output)
			}
			require.FileExists(t, filepath.Join(dir, "sampled"), "hook execution must be monitored")
			check := exec.CommandContext(t.Context(), "bash", "-ec", `flock -xn "$TEST_HOOK_LOCK" true`)
			output, err = check.CombinedOutput()
			require.NoError(t, err, "hook descendants survived completion/cancellation: %s", output)
		})
	}
}

const (
	// Reject unexpected reads so tests cannot silently miss a discovery path.
	fakeKubectl = `#!/usr/bin/env bash
set -euo pipefail

if [[ "$1 $2" == "create --dry-run=client" ]]; then
  input=$(cat)
  [[ "$input" == *"kind: CSIDriver"* && "$*" == *"app\\.kubernetes\\.io/version"* ]]
  printf '%s' "${TEST_TARGET_VERSION:-latest}"
  exit 0
fi
if [[ "$1" == get ]]; then
  case "$2" in
    deployment.apps/csi-azurelustre-controller)
      [[ "$3" == daemonset.apps/csi-azurelustre-node && "$*" == *" -n "*" --ignore-not-found -o name" ]]
      printf '%s' "${TEST_UNLABELED_LEGACY}"
      ;;
    csidrivers.storage.k8s.io)
      [[ "$3" == azurelustre.csi.azure.com && "$4" == --ignore-not-found && "$*" == *'app\.kubernetes\.io/version'* && "$*" == *'helm\.sh/chart'* ]]
      if [[ "${TEST_DISCOVERY_ERROR}" == driver ]]; then
        echo "discovery failed" >&2
        exit 1
      fi
      if [[ -n "${TEST_DRIVER}" ]]; then
        printf 'azurelustre.csi.azure.com|%s|%s' "${TEST_INSTALLED_VERSION}" "${TEST_INSTALLED_CHART}"
      fi
      ;;
    deployments.apps,daemonsets.apps,pods)
      [[ "$3" == --all-namespaces && "$4" == -l ]]
      case "$5" in
        app.kubernetes.io/name=azurelustre-csi-driver)
          key=name
          namespaces="${TEST_NAME_NS}"
          ;;
        app.kubernetes.io/part-of=azurelustre-csi-driver)
          key=part-of
          namespaces="${TEST_PART_OF_NS}"
          ;;
        "app in (csi-azurelustre-controller,csi-azurelustre-node)")
          key=legacy
          namespaces="${TEST_LEGACY_NS}"
          ;;
        *) echo "unexpected selector: $5" >&2; exit 1 ;;
      esac
      if [[ "${TEST_DISCOVERY_ERROR}" == "${key}" ]]; then
        echo "discovery failed" >&2
        exit 1
      fi
      printf '%s\n' "${namespaces}"
      ;;
    configmap) exit 1 ;;
    daemonsets.apps|persistentvolumes) ;;
    *) echo "unexpected read: $*" >&2; exit 1 ;;
  esac
  exit 0
fi

printf '%s\n' "$*" >> "${TEST_MUTATIONS}"
case "$1" in
  create) printf 'kind: Namespace\nmetadata:\n  name: azurelustre-system\n' ;;
  apply|delete)
    if [[ "$2" == -f && "$3" == - ]]; then
      cat >> "${TEST_MUTATIONS}"
    fi
    ;;
  rollout) ;;
  *) echo "unexpected mutation: $*" >&2; exit 1 ;;
esac
`
)
