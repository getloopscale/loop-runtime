#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# without_network.sh <command...>: runs the command with every HTTP and HTTPS client pointed at a
# proxy that refuses the connection, Go's module proxy off and helm homes of its own. The chart
# tests download nothing (#2006): a test that reaches for a chart, an index or a module fails on
# the pull request that adds it, not on a later one the day a registry is slow.
#
# Loopback stays reachable, as Go never proxies it: the chart tests serve their records to helm
# from 127.0.0.1. Build the packages first (go test -run '^$'), so go needs no module download.
# Before the command, the script checks that the block holds: a request that still reaches
# the network fails the run instead of proving nothing.
set -euo pipefail

[ "$#" -gt 0 ] || { echo "without_network.sh: usage: without_network.sh <command...>" >&2; exit 2; }

dead=http://127.0.0.1:1
export HTTPS_PROXY=$dead https_proxy=$dead HTTP_PROXY=$dead http_proxy=$dead ALL_PROXY=$dead all_proxy=$dead
export NO_PROXY='' no_proxy=''
export GOPROXY=off GOFLAGS="${GOFLAGS:+$GOFLAGS }-mod=readonly"
homes=$(mktemp -d)
trap 'rm -rf "$homes"' EXIT
export HELM_CACHE_HOME=$homes/cache HELM_CONFIG_HOME=$homes/config HELM_DATA_HOME=$homes/data

# Any HTTP answer, a 401 included, means the request left the machine.
probe=https://ghcr.io/v2/
if curl -sS --max-time 20 -o /dev/null "$probe" 2>/dev/null; then
  echo "without_network.sh: $probe still answers through the blocked proxy, so the command would not prove it needs no network" >&2
  exit 1
fi

"$@"
