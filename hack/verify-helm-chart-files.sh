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

PKG_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "${PKG_ROOT}"

# This script verifies that the helm chart files in the charts/ directory
# are consistent with the Kubernetes deployment files in the deploy/ directory.
# It checks that for each deploy file, the corresponding helm chart template
# generates the same Kubernetes manifests when rendered with helm template.
# It also checks that there are no unlisted files between the two directories.
#
# The REPOSITORY environment variable can be set to specify the image repository
# to use when rendering the helm charts and normalizing deploy yaml comparisons.
# If not set, it defaults to the MCR production path.
#
# The COLOR environment variable can be set to control diff coloring.
# It defaults to "always".

# The MCR production image path used in deploy yamls
MCR_REPOSITORY="mcr.microsoft.com/oss/v2/kubernetes-csi/azurelustre-csi"
REPOSITORY=${REPOSITORY:-${MCR_REPOSITORY}}
COLOR=${COLOR:-always}
KUBE_VERSION="1.29.0"

# Temp directory for intermediate files during diff comparisons
DIFF_TEMP_DIR=$(mktemp -d)
trap 'rm -rf "${DIFF_TEMP_DIR}"' EXIT

HELM_BIN=$("${PKG_ROOT}/hack/ensure-helm.sh")
YQ_BIN=$("${PKG_ROOT}/hack/ensure-yq.sh")
HELM_DIR=$(dirname "${HELM_BIN}")
YQ_DIR=$(dirname "${YQ_BIN}")
export PATH="${HELM_DIR}:${YQ_DIR}:${PATH}"

# Map of deploy files to chart template files. Per-flavor node DaemonSet entries
# are derived from the Makefile's canonical flavor list (`make print-all-flavors`)
# so adding a new flavor in the Makefile automatically extends this check.
declare -A CHARTS_FOR_DEPLOY_FILE=(
["deploy/csi-azurelustre-controller.yaml"]="templates/controller-deployment.yaml"
["deploy/csi-azurelustre-driver.yaml"]="templates/csidriver.yaml"
["deploy/rbac-csi-azurelustre-controller.yaml"]="templates/controller-serviceaccount.yaml templates/controller-clusterrole.yaml templates/controller-clusterrolebinding.yaml"
["deploy/rbac-csi-azurelustre-node.yaml"]="templates/node-serviceaccount.yaml templates/node-clusterrole.yaml templates/node-clusterrolebinding.yaml"
["deploy/pdb-csi-azurelustre-controller.yaml"]="templates/controller-pdb.yaml"
)

# Populate per-flavor node DaemonSet entries from the Makefile flavor list.
ALL_FLAVORS=$(make -s print-all-flavors)
for flavor in ${ALL_FLAVORS}; do
  CHARTS_FOR_DEPLOY_FILE["deploy/csi-azurelustre-node-${flavor}.yaml"]="templates/node-daemonset-${flavor}.yaml"
done

# Templates that intentionally have NO deploy/ equivalent, exempt from the
# deploy<->charts mirror enforced by check_unlisted_files:
# - Helm lifecycle hooks (helm.sh/hook) that only run inside
#   `helm install/uninstall`; there is no meaningful `kubectl apply` static
#   manifest for them.
# - Optional extension-only Geneva logging resources, which require
#   logging.enabled and explicit public-cloud metadata, and the status
#   ConfigMap recording why requested telemetry stayed off.
# Keyed by template basename.
declare -A CHART_ONLY_TEMPLATES=(
  ["predelete-guard-job.yaml"]=1
  ["predelete-guard-rbac.yaml"]=1
  ["geneva-collector-configmap.yaml"]=1
  ["geneva-collector-daemonset.yaml"]=1
  ["geneva-mds-deployment.yaml"]=1
  ["geneva-mds-networkpolicy.yaml"]=1
  ["geneva-mds-rbac.yaml"]=1
  ["geneva-mds-service.yaml"]=1
  ["geneva-mds-serviceaccount.yaml"]=1
  ["geneva-priorityclass.yaml"]=1
  ["geneva-status-configmap.yaml"]=1
)

yq_format() {
  # Format yaml for diffing
  yq eval -o=props --properties-array-brackets '
    ... comments="" | # Remove comments from files
    del( # Helm-specific things can be ignored
        .metadata.labels.[
            "helm.sh/chart",
            "app.kubernetes.io/instance",
            "app.kubernetes.io/managed-by",
            "app.kubernetes.io/version"
        ],
        .spec.template.metadata.labels.[
            "app.kubernetes.io/instance",
            "app.kubernetes.io/managed-by",
            "app.kubernetes.io/version",
            "helm.sh/chart"
        ]
    ) |
    {(documentIndex | tostring): .} | # Split multi-doc yaml into separate documents
    style="" # Pretty print
    sort_keys(..) |
    (.. | select( (tag == "!!map" or tag =="!!seq") and length == 0)) = "" # This is necessary to detect empty maps and arrays
    ' "${1}"
}

check_unlisted_files() {
  # Check for files that aren't listed in the CHARTS_FOR_DEPLOY_FILE between deploy and charts
  local version=${1}
  local file_not_found=false
  local referenced_deploy_files referenced_charts_files all_deploy_files all_charts_files

  echo "== Checking for unlisted files between deploy and charts for version: ${version} =="

  referenced_deploy_files=$(printf "%s\n" "${!CHARTS_FOR_DEPLOY_FILE[@]}" | sort)
  referenced_charts_files=$(printf "%s\n" "${CHARTS_FOR_DEPLOY_FILE[@]}" | sort)
  all_deploy_files=$(ls deploy/*.yaml)
  all_charts_files=$(ls charts/"${version}"/azurelustre-csi-driver/templates/*.yaml)

  for file in ${all_deploy_files}; do
    # Check for all actual deploy files in charts references
    if ! grep -q -R -F "${file}" - <<<"${referenced_deploy_files}"; then
      echo "File ${file} missing from list of charts files!"
      file_not_found=true
    fi
  done
  for file in ${all_charts_files}; do
    # Chart-only templates have no deploy/ counterpart by design; skip them.
    if [[ -n "${CHART_ONLY_TEMPLATES[$(basename "${file}")]:-}" ]]; then
      continue
    fi
    # Check for all actual chart files in deploy references
    if ! grep -q -R -F "templates/$(basename "${file}")" - <<<"${referenced_charts_files}"; then
      echo "File ${file} missing from list of deploy files!"
      file_not_found=true
    fi
  done
  if [[ "${file_not_found}" == true ]]; then
    echo "Inconsistent chart and deploy files found!"
    echo
    return 1
  fi
  echo "No unlisted files found between deploy and charts for version: ${version}"
  echo
  return 0
}

helm_template() {
  # Generate yaml from helm templates matching specific deploy file
  local version=${1}
  local version_override=${VERSION_OVERRIDE:-${DRIVER_VERSION}}
  local deploy_file=${2}
  local repository=${REPOSITORY}
  local show_only=()
  for value in ${CHARTS_FOR_DEPLOY_FILE[${deploy_file}]}; do
    # Collect the templates that correspond to the deploy file
    show_only+=("--show-only" "${value}")
  done
  helm template \
    --kube-version "${KUBE_VERSION}" \
    --set "fullnameOverride=csi-azurelustre" \
    --set "image.repository=${repository}" \
    --set "image.tag=${version_override}" \
    --namespace kube-system \
    chart-test \
    "${show_only[@]}" \
    ./charts/"${version}"/azurelustre-csi-driver/
}

chart_mapping() {
  # Return list of chart file names by document index
  # Meant for display purposes
  local deploy_file=${1}
  IFS=" " read -r -a charts <<< "${CHARTS_FOR_DEPLOY_FILE[${deploy_file}]}"
  for index in "${!charts[@]}"; do
    echo
    echo -n "${index}: ${charts[${index}]}"
  done
  echo
}

pad_to_length() {
  # Pad string to length with spaces to align diff output
  local str=${1}
  local len=${2}
  printf "%-${len}s" "${str}"
}

diff_outputs() {
  # Show diff output between deploy file and generated chart template
  local version=${1}
  local deploy_file=${2}
  local color_match=$'\\(\x1b\\[[0-9;]*m\\)\\?' # Optionally match color codes at line start (ESC byte via $'...')
  local chart_list
  chart_list=$(chart_mapping "${deploy_file}")

  IFS=" " read -r -a charts_for_deploy_file <<< "${CHARTS_FOR_DEPLOY_FILE[${deploy_file}]}"

  local replacements=()
  for index in "${!charts_for_deploy_file[@]}"; do
    local max_length=${#deploy_file}
    local replacement=${charts_for_deploy_file[${index}]}
    if (( ${#replacement} > max_length )); then
      # Adjust padding length if replacement is longer than deploy file name
      max_length=${#replacement}
    fi
    replacement=$(pad_to_length "${replacement}" "${max_length}")
    # Replace start of chart diff line with chart file name
    replacements+=("-e" $"s|^${color_match}+${index}|\\1${replacement}: |")

    local deploy_file_replacement
    deploy_file_replacement=$(pad_to_length "${deploy_file}" "${max_length}")
    # Replace start of deploy diff line with deploy file name
    replacements+=("-e" $"s|^${color_match}-${index}|\\1${deploy_file_replacement}: |")
  done
  # Replace any remaining +{number} with deploy file name (extra documents in yaml beyond chart files)
  replacements+=("-e" $"s|^${color_match}-[0-9]\+|\\1${deploy_file}: |")

  # Generate formatted output for each side into temp files so we can
  # detect failures in helm_template or yq_format before diffing.
  # Without this, symmetric failures (e.g. yq broken on both sides)
  # produce two empty files and diff reports "no differences".
  local deploy_formatted="${DIFF_TEMP_DIR}/deploy.props"
  local chart_formatted="${DIFF_TEMP_DIR}/chart.props"

  if ! sed "s|${MCR_REPOSITORY}|${REPOSITORY}|g" "${deploy_file}" | yq_format - > "${deploy_formatted}"; then
    echo "ERROR: yq_format failed on deploy file ${deploy_file}"
    return 1
  fi
  if [[ ! -s "${deploy_formatted}" ]]; then
    echo "ERROR: yq_format produced empty output for deploy file ${deploy_file}"
    return 1
  fi

  if ! helm_template "${version}" "${deploy_file}" | yq_format - > "${chart_formatted}"; then
    echo "ERROR: helm_template or yq_format failed for chart version ${version}, deploy file ${deploy_file}"
    return 1
  fi
  if [[ ! -s "${chart_formatted}" ]]; then
    echo "ERROR: helm_template + yq_format produced empty output for ${deploy_file}"
    return 1
  fi

  if output=$(diff -L"Deploy file ${deploy_file}" -L"Charts:${chart_list}" --color="${COLOR}" -u --ignore-space-change "${deploy_formatted}" "${chart_formatted}"); then
    echo "No significant differences found"
    return 0
  else
    # Show diff with more readable file names
    sed "${replacements[@]}" <<<"${output}"
    return 1
  fi
}

check_file_diffs() {
  # Check for diffs between deploy files and generated chart templates
  local version=${1}
  local diff_issues=false
  local sorted_deploy_files
  sorted_deploy_files=$(printf "%s\n" "${!CHARTS_FOR_DEPLOY_FILE[@]}" | sort)

  echo "== Checking file differences between deploy and charts for version: ${version} =="
  for deploy_file in ${sorted_deploy_files}; do
    echo -n "Checking for differences between chart and deploy yaml for file: ${deploy_file}: "
    if ! diff_outputs  "${version}" "${deploy_file}"; then
      diff_issues=true
    fi
  done
  if [[ "${diff_issues}" == true ]]; then
    return 1
  fi
  return 0
}

check_node_template_consistency() {
  # Verify the per-flavor node DaemonSet templates share the same structure.
  # They are split from a single source per OS SKU, so after normalizing the
  # flavor token they must be byte-identical. Any remaining diff is real
  # structural drift (e.g. a feature added to one flavor's template but not
  # another's). Legitimate per-flavor *values* live in values.yaml, not in the
  # templates, so this has near-zero false-positive surface.
  local version=${1}
  local templates_dir="./charts/${version}/azurelustre-csi-driver/templates"
  local consistency_issues=false

  echo "== Checking node DaemonSet template consistency for version: ${version} =="

  # ALL_FLAVORS (the Makefile's canonical list) is the full required set. The
  # driver has shipped a distinct image per OS SKU since v0.4.0, so every
  # currently-supported flavor MUST have a matching node DaemonSet template --
  # a missing one is drift, not an optional case.
  local flavor
  for flavor in ${ALL_FLAVORS}; do
    if [[ ! -f "${templates_dir}/node-daemonset-${flavor}.yaml" ]]; then
      echo "ERROR: missing node DaemonSet template: node-daemonset-${flavor}.yaml"
      consistency_issues=true
    fi
  done
  if [[ "${consistency_issues}" == true ]]; then
    echo
    return 1
  fi

  # Build a sed program that collapses every known flavor token to a
  # placeholder so only structural differences survive the comparison.
  local flavor_sed=()
  for flavor in ${ALL_FLAVORS}; do
    flavor_sed+=("-e" "s/${flavor}/FLAVOR/g")
  done

  # Use the first flavor as the reference; every other flavor's template must
  # match it once the flavor token is normalized away.
  local flavors_arr
  read -r -a flavors_arr <<< "${ALL_FLAVORS}"
  local reference_flavor=${flavors_arr[0]}
  local reference_file="${DIFF_TEMP_DIR}/node-${reference_flavor}.normalized"
  sed "${flavor_sed[@]}" "${templates_dir}/node-daemonset-${reference_flavor}.yaml" > "${reference_file}"

  local output
  for flavor in "${flavors_arr[@]:1}"; do
    local normalized="${DIFF_TEMP_DIR}/node-${flavor}.normalized"
    sed "${flavor_sed[@]}" "${templates_dir}/node-daemonset-${flavor}.yaml" > "${normalized}"
    if ! output=$(diff -L"node-daemonset-${reference_flavor}.yaml (flavor-normalized)" \
                       -L"node-daemonset-${flavor}.yaml (flavor-normalized)" \
                       --color="${COLOR}" -u "${reference_file}" "${normalized}"); then
      echo "ERROR: node-daemonset-${flavor}.yaml differs in structure from node-daemonset-${reference_flavor}.yaml"
      echo "  (per-flavor values may differ, but structure must match; see diff below)"
      echo "${output}"
      consistency_issues=true
    fi
  done

  if [[ "${consistency_issues}" == true ]]; then
    echo
    return 1
  fi
  echo "Node DaemonSet templates are structurally consistent across flavors: ${ALL_FLAVORS}"
  echo
  return 0
}

check_source_version_metadata() {
  # Ev2 injects release metadata into a temporary copy before packaging.
  # Keep the canonical source chart version-neutral.
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local version_issues=false

  local chart_version
  chart_version=$(yq '.version' "${chart_dir}/Chart.yaml")
  local app_version
  app_version=$(yq '.appVersion' "${chart_dir}/Chart.yaml")
  local image_tag
  image_tag=$(yq '.image.tag' "${chart_dir}/values.yaml")

  echo "== Checking source version metadata for chart: ${version} =="
  echo "  Chart.yaml version: ${chart_version}"
  echo "  Chart.yaml appVersion: ${app_version}"
  echo "  values.yaml image.tag: ${image_tag}"

  if [[ "${chart_version}" != "0.0.0" ]]; then
    echo "ERROR: Source Chart.yaml version must be '0.0.0', got '${chart_version}'"
    version_issues=true
  fi

  if [[ "${app_version}" != "latest" ]]; then
    echo "ERROR: Source Chart.yaml appVersion must be 'latest', got '${app_version}'"
    version_issues=true
  fi

  if [[ "${image_tag}" != "latest" ]]; then
    echo "ERROR: Source values.yaml image.tag must be 'latest', got '${image_tag}'"
    version_issues=true
  fi

  # Check rendered app.kubernetes.io/version labels
  local rendered
  if ! rendered=$(helm template \
    --kube-version "${KUBE_VERSION}" \
    --set "fullnameOverride=csi-azurelustre" \
    --namespace kube-system \
    chart-test \
    "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed for chart version ${version}:"
    echo "${rendered}"
    echo
    return 1
  fi

  local found_versions
  found_versions=$(echo "${rendered}" | grep -oP 'app\.kubernetes\.io/version:\s*\K\S+' | tr -d '"' | sort -u)

  if [[ -z "${found_versions}" ]]; then
    echo "ERROR: No app.kubernetes.io/version labels found in rendered chart output"
    version_issues=true
  elif [[ $(echo "${found_versions}" | wc -l) -ne 1 ]]; then
    echo "ERROR: Multiple different app.kubernetes.io/version values found in rendered output:"
    echo "${found_versions}"
    version_issues=true
  elif [[ "${found_versions}" != "${app_version}" ]]; then
    echo "ERROR: Rendered app.kubernetes.io/version label '${found_versions}' does not match Chart.yaml appVersion '${app_version}'"
    version_issues=true
  fi

  if [[ "${version_issues}" == true ]]; then
    echo
    return 1
  fi

  echo "Source chart metadata is version-neutral"
  echo
  return 0
}

check_driver_identity_render() {
  local version=${1} case_name=${2} driver_name=${3}
  shift 3
  local rendered driver_object first_args guard_arg registrations sockets
  local flavors driver_args registration_paths socket_paths
  read -r -a flavors <<<"${ALL_FLAVORS}"

  if ! rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --namespace kube-system chart-identity \
    "./charts/${version}/azurelustre-csi-driver" "$@" 2>&1); then
    echo "ERROR: ${case_name}: helm template failed:"
    echo "${rendered}"
    return 1
  fi
  if ! driver_object=$(yq -r -N 'select(.kind == "CSIDriver") | .metadata.name' <<<"${rendered}") ||
     ! first_args=$(yq -r -N 'select(.kind == "Deployment" or .kind == "DaemonSet")
       | .spec.template.spec.containers[] | select(.name == "azurelustre") | .args[0]' <<<"${rendered}") ||
     ! guard_arg=$(yq -r -N 'select(.kind == "Job" and .metadata.labels."app.kubernetes.io/component" == "predelete-guard")
       | .spec.template.spec.containers[].args[] | select(test("^--drivername="))' <<<"${rendered}") ||
     ! registrations=$(yq -r -N 'select(.kind == "DaemonSet")
       | .spec.template.spec.containers[] | select(.name == "node-driver-registrar")
       | .env[] | select(.name == "DRIVER_REG_SOCK_PATH") | .value' <<<"${rendered}") ||
     ! sockets=$(yq -r -N 'select(.kind == "DaemonSet")
       | .spec.template.spec.volumes[] | select(.name == "socket-dir") | .hostPath.path' <<<"${rendered}"); then
    echo "ERROR: ${case_name}: could not inspect rendered driver identities"
    return 1
  fi

  mapfile -t driver_args <<<"${first_args}"
  mapfile -t registration_paths <<<"${registrations}"
  mapfile -t socket_paths <<<"${sockets}"
  if [[ "${driver_object}" != "${driver_name}" ||
        "${guard_arg}" != "--drivername=${driver_name}" ||
        "${#driver_args[@]}" -ne $((${#flavors[@]} + 1)) ||
        "${#registration_paths[@]}" -ne "${#flavors[@]}" ||
        "${#socket_paths[@]}" -ne "${#flavors[@]}" ]]; then
    echo "ERROR: ${case_name}: expected one CSIDriver/guard, one controller and every node flavor using ${driver_name}"
    printf 'CSIDriver=%s\nguard=%s\ndriver args=%s\nregistration paths=%s\nsocket paths=%s\n' \
      "${driver_object}" "${guard_arg}" "${first_args}" "${registrations}" "${sockets}"
    return 1
  fi
  local argument index
  for argument in "${driver_args[@]}"; do
    if [[ "${argument}" != "--drivername=${driver_name}" ]]; then
      echo "ERROR: ${case_name}: expected --drivername=${driver_name}, got ${argument}"
      return 1
    fi
  done
  for ((index = 0; index < ${#socket_paths[@]}; index++)); do
    if [[ "${socket_paths[index]}" != */plugins/"${driver_name}" ||
          "${registration_paths[index]}" != "${socket_paths[index]}/csi.sock" ]]; then
      echo "ERROR: ${case_name}: registration and socket paths disagree for ${driver_name}"
      printf 'registration=%s\nsocket=%s\n' "${registration_paths[index]}" "${socket_paths[index]}"
      return 1
    fi
  done
  echo "PASS: ${case_name}"
}

check_driver_identity() {
  local version=${1}
  local driver_name=test.csi.example.com
  local component flag arguments output
  echo "== Checking consistent driver identity for version: ${version} =="

  check_driver_identity_render "${version}" "default driver identity" azurelustre.csi.azure.com || return 1
  check_driver_identity_render "${version}" "configured driver identity" "${driver_name}" \
    --set-string "csidriver.name=${driver_name}" || return 1

  for component in controller node; do
    for flag in --drivername -drivername; do
      for arguments in "[\"${flag}=${driver_name}\"]" "[\"${flag}\",\"${driver_name}\"]"; do
        check_driver_identity_render "${version}" "matching ${component}.extraArgs ${arguments}" "${driver_name}" \
          --set-string "csidriver.name=${driver_name}" \
          --set-json "${component}.extraArgs=${arguments}" || return 1
      done
      for arguments in "[\"${flag}=other.csi.example.com\"]" "[\"${flag}\",\"other.csi.example.com\"]" "[\"${flag}\"]"; do
        if output=$(helm template --kube-version "${KUBE_VERSION}" \
          --namespace kube-system chart-identity "./charts/${version}/azurelustre-csi-driver" \
          --set-string "csidriver.name=${driver_name}" \
          --set-json "${component}.extraArgs=${arguments}" 2>&1); then
          echo "ERROR: conflicting/incomplete ${component}.extraArgs ${arguments} unexpectedly rendered"
          return 1
        fi
        if [[ "${output}" != *"drivername in ${component}.extraArgs must match csidriver.name"* ]]; then
          echo "ERROR: ${component}.extraArgs ${arguments} failed for an unexpected reason:"
          echo "${output}"
          return 1
        fi
        echo "PASS: rejected ${component}.extraArgs ${arguments}"
      done
    done
  done
}

check_conditional_blocks() {
  # podAnnotations, podLabels and imagePullSecrets are empty by default, so a
  # mis-indented `{{- with .Values.podAnnotations }}` block only breaks when the
  # value is set — invisible to helm lint and to the default-value diff in
  # check_file_diffs. Render once with them populated and confirm (a) the output
  # parses and (b) the injected keys land under spec.template.metadata for every
  # workload. imagePullSecrets lands on the ServiceAccount, so it is covered by
  # the parse step only, not the placement assertion.
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"

  echo "== Checking conditionally-rendered pod metadata for version: ${version} =="

  local rendered
  if ! rendered=$(helm template \
    --kube-version "${KUBE_VERSION}" \
    --set "fullnameOverride=csi-azurelustre" \
    --set "podAnnotations.probe=present" \
    --set "podLabels.probe=present" \
    --set "imagePullSecrets[0]=verify-pull-secret" \
    --namespace kube-system \
    chart-test \
    "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed with pod metadata populated:"
    echo "${rendered}"
    echo
    return 1
  fi

  # yq parses every document (failing on broken YAML) and prints the injected
  # key per workload; a leaked or mis-indented block yields MISSING.
  local probes
  if ! probes=$(printf '%s\n' "${rendered}" | yq eval \
    'select(.kind == "Deployment" or .kind == "DaemonSet")
       | .metadata.name
         + " annotation=" + (.spec.template.metadata.annotations.probe // "MISSING")
         + " label=" + (.spec.template.metadata.labels.probe // "MISSING")' - 2>&1); then
    echo "ERROR: rendered chart is not valid YAML with pod metadata populated:"
    echo "${probes}"
    echo
    return 1
  fi

  if grep -q 'MISSING' <<<"${probes}"; then
    echo "ERROR: podAnnotations/podLabels did not render under spec.template.metadata:"
    echo "${probes}"
    echo
    return 1
  fi

  echo "Conditional pod metadata renders correctly:"
  echo "${probes}"
  echo
  return 0
}

check_workload_identity() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local rendered pod_label client_id tenant_id sa_name token_creds

  echo "== Checking workload identity configuration for version: ${version} =="
  if ! rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --set "fullnameOverride=csi-azurelustre" \
    --set "IdentityClientId=test-client-id" --namespace kube-system \
    chart-test "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed with workload identity disabled:"
    echo "${rendered}"
    return 1
  fi
  if grep -q 'azure.workload.identity' <<<"${rendered}"; then
    echo "ERROR: workload identity metadata rendered while disabled"
    return 1
  fi
  token_creds=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "azurelustre") | .env[] | select(.name == "AZURE_TOKEN_CREDENTIALS") | .value' -)
  if [[ "${token_creds}" != "ManagedIdentityCredential" ]]; then
    echo "ERROR: controller must set the credential to managed identity while workload identity is disabled, got '${token_creds}'"
    return 1
  fi

  if rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --set "IsWorkloadIdentityEnabled=Enabled" \
    --namespace kube-system chart-test "${chart_dir}" 2>&1); then
    echo "ERROR: workload identity rendered without IdentityClientId"
    return 1
  fi
  if [[ "${rendered}" != *"IdentityClientId must be set"* ]]; then
    echo "ERROR: missing IdentityClientId produced an unexpected error:"
    echo "${rendered}"
    return 1
  fi

  # A near-miss value must be rejected at render time: anything but an exact
  # "Enabled" would otherwise skip both the label and the IdentityClientId guard.
  if rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --set "IsWorkloadIdentityEnabled=enabled" \
    --set "IdentityClientId=test-client-id" --namespace kube-system \
    chart-test "${chart_dir}" 2>&1); then
    echo "ERROR: invalid IsWorkloadIdentityEnabled value rendered successfully"
    return 1
  fi
  if [[ "${rendered}" != *"must be 'Enabled' or 'Disabled'"* ]]; then
    echo "ERROR: invalid IsWorkloadIdentityEnabled produced an unexpected error:"
    echo "${rendered}"
    return 1
  fi

  if ! rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --set "fullnameOverride=csi-azurelustre" \
    --set "IsWorkloadIdentityEnabled=Enabled" --set "IdentityClientId=test-client-id" \
    --set "IdentityTenantId=test-tenant-id" --namespace kube-system \
    chart-test "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed with workload identity enabled:"
    echo "${rendered}"
    return 1
  fi
  # The webhook injects AZURE_CLIENT_ID only for the SA the pod actually runs as,
  # so read the name off the Deployment rather than assuming the default.
  sa_name=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName' -)
  pod_label=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment") | .spec.template.metadata.labels."azure.workload.identity/use"' -)
  client_id=$(printf '%s\n' "${rendered}" | yq eval "select(.kind == \"ServiceAccount\" and .metadata.name == \"${sa_name}\") | .metadata.annotations.\"azure.workload.identity/client-id\"" -)
  tenant_id=$(printf '%s\n' "${rendered}" | yq eval "select(.kind == \"ServiceAccount\" and .metadata.name == \"${sa_name}\") | .metadata.annotations.\"azure.workload.identity/tenant-id\"" -)
  if [[ "${pod_label}" != "true" || "${client_id}" != "test-client-id" || "${tenant_id}" != "test-tenant-id" ]]; then
    echo "ERROR: workload identity metadata did not render correctly"
    printf 'pod label=%s, client ID=%s, tenant ID=%s\n' "${pod_label}" "${client_id}" "${tenant_id}"
    return 1
  fi

  token_creds=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment") | .spec.template.spec.containers[] | select(.name == "azurelustre") | .env[] | select(.name == "AZURE_TOKEN_CREDENTIALS") | .value' -)
  if [[ "${token_creds}" != "WorkloadIdentityCredential" ]]; then
    echo "ERROR: controller must set the credential to workload identity, got '${token_creds}'"
    return 1
  fi

  echo "Workload identity renders correctly (annotations land on ${sa_name})"
}

check_geneva_logging() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local values_file="${DIFF_TEMP_DIR}/geneva-values.yaml"
  local rendered_file="${DIFF_TEMP_DIR}/geneva-rendered.yaml"
  local metadata_error_file="${DIFF_TEMP_DIR}/geneva-metadata-error.txt"
  local namespace
  local collector_config service_name deployment_name forward_host
  local scenario release_name fullname_override long_release long_fullname
  local metadata_field cluster_resource_id extension_resource_id
  local expected_role identity_case identity_resource_id identity_extension_id expected_identity_role
  local cloud_setting dimension_override invalid_setting
  local package_dir="${DIFF_TEMP_DIR}/geneva-package"
  local baseline_file="${DIFF_TEMP_DIR}/geneva-baseline.yaml"
  local version_file="${DIFF_TEMP_DIR}/geneva-version.yaml"
  local changed_file="${DIFF_TEMP_DIR}/geneva-config-change.yaml"
  local base_checksum changed_checksum

  echo "== Checking opt-in Geneva configuration for version: ${version} =="

  # Render-only identity fixture; no credentials or live cluster are needed.
  cat > "${values_file}" <<'EOF'
fullnameOverride: geneva-chart-test
Azure:
  Cluster:
    Cloud: AZUREPUBLICCLOUD
    Region: westus
    ResourceId: /subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/test/providers/Microsoft.ContainerService/managedClusters/chart-test
  Extension:
    Name: geneva-test-extension
    ResourceId: /subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/test/providers/Microsoft.ContainerService/managedClusters/chart-test/providers/Microsoft.KubernetesConfiguration/extensions/geneva-test-extension
  Identity:
    isEnabled: true
    # Shape of the payload the extension manager injects: one unnamed container
    # with inline comments and no trailing newline.
    MSIAdapterYaml: |-
      - command:
          - /addon-token-adapter
        args:
          - --secret-namespace=kube-system          # Note that this must match consts.DefaultSecretNamespace in addon-token-reconciler
          - --secret-name=extensions-aad-msi-token  # Note that this must match consts.ExtensionManagerGenevaTokenSecretName in addon-token-reconciler
          - --token-server-listening-port=8888
          - --token-server-forwarding-port=8889
          - --ignore-aud-trailing-slash=true
        image: "example.invalid/addon-token-adapter:chart-test"
        imagePullPolicy: IfNotPresent
        livenessProbe:
          httpGet:
            path: /healthz
            port: 9999
        resources:
          limits:
            cpu: 100m
            memory: 100Mi
          requests:
            cpu: 20m
            memory: 50Mi
        securityContext:
          capabilities:
            drop:
            - ALL
            add:
            - NET_ADMIN
            - NET_RAW
logging:
  geneva:
    environment: fixture
    account: fixture
    namespace: fixture
    configVersion: "1.0"
EOF
  cluster_resource_id=$(yq eval '.Azure.Cluster.ResourceId' "${values_file}")
  extension_resource_id=$(yq eval '.Azure.Extension.ResourceId' "${values_file}")
  expected_role="${cluster_resource_id,,}"
  expected_role="${expected_role//\//_}"

  local managed="${DIFF_TEMP_DIR}/managed-${version}" platform="${DIFF_TEMP_DIR}/platform.yaml" profile expected
  cp -R "${chart_dir}" "${managed}"
  yq eval 'del(.logging)' "${values_file}" > "${platform}"
  for profile in test production; do
    printf '%s\n' "${profile}" > "${managed}/files/geneva-profile"
    if ! helm template chart-test "${managed}" -f "${platform}" > /dev/null; then
      echo "ERROR: the shipped ${profile} Geneva route must render"
      return 1
    fi
  done
  # Synthetic revisions keep the route checks independent of the approved values.
  printf 'test\n' > "${managed}/files/geneva-profile"
  yq eval -i '.routes.test.configVersion = "" | .routes.production.configVersion = "2.2"' "${managed}/files/geneva.yaml"
  if helm template chart-test "${managed}" -f "${platform}" > /dev/null 2> "${metadata_error_file}" ||
    ! grep -q 'approved GCS configVersion' "${metadata_error_file}"; then
    echo "ERROR: a test release must not fall back to the production revision"
    return 1
  fi
  yq eval -i '.routes.test.configVersion = "1.1"' "${managed}/files/geneva.yaml"
  for profile in test production; do
    printf '%s\n' "${profile}" > "${managed}/files/geneva-profile"
    expected="DiagnosticsProd/AZSCTestLogs/AZSCTestCSI/1.1"
    if [[ ${profile} == production ]]; then expected="DiagnosticsProd/AZSClogs/AZSCSILogs/2.2"; fi
    # shellcheck disable=SC2016 # $e belongs to yq's reduction, not the shell.
    if ! helm template chart-test "${managed}" -f "${platform}" > "${rendered_file}" ||
      ! EXPECTED="${expected}" yq eval --exit-status '
        select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
        | .spec.template.spec.containers[] | select(.name == "mdsd")
        | .env[] as $e ireduce ({}; .[$e.name] = $e.value)
        | [.MONITORING_GCS_ENVIRONMENT, .MONITORING_GCS_ACCOUNT, .MONITORING_GCS_NAMESPACE, .MONITORING_CONFIG_VERSION]
        | join("/") == strenv(EXPECTED)
      ' "${rendered_file}" > /dev/null; then
      echo "ERROR: incorrect managed ${profile} Geneva route"
      return 1
    fi
  done
  for invalid_setting in logging.geneva.account=other logging.geneva.source=other logging.geneva.image.tag=other logging.collector.image.repository=other; do
    if helm template chart-test "${managed}" -f "${platform}" --set-string "${invalid_setting}" > /dev/null 2> "${metadata_error_file}" ||
      ! grep -q 'fixed by the extension package' "${metadata_error_file}"; then
      echo "ERROR: managed package did not reject ${invalid_setting}"
      return 1
    fi
  done
  for cloud_setting in \
    logging.enabled=false Azure.Cluster.Cloud=AzureUSGovernmentCloud Azure.Cluster.Cloud=unknown Azure.Cluster.Cloud= \
    Azure=unknown Azure.Cluster=unknown 'Azure.Cluster=unknown,logging.enabled=false'; do
    if ! helm template chart-test "${managed}" -f "${platform}" --set-string "${cloud_setting}" > "${rendered_file}" ||
      ! grep -q '^# Source: .*/templates/controller-deployment.yaml' "${rendered_file}" ||
      ! grep -q '^# Source: .*/templates/node-daemonset-' "${rendered_file}" ||
      grep -q '^# Source: .*/templates/geneva-' "${rendered_file}"; then
      echo "ERROR: managed package must render CSI without Geneva for ${cloud_setting}"
      return 1
    fi
  done
  if ! helm template chart-test "${managed}" -f "${platform}" --set-string "Azure.Cluster.Cloud= azurepubliccloud " > "${rendered_file}" ||
    ! yq eval --exit-status '
      select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
      | .spec.template.spec.containers[] | select(.name == "mdsd")
      | .env[] | select(.name == "customEnvironment") | .value == "AzurePublicCloud"
    ' "${rendered_file}" > /dev/null; then
    echo "ERROR: managed Geneva must normalize the Azure public cloud name"
    return 1
  fi
  # helm upgrade --reuse-values renders with the previous release's chart defaults. Null
  # overrides reproduce an upgrade from a release whose chart had no logging defaults.
  if ! helm template chart-test "${managed}" -f "${platform}" --set logging=null > "${rendered_file}" ||
    grep -q '^# Source: .*/templates/geneva-' "${rendered_file}" ||
    ! grep -q '^# Source: .*/templates/node-daemonset-' "${rendered_file}"; then
    echo "ERROR: reused pre-Geneva values must leave packaged telemetry off without blocking CSI"
    return 1
  fi
  if helm template chart-test "${managed}" -f "${platform}" \
    --set logging.enabled=true,logging.geneva=null,logging.collector=null > /dev/null 2> "${metadata_error_file}" ||
    ! grep -Fq -- '--reset-then-reuse-values' "${metadata_error_file}"; then
    echo "ERROR: enabling Geneva over reused pre-Geneva values must fail with upgrade guidance"
    return 1
  fi

  for cloud_setting in \
    Azure.Cluster.Cloud=AZURECHINACLOUD Azure.Cluster.Cloud=AZUREUSGOVERNMENTCLOUD \
    Azure.Cluster.Cloud=unknown Azure.Cluster=unknown Azure=unknown \
    Azure.Cluster.Cloud= Azure.Cluster.Cloud=null Azure.Cluster=null Azure=null; do
    if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
      --set "logging.enabled=true" --set "${cloud_setting}" \
      --set-string "logging.geneva.account=" --set "logging.geneva.replicas=0" > "${rendered_file}"; then
      echo "ERROR: disabled cloud must not require telemetry metadata (${cloud_setting})"
      return 1
    fi
    if grep -q '^# Source: .*/templates/geneva-' "${rendered_file}"; then
      echo "ERROR: Geneva resources rendered for a disabled cloud (${cloud_setting})"
      return 1
    fi
  done
  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --set-string "logging.enabled=false" --set-string "Azure.Cluster.Cloud=AZUREPUBLICCLOUD" \
    > "${rendered_file}" \
    || grep -q '^# Source: .*/templates/geneva-' "${rendered_file}"; then
    echo "ERROR: string-valued logging.enabled=false must disable telemetry"
    return 1
  fi

  local -a enabled=(chart-test "${chart_dir}" --namespace azurelustre-system --values "${values_file}" --set logging.enabled=true)
  for invalid_setting in 'logging.geneva.source=*' 'logging.geneva.source=kube.raw' 'logging.geneva.environment=' 'logging.geneva.account= ' \
    'logging.geneva.namespace=' 'logging.geneva.configVersion=' 'logging.geneva.replicas=0' \
    'logging.enabled=ture' \
    'logging.geneva.region=eastus' 'logging.geneva.fluentForwardPort=65536' 'logging.geneva.fluentForwardPort=0' \
    'logging.geneva.fluentForwardPort=8888' 'logging.geneva.fluentForwardPort=8889' 'logging.geneva.fluentForwardPort=9999' \
    "logging.geneva.extensionResourceId=${extension_resource_id}-other" \
    "logging.geneva.extensionResourceId=${cluster_resource_id}-other/providers/Microsoft.KubernetesConfiguration/extensions/test"; do
    if helm template "${enabled[@]}" --set-string "${invalid_setting}" > "${rendered_file}" 2> "${metadata_error_file}" \
      || ! grep -Fq "${invalid_setting%%=*}" "${metadata_error_file}"; then
      echo "ERROR: expected field-specific rejection for ${invalid_setting}"
      cat "${metadata_error_file}"
      return 1
    fi
  done

  if ! helm template "${enabled[@]}" --kube-version 1.30.0 \
    --set-json 'controller.tolerations=[{"key":"custom-controller","operator":"Exists"}]' \
    --set-json 'node.tolerations=[{"key":"custom-node","operator":"Exists"}]' \
    --set-json 'logging.collector.tolerations=[{"key":"custom-node","operator":"Exists"},{"key":"extra","operator":"Exists"}]' \
    --set logging.geneva.replicas=2 --set logging.geneva.fluentForwardPort=18130 > "${rendered_file}"; then
    return 1
  fi
  if ! yq eval-all -o=json '[.]' "${rendered_file}" | python3 -c '
import json, math, re, sys
docs = [d for d in json.load(sys.stdin) if d]
def workload(kind, component):
    match, = (d for d in docs if d["kind"] == kind and
              d["metadata"]["labels"]["app.kubernetes.io/component"] == component)
    return match
mds = workload("Deployment", "geneva-mds")
collector = workload("DaemonSet", "geneva-collector")
policy = workload("NetworkPolicy", "geneva-mds")
assert sorted(t["key"] for t in collector["spec"]["template"]["spec"]["tolerations"]) == ["custom-controller", "custom-node", "extra"]
assert mds["spec"]["replicas"] == 2
for w in (collector, mds):
    pod = w["spec"]["template"]["spec"]
    assert all(v["emptyDir"].get("sizeLimit") for v in pod["volumes"] if "emptyDir" in v)
    for c in pod["containers"]:
        assert all(c["resources"][k]["ephemeral-storage"] for k in ("requests", "limits"))
mds_pod = mds["spec"]["template"]["spec"]
mdsd, = mds_pod["containers"]
assert mdsd["name"] == "mdsd"
drain = mdsd["lifecycle"]["preStop"]["sleep"]["seconds"]
assert drain == 180 and mds_pod["terminationGracePeriodSeconds"] == drain + 30
assert all(mdsd[probe]["terminationGracePeriodSeconds"] < drain for probe in ("startupProbe", "livenessProbe"))
assert mdsd["securityContext"] == {
    "runAsUser": 65532, "runAsGroup": 65532, "runAsNonRoot": True, "readOnlyRootFilesystem": True,
    "allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]},
}
# A pod-level identity would also apply to the root token-adapter sidecar.
assert mds["spec"]["template"]["spec"]["securityContext"] == {"seccompProfile": {"type": "RuntimeDefault"}}
mds_volumes = {v["name"]: v for v in mds["spec"]["template"]["spec"]["volumes"]}
assert all("emptyDir" in mds_volumes[m["name"]] and not m.get("readOnly") for m in mdsd["volumeMounts"])
assert {m["mountPath"] for m in mdsd["volumeMounts"]} == {
    "/var/run/mdsd", "/geneva/geneva_config", "/geneva/geneva_logs", "/var/opt/microsoft/linuxmonagent",
    "/tmp", "/opt/microsoft/azure-mdsd/bin/GcsConfig", "/etc/mdsd.d", "/etc/logrotate.d",
}
adapter, = mds_pod["initContainers"]
assert adapter["name"] == "addon-token-adapter" and adapter["restartPolicy"] == "Always"
assert adapter["command"] == ["/addon-token-adapter"]
assert adapter["args"][:2] == ["--secret-namespace=kube-system", "--secret-name=extensions-aad-msi-token"]
assert adapter["livenessProbe"]["httpGet"]["port"] == 9999
assert adapter["securityContext"]["capabilities"] == {"drop": ["ALL"], "add": ["NET_ADMIN", "NET_RAW"]}
spread, = mds["spec"]["template"]["spec"]["topologySpreadConstraints"]
assert spread["labelSelector"] == mds["spec"]["selector"] and spread["topologyKey"] == "kubernetes.io/hostname"
assert policy["metadata"]["namespace"] == collector["metadata"]["namespace"] == mds["metadata"]["namespace"]
assert policy["spec"]["policyTypes"] == ["Ingress"]
assert policy["spec"]["podSelector"] == mds["spec"]["selector"]
assert policy["spec"]["ingress"] == [{
    "from": [{"podSelector": collector["spec"]["selector"]}],
    "ports": [{"port": 18130, "protocol": "TCP"}],
}]
# Telemetry outranks default-priority pods but never preempts, and the
# collector skips the virtual nodes that the CSI node plugin skips.
priority = workload("PriorityClass", "geneva")
assert priority["metadata"]["name"] == "azurelustre-system.geneva-chart-test-geneva"
assert priority["value"] > 0 and priority["preemptionPolicy"] == "Never" and priority["globalDefault"] is False
assert {w["spec"]["template"]["spec"]["priorityClassName"] for w in (collector, mds)} == {priority["metadata"]["name"]}
node_terms = [e for d in docs if d["kind"] == "DaemonSet" and d["metadata"]["labels"]["app.kubernetes.io/component"] == "node"
              for t in d["spec"]["template"]["spec"]["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
              for e in t["matchExpressions"] if e["key"] == "type"]
assert len(node_terms) == 3 and all(t == node_terms[0] for t in node_terms)
assert collector["spec"]["template"]["spec"]["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"] == {
    "nodeSelectorTerms": [{"matchExpressions": [node_terms[0]]}]}
# Fluent Bit sizes are decimal; filesystem chunks hold at most 2,048,000 bytes.
config = workload("ConfigMap", "geneva-collector")["data"]["fluent-bit.conf"]
forward, = [s for s in config.split("[OUTPUT]")[1:] if re.search(r"(?m)^\s*Name\s+forward$", s)]
assert re.search(r"(?m)^\s*net\.keepalive\s+Off$", forward)
def setting(key):
    return re.search(rf"(?m)^\s*{re.escape(key)}\s+(\S+)$", config)[1]
def size(value):
    number, unit = re.fullmatch(r"(\d+)([KMG]i?)?", value).groups()
    return int(number) * {None: 1, "K": 10**3, "M": 10**6, "G": 10**9, "Ki": 2**10, "Mi": 2**20, "Gi": 2**30}[unit]
mdsd_env = {e["name"]: e.get("value") for e in mdsd["env"]}
threshold = int(mdsd_env["MDSD_BACKPRESSURE_MONITOR_MEMORY_THRESHOLD_IN_MB"])
assert 100 <= threshold < size(mdsd["resources"]["limits"]["memory"]) / 2**20
assert sum(size(v["emptyDir"]["sizeLimit"]) for v in mds_volumes.values()) < size(mdsd["resources"]["limits"]["ephemeral-storage"])
chunks_up = int(setting("storage.max_chunks_up")) * 2048000
tmp, = (v["emptyDir"] for v in collector["spec"]["template"]["spec"]["volumes"] if v["name"] == "tmp")
assert setting("storage.path").startswith("/tmp/") and setting("Emitter_Storage.type") == "filesystem"
# In-memory chunks must pause input before the emitter rejects records, and
# the queue must fit in the emptyDir so kubelet never evicts the collector.
assert chunks_up < size(setting("Emitter_Mem_Buf_Limit"))
assert size(setting("storage.total_limit_size")) + chunks_up < size(tmp["sizeLimit"])
assert not [d for d in docs if d["metadata"].get("labels", {}).get("app.kubernetes.io/component") == "geneva-status"]
# Helm 3 --wait readiness thresholds (pkg/kube/ready.go): telemetry needs no
# ready pods, while the CSI controller still needs every replica.
def scaled(value, total, round_up):
    if isinstance(value, int):
        return value
    share = int(value.rstrip("%")) * total / 100
    return math.ceil(share) if round_up else math.floor(share)
def deployment_ready_target(deployment, replicas):
    rolling = deployment["spec"].get("strategy", {}).get("rollingUpdate", {})
    surge = scaled(rolling.get("maxSurge", "25%"), replicas, True)
    unavailable = scaled(rolling.get("maxUnavailable", "25%"), replicas, False)
    return replicas - min(unavailable or int(surge == 0), replicas)
assert mds["spec"]["strategy"] == {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": "100%"}}
assert collector["spec"]["updateStrategy"] == {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": "100%"}}
for count in (1, 2, 3, 10):
    assert deployment_ready_target(mds, count) == 0
    assert count - scaled(collector["spec"]["updateStrategy"]["rollingUpdate"]["maxUnavailable"], count, True) == 0
controller = workload("Deployment", "controller")
assert deployment_ready_target(controller, controller["spec"]["replicas"]) == controller["spec"]["replicas"] > 0
'; then
    echo "ERROR: Geneva placement, priority, queue bounds, storage limits, MDSD hardening, MSI adapter splice, namespace-local Forward policy or non-blocking rollout mismatch"
    return 1
  fi

  # Node drains must not wait for replacement exporters at any replica count.
  # Kubernetes reserves PriorityClass names starting with "system-".
  if ! CHART="${chart_dir}" VALUES="${values_file}" python3 -c '
import json, os, subprocess
def render(namespace, *extra):
    out = subprocess.run(["helm", "template", "chart-test", os.environ["CHART"], "--namespace", namespace,
                          "--values", os.environ["VALUES"], "--set", "logging.enabled=true", *extra],
                         capture_output=True, text=True, check=True).stdout
    docs = json.loads(subprocess.run(["yq", "eval-all", "-o=json", "-I=0", "[.]"], input=out,
                                     capture_output=True, text=True, check=True).stdout)
    budget, = (d for d in docs if d and d["kind"] == "PodDisruptionBudget")
    assert budget["spec"]["selector"]["matchLabels"]["app.kubernetes.io/component"] == "controller"
    return {(d["kind"], d["metadata"]["labels"]["app.kubernetes.io/component"]): d for d in docs
            if d and d["metadata"].get("labels", {}).get("app.kubernetes.io/component", "").startswith("geneva")}
default = render("azurelustre-system")
assert default[("Deployment", "geneva-mds")]["spec"]["replicas"] == 2
single = render("azurelustre-system", "--kube-version", "1.29.0", "--set", "logging.geneva.replicas=1")
assert single[("Deployment", "geneva-mds")]["spec"]["replicas"] == 1
pod = single[("Deployment", "geneva-mds")]["spec"]["template"]["spec"]
assert "topologySpreadConstraints" not in pod
assert pod["containers"][0]["lifecycle"]["preStop"] == {"exec": {"command": ["/bin/sleep", "180"]}}
reserved = render("system-csi", "--set", "logging.geneva.replicas=3")
assert reserved[("Deployment", "geneva-mds")]["spec"]["replicas"] == 3
name = reserved[("PriorityClass", "geneva")]["metadata"]["name"]
assert name == "amlfs-system-csi.geneva-chart-test-geneva"
assert all(reserved[k]["spec"]["template"]["spec"]["priorityClassName"] == name
           for k in (("Deployment", "geneva-mds"), ("DaemonSet", "geneva-collector")))
'; then
    echo "ERROR: Geneva exporter replica count, controller-only disruption budget or reserved PriorityClass naming mismatch"
    return 1
  fi

  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --values "${values_file}" \
    --set "logging.geneva.replicas=0,logging.geneva.fluentForwardPort=9999" --set-string "logging.geneva.configVersion=" \
    > "${rendered_file}"; then
    echo "ERROR: default logging-disabled render failed"
    return 1
  fi
  if grep -q '^# Source: .*/templates/geneva-' "${rendered_file}"; then
    echo "ERROR: Geneva resources rendered while logging is disabled"
    return 1
  fi

  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --values "${values_file}" --set "logging.enabled=true" --set "rbac.create=false" \
    > "${rendered_file}"; then
    echo "ERROR: Geneva render failed with preprovisioned RBAC"
    return 1
  fi
  if ! yq eval-all --exit-status '
    [select(.apiVersion == "rbac.authorization.k8s.io/v1")] | length == 0
  ' "${rendered_file}" > /dev/null; then
    echo "ERROR: RBAC resources rendered with rbac.create=false"
    return 1
  fi
  if ! yq eval-all --exit-status '
    [select(.kind == "ServiceAccount"
      and (.metadata.labels."app.kubernetes.io/component" == "geneva-collector"
        or .metadata.labels."app.kubernetes.io/component" == "geneva-mds"))
      | .metadata.name]
    | sort | join(",") == "geneva-chart-test-geneva-collector,geneva-chart-test-geneva-mds"
  ' "${rendered_file}" > /dev/null; then
    echo "ERROR: Geneva ServiceAccounts must still render with preprovisioned RBAC"
    return 1
  fi

  # Missing or invalid platform-injected metadata must turn off only telemetry
  # and name the fields, in a fixed order, in the status ConfigMap.
  if ! CHART="${chart_dir}" VALUES="${values_file}" MANAGED="${managed}" PLATFORM="${platform}" \
    CLUSTER_ID="${cluster_resource_id}" python3 -c '
import json, os, subprocess, sys
cluster = os.environ["CLUSTER_ID"]
suffix = "/providers/Microsoft.KubernetesConfiguration/extensions/geneva-test-extension"
arc = cluster.replace("Microsoft.ContainerService/managedClusters", "Microsoft.Kubernetes/connectedClusters")
explicit = [os.environ["CHART"], "--values", os.environ["VALUES"], "--set", "logging.enabled=true"]
packaged = [os.environ["MANAGED"], "--values", os.environ["PLATFORM"]]
def strings(*settings):
    return [arg for setting in settings for arg in ("--set-string", setting)]
bad_adapter = "Azure.Identity.MSIAdapterYaml is invalid"
cases = [
    ("Azure.Cluster.Region is missing", packaged + strings("Azure.Cluster.Region=")),
    ("Azure.Cluster.Region is invalid", explicit + strings("Azure.Cluster.Region=west-us")),
    ("Azure.Cluster.ResourceId is missing", explicit + strings("Azure.Cluster.ResourceId=")),
    ("Azure.Cluster.ResourceId is invalid", explicit + strings("Azure.Cluster.ResourceId=/subscriptions/test")),
    ("Azure.Cluster.ResourceId is invalid", explicit + strings(f"Azure.Cluster.ResourceId={cluster}/invalid")),
    ("Azure.Cluster.ResourceId is invalid",
     explicit + strings(f"Azure.Cluster.ResourceId={arc}", f"Azure.Extension.ResourceId={arc}{suffix}")),
    ("Azure.Extension.ResourceId is missing", explicit + strings("Azure.Extension.ResourceId=")),
    ("Azure.Extension.ResourceId is missing", explicit + strings("Azure.Extension=not-a-map")),
    (None, explicit + strings("Azure.Extension=not-a-map", f"logging.geneva.extensionResourceId={cluster}{suffix}")),
    ("Azure.Extension.ResourceId is invalid", explicit + strings("Azure.Extension.ResourceId=friendly-name")),
    ("Azure.Extension.ResourceId is invalid", explicit + strings(f"Azure.Extension.ResourceId={cluster}-other{suffix}")),
    ("Azure.Extension.Name does not match Azure.Extension.ResourceId", explicit + strings("Azure.Extension.Name=other")),
    ("Azure.Identity.isEnabled is not true", explicit + strings("Azure.Identity.isEnabled=false")),
    ("Azure.Identity.Type is unsupported", explicit + strings("Azure.Identity.Type=SystemAssigned")),
    ("Azure.Identity.MSIAdapterYaml is missing", explicit + strings("Azure.Identity.MSIAdapterYaml=")),
    (bad_adapter, explicit + strings("Azure.Identity.MSIAdapterYaml=- image: a\n- image: b")),
    (bad_adapter, explicit + strings("Azure.Identity.MSIAdapterYaml=image: a")),
    (bad_adapter, explicit + strings("Azure.Identity.MSIAdapterYaml=- command: [x]")),
    (bad_adapter, explicit + strings("Azure.Identity.MSIAdapterYaml=- image: [")),
    (bad_adapter, explicit + ["--set-json", "Azure.Identity.MSIAdapterYaml=" + json.dumps([{"image": "a"}])]),
    (bad_adapter, packaged + strings("Azure.Identity.MSIAdapterYaml=- image: a\n  args: wrong-type")),
    (bad_adapter, explicit + strings("Azure.Identity.MSIAdapterYaml=- image: [a]")),
    (None, explicit + strings("Azure.Identity.MSIAdapterYaml=- image: a")),
    (None, packaged + strings("Azure.Identity.MSIAdapterYaml=- image: a\n  command: []\n  args: [\"123\"]")),
    ("Azure.Identity.isEnabled is not true; Azure.Identity.MSIAdapterYaml is missing",
     explicit + ["--set", "Azure.Identity=null"]),
    ("Azure.Cluster.Region is missing; Azure.Cluster.ResourceId is invalid; Azure.Identity.isEnabled is not true",
     explicit + strings("Azure.Cluster.Region=", "Azure.Cluster.ResourceId=/subscriptions/test", "Azure.Identity.isEnabled=false")),
    (None, explicit + strings("Azure.Identity.Type=AKSCreated")),
]
for invalid in ("command: /adapter", "command: [false]", "args: [123]", "args: null", "restartPolicy: Never",
                "livenessProbe: false", "resources: []", "securityContext: invalid", "imagePullPolicy: 1"):
    cases.append((bad_adapter, explicit + strings(f"Azure.Identity.MSIAdapterYaml=- image: a\n  {invalid}")))
failures = []
adapter = """- image: example.invalid/adapter
  args: ["--token-server-listening-port=18888", "--token-server-forwarding-port", "18889"]
  livenessProbe: {httpGet: {path: /healthz, port: 19999}}"""
for port in (18888, 18889, 19999):
    render = subprocess.run(["helm", "template", "chart-test", *packaged,
                             "--set-json", "Azure.Identity.MSIAdapterYaml=" + json.dumps(adapter),
                             "--set", f"logging.geneva.fluentForwardPort={port}"],
                            capture_output=True, text=True)
    if not render.returncode or "logging.geneva.fluentForwardPort" not in render.stderr:
        failures.append(f"expected rejection of injected adapter port {port}: {render.stderr.strip()}")
for reason, args in cases:
    render = subprocess.run(["helm", "template", "chart-test", *args, "--namespace", "azurelustre-system"],
                            capture_output=True, text=True)
    if render.returncode:
        failures.append(f"{reason}: render failed: {render.stderr.strip()}")
        continue
    sources = {line.split("/templates/")[-1] for line in render.stdout.splitlines() if line.startswith("# Source: ")}
    geneva = {source for source in sources if source.startswith("geneva-")}
    docs = json.loads(subprocess.run(["yq", "eval-all", "-o=json", "-I=0", "[.]"], input=render.stdout,
                                     capture_output=True, text=True, check=True).stdout)
    status = [(d["metadata"]["namespace"], d["data"]) for d in docs
              if d and d["metadata"]["name"] == "geneva-chart-test-telemetry-status"]
    csi = {"controller-deployment.yaml", "csidriver.yaml"} <= sources and any(
        source.startswith("node-daemonset-") for source in sources)
    if reason:
        healthy = geneva == {"geneva-status-configmap.yaml"} and status == [
            ("azurelustre-system", {"enabled": "false", "reason": reason})]
    else:
        healthy = "geneva-mds-deployment.yaml" in geneva and "geneva-status-configmap.yaml" not in geneva and not status
    if not (csi and healthy):
        failures.append(f"{reason}: rendered {sorted(geneva)} with status {status}")
if failures:
    sys.exit("\n".join(failures))
'; then
    echo "ERROR: Azure.* metadata problems must turn off only telemetry and record the exact reason"
    return 1
  fi

  for namespace in azurelustre-system azurelustre-system-another-installation; do
    if ! helm template chart-test "${chart_dir}" --namespace "${namespace}" \
      --values "${values_file}" --set "logging.enabled=true" > "${rendered_file}"; then
      echo "ERROR: Geneva render failed in ${namespace}"
      return 1
    fi

    # shellcheck disable=SC2016 # Kubernetes expands these literal env references, not this shell.
    if ! GENEVA_ROLE="${expected_role}" yq eval-all --exit-status '
      [select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
        | .spec.template.spec.containers[] | select(.name == "mdsd")
        | .env | map({"key": .name, "value": .}) | from_entries]
      | [
          (length == 1),
          (.[0].TENANT.value == "00000000-0000-0000-0000-000000000001"),
          (.[0].MONITORING_TENANT.value == .[0].TENANT.value),
          (.[0].ROLE.value == strenv(GENEVA_ROLE)),
          (.[0].MONITORING_ROLE.value == .[0].ROLE.value),
          (.[0].GENEVA_POD_NAMESPACE.valueFrom.fieldRef.fieldPath == "metadata.namespace"),
          (.[0].GENEVA_POD_NAME.valueFrom.fieldRef.fieldPath == "metadata.name"),
          (.[0].ROLEINSTANCE.value == "$(GENEVA_POD_NAMESPACE).$(GENEVA_POD_NAME)"),
          (.[0].MONITORING_ROLE_INSTANCE.value == "$(ROLEINSTANCE)")
        ] | all
    ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva identity must use subscription, underscore-separated cluster ID, and namespace-qualified exporter (${namespace})"
      return 1
    fi

    collector_config=$(yq eval 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .data."fluent-bit.conf"' "${rendered_file}")
    if [[ "$(awk '$1 == "Add" && $2 == "ClusterResourceId" { print $3 }' <<<"${collector_config}")" != "\"${cluster_resource_id}\"" \
      || "$(awk '$1 == "Add" && $2 == "ExtensionResourceId" { print $3 }' <<<"${collector_config}")" != "\"${extension_resource_id}\"" ]]; then
      echo "ERROR: Geneva records must contain the injected cluster and extension resource IDs (${namespace})"
      return 1
    fi
    for metadata_field in ClusterResourceId ExtensionResourceId Node NamespaceName PodName ContainerName; do
      if ! grep -Eq "^[[:space:]]*Allowlist_key[[:space:]]+${metadata_field}$" <<<"${collector_config}"; then
        echo "ERROR: Geneva payload allow-list is missing ${metadata_field} (${namespace})"
        return 1
      fi
    done

    if ! GENEVA_NAMESPACE="${namespace}" yq eval-all --exit-status '
      [select(.apiVersion == "rbac.authorization.k8s.io/v1"
        and .metadata.labels."app.kubernetes.io/component" == "geneva-collector")]
      | sort_by(.kind)
      | [
          (length == 2),
          (.[0].kind == "Role"),
          (.[0].metadata.name == "geneva-chart-test-geneva-collector"),
          (.[0].metadata.namespace == strenv(GENEVA_NAMESPACE)),
          (.[0].rules | length == 1),
          (.[0].rules[0] | keys | sort | join(",") == "apiGroups,resources,verbs"),
          (.[0].rules[0].apiGroups | length == 1),
          (.[0].rules[0].apiGroups[0] == ""),
          (.[0].rules[0].resources | join(",") == "pods"),
          (.[0].rules[0].verbs | sort | join(",") == "get,list,watch"),
          (.[1].kind == "RoleBinding"),
          (.[1].metadata.name == "geneva-chart-test-geneva-collector"),
          (.[1].metadata.namespace == strenv(GENEVA_NAMESPACE)),
          (.[1].roleRef.apiGroup == "rbac.authorization.k8s.io"),
          (.[1].roleRef.kind == "Role"),
          (.[1].roleRef.name == .[0].metadata.name),
          (.[1].subjects | length == 1),
          (.[1].subjects[0].kind == "ServiceAccount"),
          (.[1].subjects[0].name == "geneva-chart-test-geneva-collector"),
          (.[1].subjects[0].namespace == strenv(GENEVA_NAMESPACE))
        ] | all
    ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva collector RBAC must remain namespace-local pod reads (${namespace})"
      return 1
    fi

    if ! GENEVA_NAMESPACE="${namespace}" \
      GENEVA_TOKEN_RBAC_NAME="${namespace}.geneva-chart-test-geneva-token" \
      yq eval-all --exit-status '
        [select(.apiVersion == "rbac.authorization.k8s.io/v1"
          and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")]
        | sort_by(.kind)
        | [
            (length == 2),
            (.[0].kind == "ClusterRole"),
            (.[0].metadata.name == strenv(GENEVA_TOKEN_RBAC_NAME)),
            (.[0].metadata | has("namespace") | not),
            (.[0].aggregationRule == null),
            (.[0].rules | length == 1),
            (.[0].rules[0] | keys | sort | join(",") == "apiGroups,resourceNames,resources,verbs"),
            (.[0].rules[0].apiGroups | length == 1),
            (.[0].rules[0].apiGroups[0] == ""),
            (.[0].rules[0].resources | join(",") == "secrets"),
            (.[0].rules[0].resourceNames | join(",") == "extensions-aad-msi-token"),
            (.[0].rules[0].verbs | sort | join(",") == "get,watch"),
            (.[1].kind == "ClusterRoleBinding"),
            (.[1].metadata.name == strenv(GENEVA_TOKEN_RBAC_NAME)),
            (.[1].metadata | has("namespace") | not),
            (.[1].roleRef.apiGroup == "rbac.authorization.k8s.io"),
            (.[1].roleRef.kind == "ClusterRole"),
            (.[1].roleRef.name == .[0].metadata.name),
            (.[1].subjects | length == 1),
            (.[1].subjects[0].kind == "ServiceAccount"),
            (.[1].subjects[0].name == "geneva-chart-test-geneva-mds"),
            (.[1].subjects[0].namespace == strenv(GENEVA_NAMESPACE))
          ] | all
      ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva token RBAC must grant only named-Secret get/watch to MDSD with namespace-qualified names (${namespace})"
      return 1
    fi
  done

  local identity_group unicode_role="${expected_role/resourcegroups_test/resourcegroups_rg--}"
  for identity_case in canonicalized different-cluster parentheses unicode-upper unicode-lower unicode-other; do
    identity_resource_id="${cluster_resource_id^^}/"
    identity_extension_id="${extension_resource_id}"
    expected_identity_role="${expected_role}"
    if [[ "${identity_case}" != "canonicalized" ]]; then
      # UTF-8 escapes keep this script ASCII. Helm lowercases U+00D6 to U+00F6,
      # so both spellings share one hashed role; U+00FC must hash differently.
      case "${identity_case}" in
        parentheses) identity_group='sample(qa)' ;;
        unicode-upper) identity_group=$'rg-\xc3\x96' ;;
        unicode-lower) identity_group=$'rg-\xc3\xb6' ;;
        unicode-other) identity_group=$'rg-\xc3\xbc' ;;
        *) identity_group="" ;;
      esac
      if [[ -n "${identity_group}" ]]; then
        identity_resource_id=${cluster_resource_id/resourceGroups\/test/resourceGroups\/${identity_group}}
      else
        identity_resource_id="${cluster_resource_id}-other"
      fi
      identity_extension_id="${identity_resource_id}${extension_resource_id#"${cluster_resource_id}"}"
      case "${identity_case}" in
        unicode-upper | unicode-lower) expected_identity_role="${unicode_role}.096d56db52d4" ;;
        unicode-other) expected_identity_role="${unicode_role}.8d445e88442f" ;;
        *)
          expected_identity_role="${identity_resource_id,,}"
          expected_identity_role="${expected_identity_role//\//_}"
          ;;
      esac
    fi
    if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
      --values "${values_file}" --set "logging.enabled=true" \
      --set-string "Azure.Cluster.ResourceId=${identity_resource_id}" \
      --set-string "Azure.Extension.ResourceId=${identity_extension_id}" \
      --set-string "Azure.Extension.Name=" > "${rendered_file}"; then
      echo "ERROR: Geneva render failed for ${identity_case}"
      return 1
    fi
    if ! GENEVA_ROLE="${expected_identity_role}" GENEVA_RESOURCE_ID="${identity_resource_id}" \
      yq eval-all --exit-status '
      [select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
        | .spec.template.spec.containers[] | select(.name == "mdsd")
        | .env | map({"key": .name, "value": .}) | from_entries]
      | [
          (length == 1),
          (.[0].TENANT.value == "00000000-0000-0000-0000-000000000001"),
          (.[0].ROLE.value == strenv(GENEVA_ROLE)),
          (.[0].customResourceId.value == strenv(GENEVA_RESOURCE_ID))
        ] | all
    ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva cluster identity mismatch for ${identity_case}"
      return 1
    fi
    collector_config=$(yq eval 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .data."fluent-bit.conf"' "${rendered_file}")
    if [[ "$(awk '$1 == "Add" && $2 == "ClusterResourceId" { print $3 }' <<<"${collector_config}")" != "\"${identity_resource_id}\"" \
      || "$(awk '$1 == "Add" && $2 == "ExtensionResourceId" { print $3 }' <<<"${collector_config}")" != "\"${identity_extension_id}\"" ]]; then
      echo "ERROR: Role normalization must not alter record resource IDs (${identity_case})"
      return 1
    fi
  done

  for dimension_override in "logging.geneva.tenant=other-subscription" \
    "logging.geneva.role=${cluster_resource_id}" "logging.geneva.role=unqualified-role"; do
    if helm template chart-test "${chart_dir}" --namespace azurelustre-system \
      --values "${values_file}" --set "logging.enabled=true" \
      --set-string "${dimension_override}" \
      > "${rendered_file}" 2> "${metadata_error_file}"; then
      echo "ERROR: Geneva accepted an override of the required dimension mapping (${dimension_override})"
      return 1
    fi
    if ! grep -Fq "${dimension_override%%=*} must match" "${metadata_error_file}"; then
      echo "ERROR: Unexpected failure for a conflicting Geneva dimension:"
      cat "${metadata_error_file}"
      return 1
    fi
  done

  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --values "${values_file}" --set "logging.enabled=true" \
    --set-string "Azure.Extension.Name=" --set-string "Azure.Extension.ResourceId=" \
    --set-string "logging.geneva.tenant=00000000-0000-0000-0000-000000000001" \
    --set-string "logging.geneva.role=${expected_role}" \
    --set-string "logging.geneva.extensionResourceId=${extension_resource_id}" \
    > "${rendered_file}"; then
    echo "ERROR: Geneva rejected matching dimensions and an explicit extension ID"
    return 1
  fi
  if ! GENEVA_ROLE="${expected_role}" yq eval-all --exit-status '
    [select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
      | .spec.template.spec.containers[] | select(.name == "mdsd")
      | .env | map({"key": .name, "value": .}) | from_entries]
    | [
        (length == 1),
        (.[0].TENANT.value == "00000000-0000-0000-0000-000000000001"),
        (.[0].MONITORING_TENANT.value == .[0].TENANT.value),
        (.[0].ROLE.value == strenv(GENEVA_ROLE)),
        (.[0].MONITORING_ROLE.value == .[0].ROLE.value)
      ] | all
  ' "${rendered_file}" > /dev/null; then
    echo "ERROR: Explicit matching dimensions changed the Geneva identity"
    return 1
  fi
  collector_config=$(yq eval 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .data."fluent-bit.conf"' "${rendered_file}")
  if [[ "$(awk '$1 == "Add" && $2 == "ExtensionResourceId" { print $3 }' <<<"${collector_config}")" != "\"${extension_resource_id}\"" ]]; then
    echo "ERROR: Explicit Geneva extension resource ID override was not preserved"
    return 1
  fi

  # Dimension overrides differing only in case resolve to the canonical identity.
  identity_resource_id=${cluster_resource_id/00000000-0000-0000-0000-000000000001/0000000A-0000-0000-0000-00000000000B}
  expected_identity_role="${identity_resource_id,,}"
  expected_identity_role="${expected_identity_role//\//_}"
  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --values "${values_file}" --set "logging.enabled=true" \
    --set-string "Azure.Cluster.ResourceId=${identity_resource_id}" \
    --set-string "Azure.Extension.ResourceId=${identity_resource_id}${extension_resource_id#"${cluster_resource_id}"}" \
    --set-string "logging.geneva.tenant=0000000A-0000-0000-0000-00000000000B" \
    --set-string "logging.geneva.role=${identity_resource_id//\//_}" \
    > "${rendered_file}"; then
    echo "ERROR: Geneva rejected dimension overrides that differ only in case"
    return 1
  fi
  if ! GENEVA_ROLE="${expected_identity_role}" yq eval-all --exit-status '
    [select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds")
      | .spec.template.spec.containers[] | select(.name == "mdsd")
      | .env | map({"key": .name, "value": .}) | from_entries]
    | [
        (length == 1),
        (.[0].TENANT.value == "0000000a-0000-0000-0000-00000000000b"),
        (.[0].ROLE.value == strenv(GENEVA_ROLE))
      ] | all
  ' "${rendered_file}" > /dev/null; then
    echo "ERROR: Case-only Geneva dimension overrides must render the canonical lowercase identity"
    return 1
  fi

  printf -v long_release 'r%.0s' {1..53}
  printf -v long_fullname 'n%.0s' {1..63}
  local priority_class dns_subdomain='^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$'
  namespace=geneva-chart-namespace
  for scenario in standard truncation long-release long-fullname dotted-release numeric-release; do
    release_name=chart-test
    fullname_override=geneva-chart-test
    case "${scenario}" in
      standard) ;;
      truncation)
        release_name=azurelustre-extension
        fullname_override=""
        ;;
      long-release)
        release_name="${long_release}"
        fullname_override=""
        ;;
      long-fullname)
        fullname_override="${long_fullname}"
        ;;
      dotted-release)
        release_name=team.csi
        fullname_override=""
        ;;
      numeric-release)
        release_name=2csi
        fullname_override=""
        ;;
      *)
        echo "ERROR: Unknown Geneva naming scenario: ${scenario}"
        return 1
        ;;
    esac
    if ! helm template "${release_name}" "${chart_dir}" --namespace "${namespace}" \
      --values "${values_file}" --set "logging.enabled=true" --set-string "Azure.Cluster.Cloud=AzurePublicCloud" \
      --set-string "fullnameOverride=${fullname_override}" > "${rendered_file}"; then
      echo "ERROR: Geneva render failed for ${scenario}"
      return 1
    fi

    service_name=$(yq eval 'select(.kind == "Service" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds") | .metadata.name' "${rendered_file}")
    deployment_name=$(yq eval 'select(.kind == "Deployment" and .metadata.labels."app.kubernetes.io/component" == "geneva-mds") | .metadata.name' "${rendered_file}")
    collector_config=$(yq eval 'select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .data."fluent-bit.conf"' "${rendered_file}")
    forward_host=$(awk '$1 == "Host" { print $2 }' <<<"${collector_config}")
    if [[ ! "${service_name}" =~ ^[a-z][a-z0-9-]*$ || ${#service_name} -gt 63 \
      || "${service_name}" != *-geneva-mds \
      || "${deployment_name}" != "${service_name}" \
      || "${forward_host}" != "${service_name}.${namespace}.svc.cluster.local" ]]; then
      echo "ERROR: Geneva Service names and references must agree and fit in 63 characters (${scenario})"
      return 1
    fi
    if [[ "${scenario}" == "standard" && "${service_name}" != "geneva-chart-test-geneva-mds" ]]; then
      echo "ERROR: Existing short Geneva Service names must remain unchanged"
      return 1
    fi
    priority_class=$(yq eval 'select(.kind == "PriorityClass") | .metadata.name' "${rendered_file}")
    if [[ ! "${priority_class}" =~ ${dns_subdomain} || ${#priority_class} -gt 253 ]]; then
      echo "ERROR: Geneva PriorityClass name must be a DNS subdomain (${scenario})"
      return 1
    fi

    if ! python3 hack/verify-geneva-sources.py "${rendered_file}" "${scenario}"; then
      echo "ERROR: Geneva source selection failed (${scenario})"
      return 1
    fi
    if grep -Eq '^[[:space:]]*(Exclude_Path|Multiline|Parser_Firstline|Parsers_File)[[:space:]]' <<<"${collector_config}" \
      || ! grep -Eq '^[[:space:]]*Labels[[:space:]]+On$' <<<"${collector_config}" \
      || ! grep -Eq '^[[:space:]]*multiline\.parser[[:space:]]+cri$' <<<"${collector_config}" \
      || ! grep -Eq '^[[:space:]]*Offset_Key[[:space:]]+cri_offset$' <<<"${collector_config}" \
      || ! grep -Eq '^[[:space:]]*Merge_Log[[:space:]]+Off$' <<<"${collector_config}" \
      || ! grep -Eq '^[[:space:]]*DB[[:space:]]+/tmp/azurelustre-tail\.db$' <<<"${collector_config}"; then
      echo "ERROR: Geneva collector must retain scoped inputs, Kubernetes labels, CRI parsing, and tail checkpoints (${scenario})"
      return 1
    fi
    if ! yq eval-all --exit-status '
      [select(.kind == "DaemonSet"
        and .metadata.labels."app.kubernetes.io/component" == "geneva-collector")]
      | [
          (length == 1),
          ([.[0].spec.template.spec.volumes[]
            | select(.name == "tmp" and has("emptyDir"))] | length == 1),
          ([.[0].spec.template.spec.containers[] | select(.name == "fluent-bit")
            | .volumeMounts[]
            | select(.name == "tmp" and .mountPath == "/tmp" and .readOnly != true)]
            | length == 1)
        ] | all
    ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva tail checkpoints require a writable pod-lifetime emptyDir (${scenario})"
      return 1
    fi
  done

  mkdir "${package_dir}"
  if ! helm package "${chart_dir}" --version "0.0.0-geneva-checksum-test" \
    --destination "${package_dir}" > /dev/null \
    || ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
      --values "${values_file}" --set "logging.enabled=true" > "${baseline_file}" \
    || ! helm template chart-test "${package_dir}/azurelustre-csi-driver-0.0.0-geneva-checksum-test.tgz" \
      --namespace azurelustre-system --values "${values_file}" \
      --set "logging.enabled=true" > "${version_file}"; then
    echo "ERROR: Could not render the Geneva chart-version-only comparison"
    return 1
  fi
  for rendered_file in "${baseline_file}" "${version_file}"; do
    if ! yq eval-all --exit-status '
      [select(.metadata.labels."app.kubernetes.io/component" == "geneva-collector"
        or .metadata.labels."app.kubernetes.io/component" == "geneva-mds")]
      | [
          ([.[] | select(.kind == "DaemonSet" or .kind == "Deployment")] | length == 2),
          ([.[] | select(.metadata.annotations."helm.sh/hook" != null)] | length == 0)
        ] | all
    ' "${rendered_file}" > /dev/null; then
      echo "ERROR: Geneva must render ordinary collector/exporter workloads, not hooks"
      return 1
    fi
    yq eval '
      select(.kind == "ConfigMap" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector")
      | .data | sort_keys(..)
    ' "${rendered_file}" > "${rendered_file}.data"
    yq eval '
      select((.kind == "DaemonSet" or .kind == "Deployment")
        and (.metadata.labels."app.kubernetes.io/component" == "geneva-collector"
          or .metadata.labels."app.kubernetes.io/component" == "geneva-mds"))
      | .spec.template | sort_keys(..)
    ' "${rendered_file}" > "${rendered_file}.pods"
  done
  if ! cmp -s "${baseline_file}.data" "${version_file}.data" \
    || ! cmp -s "${baseline_file}.pods" "${version_file}.pods"; then
    echo "ERROR: A chart-version-only change must preserve Geneva configuration and Pod templates"
    return 1
  fi
  if ! helm template chart-test "${chart_dir}" --namespace azurelustre-system \
    --values "${values_file}" --set "logging.enabled=true" \
    --set "logging.geneva.source=checksum-change" > "${changed_file}"; then
    echo "ERROR: Could not render a genuine collector configuration change"
    return 1
  fi
  base_checksum=$(yq eval 'select(.kind == "DaemonSet" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .spec.template.metadata.annotations."checksum/config"' "${baseline_file}")
  changed_checksum=$(yq eval 'select(.kind == "DaemonSet" and .metadata.labels."app.kubernetes.io/component" == "geneva-collector") | .spec.template.metadata.annotations."checksum/config"' "${changed_file}")
  if [[ -z "${base_checksum}" || "${base_checksum}" == null || "${base_checksum}" == "${changed_checksum}" ]]; then
    echo "ERROR: A genuine collector configuration change must update its rollout checksum"
    return 1
  fi

  echo "Geneva cloud gates, identity, raw resource IDs, RBAC, checkpoints, and rollout stability render correctly"
}

check_helm_lint() {
  # Run `helm lint` on the chart source.  Lint is the most fundamental
  # source-side check — if it fails, the rendering/diff work below is
  # suspect anyway, so this runs first per chart.
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"

  echo "== Linting chart: ${version} =="
  if ! helm lint --kube-version "${KUBE_VERSION}" "${chart_dir}"; then
    echo
    return 1
  fi
  echo
  return 0
}

check_deploy_version_labels() {
  # Verify that app.kubernetes.io/version labels in deploy yamls match DRIVER_VERSION
  echo "== Checking deploy yaml version label consistency =="
  local deploy_issues=false

  local deploy_versions
  deploy_versions=$(grep -ohP 'app\.kubernetes\.io/version:\s*\K\S+' deploy/*.yaml | sort -u)

  if [[ -z "${deploy_versions}" ]]; then
    echo "Warning: No app.kubernetes.io/version labels found in deploy yamls"
    echo
    return 0
  fi

  if [[ $(echo "${deploy_versions}" | wc -l) -ne 1 ]]; then
    echo "ERROR: Multiple different app.kubernetes.io/version values found across deploy yamls:"
    echo "${deploy_versions}"
    deploy_issues=true
  elif [[ "${deploy_versions}" != "${DRIVER_VERSION}" ]]; then
    echo "ERROR: Deploy yaml app.kubernetes.io/version '${deploy_versions}' does not match image version '${DRIVER_VERSION}'"
    deploy_issues=true
  fi

  if [[ "${deploy_issues}" == true ]]; then
    echo
    return 1
  fi

  echo "Deploy yaml version labels consistent: ${deploy_versions}"
  echo
  return 0
}

check_service_account_names() {
  # Render WITHOUT fullnameOverride on purpose: the defaults are hardcoded
  # literals (the controller default is the AKS extension's fixed
  # federated-credential subject), so only a plain render distinguishes them
  # from the older "{{ fullname }}-*-sa" form.
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local rendered ctrl node

  echo "== Checking ServiceAccount names for version: ${version} =="

  rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --namespace kube-system chart-test "${chart_dir}")
  ctrl=$(yq eval 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  node=$(yq ea '[select(.kind == "DaemonSet") | .spec.template.spec.serviceAccountName] | unique | .[]' - <<<"${rendered}")
  if [[ "${ctrl}" != "csi-azurelustre-controller-sa" || "${node}" != "csi-azurelustre-node-sa" ]]; then
    echo "ERROR: default SA names wrong: controller='${ctrl}', node='${node}'"
    return 1
  fi

  # The names are fixed by design, so an attempted override must be ignored.
  rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --namespace kube-system chart-test "${chart_dir}" \
    --set "serviceAccount.controller.name=custom-controller-sa" \
    --set "serviceAccount.node.name=custom-node-sa")
  ctrl=$(yq eval 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  node=$(yq ea '[select(.kind == "DaemonSet") | .spec.template.spec.serviceAccountName] | unique | .[]' - <<<"${rendered}")
  if [[ "${ctrl}" != "csi-azurelustre-controller-sa" || "${node}" != "csi-azurelustre-node-sa" ]]; then
    echo "ERROR: SA names must not be overridable: controller='${ctrl}', node='${node}'"
    return 1
  fi

  echo "ServiceAccount names render correctly (fixed, not overridable)"
}

check_node_service_account_tokens() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local rendered="${DIFF_TEMP_DIR}/node-tokens-chart.yaml"
  local deployed="${DIFF_TEMP_DIR}/node-tokens-deploy.yaml"
  local flavor_count
  flavor_count=$(wc -w <<<"${ALL_FLAVORS}")

  echo "== Checking driver-only node ServiceAccount credentials for version: ${version} =="

  if ! helm template --kube-version "${KUBE_VERSION}" \
    --namespace token-test chart-test "${chart_dir}" > "${rendered}"; then
    return 1
  fi
  if ! yq eval '.' deploy/rbac-csi-azurelustre-node.yaml deploy/csi-azurelustre-node-*.yaml > "${deployed}"; then
    return 1
  fi

  local manifest checks sa_disabled
  for manifest in "${rendered}" "${deployed}"; do
    sa_disabled=$(yq eval 'select(.kind == "ServiceAccount" and .metadata.name == "csi-azurelustre-node-sa")
      | .automountServiceAccountToken == false' "${manifest}")
    if [[ "${sa_disabled}" != "true" ]]; then
      echo "ERROR: node ServiceAccount must disable token automount in ${manifest}"
      return 1
    fi

    # Preserve the in-cluster credential bundle and its rotation, without
    # exposing it to any sidecar or init container.
    # shellcheck disable=SC2016 # Dollar-prefixed variables belong to yq, not Bash.
    if ! checks=$(yq eval -N '
      select(.kind == "DaemonSet") |
      .spec.template.spec as $pod |
      [$pod.volumes[] | select(.name == "kube-api-access")] as $volumes |
      $volumes[0].projected.sources as $sources |
      .metadata.name + ": " + ((
        $pod.automountServiceAccountToken == false and
        ($volumes | length) == 1 and
        ([$pod.volumes[].projected.sources[]? | select(has("serviceAccountToken"))] | length) == 1 and
        ([$sources[]? | select(
          .serviceAccountToken.path == "token" and
          .serviceAccountToken.audience == null and
          .serviceAccountToken.expirationSeconds >= 600
        )] | length) == 1 and
        ([$sources[]? | select(.configMap.name == "kube-root-ca.crt") |
          .configMap.items[] | select(.key == "ca.crt" and .path == "ca.crt")] | length) == 1 and
        ([$sources[]?.downwardAPI.items[]? |
          select(.path == "namespace" and .fieldRef.fieldPath == "metadata.namespace")] | length) == 1 and
        ([$pod.containers[] | select(.name == "azurelustre") | .volumeMounts[] |
          select(.name == "kube-api-access" and
            .mountPath == "/var/run/secrets/kubernetes.io/serviceaccount" and
            .readOnly == true and .subPath == null and .subPathExpr == null)] | length) == 1 and
        ([$pod.containers[] | select(.name != "azurelustre") | .volumeMounts[]? |
          select(.name == "kube-api-access")] | length) == 0 and
        ([$pod.initContainers[]?.volumeMounts[]? |
          select(.name == "kube-api-access")] | length) == 0
      ) | tostring)' "${manifest}"); then
      echo "ERROR: could not inspect node credentials in ${manifest}"
      return 1
    fi
    if [[ $(grep -c ': true$' <<<"${checks}") -ne "${flavor_count}" ]] || grep -qv ': true$' <<<"${checks}"; then
      echo "ERROR: node credentials must be projected only into the driver in ${manifest}:"
      echo "${checks}"
      return 1
    fi
  done

  echo "Node credentials are driver-only in every chart and deploy flavor"
}

check_chart_source_layout() {
  local layout_issues=false
  local packaged_charts unexpected_dirs

  echo "== Checking chart source layout =="

  if [[ -e charts/index.yaml ]]; then
    echo "ERROR: charts/index.yaml is not used for OCI distribution"
    layout_issues=true
  fi

  if ! packaged_charts=$(find charts -type f -name '*.tgz' -print); then
    echo "ERROR: Could not inspect packaged charts" >&2
    return 1
  fi
  if [[ -n "${packaged_charts}" ]]; then
    echo "ERROR: Packaged charts must not be committed:"
    printf '%s\n' "${packaged_charts}"
    layout_issues=true
  fi

  if ! unexpected_dirs=$(find charts -mindepth 1 -maxdepth 1 -type d ! -name latest -print); then
    echo "ERROR: Could not inspect chart source directories" >&2
    return 1
  fi
  if [[ -n "${unexpected_dirs}" ]]; then
    echo "ERROR: Only charts/latest may contain chart source:"
    printf '%s\n' "${unexpected_dirs}"
    layout_issues=true
  fi

  if [[ ! -d charts/latest/azurelustre-csi-driver ]]; then
    echo "ERROR: Canonical chart source is missing from charts/latest/azurelustre-csi-driver"
    layout_issues=true
  fi

  if [[ "${layout_issues}" == true ]]; then
    echo
    return 1
  fi

  echo "Chart layout contains one unpackaged canonical source chart"
  echo
}

echo "Verifying helm chart files against deploy yamls ..."

issues_found=false
failures=()

if ! check_chart_source_layout; then
  issues_found=true
  failures+=("Chart source layout check")
fi

# Get expected image version from deploy files
DRIVER_VERSION=$(grep -ohP "image:.*azurelustre-csi:\K[^-]*" deploy/*.yaml | sort -u)
if [[ $(echo "${DRIVER_VERSION}" | wc -l) -ne 1 ]]; then
  echo "Failed to get expected image version from deploy files! Found versions:"
  echo "${DRIVER_VERSION}"
  exit 1
fi
echo "Using expected driver version: ${DRIVER_VERSION}"

if ! check_deploy_version_labels; then
  issues_found=true
  failures+=("Deploy yaml version label check")
fi

version=latest
echo
echo "=== Checking version: ${version} ==="

if ! check_helm_lint "${version}"; then
  issues_found=true
  failures+=("Helm lint (version: ${version})")
else
  if ! check_unlisted_files "${version}"; then
    issues_found=true
    failures+=("Unlisted files check (version: ${version})")
  fi

  if ! check_file_diffs "${version}"; then
    issues_found=true
    failures+=("File diff check (version: ${version})")
  fi

  if ! check_node_template_consistency "${version}"; then
    issues_found=true
    failures+=("Node template consistency check (version: ${version})")
  fi

  if ! check_source_version_metadata "${version}"; then
    issues_found=true
    failures+=("Source version metadata check (version: ${version})")
  fi

  if ! check_service_account_names "${version}"; then
    issues_found=true
    failures+=("ServiceAccount name check (version: ${version})")
  fi

  if ! check_node_service_account_tokens "${version}"; then
    issues_found=true
    failures+=("Driver-only node ServiceAccount credentials check (version: ${version})")
  fi

  if ! check_driver_identity "${version}"; then
    issues_found=true
    failures+=("Driver identity consistency check (version: ${version})")
  fi

  if ! check_conditional_blocks "${version}"; then
    issues_found=true
    failures+=("Conditional pod metadata check (version: ${version})")
  fi

  if ! check_workload_identity "${version}"; then
    issues_found=true
    failures+=("Workload identity configuration check (version: ${version})")
  fi

  if ! check_geneva_logging "${version}"; then
    issues_found=true
    failures+=("Geneva configuration check (version: ${version})")
  fi
fi

echo

if [[ "${issues_found}" == true ]]; then
  echo "==== FAILURE SUMMARY ===="
  printf '  - %s\n' "${failures[@]}"
  echo "========================="
  echo "Helm chart verification failed!"
  exit 1
else
  echo "Helm chart verification succeeded!"
  echo
fi
