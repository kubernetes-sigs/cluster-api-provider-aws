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

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
REPO_ROOT=${REPO_ROOT_OVERRIDE:-$REPO_ROOT}
ROOT_GOMOD=${ROOT_GOMOD:-${REPO_ROOT}/go.mod}
TOOLS_GOMOD=${TOOLS_GOMOD:-${REPO_ROOT}/hack/tools/go.mod}

mod_version() {
  awk -v m="$2" '
    $1 == "require" && $2 == m { print $3; exit }
    $1 == m && $2 ~ /^v[0-9]/ { print $2; exit }
  ' "$1"
}

semver_ge() {
  # sort -V orders "~" before the end of the string, so v1.0.0~rc.1 sorts before v1.0.0.
  local a=${1%%+*} b=${2%%+*}
  a=${a/-/\~} b=${b/-/\~}
  [[ "$(printf '%s\n' "$a" "$b" | LC_ALL=C sort -V | tail -n 1)" == "$a" ]]
}

if grep -Eq '^[[:space:]]*(replace[[:space:]]+)?k8s\.io/[^[:space:]]+([[:space:]]+v[^[:space:]]+)?[[:space:]]+=>' "${ROOT_GOMOD}" "${TOOLS_GOMOD}"; then
  echo "k8s.io/* replace directives are not supported by $(basename "$0"); update the script." >&2
  exit 1
fi

rc=0
check() { # tools_module root_module
  local tools root
  tools=$(mod_version "${TOOLS_GOMOD}" "$1")
  root=$(mod_version "${ROOT_GOMOD}" "$2")
  if [[ -z "${tools}" || -z "${root}" ]]; then
    echo "ERROR: cannot compare ${1} (hack/tools: '${tools}') with ${2} (root: '${root}')" >&2; rc=1; return
  fi
  if semver_ge "${tools}" "${root}"; then
    echo "OK: hack/tools ${1} ${tools} >= root ${2} ${root}"
  else
    echo "ERROR: hack/tools ${1} ${tools} < root ${2} ${root}. Code generators must not be older than the k8s.io libraries the root module builds against; bump hack/tools/go.mod." >&2
    rc=1
  fi
}
check k8s.io/code-generator k8s.io/apimachinery
for m in k8s.io/apimachinery k8s.io/api k8s.io/apiextensions-apiserver; do check "$m" "$m"; done
exit "${rc}"
