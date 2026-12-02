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

cd "$(dirname "${BASH_SOURCE[0]}")/.."
source pkg/azurelustreplugin/useAzureAptMirror.sh

expect_exit() {
  local expected="$1" scenario="$2" actual=0 output
  shift 2
  output=$("$@" 2>&1) || actual=$?
  if ((actual != expected)); then
    printf 'FAIL: %s: expected exit %d, got %d (%s)\n%s\n' "${scenario}" "${expected}" "${actual}" "$*" "${output}" >&2
    exit 1
  fi
}

for role in loader driver-utils; do
  export AZURELUSTRE_CSI_ROLE="${role}"
  echo "Checking Ubuntu mirror acquisition time limits for ${role}"
  command_limit=1
  expect_exit 124 "command limit expires first" run_with_timeout "$((SECONDS + 10))" "${command_limit}" sleep 3

  command_limit=10
  expect_exit 124 "remaining budget expires first" run_with_timeout "$((SECONDS + 1))" "${command_limit}" sleep 3
  expect_exit 1 "expired budget rejects a new command" run_with_timeout "${SECONDS}" "${command_limit}" true
  expect_exit 0 "command completes within budget" run_with_timeout "$((SECONDS + 10))" "${command_limit}" true
done
