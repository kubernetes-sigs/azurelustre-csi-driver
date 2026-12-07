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

# Namespace the driver is installed into. Defaults to kube-system to preserve
# historical behavior. Override (e.g. NAMESPACE=azurelustre-system) to install
# into a dedicated namespace; the manifests' hardcoded namespace is rewritten at
# apply time and the namespace is created if it does not already exist.
NAMESPACE="${NAMESPACE:-kube-system}"

function read_manifest {
  local src="$1"
  if [[ "${src}" == http* ]]; then
    curl -fsSL "${src}"
  else
    cat "${src}"
  fi
}

# Apply a manifest, rewriting its `namespace: kube-system` references to the
# configured NAMESPACE. Handles both local file paths and remote URLs.
function apply_manifest {
  read_manifest "$1" | sed "s/namespace: kube-system/namespace: ${NAMESPACE}/g" | kubectl apply -f -
}

function release_major {
  if [[ "$1" == latest ]]; then
    echo development
  elif [[ "$1" =~ ^v?(0|[1-9][0-9]*)\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$ ]]; then
    echo "${BASH_REMATCH[1]}"
  else
    echo "Cannot identify the manifest release (${1:-no version label}). Use the matching release installer; see docs/upgrade-csi-driver.md." >&2
    return 1
  fi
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
installed=$(kubectl get csidrivers.storage.k8s.io azurelustre.csi.azure.com --ignore-not-found \
  -o 'jsonpath={.metadata.name}{"|"}{.metadata.labels.app\.kubernetes\.io/version}{"|"}{.metadata.labels.helm\.sh/chart}{.metadata.annotations.meta\.helm\.sh/release-name}')
IFS='|' read -r existing_driver installed_version helm_owner <<<"${installed}"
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
if [[ -n "${helm_owner}" ]]; then
  echo "This driver is chart-managed. Upgrade the existing Helm release or AKS extension instead of applying static manifests." >&2
  exit 1
elif [[ -n "${existing_driver}" && -z "${existing_ns}" ]]; then
  echo "Error: CSIDriver azurelustre.csi.azure.com exists, but its install namespace cannot be determined." >&2
  echo "Inspect the existing install and remove any leftovers with uninstall-driver.sh before installing." >&2
  exit 1
fi

# Check the selected payload, not the installer checkout or the name of a
# branch/URL. Reuse these exact bytes when applying the cluster-scoped object.
driver_manifest=$(read_manifest "${repo}/csi-azurelustre-driver.yaml")
version_label='jsonpath={.metadata.labels.app\.kubernetes\.io/version}'
target_version=$(kubectl create --dry-run=client --validate=false -f - -o "${version_label}" <<<"${driver_manifest}")
target_major=$(release_major "${target_version}")
existing_workloads="${existing_ns}"
if [[ -z "${existing_workloads}" ]]; then
  # A named workload without labels or pods is not a fresh installation.
  existing_workloads=$(kubectl get deployment.apps/csi-azurelustre-controller \
    daemonset.apps/csi-azurelustre-node{,-jammy,-noble,-azurelinux3} -n "${NAMESPACE}" --ignore-not-found -o name)
fi
if [[ -n "${existing_workloads}" ]]; then
  installed_major=$(release_major "${installed_version}")
  if [[ "${installed_major}" != "${target_major}" ]]; then
    echo "Cannot change Azure Lustre CSI from ${installed_version} to ${target_version} in place. Keep the existing driver running and follow the migration instructions for that release pair in docs/upgrade-csi-driver.md." >&2
    if [[ "${installed_major}/${target_major}" == 0/1 ]]; then
      echo "0.x to 1.x requires a clean driver migration. Let the old driver finish unmounting first." >&2
    fi
    exit 1
  fi
fi

# Ensure the target namespace exists (kube-system always does; a custom
# namespace may not). Idempotent via server-side apply of a dry-run manifest.
if [[ "${NAMESPACE}" != "kube-system" ]]; then
  kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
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

apply_manifest "${repo}/rbac-csi-azurelustre-controller.yaml"
apply_manifest "${repo}/rbac-csi-azurelustre-node.yaml"
apply_manifest "${repo}/client-upgrade-lease.yaml"
kubectl apply -f - <<<"${driver_manifest}"
apply_manifest "${repo}/csi-azurelustre-controller.yaml"
apply_manifest "${repo}/pdb-csi-azurelustre-controller.yaml"
apply_manifest "${repo}/csi-azurelustre-node-jammy.yaml"
apply_manifest "${repo}/csi-azurelustre-node-noble.yaml"
apply_manifest "${repo}/csi-azurelustre-node-azurelinux3.yaml"

# Restart node DaemonSet pods only if the ConfigMap state changed.
# The custom entrypoint ConfigMap is only mounted into node DaemonSets,
# not the controller, so only node pods need restarting.
if [[ "${configmap_changed}" == "true" ]]; then
  echo "Custom entrypoint configuration changed, restarting node pods..."
  kubectl rollout restart daemonset csi-azurelustre-node-jammy -n "${NAMESPACE}"
  kubectl rollout restart daemonset csi-azurelustre-node-noble -n "${NAMESPACE}"
  kubectl rollout restart daemonset csi-azurelustre-node-azurelinux3 -n "${NAMESPACE}"
fi

kubectl rollout status deployment csi-azurelustre-controller -n "${NAMESPACE}" --timeout=300s
kubectl rollout status daemonset csi-azurelustre-node-jammy -n "${NAMESPACE}" --timeout=1800s
kubectl rollout status daemonset csi-azurelustre-node-noble -n "${NAMESPACE}" --timeout=1800s
kubectl rollout status daemonset csi-azurelustre-node-azurelinux3 -n "${NAMESPACE}" --timeout=1800s
echo 'Azure Lustre CSI driver installed successfully.'
