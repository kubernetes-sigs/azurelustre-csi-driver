#!/usr/bin/env bash

# Copyright 2020 The Kubernetes Authors.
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

CONFIGMAP_NAME="csi-azurelustre-entrypoint"
NODE_DAEMONSETS=(
  csi-azurelustre-node-jammy
  csi-azurelustre-node-noble
  csi-azurelustre-node-azurelinux3
)

wait_for_node_daemonsets_ready() {
  local timeout_seconds=${1}
  local deadline=$((SECONDS + timeout_seconds))

  for daemonset in "${NODE_DAEMONSETS[@]}"; do
    while (( SECONDS < deadline )); do
      local status
      status=$(kubectl get daemonset "${daemonset}" -n "${NAMESPACE}" \
        -o go-template='{{or .status.observedGeneration 0}} {{or .metadata.generation 1}} {{or .status.desiredNumberScheduled 0}} {{or .status.numberReady 0}} {{or .status.updatedNumberScheduled 0}} {{or .status.numberAvailable 0}} {{or .spec.updateStrategy.type "RollingUpdate"}}' 2>/dev/null || true)

      local observed generation desired ready updated available strategy
      read -r observed generation desired ready updated available strategy <<<"${status}"
      observed=${observed:-0}
      generation=${generation:-1}
      desired=${desired:-0}
      ready=${ready:-0}
      updated=${updated:-0}
      available=${available:-0}
      strategy=${strategy:-RollingUpdate}

      # OnDelete intentionally retains old revisions; RollingUpdate must converge.
      if (( observed >= generation && ready == desired && available == desired )) &&
        { [[ "${strategy}" == OnDelete ]] ||
          [[ "${strategy}" == RollingUpdate && "${updated}" -eq "${desired}" ]]; }; then
        break
      fi
      sleep 5
    done

    if (( SECONDS >= deadline )); then
      echo "Timed out waiting for ${daemonset} readiness and update-strategy convergence." >&2
      return 1
    fi
  done
}

# Namespace the driver is installed into. Defaults to kube-system to preserve
# historical behavior. Override (e.g. NAMESPACE=azurelustre-system) to install
# into a dedicated namespace; the manifests' hardcoded namespace is rewritten at
# apply time and the namespace is created if it does not already exist.
NAMESPACE="${NAMESPACE:-kube-system}"

# Apply a manifest, rewriting its `namespace: kube-system` references to the
# configured NAMESPACE. Handles both local file paths and remote URLs.
function apply_manifest {
  local src="$1"
  if [[ "${src}" == http* ]]; then
    curl -fsSL "${src}"
  else
    cat "${src}"
  fi | sed "s/namespace: kube-system/namespace: ${NAMESPACE}/g" | kubectl apply -f -
}

function usage {
    echo "Usage: $0 [--custom-entrypoint <file>] [branch|local|url]"
    echo
    echo "branch: The branch from which to install the Azure Lustre CSI Driver to install. Default is 'main'."
    echo "local: Deploy out of local filesystem."
    echo
    echo "Options:"
    echo "  --custom-entrypoint <file>  Use a custom entrypoint script via ConfigMap instead of the"
    echo "                              built-in entrypoint. The file will be mounted into the CSI driver"
    echo "                              containers. Without this flag, the built-in entrypoint is used."
    echo
    echo "Example:"
    echo "$0 # install from remote main"
    echo "$0 main # install from remote branch or reference"
    echo "$0 local # install from locally checked out branch"
    echo "$0 https://raw.githubusercontent.com/csmuell/azurelustre-csi-driver/main # install from given remote repository/branch"
    echo "$0 --custom-entrypoint ./my-entrypoint.sh local # install with custom entrypoint"
    exit 1
}

custom_entrypoint=""

# Parse --custom-entrypoint flag (must come before positional args)
while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --custom-entrypoint)
      if [[ "$#" -lt 2 ]]; then
        echo "Error: --custom-entrypoint requires a file path argument."
        usage
      fi
      custom_entrypoint="$2"
      shift 2
      ;;
    --help)
      usage
      ;;
    *)
      break
      ;;
  esac
done

if [[ "$#" -gt 1 ]]; then
  usage
fi

branch="main"
repo="https://raw.githubusercontent.com/kubernetes-sigs/azurelustre-csi-driver/${branch}/deploy"

if [[ "$#" -eq 1 ]]; then
  case "$1" in
    local)
      repo="$(git rev-parse --show-toplevel)/deploy"
      ;;
    http*)
      repo="${1}/deploy"
      ;;
    *)
      branch="${1}"
      repo="https://raw.githubusercontent.com/kubernetes-sigs/azurelustre-csi-driver/${branch}/deploy"
      ;;
  esac
fi

verify="${repo}/install-driver.sh"
if ! [[ -f "${verify}" ]]; then
  if ! curl -L -Is --fail "${verify}" > /dev/null; then
    echo "Unknown repository: ${repo} ${verify} does not exist."
    usage
  fi
fi

echo
echo "Installing Azure Lustre CSI Driver branch: ${branch}, repo: ${repo} ..."
echo "Target namespace: ${NAMESPACE}"

# CSIDriver is cluster-scoped and has no install namespace. Check workloads too,
# including node-only/partial installs and older releases without standard labels.
# Do not suppress discovery errors: an unreadable cluster is not an empty cluster.
existing_driver="$(kubectl get csidrivers.storage.k8s.io azurelustre.csi.azure.com \
  --ignore-not-found -o name)"
existing_ns=""
for selector in \
  "app.kubernetes.io/name=azurelustre-csi-driver" \
  "app.kubernetes.io/part-of=azurelustre-csi-driver" \
  "app in (csi-azurelustre-controller,csi-azurelustre-node)"; do
  namespaces="$(kubectl get deployments.apps,daemonsets.apps,pods --all-namespaces \
    -l "${selector}" -o jsonpath='{range .items[*]}{.metadata.namespace}{"\n"}{end}')"
  existing_ns+="${namespaces}"$'\n'
done
existing_ns="$(printf '%s' "${existing_ns}" | sort -u | sed '/^$/d')"
other_ns="$(printf '%s\n' "${existing_ns}" | grep -Fvx -- "${NAMESPACE}" || true)"
if [[ -n "${other_ns}" ]]; then
  echo "Error: Azure Lustre CSI driver already installed in namespace(s): ${other_ns//$'\n'/ }" >&2
  echo "Uninstall it first (NAMESPACE=<ns> ./deploy/uninstall-driver.sh) or set" >&2
  echo "NAMESPACE to that namespace to upgrade in place. Concurrent installs in" >&2
  echo "multiple namespaces are not supported (cluster-scoped CSIDriver/RBAC are shared)." >&2
  exit 1
fi
if [[ -n "${existing_driver}" && -z "${existing_ns}" ]]; then
  echo "Error: CSIDriver azurelustre.csi.azure.com exists, but its install namespace cannot be determined." >&2
  echo "Inspect the existing install and remove any leftovers with uninstall-driver.sh before installing." >&2
  exit 1
fi

# Validate both exclusive namespaces before creating either or changing workloads.
namespace_manifests=(
  "${repo}/namespace-csi-azurelustre-status-controller.yaml"
  "${repo}/namespace-csi-azurelustre-node-facts.yaml"
)
namespace_components=(status-controller-election node-fact)
namespace_names=()
missing_namespaces=()
for i in "${!namespace_manifests[@]}"; do
  namespace_manifest="${namespace_manifests[i]}"
  namespace_name=$(kubectl create --dry-run=client -f "${namespace_manifest}" -o jsonpath='{.metadata.name}')
  if [[ "${namespace_name}" == "${NAMESPACE}" ]]; then
    echo "Exclusive ${namespace_components[i]} namespace must differ from the driver namespace." >&2
    exit 1
  fi
  namespace_owner=$(kubectl get namespace "${namespace_name}" --ignore-not-found \
    -o jsonpath='{.metadata.labels.app\.kubernetes\.io/managed-by}{"|"}{.metadata.labels.app\.kubernetes\.io/component}{"|"}{.metadata.annotations.meta\.helm\.sh/release-name}')
  if [[ -z "${namespace_owner}" ]]; then
    missing_namespaces+=("${namespace_manifest}")
  elif [[ "${namespace_owner}" != "azurelustre-static|${namespace_components[i]}|" ]]; then
    echo "Refusing adoption of non-exclusive or Helm-owned ${namespace_components[i]} namespace ${namespace_name}." >&2
    exit 1
  fi
  namespace_names+=("${namespace_name}")
done
election_namespace="${namespace_names[0]}"

if [[ "${NAMESPACE}" != "kube-system" ]]; then
  kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
fi
# Atomic create refuses adoption if another installer wins the race.
for namespace_manifest in "${missing_namespaces[@]}"; do
  kubectl create -f "${namespace_manifest}"
done

# Changing lock namespaces must not overlap old and new writers. Foreground
# deletion waits for the old status-controller pods, without touching nodes.
existing_controller=$(kubectl get deployment csi-azurelustre-status-controller -n "${NAMESPACE}" --ignore-not-found \
  -o jsonpath='{.metadata.name}{"|"}{.spec.template.spec.containers[?(@.name=="status-controller")].env[?(@.name=="STATUS_CONTROLLER_ELECTION_NAMESPACE")].value}')
if [[ -n "${existing_controller}" && "${existing_controller}" != "csi-azurelustre-status-controller|${election_namespace}" ]]; then
  kubectl delete deployment csi-azurelustre-status-controller -n "${NAMESPACE}" \
    --cascade=foreground --wait=true --timeout=90s
fi

# Handle custom entrypoint ConfigMap
configmap_changed="false"
if [[ -n "${custom_entrypoint}" ]]; then
  if [[ ! -f "${custom_entrypoint}" ]]; then
    echo "Error: Custom entrypoint file not found: ${custom_entrypoint}"
    exit 1
  fi
  echo "Creating ConfigMap '${CONFIGMAP_NAME}' from custom entrypoint: ${custom_entrypoint}"
  kubectl create configmap "${CONFIGMAP_NAME}" \
    --from-file=entrypoint.sh="${custom_entrypoint}" \
    -n "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f - | grep -q "configured\|created" && configmap_changed="true"
else
  # Clean up any previously created custom entrypoint ConfigMap
  if kubectl get configmap "${CONFIGMAP_NAME}" -n "${NAMESPACE}" &>/dev/null; then
    kubectl delete configmap "${CONFIGMAP_NAME}" -n "${NAMESPACE}"
    configmap_changed="true"
  fi
fi

# Clean up objects that an in-place upgrade would otherwise leave broken:
#   - the controller Deployment: its spec.selector gained labels in the chart
#     restructure, and selectors are immutable, so `kubectl apply` over an
#     existing controller fails ("field is immutable"). Delete and recreate it.
#   - the old monolithic node DaemonSet (now per-flavor csi-azurelustre-node-<flavor>)
#   - the un-prefixed RBAC role/binding (now fullname-prefixed csi-azurelustre-*)
kubectl delete -n "${NAMESPACE}" deployment csi-azurelustre-controller --ignore-not-found
kubectl delete -n "${NAMESPACE}" daemonset csi-azurelustre-node --ignore-not-found
kubectl delete clusterrolebinding azurelustre-csi-provisioner-binding --ignore-not-found
kubectl delete clusterrole azurelustre-external-provisioner-role --ignore-not-found
# Remove legacy secret RBAC (renamed without the -secret suffix after v0.4.0) so
# in-place upgrades revoke the unused secrets grants instead of leaving them behind.
kubectl delete clusterrole csi-azurelustre-controller-secret-role --ignore-not-found
kubectl delete clusterrolebinding csi-azurelustre-controller-secret-binding --ignore-not-found
kubectl delete clusterrole csi-azurelustre-node-secret-role --ignore-not-found
kubectl delete clusterrolebinding csi-azurelustre-node-secret-binding --ignore-not-found

apply_manifest "${repo}/azurelustrenodestatus-crd.yaml"
apply_manifest "${repo}/azurelustre-compatibility-policy.yaml"
apply_manifest "${repo}/rbac-csi-azurelustre-controller.yaml"
apply_manifest "${repo}/rbac-csi-azurelustre-node.yaml"
apply_manifest "${repo}/rbac-csi-azurelustre-status-controller.yaml"
apply_manifest "${repo}/csi-azurelustre-driver.yaml"
apply_manifest "${repo}/csi-azurelustre-controller.yaml"
apply_manifest "${repo}/csi-azurelustre-status-controller.yaml"
apply_manifest "${repo}/pdb-csi-azurelustre-controller.yaml"
apply_manifest "${repo}/pdb-csi-azurelustre-status-controller.yaml"
apply_manifest "${repo}/csi-azurelustre-node-jammy.yaml"
apply_manifest "${repo}/csi-azurelustre-node-noble.yaml"
apply_manifest "${repo}/csi-azurelustre-node-azurelinux3.yaml"

if [[ "${configmap_changed}" == "true" ]]; then
  echo "Custom entrypoint configuration updated. ConfigMap-only changes do not"
  echo "restart node pods; changed DaemonSet templates can trigger a rolling update."
fi

kubectl rollout status deployment csi-azurelustre-controller -n "${NAMESPACE}" --timeout=300s
kubectl rollout status deployment csi-azurelustre-status-controller -n "${NAMESPACE}" --timeout=300s
wait_for_node_daemonsets_ready 1800
echo 'Azure Lustre CSI driver desired state applied successfully.'
