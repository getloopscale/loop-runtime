# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
# shellcheck shell=bash
# What install.sh does on the host that runs kind, the same on a GitHub runner (a user with sudo)
# and in a heavy-run job (root, no sudo, no ip binary, no NET_ADMIN, its Docker daemon sharing the
# job's network). Sourced by install.sh.

# as_root <command...>: the command as root, itself when already root, through sudo otherwise.
as_root() {
  if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi
}

# route_pod_range <pod CIDR> <node address> <node container>: routes the node's pod range through
# the node, from a container of the node's own image (it has ip, and is already pulled) on the
# host's network with NET_ADMIN alone, so the caller needs neither ip nor NET_ADMIN. On a runner the
# host's network is the runner's; in a heavy-run job it is the job's, which its daemon shares.
route_pod_range() {
  local image
  image=$(docker inspect -f '{{.Config.Image}}' "$3") || return 1
  docker run --rm --network host --cap-drop ALL --cap-add NET_ADMIN --entrypoint ip "$image" route add "$1" via "$2"
}

# kind_env <name> <value>: prints name=value for the tests, and appends it to KIND_ENV_FILE when set,
# else to GITHUB_ENV in Actions.
kind_env() {
  local file=${KIND_ENV_FILE:-${GITHUB_ENV:-}}
  echo "$1=$2"
  if [ -n "$file" ]; then echo "$1=$2" >>"$file"; fi
}
