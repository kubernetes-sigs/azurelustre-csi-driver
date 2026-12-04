#!/usr/bin/env bash

# Copyright 2018 The Kubernetes Authors.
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

PKG_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "${PKG_ROOT}"

PYTHON_BIN=$("${PKG_ROOT}/hack/ensure-python.sh")
"${PYTHON_BIN}" -m unittest discover -s "${PKG_ROOT}/test/scale" -p 'test_*.py'

"${PKG_ROOT}"/hack/verify-gofmt.sh
"${PKG_ROOT}"/hack/verify-govet.sh
"${PKG_ROOT}"/hack/verify-golangci-lint.sh
"${PKG_ROOT}"/hack/verify-gomod.sh
"${PKG_ROOT}"/hack/verify-yamllint.sh
"${PKG_ROOT}"/hack/verify-boilerplate.sh
"${PKG_ROOT}"/hack/verify-shellcheck.sh
"${PKG_ROOT}"/hack/verify-ubuntu-mirror-budget.sh
"${PKG_ROOT}"/hack/verify-markdownlint.sh
"${PKG_ROOT}"/hack/verify-helm-chart-files.sh
"${PKG_ROOT}"/hack/verify-predelete-guard.sh
"${PKG_ROOT}"/hack/verify-codespell.sh
"${PKG_ROOT}"/hack/verify-spelling.sh
