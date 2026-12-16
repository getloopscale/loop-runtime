#!/usr/bin/env bash
# Prints the key of the shared Go cache of one scope. Run from the repository root.
#
# The key changes when a dependency changes, not when our code does: Go's build cache is content
# addressed, so a stale entry costs only the packages that changed since. setup-go-cached restores
# and ci.yml saves under this key, and ci_scope.py asks whether develop holds it.
set -euo pipefail
case "${1:-}" in
  build|race|ops|public|infra) ;;
  *) echo "::error::unknown Go cache scope '${1:-}' (build, race, ops, public or infra)" >&2; exit 1 ;;
esac
sum=$(git ls-files -z -- go.work go.work.sum '*go.sum' | sort -z | xargs -0 sha256sum | sha256sum | cut -c1-20)
echo "go-${RUNNER_OS:?}-$1-${sum}"
