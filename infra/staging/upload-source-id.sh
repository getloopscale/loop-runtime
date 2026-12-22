#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# upload-source-id.sh <answer file>
#
# Prints the source id a build names from the answer of POST /api/v1/source/upload, only
# when the answer pins the archive the API stored: commit_sha is ch- and source_digest,
# the digest 64 lowercase hex, source_size a positive integer and apps a list of names. Any other
# answer fails with the answer in the message, so no build names a source it does not pin.
set -euo pipefail

answer=${1:?usage: upload-source-id.sh <answer file>}
if ! jq -er '
    select(type == "object"
      and (.source_digest | type == "string" and test("^[0-9a-f]{64}$"))
      and .commit_sha == "ch-" + .source_digest
      and (.source_size | type == "number" and . > 0 and . == floor)
      and (.apps | type == "array" and all(.[]; type == "string")))
    | .commit_sha' "$answer" 2>/dev/null; then
  printf 'upload-source-id: the upload answer does not pin the archive the API stored: %s\n' "$(head -c 400 "$answer")" >&2
  exit 1
fi
