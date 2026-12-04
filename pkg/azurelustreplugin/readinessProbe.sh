#!/bin/bash

# Copyright 2025 The Kubernetes Authors.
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

# Cleanup startup checks only mount-state ownership; runtime health must not
# prevent CSI unmounts. Driver readiness additionally checks its private record.

set -euo pipefail

if [[ "${1:-}" == --driver ]]; then
    startup_dir="${AZURELUSTRE_NODE_STARTUP_DIR:?Missing private startup directory}"
    version="${LUSTRE_VERSION:?Missing target version}"
    sha="${CLIENT_SHA_SUFFIX:?Missing target build}"
    read -r boot pod wanted observed timestamp extra <"${startup_dir}/driver-ready"
    [[ -z "${extra}" && "${boot}" == "$(< /proc/sys/kernel/random/boot_id)" &&
       "${pod}" == "${POD_UID:?Missing Pod UID}" &&
       "${wanted}" == "${version}_${sha//-/_}" &&
       "${observed}" == "$(< /sys/module/lustre/version)" && "${timestamp}" =~ ^[0-9]{10}$ ]]
    age=$(( $(date +%s) - timestamp ))
    (( age >= 0 && age <= 90 ))
fi

# The loader calls this probe under its shared lock before clearing the
# marker. Kubelet probes must not race unloading or autoload a partial stack.
if [[ "${1:-}" != --locked ]]; then
    client_dir=/run/azurelustre-csi
    exec 9>>"${client_dir}/lustre-client.lock"
    flock -sn 9 || { echo "Loader is changing the Lustre stack"; exit 1; }
    # A healthy resident module alone must not release the native sidecar's
    # startup gate while the incoming loader is still waiting for ownership.
    /app/entrypoint.sh --check-mount-generation
    if [[ "${1:-}" == --cleanup ]]; then exit 0; fi
    [[ ! -e "${client_dir}/activation-incomplete" ]] || { echo "Lustre client activation is incomplete"; exit 1; }
    /app/entrypoint.sh --check-client-compatibility
fi

# LNet must respond.
[[ -d /sys/module/lustre ]] || { echo "Lustre client module is not loaded"; exit 1; }
if ! lnetctl net show >/dev/null 2>&1; then
    echo "LNet not available or not configured"
    exit 1
fi

# At least one NID must be configured.
nid_count=$(lnetctl net show 2>/dev/null | grep -c "nid:") || true
if [[ "${nid_count}" -eq 0 ]]; then
    echo "No LNet NIDs configured"
    exit 1
fi

# The ping subcommand must be available.
if ! lnetctl ping --help >/dev/null 2>&1; then
    echo "LNet ping functionality not available"
    exit 1
fi

# Self-ping the first non-loopback NID. "sed -n 1s" rather than "head -1 | sed":
# head closes the pipe on its first line, which under pipefail can surface the
# producer's SIGPIPE as a false failure.
first_nid=$(lnetctl net show 2>/dev/null | grep "nid:" | grep -v "@lo" | sed -n '1s/.*nid: \([^ ]*\).*/\1/p' || echo "")
if [[ -z "${first_nid}" ]]; then
    echo "Unable to determine LNet NID for self-ping test"
    exit 1
fi
# Bounded below the tightest probe timeoutSeconds (the loader startupProbe's 5s)
# so a stuck self-ping fails with the message below instead of kubelet killing
# the exec and reporting only a timeout.
timeout_options=(--kill-after=1s)
if [[ "${1:-}" == --runtime ]]; then
    # Keep the shared-lock holder inside the Go supervisor's process group.
    timeout_options+=(--foreground)
fi
if ! timeout "${timeout_options[@]}" 3 lnetctl ping "${first_nid}" >/dev/null 2>&1; then
    echo "LNet self-ping test failed for NID: ${first_nid}"
    exit 1
fi

# At least one interface must be in the 'up' state.
up_interfaces=$(lnetctl net show 2>/dev/null | grep -c "status: up") || true
if [[ "${up_interfaces}" -eq 0 ]]; then
    echo "No LNet interfaces in 'up' state"
    exit 1
fi

echo "LNet readiness checks passed"
exit 0