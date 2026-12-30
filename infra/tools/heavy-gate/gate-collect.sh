#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-collect.sh <manifest> <out-dir>: gathers the parts of one side of a heavy-run gate into
# <out-dir>, in the layout gate-verdict.sh reads. heavy-gate.sh writes the manifest, one line per
# part: "<part> <dir> <out-file> <cache-dir> [<suites>]", <suites> the suites of the part's job,
# comma separated, when they are not the part alone. <dir> is the directory gate-job.sh wrote, a job's
# or one in the base cache. <out-file> is the job's heavy-run output, "-" for a cached part.
# <cache-dir> is where a part that ran clean is kept for the next gate on the same base, "-" for
# none; its name carries the develop tip the part ran on, as <base>-<develop>-<key>/<part>.
#
# The parts of infra (infra-unit and infra-charts, or one shard each, infra-unit-0 to
# infra-charts-2) become one suite, infra, with the failures
# of all of them: each side may cut its shards in another place, and a test that fails on both
# sides is the same failure whichever shard ran it. <out-dir>/gate.done is written only when every
# part ran to the end. It exits 3 while a job has not ended.
set -euo pipefail
[ $# = 2 ] || { echo "usage: gate-collect.sh <manifest> <out-dir>" >&2; exit 2; }
manifest=$1 out=$2

while read -r part dir out_file cache; do
  [ "$out_file" = - ] || grep -q '^heavy-run: [a-z0-9-]* exited' "$out_file" 2> /dev/null ||
    { echo "gate-collect.sh: the job of $part ($out_file) has not ended"; exit 3; }
done < "$manifest"

rm -rf "$out"
mkdir -p "$out"
complete=true
while read -r part dir out_file cache suites; do
  [ -n "$suites" ] || suites=$part
  if [ ! -f "$dir/gate.done" ]; then
    echo "gate-collect.sh: $part did not run to the end ($dir)"
    complete=false
  fi
  for s in ${suites//,/ }; do
    case $s in
      infra-unit | infra-charts | infra-unit-[0-9]* | infra-charts-[0-9]*) suite=infra ;;
      api-db-[0-9]*) suite=api-db ;;
      mutants-[0-9]*) suite=mutants-run ;;
      *) suite=$s ;;
    esac
    touch "$out/$suite.fails" "$out/$suite.blind"
    if [ ! -f "$dir/$s.fails" ]; then
      echo "gate-collect.sh: $part ran no $s ($dir)"
      complete=false
      continue
    fi
    sed '/^--- FAIL: shard /d' "$dir/$s.fails" >> "$out/$suite.fails"
    cat "$dir/$s.blind" >> "$out/$suite.blind"
    # What the suite left to CI (DEFERRED-TO-CI), which the verdict lists.
    [ ! -f "$dir/$s.deferred" ] || cat "$dir/$s.deferred" >> "$out/$suite.deferred"
  done
  [ -f "$dir/gate.done" ] || continue
  # A part with a blind spot is never kept: the next gate runs it again. Nor is one whose tree
  # heavy-run put on another develop tip than the one in the cache's name, which a merge between
  # start and dispatch does.
  parent=""
  [ "$out_file" = - ] || parent=$(sed -nE 's/^heavy-run: git: .* is commit [0-9a-f]+ on ([0-9a-f]{40}) .*/\1/p' "$out_file" | head -n 1)
  blind=false
  for s in ${suites//,/ }; do [ ! -s "$dir/$s.blind" ] || blind=true; done
  if [ "$cache" != - ] && [ -n "$parent" ] && [[ $cache == *"-$parent-"* ]] && [ "$blind" = false ]; then
    mkdir -p "$(dirname "$cache")"
    tmp=$(mktemp -d "$cache.XXXXXX")
    for s in ${suites//,/ }; do cp "$dir/$s.fails" "$dir/$s.blind" "$tmp/"; done
    cp "$dir/gate.done" "$tmp/"
    rm -rf "$cache"
    mv -T "$tmp" "$cache"
  fi
done < "$manifest"
for f in "$out"/*.fails "$out"/*.blind; do
  [ -e "$f" ] || continue
  sort -u -o "$f" "$f"
done
if [ "$complete" = true ]; then echo "rc=0" > "$out/gate.done"; fi
