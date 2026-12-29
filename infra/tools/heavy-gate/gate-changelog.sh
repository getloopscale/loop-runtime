#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-changelog.sh <repo> <head> <base>: ci.yml's changelog-fragments check of the head against
# the base, `changelog_fragments.py check <base>`, with the head's own script, in a worktree of the
# head made and removed here. It needs no heavy-run slot: heavy-gate.sh start runs it where it
# runs. It exits as the check does.
set -euo pipefail
[ $# = 3 ] || { echo "usage: gate-changelog.sh <repo> <head> <base>" >&2; exit 2; }
repo=$1 head=$2 base=$3
tree=$(mktemp -d)
git -C "$repo" worktree add -q --detach "$tree" "$head"
rc=0
(cd "$tree" && python3 -I .github/scripts/changelog_fragments.py check "$base") || rc=$?
git -C "$repo" worktree remove --force "$tree"
exit "$rc"
