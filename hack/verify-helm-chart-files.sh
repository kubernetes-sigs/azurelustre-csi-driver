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

# Keep verifier intermediates in the checkout, not a shared system directory.
DIFF_TEMP_DIR="$(pwd)/_output/helm-chart-files-$$"
mkdir -p "${DIFF_TEMP_DIR}"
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
["deploy/azurelustre-compatibility-policy.yaml"]="templates/compatibility-policy-configmap.yaml"
["deploy/azurelustrenodestatus-crd.yaml"]="crds/azurelustrenodestatuses.yaml"
["deploy/csi-azurelustre-controller.yaml"]="templates/controller-deployment.yaml"
["deploy/csi-azurelustre-status-controller.yaml"]="templates/status-controller-deployment.yaml"
["deploy/namespace-csi-azurelustre-status-controller.yaml"]="templates/status-controller-namespace.yaml"
["deploy/namespace-csi-azurelustre-node-facts.yaml"]="templates/node-fact-namespace.yaml"
["deploy/csi-azurelustre-driver.yaml"]="templates/csidriver.yaml"
["deploy/rbac-csi-azurelustre-controller.yaml"]="templates/controller-serviceaccount.yaml templates/controller-clusterrole.yaml templates/controller-clusterrolebinding.yaml"
["deploy/rbac-csi-azurelustre-node.yaml"]="templates/node-serviceaccount.yaml templates/node-clusterrole.yaml templates/node-clusterrolebinding.yaml templates/node-status-role.yaml templates/node-status-rolebinding.yaml"
["deploy/rbac-csi-azurelustre-status-controller.yaml"]="templates/status-controller-rbac.yaml"
["deploy/pdb-csi-azurelustre-controller.yaml"]="templates/controller-pdb.yaml"
["deploy/pdb-csi-azurelustre-status-controller.yaml"]="templates/status-controller-pdb.yaml"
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
  all_charts_files=$(find "charts/${version}/azurelustre-csi-driver/templates" \
    "charts/${version}/azurelustre-csi-driver/crds" -maxdepth 1 -type f -name '*.yaml' | sort)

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
    local relative_file=${file#charts/"${version}"/azurelustre-csi-driver/}
    if ! grep -q -R -F "${relative_file}" - <<<"${referenced_charts_files}"; then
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
    --include-crds \
    --set "fullnameOverride=csi-azurelustre" \
    --set "image.repository=${repository}" \
    --set "image.tag=${version_override}" \
    --namespace kube-system \
    azurelustre \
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

check_node_rollout_safety() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local rendered
  local rollout_issues=false

  echo "== Checking node DaemonSet rollout safety for version: ${version} =="

  if ! rendered=$(helm template \
    --set "fullnameOverride=csi-azurelustre" \
    --namespace kube-system \
    chart-test \
    "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed while checking node rollout safety:"
    echo "${rendered}"
    echo
    return 1
  fi

  local node_count expected_count
  node_count=$(printf '%s\n' "${rendered}" | yq eval \
    'select(.kind == "DaemonSet" and .metadata.labels.app == "csi-azurelustre-node") | .metadata.name' - |
    sed '/^---$/d' | wc -l)
  expected_count=$(wc -w <<<"${ALL_FLAVORS}")
  if [[ "${node_count}" -ne "${expected_count}" ]]; then
    echo "ERROR: expected ${expected_count} node DaemonSets, found ${node_count}"
    rollout_issues=true
  fi

  local unsafe_strategy
  unsafe_strategy=$(printf '%s\n' "${rendered}" | yq eval \
    'select(.kind == "DaemonSet" and .metadata.labels.app == "csi-azurelustre-node")
      | select(.spec.updateStrategy.type != "RollingUpdate" or .spec.updateStrategy.rollingUpdate.maxUnavailable != "10%")
      | .metadata.name' - | sed '/^---$/d')
  if [[ -n "${unsafe_strategy}" ]]; then
    echo "ERROR: node DaemonSets must default to RollingUpdate with maxUnavailable=10%:"
    echo "${unsafe_strategy}"
    rollout_issues=true
  fi

  local unstable_labels
  unstable_labels=$(printf '%s\n' "${rendered}" | yq eval \
    'select(.kind == "DaemonSet" and .metadata.labels.app == "csi-azurelustre-node")
      | select(
          .spec.template.metadata.labels."app.kubernetes.io/version" != null or
          .spec.template.metadata.labels."helm.sh/chart" != null
        )
      | .metadata.name' - | sed '/^---$/d')
  if [[ -n "${unstable_labels}" ]]; then
    echo "ERROR: chart/app version labels must not create node pod-template revisions:"
    echo "${unstable_labels}"
    rollout_issues=true
  fi

  local rolling_rendered rolling_issues budget_case expected_budget
  local -a budget_overrides
  for budget_case in structured legacy-count legacy-percentage structured-precedence; do
    case "${budget_case}" in
      structured)
        expected_budget=1
        budget_overrides=(--set "node.updateStrategy.rollingUpdate.maxUnavailable=1")
        ;;
      legacy-count)
        expected_budget=1
        budget_overrides=(--set "node.updateStrategy.maxUnavailable=1")
        ;;
      legacy-percentage)
        expected_budget="25%"
        budget_overrides=(--set "node.updateStrategy.maxUnavailable=25%")
        ;;
      structured-precedence)
        expected_budget=2
        budget_overrides=(--set "node.updateStrategy.maxUnavailable=1"
          --set "node.updateStrategy.rollingUpdate.maxUnavailable=2")
        ;;
      *)
        echo "ERROR: unknown rolling-update budget case: ${budget_case}"
        return 1
        ;;
    esac
    if ! rolling_rendered=$(helm template \
      --set "fullnameOverride=csi-azurelustre" \
      "${budget_overrides[@]}" \
      --namespace kube-system \
      chart-test \
      "${chart_dir}" 2>&1); then
      echo "ERROR: helm template failed for the rolling-update budget override (${budget_case}):"
      echo "${rolling_rendered}"
      echo
      return 1
    fi

    rolling_issues=$(printf '%s\n' "${rolling_rendered}" | EXPECTED_BUDGET="${expected_budget}" yq eval \
      'select(.kind == "DaemonSet" and .metadata.labels.app == "csi-azurelustre-node")
        | select(
            .spec.updateStrategy.type != "RollingUpdate" or
            .spec.updateStrategy.rollingUpdate.maxUnavailable != env(EXPECTED_BUDGET)
          )
        | .metadata.name' - | sed '/^---$/d')
    if [[ -n "${rolling_issues}" ]]; then
      echo "ERROR: rolling-update budget override (${budget_case}) did not render as requested:"
      echo "${rolling_issues}"
      rollout_issues=true
    fi
  done

  local ondelete_rendered ondelete_issues
  if ! ondelete_rendered=$(helm template \
    --set "fullnameOverride=csi-azurelustre" \
    --set "node.updateStrategy.type=OnDelete" \
    --namespace kube-system chart-test "${chart_dir}" 2>&1); then
    echo "ERROR: helm template failed for explicit OnDelete staging: ${ondelete_rendered}"
    return 1
  fi
  ondelete_issues=$(printf '%s\n' "${ondelete_rendered}" | yq eval '
    select(.kind == "DaemonSet" and .metadata.labels.app == "csi-azurelustre-node")
    | select(.spec.updateStrategy.type != "OnDelete" or .spec.updateStrategy.rollingUpdate != null)
    | .metadata.name' - | sed '/^---$/d')
  if [[ -n "${ondelete_issues}" ]]; then
    echo "ERROR: explicit OnDelete staging must omit rollingUpdate settings:"
    echo "${ondelete_issues}"
    rollout_issues=true
  fi
  if [[ "$(printf '%s\n' "${rendered}" | yq 'select(.kind == "DaemonSet") | .spec.template' -)" != \
    "$(printf '%s\n' "${ondelete_rendered}" | yq 'select(.kind == "DaemonSet") | .spec.template' -)" ]]; then
    echo "ERROR: choosing OnDelete must not change the desired node pod templates"
    rollout_issues=true
  fi

  local startup_issues legacy_rendered
  # shellcheck disable=SC2016 # Dollar-prefixed names belong to yq, not Bash.
  startup_issues=$(printf '%s\n' "${rendered}" | yq eval '
    select(.kind == "DaemonSet") |
    .spec.template.spec.initContainers[0] as $loader |
    (.spec.template.spec.containers[] | select(.name == "azurelustre")) as $driver |
    select(
      $loader.restartPolicy != "Always" or $loader.startupProbe != null or
      $loader.livenessProbe.exec.command[0] != "/app/startupState.sh" or
      $loader.readinessProbe.exec.command[0] != "/app/readinessProbe.sh" or
      $driver.readinessProbe.exec.command[2] != "test -S /csi/csi.sock && /app/readinessProbe.sh" or
      $driver.livenessProbe.httpGet.path != "/healthz" or
      ([($loader.env + $driver.env)[] | select(.name == "AZURELUSTRE_NODE_STARTUP_DIR" and .value == "/run/azurelustre/startup")] | length) != 2 or
      ([($loader.env + $driver.env)[] | select(.name == "POD_UID" and .valueFrom.fieldRef.fieldPath == "metadata.uid")] | length) != 2 or
      ([$driver.env[] | select(.name == "NODE_FLAVOR" and .valueFrom.fieldRef.fieldPath == "metadata.labels['\''flavor'\'']")] | length) != 1 or
      ([($loader.volumeMounts + $driver.volumeMounts)[] | select(.name == "node-startup" and .mountPath == "/run/azurelustre/startup")] | length) != 2 or
      ([.spec.template.spec.volumes[] | select(.name == "node-startup" and .emptyDir != null)] | length) != 1
    ) | .metadata.name' - | sed '/^---$/d')
  if [[ -n "${startup_issues}" ]]; then
    echo "ERROR: default cleanup-capable startup lost a readiness or lifecycle guard:"
    echo "${startup_issues}"
    rollout_issues=true
  fi
  if ! legacy_rendered=$(helm template --namespace kube-system chart-test "${chart_dir}" \
    --set node.cleanupCapableStartup=false 2>&1); then
    echo "ERROR: legacy startup opt-out failed rendering: ${legacy_rendered}"
    return 1
  fi
  startup_issues=$(printf '%s\n' "${legacy_rendered}" | yq eval '
    select(.kind == "DaemonSet")
    | select(.spec.template.spec.initContainers[0].startupProbe == null or
        ([.spec.template.spec.volumes[] | select(.name == "node-startup")] | length) > 0 or
        ([.spec.template.spec.containers[].env[] | select(.name == "AZURELUSTRE_NODE_STARTUP_DIR" or .name == "NODE_FLAVOR")] | length) > 0)
    | .metadata.name' - | sed '/^---$/d')
  if [[ -n "${startup_issues}" ]]; then
    echo "ERROR: legacy startup opt-out must retain the existing loader gate:"
    echo "${startup_issues}"
    rollout_issues=true
  fi
  local startup_values edited_startup_rendered
  startup_values="${DIFF_TEMP_DIR}/${version}-startup-values.yaml"
  # Exercise editing the shipped declaration rather than adding the right key.
  sed 's/cleanupCapableStartup: true/cleanupCapableStartup: false/' \
    "${chart_dir}/values.yaml" > "${startup_values}"
  if ! edited_startup_rendered=$(helm template --namespace kube-system chart-test "${chart_dir}" \
    -f "${startup_values}" 2>&1); then
    echo "ERROR: edited startup defaults failed rendering: ${edited_startup_rendered}"
    return 1
  fi
  if [[ "$(printf '%s\n' "${legacy_rendered}" | yq 'select(.kind == "DaemonSet")' -)" != \
    "$(printf '%s\n' "${edited_startup_rendered}" | yq 'select(.kind == "DaemonSet")' -)" ]]; then
    echo "ERROR: editing the shipped cleanupCapableStartup declaration differs from --set"
    rollout_issues=true
  fi
  if helm template chart-test "${chart_dir}" --set-string node.cleanupCapableStartup=invalid >/dev/null 2>&1; then
    echo "ERROR: cleanupCapableStartup must be boolean"
    rollout_issues=true
  fi

  if [[ "${rollout_issues}" == true ]]; then
    echo
    return 1
  fi

  echo "Node DaemonSets default to RollingUpdate, retain explicit OnDelete, and have stable pod-template labels"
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
  sa_name=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "azurelustre")) | .spec.template.spec.serviceAccountName' -)
  pod_label=$(printf '%s\n' "${rendered}" | yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "azurelustre")) | .spec.template.metadata.labels."azure.workload.identity/use"' -)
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
  local rendered ctrl status_ctrl node

  echo "== Checking ServiceAccount names for version: ${version} =="

  rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --namespace kube-system chart-test "${chart_dir}")
  ctrl=$(yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "azurelustre")) | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  status_ctrl=$(yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "status-controller")) | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  node=$(yq ea '[select(.kind == "DaemonSet") | .spec.template.spec.serviceAccountName] | unique | .[]' - <<<"${rendered}")
  if [[ "${ctrl}" != "csi-azurelustre-controller-sa" ||
    "${status_ctrl}" != "csi-azurelustre-status-controller-sa" ||
    "${node}" != "csi-azurelustre-node-sa" ]]; then
    echo "ERROR: default SA names wrong: controller='${ctrl}', status-controller='${status_ctrl}', node='${node}'"
    return 1
  fi

  # The names are fixed by design, so an attempted override must be ignored.
  rendered=$(helm template --kube-version "${KUBE_VERSION}" \
    --namespace kube-system chart-test "${chart_dir}" \
    --set "serviceAccount.controller.name=custom-controller-sa" \
    --set "serviceAccount.node.name=custom-node-sa")
  ctrl=$(yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "azurelustre")) | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  status_ctrl=$(yq eval 'select(.kind == "Deployment" and (.spec.template.spec.containers[] | .name == "status-controller")) | .spec.template.spec.serviceAccountName' - <<<"${rendered}")
  node=$(yq ea '[select(.kind == "DaemonSet") | .spec.template.spec.serviceAccountName] | unique | .[]' - <<<"${rendered}")
  if [[ "${ctrl}" != "csi-azurelustre-controller-sa" ||
    "${status_ctrl}" != "csi-azurelustre-status-controller-sa" ||
    "${node}" != "csi-azurelustre-node-sa" ]]; then
    echo "ERROR: SA names must not be overridable: controller='${ctrl}', status-controller='${status_ctrl}', node='${node}'"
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

check_mount_admission_controls() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local rendered node_capability policy

  echo "== Checking mount admission controls for version: ${version} =="

  rendered=$(helm template --kube-version "${KUBE_VERSION}" --namespace kube-system chart-test "${chart_dir}" \
    --set "compatibilityPolicy.mountAdmission.capabilityEnabled=true" \
    --set "compatibilityPolicy.mountAdmission.enforce=false")
  node_capability=$(yq ea '[select(.kind == "DaemonSet") |
    .spec.template.spec.containers[] | select(.name == "azurelustre") |
    .env[] | select(.name == "MOUNT_ADMISSION_POLICY_ENABLED") | .value] |
    unique | .[]' - <<<"${rendered}")
  policy=$(yq eval 'select(.kind == "ConfigMap") | .data."policy.yaml"' - <<<"${rendered}")

  if [[ "${node_capability}" != "true" ]] || ! grep -q '^  enforce: false$' <<<"${policy}"; then
    echo "ERROR: node capability and dynamic enforcement are not independently configurable"
    return 1
  fi

  echo "Mount admission capability stages independently from dynamic enforcement"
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

check_flavor_image_policy() {
  local version=${1}
  local chart_dir="./charts/${version}/azurelustre-csi-driver"
  local jammy noble prior rendered policy role flavor digest actual
  jammy="sha256:$(printf '%064d' 0 | tr '0' 'a')"
  noble="sha256:$(printf '%064d' 0 | tr '0' 'b')"
  prior="sha256:$(printf '%064d' 0 | tr '0' 'c')"
  local image_args=(--set compatibilityPolicy.mountAdmission.enforce=true)
  for role in driver loader; do
    for flavor in jammy noble; do
      digest=${jammy}
      [[ "${flavor}" != noble ]] || digest=${noble}
      image_args+=(--set-string "compatibilityPolicy.images.${role}.${flavor}.desiredDigest=${digest}"
        --set-string "compatibilityPolicy.images.${role}.${flavor}.approvedDigests[0]=${digest}")
    done
    image_args+=(--set-string "compatibilityPolicy.images.${role}.jammy.approvedDigests[1]=${prior}")
  done
  if ! rendered=$(helm template chart-test "${chart_dir}" --namespace kube-system "${image_args[@]}" 2>&1); then
    echo "ERROR: per-flavor image policy failed to render: ${rendered}"
    return 1
  fi
  policy=$(yq 'select(.kind == "ConfigMap") | .data."policy.yaml"' - <<<"${rendered}")
  for role in driver loader; do
    for flavor in jammy noble; do
      digest=${jammy}
      [[ "${flavor}" != noble ]] || digest=${noble}
      actual=$(yq ".images.${role}.${flavor}.desiredDigest" - <<<"${policy}")
      if [[ "${actual}" != "${digest}" ]]; then
        echo "ERROR: ${role}/${flavor} desired digest changed or leaked from another flavor"
        return 1
      fi
    done
    actual=$(yq ".images.${role}.jammy.approvedDigests[1]" - <<<"${policy}")
    [[ "${actual}" == "${prior}" ]] || { echo "ERROR: prior ${role}/jammy digest lost"; return 1; }
    actual=$(yq ".images.${role}.noble.approvedDigests | length" - <<<"${policy}")
    [[ "${actual}" == 1 ]] || { echo "ERROR: jammy approvals leaked into noble"; return 1; }
    actual=$(yq ".images.${role}.azurelinux3.desiredDigest" - <<<"${policy}")
    [[ -z "${actual}" ]] || { echo "ERROR: unused OS borrowed a desired digest"; return 1; }
  done
  # Old global keys must fail, not be silently ignored after Helm merges values.
  for invalid in \
    "compatibilityPolicy.images.driver.desiredDigest=${jammy}" \
    "compatibilityPolicy.images.driver.jamyy.desiredDigest=${jammy}" \
    "compatibilityPolicy.images.driver.noble.desiredDigest=not-a-digest"; do
    if rendered=$(helm template chart-test "${chart_dir}" --set-string "${invalid}" 2>&1); then
      echo "ERROR: invalid image policy values accepted: ${invalid}"
      return 1
    fi
    if [[ "${rendered}" != *"schema"* ]]; then
      echo "ERROR: invalid image policy failed for a reason other than schema validation: ${rendered}"
      return 1
    fi
  done
  local invalid_args
  for invalid in empty incomplete unapproved; do
    invalid_args=(--set compatibilityPolicy.mountAdmission.enforce=true)
    if [[ "${invalid}" == incomplete ]]; then
      invalid_args+=(--set-string "compatibilityPolicy.images.driver.jammy.desiredDigest=${jammy}"
        --set-string "compatibilityPolicy.images.driver.jammy.approvedDigests[0]=${jammy}")
    elif [[ "${invalid}" == unapproved ]]; then
      invalid_args=("${image_args[@]}" --set-string "compatibilityPolicy.images.driver.noble.desiredDigest=${prior}")
    fi
    if rendered=$(helm template chart-test "${chart_dir}" "${invalid_args[@]}" 2>&1); then
      echo "ERROR: ${invalid} enforced image policy accepted by Helm"
      return 1
    fi
    if [[ "${rendered}" != *"image policy"* ]]; then
      echo "ERROR: unexpected image policy validation error: ${rendered}"
      return 1
    fi
  done
  echo "Per-flavor image policy rendering and values schema verified"
}

echo "Verifying helm chart files against deploy yamls ..."

issues_found=false
failures=()

if ! hack/verify-status-controller.sh; then
  issues_found=true
  failures+=("Status controller health and election isolation")
fi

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

  if ! check_node_rollout_safety "${version}"; then
    issues_found=true
    failures+=("Node rollout safety check (version: ${version})")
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

  if ! check_mount_admission_controls "${version}"; then
    issues_found=true
    failures+=("Mount admission control check (version: ${version})")
  fi

  if ! check_flavor_image_policy "${version}"; then
    issues_found=true
    failures+=("Per-flavor image policy check (version: ${version})")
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
