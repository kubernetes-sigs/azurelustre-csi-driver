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

# Behavioral tests for Helm and direct-install pre-delete guards. No Kubernetes
# cluster is required.

set -euo pipefail

PKG_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
CHART_DIR="${PKG_ROOT}/charts/latest/azurelustre-csi-driver"
UNINSTALL_SCRIPT="${PKG_ROOT}/deploy/uninstall-driver.sh"

WORK_DIR=$(mktemp -d)
trap 'rm -rf "${WORK_DIR}"' EXIT

HELM_BIN=$("${PKG_ROOT}/hack/ensure-helm.sh")
YQ_BIN=$("${PKG_ROOT}/hack/ensure-yq.sh")
HELM_DIR=$(dirname "${HELM_BIN}")
YQ_DIR=$(dirname "${YQ_BIN}")
export PATH="${HELM_DIR}:${YQ_DIR}:${PATH}"

STUB_DIR="${WORK_DIR}/stubs"
mkdir -p "${STUB_DIR}"
cat >"${STUB_DIR}/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

printf '%s\n' "$*" >>"${KUBECTL_LOG}"
if [[ "${1:-} ${2:-}" == "get persistentvolumes" ]]; then
  expected_output='-o=jsonpath={range .items[?(@.spec.csi.driver=="azurelustre.csi.azure.com")]}{.metadata.name}{"\n"}{end}'
  if [[ "${3:-}" != "${expected_output}" ]]; then
    echo "unexpected PersistentVolume output expression: ${3:-<missing>}" >&2
    exit 2
  fi
  if [[ "${KUBECTL_GET_EXIT:-0}" -ne 0 ]]; then
    echo "simulated PersistentVolume list failure" >&2
    exit "${KUBECTL_GET_EXIT}"
  fi
  printf '%s' "${KUBECTL_PV_OUTPUT:-}"
elif [[ "${1:-} ${2:-} ${3:-}" == "delete -f -" || "${1:-} ${2:-} ${3:-}" == "apply -f -" ]]; then
  # Match kubectl's stdin consumption instead of giving the producer SIGPIPE.
  cat >/dev/null
elif [[ "${1:-} ${2:-}" == "patch --local" ]]; then
  cat
elif [[ "${1:-} ${2:-} ${3:-}" == "create -f -" ]]; then
  cat >/dev/null
  echo test-predelete-guard
elif [[ "${1:-}" == "wait" ]]; then
  if [[ "$*" == *"--for=condition=complete"* && "${GUARD_SUCCEEDED:-1}" != "1" ]]; then
    exit 1
  fi
  exit "${GUARD_WAIT_EXIT:-0}"
elif [[ "${1:-}" == "logs" ]]; then
  echo "simulated activation guard diagnostics"
fi
EOF
chmod +x "${STUB_DIR}/kubectl"

FAILURES=0
KUBECTL_LOG="${WORK_DIR}/kubectl.log"

run_uninstall_case() {
  local name=$1 pv_output=$2 get_exit=$3 force=$4 expect_block=$5 expect_delete=$6 expected_text=$7
  local -a args=()
  [[ "${force}" == "1" ]] && args+=(--force)
  : >"${KUBECTL_LOG}"

  local output rc
  set +e
  output=$(PATH="${STUB_DIR}:${PATH}" KUBECTL_LOG="${KUBECTL_LOG}" \
    KUBECTL_PV_OUTPUT="${pv_output}" KUBECTL_GET_EXIT="${get_exit}" \
    bash "${UNINSTALL_SCRIPT}" "${args[@]}" 2>&1)
  rc=$?
  set -e

  local blocked=0 deleted=0
  [[ "${rc}" -ne 0 ]] && blocked=1
  grep -q '^delete ' "${KUBECTL_LOG}" && deleted=1

  if [[ "${force}" == "1" ]] && grep -q '^get persistentvolumes ' "${KUBECTL_LOG}"; then
    echo "FAIL: ${name}: --force invoked the PersistentVolume check"
    FAILURES=$((FAILURES + 1))
    return
  fi
  if [[ "${deleted}" == "1" ]]; then
    local guard_line delete_line expected_mode=--pre-delete-check
    [[ "${force}" != "1" ]] || expected_mode=--pre-delete-check=false
    guard_line=$(grep -n '^wait .*--for=condition=complete ' "${KUBECTL_LOG}" | cut -d: -f1)
    delete_line=$(grep -n '^delete ' "${KUBECTL_LOG}" | head -n 1 | cut -d: -f1)
    if [[ -z "${guard_line}" || "${guard_line}" -ge "${delete_line}" ]] || \
      ! grep '^patch --local ' "${KUBECTL_LOG}" | grep -qF "\"value\":\"${expected_mode}\""; then
      echo "FAIL: ${name}: destructive teardown did not follow the expected activation guard"
      FAILURES=$((FAILURES + 1))
      return
    fi
  fi

  if [[ "${blocked}" == "${expect_block}" && "${deleted}" == "${expect_delete}" ]] && \
    grep -qF -- "${expected_text}" <<<"${output}"; then
    echo "PASS: ${name} (blocked=${blocked}, deleted=${deleted})"
  else
    echo "FAIL: ${name}"
    echo "  expected blocked=${expect_block}, deleted=${expect_delete}, text=${expected_text}"
    echo "  got exit=${rc}, blocked=${blocked}, deleted=${deleted}"
    echo "  output: ${output}"
    echo "  kubectl calls:"
    sed 's/^/    /' "${KUBECTL_LOG}"
    FAILURES=$((FAILURES + 1))
  fi
}

echo "== Testing rendered uninstall guidance =="
# helm template omits NOTES.txt. Render the unchanged source through tpl in a
# temporary ConfigMap to exercise Helm's engine without a Kubernetes connection.
NOTES_CHART="${WORK_DIR}/notes-chart"
cp -a "${CHART_DIR}" "${NOTES_CHART}"
cp "${CHART_DIR}/templates/NOTES.txt" "${NOTES_CHART}/notes-source.txt"
cat >"${NOTES_CHART}/templates/notes-probe.yaml" <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: notes-probe
data:
  notes: {{ tpl (.Files.Get "notes-source.txt") . | toYaml | nindent 4 }}
EOF

expected_diagnostics="  kubectl -n docs-namespace get jobs,pods -l app.kubernetes.io/instance=docs-test,app.kubernetes.io/component=predelete-guard
  kubectl -n docs-namespace describe jobs -l app.kubernetes.io/instance=docs-test,app.kubernetes.io/component=predelete-guard
  kubectl -n docs-namespace logs -l app.kubernetes.io/instance=docs-test,app.kubernetes.io/component=predelete-guard -c predelete-guard --tail=-1"
for deadline in 300 721; do
  for guard_enabled in true false; do
    for rbac_create in true false; do
      rendered=$(helm template docs-test "${NOTES_CHART}" --namespace docs-namespace \
        -s templates/notes-probe.yaml --set-string csidriver.name=docs.csi.example.com \
        --set "preDeleteGuard.enabled=${guard_enabled},rbac.create=${rbac_create},preDeleteGuard.ttlSecondsAfterFinished=61,preDeleteGuard.activeDeadlineSeconds=${deadline}")
      notes=$(yq eval '.data.notes' - <<<"${rendered}")
      guard_notes_valid=false
      disabled_warning=false
      rbac_warning=false
      expected_rbac_warning=false
      if [[ "${guard_enabled}" == true ]]; then
        if [[ "${notes}" == *"The guard checks ALL PVs using docs.csi.example.com"* && \
          "${notes}" == *$'It cannot detect CreateVolume before its PV appears.\nIt fails closed if the check cannot run.'* && \
          "${notes}" == *"${expected_diagnostics}"* && \
          "${notes}" == *"Failed Job TTL is 61 seconds after completion"* ]]; then
          guard_notes_valid=true
        fi
      elif [[ "${notes}" != *"The guard checks"* && "${notes}" != *"Failed Job TTL"* && \
        "${notes}" != *"app.kubernetes.io/component=predelete-guard"* ]]; then
        guard_notes_valid=true
      fi
      [[ "${notes}" == *"WARNING: preDeleteGuard.enabled=false"* ]] && disabled_warning=true
      [[ "${notes}" == *"WARNING: preDeleteGuard.enabled=true but rbac.create=false"* ]] && rbac_warning=true
      [[ "${guard_enabled}" == true && "${rbac_create}" == false ]] && expected_rbac_warning=true
      if [[ "${notes}" == *"Choose what data to retain BEFORE deleting claims"* && \
        "${notes}" == *'reclaim policy "Delete"'* && "${notes}" == *'"Retain" preserves it.'* && \
        "${notes}" == *"helm uninstall docs-test -n docs-namespace --wait --timeout $((deadline + 60))s"* && \
        "${notes}" == *"https://github.com/kubernetes-sigs/azurelustre-csi-driver/blob/development/charts/README.md#uninstall"* && \
        "${guard_notes_valid}" == true && "${disabled_warning}" != "${guard_enabled}" && \
        "${rbac_warning}" == "${expected_rbac_warning}" ]]; then
        echo "PASS: uninstall notes (guard=${guard_enabled}, rbac=${rbac_create}, deadline=${deadline})"
      else
        echo "FAIL: uninstall notes (guard=${guard_enabled}, rbac=${rbac_create}, deadline=${deadline})"
        printf '%s\n' "${notes}"
        FAILURES=$((FAILURES + 1))
      fi
    done
  done
done

echo "== Testing rendered Helm guard =="
rendered=$(helm template chart-test "${CHART_DIR}" --namespace kube-system \
  --set "fullnameOverride=$(printf 'a%.0s' {1..63})")
job_name=$(yq eval 'select(.kind == "Job") | .metadata.name' - <<<"${rendered}")
job_command=$(yq eval 'select(.kind == "Job") | .spec.template.spec.containers[0].command[0]' - <<<"${rendered}")
job_args=$(yq eval -o=json -I=0 'select(.kind == "Job") | .spec.template.spec.containers[0].args' - <<<"${rendered}")
job_ttl=$(yq eval 'select(.kind == "Job") | .spec.ttlSecondsAfterFinished' - <<<"${rendered}")
job_image=$(yq eval 'select(.kind == "Job") | .spec.template.spec.containers[0].image' - <<<"${rendered}")
job_pull_policy=$(yq eval 'select(.kind == "Job") | .spec.template.spec.containers[0].imagePullPolicy' - <<<"${rendered}")
job_hook=$(yq eval 'select(.kind == "Job") | .metadata.annotations."helm.sh/hook"' - <<<"${rendered}")
job_delete_policy=$(yq eval 'select(.kind == "Job") | .metadata.annotations."helm.sh/hook-delete-policy"' - <<<"${rendered}")
rbac_verbs=$(yq eval -o=json -I=0 'select(.kind == "ClusterRole" and (.metadata.name | test("predelete-guard$"))) | .rules[0].verbs' - <<<"${rendered}")
guard_resources=$(yq 'select(.kind == "ClusterRole" and (.metadata.name | test("predelete-guard$"))) | .rules[0].resources | join(",")' - <<<"${rendered}")
control_namespace=$(yq 'select(.kind == "Namespace") | .metadata.name' - <<<"${rendered}")
guard_namespace=$(yq 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "STATUS_CONTROLLER_ELECTION_NAMESPACE") | .value' - <<<"${rendered}")
guard_lease_names=$(yq 'select(.kind == "Role" and .metadata.labels."app.kubernetes.io/component" == "predelete-guard") | .rules[1].resourceNames | join(",")' - <<<"${rendered}")
guard_lease_verbs=$(yq 'select(.kind == "Role" and .metadata.labels."app.kubernetes.io/component" == "predelete-guard") | .rules[1].verbs | join(",")' - <<<"${rendered}")
driver_repository=$(yq eval '.image.repository' "${CHART_DIR}/values.yaml")
driver_tag=$(yq eval '.image.tag' "${CHART_DIR}/values.yaml")

if [[ ${#job_name} -le 63 && "${job_name}" == *-predelete-guard && \
  "${job_command}" == "/app/azurelustreplugin" && \
  "${job_args}" == *'--pre-delete-check'* && "${job_args}" == *'--pre-delete-activation-check'* && \
  "${job_args}" == *'--pre-delete-check-timeout=30s'* && \
  "${job_image}" == "${driver_repository}:${driver_tag}-noble" && \
  "${job_pull_policy}" == "Always" && "${job_hook}" == "pre-delete" && \
  "${job_delete_policy}" == "before-hook-creation,hook-succeeded" && \
  "${job_ttl}" == "300" && "${rbac_verbs}" == '["list"]' && \
  "${guard_resources}" == "persistentvolumes,nodes" && "${guard_namespace}" == "${control_namespace}" && \
  "${guard_lease_names}" == azurelustre-node-activation-budget && "${guard_lease_verbs}" == get,update ]]; then
  echo "PASS: rendered Helm guard contract"
else
  echo "FAIL: rendered Helm guard contract"
  printf '  name=%s\n  command=%s\n  args=%s\n  image=%s\n  pullPolicy=%s\n  hook=%s\n  deletePolicy=%s\n  ttl=%s\n  verbs=%s\n' \
    "${job_name}" "${job_command}" "${job_args}" "${job_image}" "${job_pull_policy}" \
    "${job_hook}" "${job_delete_policy}" "${job_ttl}" "${rbac_verbs}"
  FAILURES=$((FAILURES + 1))
fi

echo "== Testing activation guard permission lifetime =="
installed=$(helm template chart-test "${CHART_DIR}" --namespace kube-system --no-hooks)
control_namespace=$(yq 'select(.kind == "Namespace") | .metadata.name' - <<<"${installed}")
activation_rbac=$(CONTROL_NAMESPACE="${control_namespace}" yq -N 'select((.kind == "Role" or .kind == "RoleBinding") and
  .metadata.labels."app.kubernetes.io/component" == "predelete-guard" and
  .metadata.namespace == strenv(CONTROL_NAMESPACE) and .metadata.annotations."helm.sh/resource-policy" == "keep") | .kind' - <<<"${installed}")
namespace_policy=$(yq 'select(.kind == "Namespace") | .metadata.annotations."helm.sh/resource-policy" // ""' - <<<"${installed}")
if [[ "${activation_rbac}" == $'Role\nRoleBinding' && -z "${namespace_policy}" ]]; then
  echo "PASS: activation permissions are ordinary retained resources, but their namespace is not retained"
else
  echo "FAIL: activation permissions must survive partial Helm deletion without requiring a namespace hook"
  FAILURES=$((FAILURES + 1))
fi

for setting in preDeleteGuard.enabled rbac.create; do
  rendered=$(helm template chart-test "${CHART_DIR}" --set "${setting}=false")
  activation_rbac=$(yq 'select((.kind == "Role" or .kind == "RoleBinding") and .metadata.labels."app.kubernetes.io/component" == "predelete-guard") | .kind' - <<<"${rendered}")
  if [[ -z "${activation_rbac}" ]]; then
    echo "PASS: ${setting}=false does not provision activation guard permissions"
  else
    echo "FAIL: ${setting}=false rendered activation guard permissions"
    FAILURES=$((FAILURES + 1))
  fi
done

echo "== Testing guard-only maintenance-cordon scheduling =="
default_tolerations=$(yq -o=json -I=0 '.controller.tolerations | sort_keys(..)' "${CHART_DIR}/values.yaml")
for tolerations in "${default_tolerations}" '[]' 'null' '[{"effect":"NoSchedule","key":"example.invalid/maintenance","operator":"Exists"}]'; do
  rendered=$(helm template chart-test "${CHART_DIR}" \
    -s templates/predelete-guard-job.yaml -s templates/controller-deployment.yaml \
    --set-json "controller.tolerations=${tolerations}")
  configured_tolerations=$(yq -o=json -I=0 '. // []' - <<<"${tolerations}")
  guard_cordon=$(yq -o=json -I=0 'select(.kind == "Job") | .spec.template.spec.tolerations[] |
    select(.key == "node.kubernetes.io/unschedulable") | sort_keys(..)' - <<<"${rendered}")
  guard_custom=$(yq -o=json -I=0 'select(.kind == "Job") | .spec.template.spec.tolerations |
    map(select(.key != "node.kubernetes.io/unschedulable")) | sort_keys(..)' - <<<"${rendered}")
  controller_tolerations=$(yq -o=json -I=0 'select(.kind == "Deployment") |
    (.spec.template.spec.tolerations // []) | sort_keys(..)' - <<<"${rendered}")
  if [[ "${guard_cordon}" == '{"effect":"NoSchedule","key":"node.kubernetes.io/unschedulable","operator":"Exists"}' && \
    "${guard_custom}" == "${configured_tolerations}" && "${controller_tolerations}" == "${configured_tolerations}" ]]; then
    echo "PASS: guard tolerates manual cordons and preserves controller tolerations ${tolerations}"
  else
    echo "FAIL: guard-only cordon exception or custom/controller tolerations changed"
    FAILURES=$((FAILURES + 1))
  fi
done

rendered=$(helm template chart-test "${CHART_DIR}" -s templates/predelete-guard-job.yaml \
  --set-string image.repository=example.invalid/driver,image.tag=guard-candidate \
  --set image.pullPolicy=Never \
  --set-string csidriver.name=test.csi.example.com,preDeleteGuard.checkTimeout=45s)
job_image=$(yq eval '.spec.template.spec.containers[0].image' - <<<"${rendered}")
job_pull_policy=$(yq eval '.spec.template.spec.containers[0].imagePullPolicy' - <<<"${rendered}")
job_args=$(yq eval -o=json -I=0 '.spec.template.spec.containers[0].args' - <<<"${rendered}")
if [[ "${job_image}" == "example.invalid/driver:guard-candidate-noble" && \
  "${job_pull_policy}" == "Never" && \
  "${job_args}" == '["--pre-delete-check","--pre-delete-activation-check","--pre-delete-check-timeout=45s","--drivername=test.csi.example.com"]' ]]; then
  echo "PASS: guard follows the selected driver image, pull policy, name, and timeout"
else
  echo "FAIL: guard image/argument overrides"
  printf '  image=%s\n  pullPolicy=%s\n  args=%s\n' "${job_image}" "${job_pull_policy}" "${job_args}"
  FAILURES=$((FAILURES + 1))
fi

rendered=$(helm template chart-test "${CHART_DIR}" -s templates/predelete-guard-job.yaml \
  --set image.pullPolicy=Never,preDeleteGuard.imagePullPolicy=IfNotPresent)
job_pull_policy=$(yq eval '.spec.template.spec.containers[0].imagePullPolicy' - <<<"${rendered}")
if [[ "${job_pull_policy}" == "IfNotPresent" ]]; then
  echo "PASS: explicit guard pull policy overrides the driver policy"
else
  echo "FAIL: expected explicit IfNotPresent override, got ${job_pull_policy}"
  FAILURES=$((FAILURES + 1))
fi

echo "== Testing direct uninstall guard =="
run_uninstall_case "allow: no matching PVs" "" 0 0 0 1 "Uninstalled Azure Lustre CSI driver successfully."
run_uninstall_case "block: matching PVs" $'pv-a\npv-b\n' 0 0 1 0 "pv-a"
run_uninstall_case "block: API failure" "" 1 0 1 0 "could not list PersistentVolumes"
run_uninstall_case "allow: explicit force" "" 1 1 0 1 "--force skips the PersistentVolume safety check"
GUARD_SUCCEEDED=0 run_uninstall_case "block: activation remains without PVs" "" 0 0 1 0 "retaining the driver and activation ledger"
GUARD_SUCCEEDED=0 run_uninstall_case "block: force cannot skip activation" "" 1 1 1 0 "retaining the driver and activation ledger"
GUARD_WAIT_EXIT=1 run_uninstall_case "block: guard API failure or timeout" "" 0 0 1 0 "retaining the driver and activation ledger"

# A 2 MiB YAML comment exceeds a pipe buffer, making an unread stdin fail
# reliably without changing the production uninstall script or manifests.
UNINSTALL_DIR="${WORK_DIR}/deploy"
mkdir -p "${UNINSTALL_DIR}"
cp "${UNINSTALL_SCRIPT}" "${PKG_ROOT}"/deploy/*.yaml "${UNINSTALL_DIR}/"
printf '\n#%*s\n' "$((2 * 1024 * 1024))" '' \
  >>"${UNINSTALL_DIR}/csi-azurelustre-controller.yaml"
UNINSTALL_SCRIPT="${UNINSTALL_DIR}/uninstall-driver.sh"
run_uninstall_case "allow: manifest larger than a pipe buffer" "" 0 0 0 1 "Uninstalled Azure Lustre CSI driver successfully."

echo
if [[ "${FAILURES}" -ne 0 ]]; then
  echo "Pre-delete guard verification FAILED (${FAILURES} case(s))."
  exit 1
fi
echo "Pre-delete guard verification succeeded!"
