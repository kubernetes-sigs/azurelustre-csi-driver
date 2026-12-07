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

declare -A owned_pods=()
hook_pid=""

# Run only on an approved disposable node/PVC. The two executable hooks perform
# the installation owner's reviewed upgrade/rollback, never an image-only patch.
function kube() {
  timeout 660 kubectl --context "${TEST_CONTEXT:?Missing explicit test context}" --request-timeout=30s "$@"
}

function node_driver() {
  kube get pods -n "${DRIVER_NAMESPACE:?Missing driver namespace}" -l app=csi-azurelustre-node \
    --field-selector "spec.nodeName=${TEST_NODE:?Missing test worker}" -o json |
    jq -er '[.items[] | select(.metadata.deletionTimestamp == null)] |
      if length == 1 then .[0] else error("Expected one node driver") end'
}

function runtime_matches() {
  local image="$1" loaded="$2" desired="$3" pod status actual_loaded actual_desired state
  pod=$(node_driver) || return 1
  jq -e --arg image "${image}" '
    any(.spec.containers[]; .name == "azurelustre" and .image == $image) and
    any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<<"${pod}" >/dev/null || return 1
  status=$(timeout 15 kubectl --context "${TEST_CONTEXT}" exec -n "${DRIVER_NAMESPACE}" \
    "$(jq -r '.metadata.name' <<<"${pod}")" -c lustre-loader -- /app/entrypoint.sh --client-status) || return 1
  IFS=$'\t' read -r actual_loaded actual_desired state <<<"${status}"
  printf 'node=%s loaded=%s desired=%s state=%s\n' "${TEST_NODE}" "${actual_loaded}" "${actual_desired}" "${state}"
  [[ "${actual_loaded}" == "${loaded}" && "${actual_desired}" == "${desired}" ]] || return 1
  [[ "${loaded}" != "${desired}" || "${state}" == current ]]
}

function await_runtime() {
  local deadline=$((SECONDS + 1200))
  until runtime_matches "$@"; do
    if (( SECONDS >= deadline )); then echo "Timed out waiting for the expected client/driver identities." >&2; return 1; fi
    sleep 5
  done
}

function start_io() {
  # Every pod reads the same checksum after adoption or rollback. The directory
  # belongs only to this run; the supplied PVC and its other contents are retained.
  local created
  created=$(jq -n --arg ns "${TEST_NAMESPACE:?Missing workload namespace}" --arg name "${test_pod}" --arg node "${TEST_NODE}" \
    --arg claim "${TEST_PVC:?Missing disposable PVC}" --arg run "${run_id}" '{
      apiVersion: "v1", kind: "Pod",
      metadata: {name: $name, namespace: $ns, labels: {"azurelustre-upgrade-test": $run}},
      spec: {
        nodeName: $node, restartPolicy: "Never", automountServiceAccountToken: false,
        containers: [{
          name: "io", image: "mcr.microsoft.com/azurelinux/busybox:1.36",
          env: [
            {name: "RUN_ID", value: $run},
            {name: "INITIALIZE_DATA", value: env.INITIALIZE_DATA},
            {name: "WRITER_ID", valueFrom: {fieldRef: {fieldPath: "metadata.uid"}}}
          ],
          command: ["/bin/sh", "-ec", "
            dir=/mnt/test/.csi-upgrade-$RUN_ID
            if [ \"$INITIALIZE_DATA\" = true ]; then
              mkdir \"$dir\"
              cd \"$dir\"
              dd if=/dev/urandom of=payload bs=1048576 count=1
              sha256sum payload >checksum
              sync
            else
              cd \"$dir\"
              test -s payload && test -s checksum
            fi
            sha256sum -c checksum
            counter=0
            trap \"exit 0\" TERM INT
            while true; do
              counter=$((counter + 1))
              printf \"%s\\n\" \"$counter\" >\"next-$WRITER_ID\"
              sync
              test \"$(cat \"next-$WRITER_ID\")\" = \"$counter\"
              sha256sum -c checksum
              mv \"next-$WRITER_ID\" \"progress-$WRITER_ID\"
              sleep 1
            done"],
          volumeMounts: [{name: "test", mountPath: "/mnt/test"}],
          readinessProbe: {exec: {command: ["/bin/sh", "-ec",
            "test -s /mnt/test/.csi-upgrade-$RUN_ID/progress-$WRITER_ID"]}, periodSeconds: 2},
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: ["ALL"]}}
        }],
        volumes: [{name: "test", persistentVolumeClaim: {claimName: $claim}}]
      }
    }' | kube create -f - -o json) || return 1
  io_uid=$(jq -er --arg name "${test_pod}" --arg run "${run_id}" '
    select(.metadata.name == $name and .metadata.labels["azurelustre-upgrade-test"] == $run) |
    .metadata.uid | select(type == "string" and length > 0)' <<<"${created}") || return 1
  owned_pods["${test_pod}"]="${io_uid}"
  INITIALIZE_DATA=false
  export INITIALIZE_DATA
  kube wait -n "${TEST_NAMESPACE}" --for=condition=Ready "pod/${test_pod}" --timeout=10m
}

function io_progress() {
  timeout 15 kubectl --context "${TEST_CONTEXT}" --request-timeout=10s \
    get pod -n "${TEST_NAMESPACE}" "${test_pod}" -o json |
    jq -e --arg uid "${io_uid}" '.metadata.uid == $uid and
      any(.status.conditions[]?; .type == "Ready" and .status == "True") and
      all(.status.containerStatuses[]; .restartCount == 0 and .state.running != null)' >/dev/null || return 1
  # shellcheck disable=SC2016 # Variables expand in the workload shell, not on this host.
  timeout 15 kubectl --context "${TEST_CONTEXT}" --request-timeout=10s \
    exec -n "${TEST_NAMESPACE}" "${test_pod}" -c io -- /bin/sh -ec \
    'cd "/mnt/test/.csi-upgrade-$RUN_ID"; sha256sum -c checksum >/dev/null; cat "progress-$WRITER_ID"'
}

function verify_io() {
  local before current deadline=$((SECONDS + 60))
  before=$(io_progress) || return 1
  [[ "${before}" =~ ^[0-9]+$ ]] || return 1
  while (( SECONDS < deadline )); do
    sleep 2
    current=$(io_progress) || return 1
    [[ "${current}" =~ ^[0-9]+$ ]] || return 1
    printf 'pod=%s uid=%s progress=%s\n' "${test_pod}" "${io_uid}" "${current}"
    if (( current > before )); then return 0; fi
  done
  echo "Writer ${test_pod}/${io_uid} stopped advancing." >&2
  return 1
}

function run_hook() {
  local result=0
  # timeout owns a process group so failure cleanup can stop only this hook.
  timeout --kill-after=5s 1800 "$1" "${TEST_CONTEXT}" "${DRIVER_NAMESPACE}" &
  hook_pid=$!
  while kill -0 "${hook_pid}" 2>/dev/null; do
    if ! verify_io; then
      kill -KILL -- "-${hook_pid}" "${hook_pid}" 2>/dev/null || true
      wait "${hook_pid}" || true
      hook_pid=""
      return 1
    fi
  done
  wait "${hook_pid}" || result=$?
  hook_pid=""
  return "${result}"
}

function stop_io() {
  local uid="${owned_pods[${test_pod}]:?Refusing to delete an unowned pod}" remaining
  if ! jq -n --arg uid "${uid}" \
    '{apiVersion: "v1", kind: "DeleteOptions", preconditions: {uid: $uid}}' |
    kube delete --raw "/api/v1/namespaces/${TEST_NAMESPACE}/pods/${test_pod}" -f - >/dev/null; then
    remaining=$(kube get pod -n "${TEST_NAMESPACE}" "${test_pod}" --ignore-not-found -o json) || return 1
    [[ -z "${remaining}" ]] || { echo "Could not delete the owned UID of ${test_pod}; refusing name-only cleanup." >&2; return 1; }
  fi
  kube wait -n "${TEST_NAMESPACE}" --for=delete "pod/${test_pod}" --timeout=2m || return 1
  unset "owned_pods[${test_pod}]"
}

function verify_fresh_consumer() {
  local primary_uid="${io_uid}"
  test_pod="${primary_pod}-probe"
  start_io || return 1
  verify_io || return 1
  stop_io || return 1
  test_pod="${primary_pod}"
  io_uid="${primary_uid}"
  verify_io
}

function cleanup() {
  local result=$?
  trap - EXIT
  if [[ -n "${hook_pid}" ]]; then
    kill -KILL -- "-${hook_pid}" "${hook_pid}" 2>/dev/null || true
    wait "${hook_pid}" || true
  fi
  for test_pod in "${!owned_pods[@]}"; do
    kube logs -n "${TEST_NAMESPACE}" "${test_pod}" -c io --tail=20 || true
    stop_io || result=1
  done
  echo "PVC evidence retained in .csi-upgrade-${run_id}; no PVC or filesystem is deleted."
  exit "${result}"
}

function main() {
  : "${TEST_CONTEXT:?Set the explicitly approved disposable cluster context}"
  : "${TEST_NAMESPACE:?Set the disposable workload namespace}"
  : "${DRIVER_NAMESPACE:?Set the existing installation namespace}"
  : "${TEST_NODE:?Set the dedicated test worker}"
  : "${TEST_PVC:?Set an existing disposable Lustre PVC}"
  : "${BEFORE_IMAGE:?Set the complete previous node-driver image reference}"
  : "${AFTER_IMAGE:?Set the complete candidate node-driver image reference}"
  : "${BEFORE_CLIENT:?Set the exact previous loaded-module identity}"
  : "${AFTER_CLIENT:?Set the exact target loaded-module identity}"
  : "${UPGRADE_SCRIPT:?Set the reviewed executable upgrade hook}"
  : "${ROLLBACK_SCRIPT:?Set the reviewed executable rollback hook}"
  [[ "${TEST_NAMESPACE}" != kube-system && -x "${UPGRADE_SCRIPT}" && -x "${ROLLBACK_SCRIPT}" ]]
  kube get pvc -n "${TEST_NAMESPACE}" "${TEST_PVC}" -o json |
    jq -e '.status.phase == "Bound" and .spec.volumeMode != "Block"' >/dev/null
  # Fail before creating a workload if the cluster is not at the requested baseline.
  runtime_matches "${BEFORE_IMAGE}" "${BEFORE_CLIENT}" "${BEFORE_CLIENT}"
  local before_driver after_driver rollback_driver
  before_driver=$(node_driver | jq -r '.metadata.uid')
  run_id="$(date +%s)-${RANDOM}"
  primary_pod="csi-client-upgrade-${run_id}"
  test_pod="${primary_pod}"
  export INITIALIZE_DATA=true
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  start_io
  verify_io

  run_hook "${UPGRADE_SCRIPT}"
  await_runtime "${AFTER_IMAGE}" "${BEFORE_CLIENT}" "${AFTER_CLIENT}"
  after_driver=$(node_driver | jq -r '.metadata.uid')
  [[ "${before_driver}" != "${after_driver}" ]] || { echo "No node pod was replaced; this did not exercise a rollout." >&2; return 1; }
  verify_io
  # A second consumer proves the busy resident client admits genuinely new mounts.
  verify_fresh_consumer
  stop_io
  await_runtime "${AFTER_IMAGE}" "${AFTER_CLIENT}" "${AFTER_CLIENT}"
  start_io
  verify_io
  runtime_matches "${AFTER_IMAGE}" "${AFTER_CLIENT}" "${AFTER_CLIENT}"

  run_hook "${ROLLBACK_SCRIPT}"
  await_runtime "${BEFORE_IMAGE}" "${AFTER_CLIENT}" "${BEFORE_CLIENT}"
  rollback_driver=$(node_driver | jq -r '.metadata.uid')
  [[ "${rollback_driver}" != "${after_driver}" ]] || { echo "No node pod was replaced during rollback." >&2; return 1; }
  verify_io
  verify_fresh_consumer
  stop_io
  await_runtime "${BEFORE_IMAGE}" "${BEFORE_CLIENT}" "${BEFORE_CLIENT}"
  start_io
  verify_io
  runtime_matches "${BEFORE_IMAGE}" "${BEFORE_CLIENT}" "${BEFORE_CLIENT}"
  echo "Upgrade, busy-client preservation, idle adoption and rollback passed with checksum I/O on ${TEST_NODE}."
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
