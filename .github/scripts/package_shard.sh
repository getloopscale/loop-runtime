#!/usr/bin/env bash
# The shards of an infra/tests package in the go job of ci.yml (infra/tests/internal/cishards).
#
#   package_shard.sh tests <list> <shard>   prints the -run pattern of the shard's tests
#   package_shard.sh report <log> <label>   prints the log without the RUN lines, then the
#                                           15 slowest top-level tests
#
# awk, not head, takes the first 15: head stops reading, sort dies of SIGPIPE, and pipefail
# fails a green shard (run 52503817298, infra-unit-0).
set -euo pipefail

case "${1:-}" in
tests)
  list="$2" shard="$3"
  tests="$(awk -F '\t' -v shard="${shard}" '!/^#/ && $1 == shard { printf "%s%s", sep, $2; sep = "|" }' "${list}")"
  if [ -z "${tests}" ]; then
    echo "::error::${list} gives shard ${shard} no test" >&2
    exit 1
  fi
  printf '^(%s)$\n' "${tests}"
  ;;
report)
  log="$2" label="$3"
  awk '!/^(=== (RUN|PAUSE|CONT|NAME)|    --- PASS: )/' "${log}"
  echo "The slowest tests of ${label}:"
  sed -nE 's/^--- (PASS|FAIL): (Test[^/ ]+) \(([0-9.]+)s\)$/\3 \2/p' "${log}" | sort -rn | awk 'NR <= 15'
  ;;
*)
  echo "usage: $0 tests <list> <shard> | report <log> <label>" >&2
  exit 2
  ;;
esac
