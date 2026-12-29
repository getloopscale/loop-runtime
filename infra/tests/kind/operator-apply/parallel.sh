#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# Background jobs for install.sh, each named, whose failure is never lost. Source it, then:
#
#   background <name> <command...>   start the command, its output in $work/<name>.log
#   wait_background                  wait for every job; print each log under its name; when any
#                                    failed, name each failed job with its exit code on stderr and
#                                    return 1, after every other job has finished
#
# $work must be a directory, and `phase` a function, as install.sh defines them.

background_names=()
background_pids=()

background() {
  local name=$1
  shift
  "$@" >"${work:?parallel.sh needs the work directory of install.sh}/$name.log" 2>&1 &
  background_pids+=("$!")
  background_names+=("$name")
}

wait_background() {
  local i code failures=()
  for i in "${!background_pids[@]}"; do
    code=0
    wait "${background_pids[i]}" || code=$?
    echo "--- ${background_names[i]} (exit $code)"
    cat "$work/${background_names[i]}.log"
    if ((code != 0)); then
      failures+=("${background_names[i]} (exit $code)")
    fi
  done
  background_names=()
  background_pids=()
  if ((${#failures[@]} > 0)); then
    local f
    for f in "${failures[@]}"; do
      echo "install.sh: $f failed; its log is above, under --- ${f%% *}" >&2
    done
    return 1
  fi
}
