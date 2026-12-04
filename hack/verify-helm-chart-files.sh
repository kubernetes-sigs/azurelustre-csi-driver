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
["deploy/client-upgrade-lease.yaml"]="templates/client-upgrade-lease.yaml"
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

# Templates that intentionally have NO deploy/ equivalent. These are Helm
# lifecycle hooks (helm.sh/hook) that only run inside `helm install/uninstall`;
# there is no meaningful `kubectl apply` static manifest for them, so they are
# exempt from the deploy<->charts mirror enforced by check_unlisted_files.
# Keyed by template basename.
declare -A CHART_ONLY_TEMPLATES=(
  ["predelete-guard-job.yaml"]=1
  ["predelete-guard-rbac.yaml"]=1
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
    # Helm-only lifecycle hooks have no deploy/ counterpart by design; skip them.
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

check_major_migration() {
  local chart="${DIFF_TEMP_DIR}/migration-chart" output from to expected
  cp -R "./charts/$1/azurelustre-csi-driver" "${chart}" || return 1
  # The release pipeline sets the chart version independently of appVersion.
  yq -i '.version = "1.0.0-rc.1" | .appVersion = "v0.7.0"' "${chart}/Chart.yaml" || return 1
  local render=(helm template migration "${chart}" --kube-version "${KUBE_VERSION}")
  "${render[@]}" >/dev/null || return 1
  if output=$("${render[@]}" --is-upgrade 2>&1) || [[ "${output}" != *"no cluster access"* ]]; then
    echo "Expected an offline upgrade to report the unavailable lookup: ${output}" >&2
    return 1
  fi
  # Helm adds the ownership annotations when it installs the rendered Deployment.
  local controller="${DIFF_TEMP_DIR}/installed-controller.yaml" override
  "${render[@]}" --show-only templates/controller-deployment.yaml --set-string csidriver.name=existing.csi.test |
    yq eval '.metadata.annotations."meta.helm.sh/release-name" = .metadata.labels."app.kubernetes.io/instance" |
      .metadata.annotations."meta.helm.sh/release-namespace" = .metadata.namespace | {"installedController": .}' - >"${controller}" || return 1
  cat >"${chart}/templates/migration-test.yaml" <<'EOF'
{{- include "azurelustre.checkCSIDriverRepair" (dict "root" . "controller" .Values.installedController) -}}
EOF
  local repair=("${render[@]}" --values "${controller}" --set-string csidriver.name=existing.csi.test)
  "${repair[@]}" >/dev/null || return 1
  while IFS='|' read -r override expected; do
    if output=$("${repair[@]}" --set-string "${override}" 2>&1) || [[ "${output}" != *"${expected}"* ]]; then
      echo "Expected CSIDriver repair with ${override} to stop with '${expected}': ${output}" >&2
      return 1
    fi
  done <<'EOF'
installedController.metadata.labels.helm\.sh/chart=azurelustre-csi-driver-0.7.0|clean driver migration
installedController.metadata.annotations.meta\.helm\.sh/release-name=other|not owned by Helm release
csidriver.name=another.csi.test|Keep csidriver.name unchanged
EOF
  # Exercise the decision on the exact metadata shape returned by Helm lookup,
  # without connecting the verifier to a cluster.
  cat >"${chart}/templates/migration-test.yaml" <<'EOF'
{{- $installed := dict "metadata" (dict "labels" (dict "helm.sh/chart" .Values.previousChart "app.kubernetes.io/version" "v9.0.0")) -}}
{{- include "azurelustre.checkReleaseMajor" (dict "chart" .Chart "installed" $installed) -}}
EOF
  while read -r from to expected; do
    yq -i ".version = \"${to}\"" "${chart}/Chart.yaml" || return 1
    if output=$("${render[@]}" --set-string "previousChart=${from}" 2>&1); then
      [[ "${expected}" == allow ]] && continue
    elif [[ "${expected}" != allow && "${output}" == *"${expected}"* ]]; then
      continue
    fi
    echo "Unexpected chart decision for ${from} -> ${to} (expected ${expected}): ${output}" >&2
    return 1
  done <<'EOF'
azurelustre-csi-driver-0.7.0 1.0.0-rc.1 clean driver migration
azurelustre-csi-driver-1.0.0-alpha.1 1.4.0 allow
azurelustre-csi-driver-1.0.0 1.0.1 allow
azurelustre-csi-driver-1.8.5_build.3 3.0.0 migration instructions for that release pair
azurelustre-csi-driver-2.0.1 1.9.9 migration instructions for that release pair
unrecognized 1.0.0 Cannot identify the installed chart
azurelustre-csi-driver-0.0.0 0.0.0 allow
azurelustre-csi-driver-1.0.0 0.0.0 migration instructions for that release pair
EOF
  echo "Chart major migration guard passed"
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

check_client_upgrade_lease_names() {
  local version=$1 release expected names flavor
  local -a flavors templates=(--show-only templates/client-upgrade-lease.yaml)
  read -r -a flavors <<<"${ALL_FLAVORS}"
  for flavor in "${flavors[@]}"; do
    templates+=(--show-only "templates/node-daemonset-${flavor}.yaml")
  done

  for release in lease-blue lease-green; do
    expected="${release}-azurelustre-csi-driver-client-upgrade"
    if ! names=$(helm template "${release}" "./charts/${version}/azurelustre-csi-driver" \
      --namespace lease-test --kube-version "${KUBE_VERSION}" "${templates[@]}" |
      yq eval -N '
        (select(.kind == "Lease" or .kind == "Role" or .kind == "RoleBinding") | .metadata.name),
        (select(.kind == "Role") | .rules[].resourceNames[]),
        (select(.kind == "RoleBinding") | .roleRef.name),
        (select(.kind == "DaemonSet") | .spec.template.spec.containers[] | select(.name == "azurelustre")
          | .env[] | select(.name == "AZURELUSTRE_CLIENT_UPGRADE_LEASE_NAME") | .value)' -); then
      echo "ERROR: could not render or inspect the client upgrade Lease for ${release}" >&2
      return 1
    fi
    if [[ $(sort -u <<<"${names}") != "${expected}" || $(wc -l <<<"${names}") -ne $((5 + ${#flavors[@]})) ]]; then
      printf 'ERROR: expected %s for the Lease, named RBAC and every node driver; got:\n%s\n' "${expected}" "${names}" >&2
      return 1
    fi
  done
  echo "Client upgrade Lease names and permissions match each Helm release"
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

check_cleanup_startup() {
  local version=$1 flavor manifest checks expected
  local rendered="${DIFF_TEMP_DIR}/cleanup-startup-chart.yaml"
  local deployed="${DIFF_TEMP_DIR}/cleanup-startup-deploy.yaml"
  local -a settings=()
  for flavor in ${ALL_FLAVORS}; do
    settings+=(--set-json "node.${flavor}.lustreClient.compatibleModuleVersions=[\"2.17.0_27_gone\",\"2.17.0_26_gtwo\"]")
  done
  helm template startup-test "./charts/${version}/azurelustre-csi-driver" \
    --kube-version "${KUBE_VERSION}" "${settings[@]}" >"${rendered}" || return 1
  yq eval '.' deploy/csi-azurelustre-node-*.yaml >"${deployed}" || return 1
  for manifest in "${rendered}" "${deployed}"; do
    expected=""
    if [[ "${manifest}" == "${rendered}" ]]; then expected="2.17.0_27_gone 2.17.0_26_gtwo"; fi
    # shellcheck disable=SC2016 # Dollar-prefixed variables are yq bindings.
    if ! checks=$(EXPECTED_COMPATIBLE="${expected}" yq eval -N '
      select(.kind == "DaemonSet") |
      .spec.template.spec as $pod |
      ($pod.initContainers[] | select(.name == "lustre-loader")) as $loader |
      ($pod.containers[] | select(.name == "azurelustre")) as $driver |
      ($loader.env + $driver.env) as $env |
      .metadata.name + ": " + ((
        ($loader.startupProbe.exec.command | join(" ")) == "/app/readinessProbe.sh --cleanup" and
        ($driver.readinessProbe.exec.command | join(" ")) == "/app/readinessProbe.sh --driver" and
        ($driver.startupProbe.exec.command | join(" ")) == "/app/azurelustreplugin --liveness-check --endpoint=$(CSI_ENDPOINT)" and
        ($driver.livenessProbe.exec.command | join(" ")) == "/app/azurelustreplugin --liveness-check --endpoint=$(CSI_ENDPOINT)" and
        $driver.startupProbe.httpGet == null and
        $driver.livenessProbe.httpGet == null and
        $driver.startupProbe.timeoutSeconds == 10 and
        $driver.livenessProbe.timeoutSeconds == 10 and
        ([$pod.volumes[] | select(.name == "startup-state-dir" and has("emptyDir") and .hostPath == null)] | length) == 1 and
        ([$loader.volumeMounts[] | select(.name == "startup-state-dir" and .mountPath == "/run/azurelustre-startup" and .readOnly == true)] | length) == 1 and
        ([$driver.volumeMounts[] | select(.name == "startup-state-dir" and .mountPath == "/run/azurelustre-startup" and .readOnly != true)] | length) == 1 and
        ([$env[] | select(.name == "AZURELUSTRE_NODE_STARTUP_DIR" and .value == "/run/azurelustre-startup")] | length) == 2 and
        ([$env[] | select(.name == "POD_UID" and .valueFrom.fieldRef.fieldPath == "metadata.uid")] | length) == 2 and
        ([$env[] | select(.name == "AZURELUSTRE_COMPATIBLE_CLIENTS" and .value == strenv(EXPECTED_COMPATIBLE))] | length) == 2
      ) | tostring)' "${manifest}"); then
      return 1
    fi
    if [[ $(grep -c ': true$' <<<"${checks}") -ne $(wc -w <<<"${ALL_FLAVORS}") ]] ||
       grep -qv ': true$' <<<"${checks}"; then
      printf 'ERROR: cleanup startup, private readiness, or compatibility wiring is invalid in %s:\n%s\n' "${manifest}" "${checks}" >&2
      return 1
    fi
  done
  echo "Cleanup startup and exact compatibility settings match all install paths"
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

  if ! check_cleanup_startup "${version}"; then
    issues_found=true
    failures+=("Cleanup startup wiring (version: ${version})")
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

  if ! check_client_upgrade_lease_names "${version}"; then
    issues_found=true
    failures+=("Release-scoped client upgrade Lease check (version: ${version})")
  fi

  if ! check_driver_identity "${version}"; then
    issues_found=true
    failures+=("Driver identity consistency check (version: ${version})")
  fi

  if ! check_major_migration "${version}"; then
    issues_found=true
    failures+=("Chart major migration check (version: ${version})")
  fi

  if ! check_conditional_blocks "${version}"; then
    issues_found=true
    failures+=("Conditional pod metadata check (version: ${version})")
  fi

  if ! check_workload_identity "${version}"; then
    issues_found=true
    failures+=("Workload identity configuration check (version: ${version})")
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
