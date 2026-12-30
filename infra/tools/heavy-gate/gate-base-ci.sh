#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-base-ci.sh <sha>: whether the base commit of a heavy-run gate passed CI on GitHub, from its
# "CI gate" check run: "green" when one completed with success, "not-green" otherwise (failed,
# still running, or never run, as on a commit no pull request or merge group tested). It exits
# non-zero, and prints no verdict, when GitHub does not answer: the gate does not guess.
# gate-verdict.sh reads the answer as GATE_BASE_CI.
set -euo pipefail
[ $# = 1 ] && [[ $1 =~ ^[0-9a-f]{40}$ ]] || { echo "usage: gate-base-ci.sh <full commit sha>" >&2; exit 2; }
runs=$(gh api "repos/getloopscale/loop-runtime/commits/$1/check-runs?check_name=CI%20gate&per_page=100" \
  --jq '.check_runs[] | [.status, (.conclusion // "")] | @tsv') ||
  { echo "gate-base-ci.sh: GitHub did not answer for the CI gate of $1" >&2; exit 3; }
if [[ $'\n'$runs$'\n' == *$'\n'completed$'\t'success$'\n'* ]]; then echo green; else echo not-green; fi
