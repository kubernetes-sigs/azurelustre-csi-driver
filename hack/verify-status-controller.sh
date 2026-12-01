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

CHART=charts/latest/azurelustre-csi-driver
FIXTURES="_output/status-controller-checks-$$"
mkdir -p "${FIXTURES}"
trap 'rm -rf "${FIXTURES}"' EXIT

fail() {
  echo "ERROR: $*" >&2
  exit 1
}

assert_yaml() {
  local expected=$1 query=$2 file=$3 actual
  actual=$(yq eval -N "${query}" "${file}")
  [[ "${actual}" == "${expected}" ]] || fail "${query}: expected '${expected}', got '${actual}'"
}

check_fact_permissions() {
  local file=$1 fullname=$2 namespace=$3 facts=$4 refs bindings expected role workload
  refs=$(yq ea '[select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") |
    select(.subjects[].name == "csi-azurelustre-node-sa") |
    .roleRef.kind + "/" + .roleRef.name] | sort | join(",")' "${file}")
  [[ "${refs}" == "ClusterRole/${fullname}-node-role,Role/${fullname}-node-status-role,Role/node-fact-writer" ]] ||
    fail "unexpected node credential grant: ${refs}"
  bindings=$(yq ea '[select(.kind == "RoleBinding" and .subjects[].name == "csi-azurelustre-node-sa") |
    .metadata.namespace] | unique | sort | join(",")' "${file}")
  expected=$(printf '%s\n' "${namespace}" "${facts}" | sort | paste -sd, -)
  [[ "${bindings}" == "${expected}" ]] || fail "node bindings escaped the driver/facts domains: ${bindings}"
  bindings=$(yq ea '[select(.kind == "RoleBinding" or .kind == "ClusterRoleBinding") |
    .subjects[] | select(.name == "csi-azurelustre-node-sa") | .namespace] | unique | join(",")' "${file}")
  [[ "${bindings}" == "${namespace}" ]] || fail "node bindings reference the wrong ServiceAccount namespace"
  assert_yaml "" 'select(.kind == "ClusterRole" and .metadata.name == "'"${fullname}"'-node-role") |
    .rules[] | select(.resources[] | test("^(leases|[*])$"))' "${file}"
  assert_yaml "" 'select(.kind == "ClusterRole" and .metadata.name == "'"${fullname}"'-node-role") |
    .aggregationRule // ""' "${file}"
  assert_yaml "${namespace}" 'select(.kind == "Role" and .metadata.name == "'"${fullname}"'-node-status-role") |
    .metadata.namespace' "${file}"
  assert_yaml "" 'select(.kind == "Role" and .metadata.name == "'"${fullname}"'-node-status-role") |
    .rules[] | select(.resources[] | test("^(leases|[*])$"))' "${file}"
  for role in writer reader; do
    assert_yaml "${facts}" 'select(.kind == "Role" and .metadata.name == "node-fact-'"${role}"'") |
      .metadata.namespace' "${file}"
    assert_yaml 1 'select(.kind == "Role" and .metadata.name == "node-fact-'"${role}"'") | .rules | length' "${file}"
    assert_yaml coordination.k8s.io 'select(.kind == "Role" and .metadata.name == "node-fact-'"${role}"'") |
      .rules[0].apiGroups | join(",")' "${file}"
    assert_yaml leases 'select(.kind == "Role" and .metadata.name == "node-fact-'"${role}"'") |
      .rules[0].resources | join(",")' "${file}"
    assert_yaml "${facts}" 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-'"${role}"'") |
      .metadata.namespace' "${file}"
    assert_yaml "node-fact-${role}" 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-'"${role}"'") |
      .roleRef.name' "${file}"
    assert_yaml Role 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-'"${role}"'") | .roleRef.kind' "${file}"
    assert_yaml 1 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-'"${role}"'") | .subjects | length' "${file}"
    assert_yaml "${namespace}" 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-'"${role}"'") |
      .subjects[0].namespace' "${file}"
  done
  assert_yaml get,create,update,patch 'select(.kind == "Role" and .metadata.name == "node-fact-writer") |
    .rules[0].verbs | join(",")' "${file}"
  assert_yaml get,list,watch 'select(.kind == "Role" and .metadata.name == "node-fact-reader") |
    .rules[0].verbs | join(",")' "${file}"
  assert_yaml csi-azurelustre-node-sa 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-writer") |
    .subjects[0].name' "${file}"
  assert_yaml csi-azurelustre-status-controller-sa 'select(.kind == "RoleBinding" and .metadata.name == "node-fact-reader") |
    .subjects[0].name' "${file}"
  for workload in $(yq -N 'select(.kind == "DaemonSet" or
    (.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "status-controller")) |
    .metadata.name' "${file}"); do
    assert_yaml "${facts}" 'select(.metadata.name == "'"${workload}"'" and (.kind == "Deployment" or .kind == "DaemonSet")) |
      .spec.template.spec.containers[] | select(.name == "azurelustre" or .name == "status-controller") |
      .env[] | select(.name == "NODE_FACT_NAMESPACE") | .value' "${file}"
  done
}

rendered="${FIXTURES}/rendered.yaml"
helm template azurelustre "${CHART}" --namespace kube-system >"${rendered}"
election_ns=$(yq 'select(.kind == "Namespace" and .metadata.labels."app.kubernetes.io/component" == "status-controller-election") | .metadata.name' "${rendered}")
facts_ns=$(yq 'select(.kind == "Namespace" and .metadata.labels."app.kubernetes.io/component" == "node-fact") | .metadata.name' "${rendered}")
[[ "${election_ns}" == azurelustre-control-f78b1d92acb5c8bd47911576df92b345 ]] || fail "unstable election namespace"
[[ "${facts_ns}" == azurelustre-facts-f78b1d92acb5c8bd47911576df92b345 ]] || fail "unstable facts namespace"
assert_yaml "" 'select(.kind == "Namespace" and .metadata.annotations."helm.sh/resource-policy" != null) |
  .metadata.name' "${rendered}"
check_fact_permissions "${rendered}" azurelustre-azurelustre-csi-driver kube-system "${facts_ns}"
yq ea '.' deploy/rbac-csi-azurelustre-node.yaml deploy/rbac-csi-azurelustre-status-controller.yaml \
  deploy/csi-azurelustre-status-controller.yaml deploy/csi-azurelustre-node-jammy.yaml \
  deploy/csi-azurelustre-node-noble.yaml deploy/csi-azurelustre-node-azurelinux3.yaml >"${FIXTURES}/static.yaml"
check_fact_permissions "${FIXTURES}/static.yaml" csi-azurelustre kube-system "${facts_ns}"
helm template alternate "${CHART}" --namespace azurelustre-system >"${FIXTURES}/custom.yaml"
custom_facts=$(yq 'select(.kind == "Namespace" and .metadata.labels."app.kubernetes.io/component" == "node-fact") |
  .metadata.name' "${FIXTURES}/custom.yaml")
check_fact_permissions "${FIXTURES}/custom.yaml" alternate-azurelustre-csi-driver azurelustre-system "${custom_facts}"

yq 'select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "status-controller")' \
  "${rendered}" >"${FIXTURES}/deployment.yaml"
deployment="${FIXTURES}/deployment.yaml"
assert_yaml 2 '.spec.replicas' "${deployment}"
assert_yaml "${election_ns}" '.spec.template.spec.containers[0].env[] | select(.name == "STATUS_CONTROLLER_ELECTION_NAMESPACE") | .value' "${deployment}"
assert_yaml '/healthz' '.spec.template.spec.containers[0].livenessProbe.httpGet.path' "${deployment}"
assert_yaml '/readyz' '.spec.template.spec.containers[0].readinessProbe.httpGet.path' "${deployment}"
assert_yaml health '.spec.template.spec.containers[0].livenessProbe.httpGet.port' "${deployment}"
assert_yaml health '.spec.template.spec.containers[0].readinessProbe.httpGet.port' "${deployment}"
assert_yaml 29654 '.spec.template.spec.containers[0].ports[] | select(.name == "health") | .containerPort' "${deployment}"
assert_yaml 2 '.spec.template.spec.containers[0].readinessProbe.timeoutSeconds' "${deployment}"
assert_yaml 2 '.spec.template.spec.containers[0].livenessProbe.timeoutSeconds' "${deployment}"
assert_yaml 1 '.spec.template.spec.containers[0].readinessProbe.failureThreshold' "${deployment}"

yq 'select(.kind == "ServiceAccount" and .metadata.name == "csi-azurelustre-status-controller-sa")' \
  "${rendered}" >"${FIXTURES}/serviceaccount.yaml"
assert_yaml 0 '(.imagePullSecrets // []) | length' "${FIXTURES}/serviceaccount.yaml"
helm template azurelustre "${CHART}" --namespace registry-test \
  --set "imagePullSecrets[0]=first-registry-secret" \
  --set "imagePullSecrets[1]=second-registry-secret" |
  yq 'select(.kind == "ServiceAccount" and .metadata.name == "csi-azurelustre-status-controller-sa")' \
    >"${FIXTURES}/pull-secrets.yaml"
assert_yaml registry-test '.metadata.namespace' "${FIXTURES}/pull-secrets.yaml"
assert_yaml first-registry-secret,second-registry-secret \
  '.imagePullSecrets | map(.name) | join(",")' "${FIXTURES}/pull-secrets.yaml"

yq 'select(.kind == "Role" and .metadata.name == "status-controller-election")' "${rendered}" >"${FIXTURES}/election-role.yaml"
assert_yaml "${election_ns}" '.metadata.namespace' "${FIXTURES}/election-role.yaml"
assert_yaml create '.rules[0].verbs | join(",")' "${FIXTURES}/election-role.yaml"
assert_yaml get,update '.rules[1].verbs | join(",")' "${FIXTURES}/election-role.yaml"
assert_yaml azurelustre-node-status-controller '.rules[1].resourceNames | join(",")' "${FIXTURES}/election-role.yaml"
assert_yaml 'leases' '.rules[0].resources | join(",")' "${FIXTURES}/election-role.yaml"
assert_yaml 'leases' '.rules[1].resources | join(",")' "${FIXTURES}/election-role.yaml"
yq 'select(.kind == "RoleBinding" and .metadata.name == "status-controller-election")' \
  "${rendered}" >"${FIXTURES}/binding.yaml"
assert_yaml "${election_ns}" '.metadata.namespace' "${FIXTURES}/binding.yaml"
assert_yaml 1 '.subjects | length' "${FIXTURES}/binding.yaml"
assert_yaml csi-azurelustre-status-controller-sa '.subjects[0].name' "${FIXTURES}/binding.yaml"
assert_yaml kube-system '.subjects[0].namespace' "${FIXTURES}/binding.yaml"

# Full-length namespaces with identical prefixes must not collapse after
# truncation. Release names are also part of the namespace ownership identity.
long_prefix=$(printf '%062d' 0 | tr '0' 'a')
names=("${election_ns}" "${facts_ns}")
for identity in "${long_prefix}a/azurelustre" "${long_prefix}b/azurelustre" "kube-system/other"; do
  namespace=${identity%/*}
  release=${identity#*/}
  for template in status-controller-namespace node-fact-namespace; do
    helm template "${release}" "${CHART}" --namespace "${namespace}" \
      --show-only "templates/${template}.yaml" >"${FIXTURES}/namespace.yaml"
    name=$(yq '.metadata.name' "${FIXTURES}/namespace.yaml")
    [[ ${#name} -le 63 && "${name}" =~ ^azurelustre-(control|facts)-[a-f0-9]{32}$ ]] || fail "invalid exclusive namespace ${name}"
    for previous in "${names[@]}"; do
      [[ "${name}" != "${previous}" ]] || fail "namespace collision for ${identity}"
    done
    names+=("${name}")
  done
done

# Exercise the same ownership helper used around the live lookup without a
# cluster. This does not simulate Helm's API-backed ownership validation.
mkdir -p "${FIXTURES}/ownership/templates"
cp "${CHART}/Chart.yaml" "${FIXTURES}/ownership/"
cp "${CHART}/templates/_helpers.tpl" "${FIXTURES}/ownership/templates/"
cat >"${FIXTURES}/ownership/templates/check.yaml" <<'TEMPLATE'
{{- include .Values.helper (dict "existing" .Values.existing "release" .Release) -}}
TEMPLATE
for component in status-controller-election node-fact; do
  helper=azurelustre.validateElectionNamespaceOwner
  [[ "${component}" != node-fact ]] || helper=azurelustre.validateNodeFactNamespaceOwner
  helm template azurelustre "${FIXTURES}/ownership" --namespace kube-system --set "helper=${helper}" >/dev/null
  owner='{"metadata":{"annotations":{"meta.helm.sh/release-name":"azurelustre","meta.helm.sh/release-namespace":"kube-system"},"labels":{"app.kubernetes.io/managed-by":"Helm","app.kubernetes.io/component":"'"${component}"'"}}}'
  helm template azurelustre "${FIXTURES}/ownership" --namespace kube-system \
    --set "helper=${helper}" --set-json "existing=${owner}" >/dev/null
  for conflict in '{"metadata":{}}' \
    "${owner/azurelustre/other}" \
    "${owner/kube-system/other}" \
    "${owner/${component}/shared}" \
    "${owner/Helm/other}"; do
    if helm template azurelustre "${FIXTURES}/ownership" --namespace kube-system \
      --set "helper=${helper}" --set-json "existing=${conflict}" >"${FIXTURES}/conflict.log" 2>&1; then
      fail "adopted conflicting ${component} namespace: ${conflict}"
    fi
    grep -q 'refusing adoption' "${FIXTURES}/conflict.log" || fail "unexpected ownership validation failure"
  done
done
helm template azurelustre "${CHART}" --namespace kube-system --set rbac.create=false >"${rendered}"
assert_yaml "${election_ns}" 'select(.kind == "Namespace" and .metadata.labels."app.kubernetes.io/component" == "status-controller-election") | .metadata.name' "${rendered}"
assert_yaml "${facts_ns}" 'select(.kind == "Namespace" and .metadata.labels."app.kubernetes.io/component" == "node-fact") | .metadata.name' "${rendered}"
assert_yaml "" 'select(.kind == "RoleBinding" and .metadata.name == "status-controller-election")' "${rendered}"
assert_yaml "" 'select(.kind == "RoleBinding" and (.metadata.name == "node-fact-writer" or .metadata.name == "node-fact-reader"))' "${rendered}"

# Run static lifecycle scripts with an exported shell mock: never contact a
# cluster. Assert ownership failures happen before any mutation.
export FIXTURES election_ns facts_ns
export owner_result="" facts_owner_result="" existing_layout="" create_failure=false namespace_get_failure=false failure_domain=control
kubectl() {
  printf '%s\n' "$*" >>"${FIXTURES}/kubectl.log"
  case "$*" in
    "get csidrivers.storage.k8s.io "* | "get deployments.apps,daemonsets.apps,pods "* | "get persistentvolumes "*) return 0 ;;
    "create namespace "*"--dry-run=client -o yaml") printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n' "$3" ;;
    "create --dry-run=client"*node-facts.yaml*) echo "${facts_ns}" ;;
    "create --dry-run=client"*status-controller.yaml*) echo "${election_ns}" ;;
    "get namespace ${facts_ns} "* | "get -f "*namespace-csi-azurelustre-node-facts.yaml*)
      [[ "${namespace_get_failure}" == false || "${failure_domain}" != facts ]] || return 1
      printf '%s' "${facts_owner_result}" ;;
    "get namespace ${election_ns} "* | "get -f "*namespace-csi-azurelustre-status-controller.yaml*)
      [[ "${namespace_get_failure}" == false || "${failure_domain}" != control ]] || return 1
      printf '%s' "${owner_result}" ;;
    "create -f "*namespace-csi-azurelustre-node-facts.yaml*)
      [[ "${create_failure}" == false || "${failure_domain}" != facts ]] ;;
    "create -f "*namespace-csi-azurelustre-status-controller.yaml*)
      [[ "${create_failure}" == false || "${failure_domain}" != control ]] ;;
    "get deployment csi-azurelustre-status-controller"*) printf '%s' "${existing_layout}" ;;
    "get configmap "*) return 1 ;;
    "get daemonset "*) echo '1 1 0 0 0 0 RollingUpdate' ;;
    "get daemonsets.apps "*) return 0 ;;
    "apply -f -" | "delete -f -"*)
      local manifest
      manifest=$(cat)
      yq eval -N '"manifest '"${1}"' " + .kind + " " + .metadata.name + " " + (.metadata.namespace // "")' \
        - <<<"${manifest}" >>"${FIXTURES}/kubectl.log"
      ;;
    "apply "* | "delete "* | "rollout "*) return 0 ;;
    *) echo "Unexpected mock kubectl call: $*" >&2; return 1 ;;
  esac
}
export -f kubectl
for scenario in kube-system/fresh kube-system/existing kube-system/migration azurelustre-system/fresh azurelustre-system/migration; do
  export NAMESPACE=${scenario%/*}
  mode=${scenario#*/}
  : >"${FIXTURES}/kubectl.log"
  owner_result=""
  facts_owner_result=""
  existing_layout=""
  if [[ "${mode}" != fresh ]]; then
    owner_result="azurelustre-static|status-controller-election|"
    facts_owner_result="azurelustre-static|node-fact|"
    existing_layout="csi-azurelustre-status-controller|${election_ns}"
  fi
  [[ "${mode}" != migration ]] || existing_layout="csi-azurelustre-status-controller|"
  bash deploy/install-driver.sh local >"${FIXTURES}/install.log" 2>&1 || fail "static ${mode} install failed"
  if [[ "${mode}" == migration ]]; then
    grep -q '^delete deployment csi-azurelustre-status-controller .*--cascade=foreground --wait=true' \
      "${FIXTURES}/kubectl.log" || fail "lock migration did not wait for old controllers"
  elif grep -q '^delete deployment csi-azurelustre-status-controller' "${FIXTURES}/kubectl.log"; then
    fail "unchanged lock layout unnecessarily stopped controllers"
  fi
  grep -q '^rollout status deployment csi-azurelustre-status-controller' "${FIXTURES}/kubectl.log" ||
    fail "static installer did not wait for status-controller readiness"
  for daemonset in jammy noble azurelinux3; do
    grep -q "^get daemonset csi-azurelustre-node-${daemonset} -n ${NAMESPACE} " "${FIXTURES}/kubectl.log" ||
      fail "node rollout readiness checked the wrong namespace for ${daemonset}"
  done
  grep -q "^manifest apply Deployment csi-azurelustre-status-controller ${NAMESPACE}$" "${FIXTURES}/kubectl.log" ||
    fail "status controller was applied in the wrong namespace"
  if grep -q '^rollout restart ' "${FIXTURES}/kubectl.log"; then
    fail "static install restarted resident node clients"
  fi
done
export NAMESPACE=kube-system
for scenario in control/foreign_owner control/helm_owner control/read_error control/create_race \
  facts/foreign_owner facts/helm_owner facts/read_error facts/create_race; do
  failure_domain=${scenario%/*}
  mode=${scenario#*/}
  : >"${FIXTURES}/kubectl.log"
  owner_result="azurelustre-static|status-controller-election|"
  facts_owner_result="azurelustre-static|node-fact|"
  namespace_get_failure=false
  create_failure=false
  conflict="other|shared|"
  [[ "${mode}" != helm_owner ]] || conflict="Helm|shared|azurelustre"
  [[ "${mode}" != read_error ]] || namespace_get_failure=true
  if [[ "${mode}" == create_race ]]; then
    conflict=""
    create_failure=true
  fi
  if [[ "${failure_domain}" == facts ]]; then
    facts_owner_result="${conflict}"
  else
    owner_result="${conflict}"
  fi
  if bash deploy/install-driver.sh local >"${FIXTURES}/install.log" 2>&1; then
    fail "static installer accepted ${scenario}"
  fi
  if grep -Eq '^(apply|delete) ' "${FIXTURES}/kubectl.log"; then
    fail "static installer mutated resources after ${scenario}"
  fi
done
namespace_get_failure=false
create_failure=false
owner_result="azurelustre-static|status-controller-election|"
facts_owner_result="azurelustre-static|node-fact|"
: >"${FIXTURES}/kubectl.log"
bash deploy/uninstall-driver.sh >"${FIXTURES}/uninstall.log" 2>&1 || fail "static uninstall failed"
grep -q '^delete -f - .*--cascade=foreground --wait=true' "${FIXTURES}/kubectl.log" ||
  fail "static uninstall did not request foreground controller deletion"
deployment_line=$(grep -n '^manifest delete Deployment csi-azurelustre-status-controller ' "${FIXTURES}/kubectl.log" | cut -d: -f1)
for namespace in "${election_ns}" "${facts_ns}"; do
  namespace_line=$(grep -n "^manifest delete Namespace ${namespace} " "${FIXTURES}/kubectl.log" | cut -d: -f1)
  [[ -n "${deployment_line}" && -n "${namespace_line}" && "${deployment_line}" -lt "${namespace_line}" ]] ||
    fail "static uninstall did not wait for controllers before deleting ${namespace}"
done
fact_binding_line=$(grep -n '^manifest delete RoleBinding node-fact-writer ' "${FIXTURES}/kubectl.log" | cut -d: -f1)
[[ -n "${fact_binding_line}" && "${fact_binding_line}" -lt "${namespace_line}" ]] ||
  fail "static uninstall deleted facts before revoking node write permission"
for domain in control facts; do
  owner_result="azurelustre-static|status-controller-election|"
  facts_owner_result="azurelustre-static|node-fact|"
  if [[ "${domain}" == facts ]]; then
    facts_owner_result="Helm|node-fact|azurelustre"
  else
    owner_result="Helm|status-controller-election|azurelustre"
  fi
  : >"${FIXTURES}/kubectl.log"
  if bash deploy/uninstall-driver.sh >"${FIXTURES}/uninstall.log" 2>&1; then
    fail "static uninstall accepted Helm ownership of ${domain}"
  fi
  if grep -q '^delete ' "${FIXTURES}/kubectl.log"; then
    fail "static uninstall mutated resources despite conflicting ${domain} namespace ownership"
  fi
done
echo "Status probes, fact/election isolation, stable naming and ownership guards verified."
