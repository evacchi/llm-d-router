#!/usr/bin/env bash

# Copyright 2026 The llm-d Authors.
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

RHDS_REPO="${RHDS_REPO:-https://github.com/red-hat-data-services/llm-d-router.git}"
ODH_REPO="${ODH_REPO:-https://github.com/opendatahub-io/llm-d-router.git}"
RHDS_BRANCH="${RHDS_BRANCH:-main}"
ODH_BRANCH="${ODH_BRANCH:-main}"
TEMP_DIR=$(mktemp -d)

cleanup() {
  rm -rf "${TEMP_DIR}"
}
trap cleanup EXIT

main() {
  local clone_dir="${TEMP_DIR}/rhds"
  local rhds_head
  local rhds_parent
  local odh_head

  echo "Cloning RHDS ${RHDS_BRANCH}..."
  git clone --quiet --branch "${RHDS_BRANCH}" --single-branch "${RHDS_REPO}" "${clone_dir}"

  cd "${clone_dir}"
  git remote add upstream "${ODH_REPO}"
  git fetch --quiet --no-tags upstream "${ODH_BRANCH}:refs/remotes/upstream/${ODH_BRANCH}"

  rhds_head=$(git rev-parse HEAD)
  rhds_parent=$(git rev-parse "${rhds_head}^1")
  odh_head=$(git rev-parse "refs/remotes/upstream/${ODH_BRANCH}")

  echo "RHDS ${RHDS_BRANCH}: ${rhds_head}"
  echo "ODH ${ODH_BRANCH}:   ${odh_head}"
  echo "RHDS first parent: ${rhds_parent}"

  if ! git merge-base --is-ancestor "${odh_head}" "${rhds_head}"; then
    echo "RHDS does not contain the current ODH head."
    exit 1
  fi
  echo "ODH head is contained in RHDS."

  echo "Replaying the synchronization merge..."
  git switch --quiet --detach "${rhds_parent}"
  GIT_EDITOR=true git merge --no-edit "${odh_head}"

  if ! git diff --quiet "${rhds_head}^{tree}" HEAD^{tree}; then
    echo "The replayed merge tree differs from RHDS."
    exit 1
  fi

  if [ -n "$(git status --short)" ]; then
    echo "The replayed merge left a dirty worktree."
    exit 1
  fi

  echo "Replay succeeded with the same tree as RHDS."
  echo "A push failure for this merge is consistent with another job winning the push race."
}

main "$@"
