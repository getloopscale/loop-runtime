#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# nightly_failures.sh: the report of the nightly run of ci.yml on develop (ci-reuse-audit.yml),
# which runs every mutant and every group of the quick TLA+ models, where the merge queue runs
# only those its lot reaches (scoped_mutants.sh, formal_group_inputs.py touched). RESULTS holds
# "<job>|<result>" lines; a job that failed opens an issue, or comments on the open one. It
# blocks nothing: no pull request waits on the nightly run. With TOKEN, RUN_URL, GITHUB_SHA,
# GITHUB_API_URL and GITHUB_REPOSITORY.
set -euo pipefail
title="The nightly run of the mutants and the TLA+ models failed on develop"
failed=()
while IFS='|' read -r job result; do
  [ -n "$job" ] || continue
  echo "nightly ${job}: ${result}"
  case $result in success | skipped) ;; *) failed+=("${job}: ${result}") ;; esac
done <<< "${RESULTS:?RESULTS lists the jobs of the nightly run}"
[ "${#failed[@]}" -gt 0 ] || { echo "every mutant and model job of the nightly run passed"; exit 0; }
printf '::error::%s\n' "${failed[@]}"
api() { curl -fsS -H "Authorization: Bearer ${TOKEN}" -H "Accept: application/vnd.github+json" "$@"; }
body="Run: ${RUN_URL} (develop at ${GITHUB_SHA}).
$(printf -- '- %s\n' "${failed[@]}")
The merge queue runs only the mutants and models its lot reaches, so this can be the first run that sees the failure. Find the commit that broke it and fix it on workspace."
number=$(api "${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}/issues?state=open&per_page=100" |
  jq -r --arg t "$title" 'map(select(.title == $t and (.pull_request | not)))[0].number // empty')
if [ -n "$number" ]; then
  jq -n --arg b "$body" '{body: $b}' | api -X POST "${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}/issues/${number}/comments" -d @- > /dev/null
  echo "commented on #${number}"
else
  jq -n --arg t "$title" --arg b "$body" '{title: $t, body: $b}' | api -X POST "${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}/issues" -d @- | jq -r '"opened #\(.number)"'
fi
