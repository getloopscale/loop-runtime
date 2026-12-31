#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# step-time.sh <record file> <step>: marks the start of a step of `task staging:platform` and
# prints how long the step before it took, as "platform-step: <step> took <seconds>s". The step
# `end` closes the last one. Only names and durations are printed, never a command or a value:
# the deploy log of 4249fb0 showed the platform script as one block, with no way to tell
# which of its steps the five minutes went to.
#
# The record holds the step under way and when it started. An external script rather than a
# shell function, because Task runs the platform script in its own shell interpreter.
set -euo pipefail

(( $# == 2 )) || { echo "usage: $0 <record file> <step>" >&2; exit 2; }
record="$1" step="$2"
[[ "$step" =~ ^[a-z0-9][a-z0-9-]*$ ]] || { echo "step-time: the step name '$step' is not lowercase words joined by hyphens" >&2; exit 2; }

now="$(date +%s%N)"
if [[ -s "$record" ]]; then
  read -r previous started <"$record"
  [[ "$previous" =~ ^[a-z0-9][a-z0-9-]*$ && "$started" =~ ^[0-9]+$ ]] \
    || { echo "step-time: $record holds no step and start time" >&2; exit 1; }
  ms=$(( (now - started) / 1000000 ))
  printf 'platform-step: %s took %d.%03ds\n' "$previous" $(( ms / 1000 )) $(( ms % 1000 ))
fi
if [[ "$step" == end ]]; then
  : >"$record"
else
  printf '%s %s\n' "$step" "$now" >"$record"
fi
