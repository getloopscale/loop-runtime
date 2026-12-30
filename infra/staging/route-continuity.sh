#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# route-continuity.sh record <state dir> <cell context>...
# route-continuity.sh check <state dir>
#
# Fails a deploy that stops a tenant app from answering (#1324). `record` runs before the deploy
# touches the API or the cells; `check` runs after the cells' sync. Each judges two things.
#
# Hosts. `record` lists the host of every route of a tenant IngressRoute (namespaces
# loop-runtime-tn-*) and asks each for / over HTTPS, as a visitor would. A host answered when it
# returned a whole response with a status from 200 to 499 other than 404, Traefik's answer for a
# route it does not serve. A 429 counts: Traefik's rate limit answers it from inside the route,
# so the route is served. `check` asks again every host that answered, and fails when one of
# them no longer does, naming the host and both statuses.
#
# Routers. A visitor reaches one Traefik replica, and a cell runs several, so a public answer
# does not prove that every replica serves the route. `record` reads each replica's routers from
# its API (routerapi, 127.0.0.1:9001 in the pod, through a port forward) and keeps the enabled
# routers of tenant namespaces; `check` requires each of them enabled on every replica the cell
# runs after the sync, naming the router and the replica that lacks it.
#
# An app at zero wakes on the first request, which the KEDA HTTP interceptor holds for up to
# 120 s (infra/helm/keda-http-addon/values.yaml), so `record` gives each request
# ROUTE_CONTINUITY_BASELINE_TIMEOUT seconds (130). A host that did not answer then is not
# judged, and is named. `check` asks only what is not resolved yet, all at once (at most
# ROUTE_CONTINUITY_PARALLEL, 8, at a time), every ROUTE_CONTINUITY_INTERVAL seconds (5), for up
# to ROUTE_CONTINUITY_WAIT seconds (150, a cold start and a router's reload); no request runs
# past that deadline. A host is asked at most once an interval, far below the cells' rate limit
# of 100 requests a second from one client.
#
# When nothing answered before the deploy, as on the first deploy after a rebuild, both steps say
# "no tenant routes to judge": such a deploy proved nothing about routes.
set -euo pipefail

log() { printf 'route-continuity: %s\n' "$*" >&2; }

parallel=${ROUTE_CONTINUITY_PARALLEL:-8}
interval=${ROUTE_CONTINUITY_INTERVAL:-5}

# probe <host> <seconds> prints the status of GET https://<host>/, or 000 when no whole response
# came back in time: curl's failure (a timeout, a cut transfer) wins over the status it printed.
probe() {
  local code
  if code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time "$2" "https://$1/"); then
    printf '%s %s\n' "$1" "$code"
  else
    printf '%s 000\n' "$1"
  fi
}
export -f probe

# settle <host> <deadline> asks the host every ROUTE_CONTINUITY_INTERVAL seconds until it is
# served or the deadline (seconds since the epoch) comes, and prints "<host> <last status>".
# No request runs past the deadline.
settle() {
  local host=$1 deadline=$2 left line code
  while :; do
    left=$(( deadline - $(date +%s) ))
    (( left < 1 )) && left=1
    line=$(probe "$host" "$left")
    code=${line##* }
    if answered "$code" || (( $(date +%s) + ROUTE_CONTINUITY_INTERVAL >= deadline )); then
      printf '%s\n' "$line"
      return
    fi
    sleep "$ROUTE_CONTINUITY_INTERVAL"
  done
}

# probe_all <seconds> reads hosts and prints "<host> <status>" for each, ROUTE_CONTINUITY_PARALLEL at a time.
probe_all() {
  xargs -r -P "$parallel" -I{} bash -c 'probe "$1" "$2"' _ {} "$1"
}

# answered reports whether a status says the route was served.
answered() {
  local code=$1
  [[ "$code" =~ ^[0-9]{3}$ ]] && (( code >= 200 && code < 500 && code != 404 ))
}
export -f answered settle
export ROUTE_CONTINUITY_INTERVAL=$interval

# routers <cell> prints "<pod> <router>" for every enabled router of a tenant namespace on every
# Traefik replica of the cell.
routers() {
  local cell=$1 pod out pf port
  for pod in $(kubectl --context "$cell" -n traefik get pods -l app.kubernetes.io/name=traefik \
    --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}'); do
    out=$(mktemp)
    kubectl --context "$cell" -n traefik port-forward "pod/$pod" :9001 >"$out" 2>&1 &
    pf=$!
    port=""
    for _ in $(seq 1 50); do
      port=$(sed -nE 's/^Forwarding from 127\.0\.0\.1:([0-9]+) .*/\1/p' "$out" | head -1)
      [[ -n "$port" ]] && break
      sleep 0.2
    done
    if [[ -z "$port" ]]; then
      kill "$pf" 2>/dev/null || true
      log "no port forward to $cell/$pod: $(cat "$out")"
      rm -f "$out"
      return 1
    fi
    if ! curl -sf --max-time 20 "http://127.0.0.1:$port/api/http/routers?per_page=100000" |
      jq -r --arg pod "$pod" '.[] | select(.status == "enabled") | select(.name | startswith("loop-runtime-tn-")) | select(.entryPoints != ["preview"]) | "\($pod) \(.name)"'; then
      kill "$pf" 2>/dev/null || true
      rm -f "$out"
      log "cannot read the routers of $cell/$pod"
      return 1
    fi
    kill "$pf" 2>/dev/null || true
    wait "$pf" 2>/dev/null || true
    rm -f "$out"
  done
}

# judged counts the hosts of a hosts file that answered.
judged() {
  local host code n=0
  while read -r host code; do
    if answered "$code"; then n=$((n + 1)); fi
  done <"$1"
  echo "$n"
}

# A preview twin, a route on the router's private preview entry point alone, lives only while
# the cell checks a candidate instance and is gone once the stable route switches (#1967):
# neither its router nor its host is judged, in record or in check.
cmd=${1:-}
state=${2:-}
case "$cmd" in
  record)
    (( $# > 2 )) || { log "usage: $0 record <state dir> <cell context>..."; exit 2; }
    shift 2
    mkdir -p "$state"
    printf '%s\n' "$@" >"$state/cells"
    for cell in "$@"; do
      kubectl --context "$cell" get ingressroutes.traefik.io -A -o json |
        jq -r '.items[] | select(.metadata.namespace | startswith("loop-runtime-tn-")) | select(.spec.entryPoints != ["preview"]) | .spec.routes[]?.match // empty' |
        { grep -oE 'Host\(`[^`]+`\)' || true; } | sed -E 's/^Host\(`(.*)`\)$/\1/'
    done | sort -u | probe_all "${ROUTE_CONTINUITY_BASELINE_TIMEOUT:-130}" | sort >"$state/hosts"
    for cell in "$@"; do
      routers "$cell" | awk '{print $2}' | sort -u | sed "s|^|$cell |"
    done >"$state/routers"
    hosts=$(wc -l <"$state/hosts" | tr -d ' ')
    answering=$(judged "$state/hosts")
    while read -r host code; do
      answered "$code" || log "$host answered $code before the deploy: not judged"
    done <"$state/hosts"
    if (( answering == 0 )) && [[ ! -s "$state/routers" ]]; then
      log "no tenant routes to judge: $hosts tenant hosts, none answering before the deploy, and no enabled tenant router"
    else
      log "recorded $hosts tenant hosts, $answering of them answering, and $(wc -l <"$state/routers" | tr -d ' ') enabled tenant routers"
    fi
    ;;
  check)
    (( $# == 2 )) || { log "usage: $0 check <state dir>"; exit 2; }
    [[ -r "$state/hosts" && -r "$state/routers" ]] || { log "cannot read $state: run record before the deploy"; exit 2; }
    answering=$(judged "$state/hosts")
    if (( answering == 0 )) && [[ ! -s "$state/routers" ]]; then
      log "no tenant routes to judge: no tenant host answered and no tenant router was enabled before the deploy"
      exit 0
    fi
    wait_for=${ROUTE_CONTINUITY_WAIT:-150}
    deadline=$(( $(date +%s) + wait_for ))
    # Each host that answered before is asked until it is served again, all at once.
    still=$(mktemp)
    while read -r host code; do
      if answered "$code"; then echo "$host"; fi
    done <"$state/hosts" | xargs -r -P "$parallel" -I{} bash -c 'settle "$1" "$2"' _ {} "$deadline" |
      while read -r host code; do
        answered "$code" || echo "$host $code"
      done >"$still"
    # Then every replica must serve every router, asked again until the same deadline.
    while :; do
      broken_routers=()
      while read -r cell; do
        want=$(awk -v c="$cell" '$1 == c {print $2}' "$state/routers")
        [[ -z "$want" ]] && continue
        have=$(routers "$cell" || true)
        for pod in $(kubectl --context "$cell" -n traefik get pods -l app.kubernetes.io/name=traefik \
          --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}'); do
          for router in $want; do
            grep -qxF "$pod $router" <<<"$have" || broken_routers+=("$cell/$pod does not serve router $router, enabled before the deploy")
          done
        done
      done <"$state/cells"
      (( ${#broken_routers[@]} == 0 )) && break
      (( $(date +%s) + interval >= deadline )) && break
      sleep "$interval"
    done
    if [[ ! -s "$still" ]] && (( ${#broken_routers[@]} == 0 )); then
      log "all $answering tenant hosts and $(wc -l <"$state/routers" | tr -d ' ') tenant routers still served after the deploy"
      exit 0
    fi
    while read -r host code; do
      log "$host answered $(awk -v h="$host" '$1 == h {print $2}' "$state/hosts") before the deploy and $code after it"
    done <"$still"
    for b in "${broken_routers[@]}"; do log "$b"; done
    log "$(wc -l <"$still" | tr -d ' ') tenant hosts and ${#broken_routers[@]} replica routers stopped being served after the deploy (for ${wait_for}s). Not going on."
    exit 1
    ;;
  *)
    log "usage: $0 record <state dir> <cell context>... | check <state dir>"
    exit 2
    ;;
esac
