#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# merge_group_changes.sh: the files a merge group changes against its base, for the jobs that run
# their mutants and TLA+ models only where the lot reaches (scoped_mutants.sh,
# formal_group_inputs.py touched). From the compare API, with BASE, HEAD_SHA, GITHUB_TOKEN,
# GITHUB_API_URL and GITHUB_REPOSITORY. It prints `changed=<JSON list of "<status>\t<path>">`,
# git's A, M and D, a rename as its old path removed and its new one added. On any doubt, an API
# that does not answer or a lot of 300 files or more (the most the API lists), it prints
# `changed=` and a warning: no changes, so every mutant and model runs.
set -uo pipefail
for v in BASE HEAD_SHA GITHUB_TOKEN GITHUB_API_URL GITHUB_REPOSITORY; do
  [ -n "${!v:-}" ] || { echo "merge_group_changes.sh: $v is not set" >&2; exit 2; }
done
unknown() { echo "::warning::$1; every mutant and model of the merge group runs" >&2; echo "changed="; exit 0; }
body=$(curl -fsS -H "Authorization: Bearer ${GITHUB_TOKEN}" -H "Accept: application/vnd.github+json" \
  "${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}/compare/${BASE}...${HEAD_SHA}") ||
  unknown "the compare of ${BASE}...${HEAD_SHA} did not answer"
count=$(jq -e '.files | if type == "array" then length else error("no files") end' <<< "$body") ||
  unknown "the compare of ${BASE}...${HEAD_SHA} is not JSON with a list of files"
[ "$count" -lt 300 ] || unknown "the merge group changes ${count} files, more than the compare lists"
changed=$(jq -c '[.files[] |
  if .status == "renamed" then ("D\t" + .previous_filename), ("A\t" + .filename)
  elif .status == "added" or .status == "copied" then "A\t" + .filename
  elif .status == "removed" then "D\t" + .filename
  else "M\t" + .filename end]' <<< "$body") || unknown "the files of the compare cannot be read"
echo "changed=${changed}"
