#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# sandbox.sh up|down|address
#
# The sandbox service of the staging environment. `up` starts it,
# or replaces it when its image or the console's key changed; `down` removes it with
# every sandbox it ran; `address` prints the URL loop-console reaches it at.
#
# The API listens on the gateway of the core VPC's Docker network, which the emulator
# creates on the host's Docker. `up` and `address` therefore need the VPC to exist
# (LOOP_RUNTIME_VPC_ID).
#
# The service itself, and every sandbox it starts, runs on a rootless Docker daemon of a
# user of its own (sandbox-docker.sh), never on the host's root daemon: the API drives
# Docker for customer code, and the root daemon's socket is root on the host (#293).
#
# up reads:
#   LOOP_RUNTIME_VPC_ID      the core VPC, an output of infra-live
#   SANDBOX_GATEWAY_PUBKEY   base64 Ed25519 public keys the sandbox trusts, comma-separated:
#                            loop-console's and the platform MCP server's
#   SANDBOX_IMAGE            optional; default: the pin of the staging environment
#   REGISTRY_MIRROR_FILE     optional; the registry an image the host lacks is taken from
#   SANDBOX_DOCKER_HOST      optional; the rootless daemon, default: what sandbox-docker.sh prints
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE="$ROOT/infra/staging/sandbox/compose.yaml"
STATE="${SANDBOX_STATE_DIR:-/var/lib/loop-runtime-staging/sandbox}"
PORT="${SANDBOX_PORT:-8090}"
# What sandboxes are created from, pulled ahead so a first create does not wait for it.
WARM_IMAGES="${SANDBOX_WARM_IMAGES:-python:3.12-slim}"

log() { printf '[staging-sandbox] %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

gateway() {
  local vpc="${LOOP_RUNTIME_VPC_ID:?LOOP_RUNTIME_VPC_ID is not set}" network
  network="$(docker network ls -q --filter "label=aws-emulator.vpc-id=$vpc" | head -n1)"
  [ -n "$network" ] || fail "no Docker network for $vpc: the emulator has not created the VPC"
  docker network inspect "$network" -f '{{(index .IPAM.Config 0).Gateway}}'
}

# The rootless daemon the service runs on, started if it is not.
sandbox_docker_host() {
  if [ -z "${SANDBOX_DOCKER_HOST:-}" ]; then
    SANDBOX_DOCKER_HOST="$(bash "$ROOT/infra/staging/sandbox-docker.sh")" || fail "the rootless daemon is not available"
  fi
  printf '%s\n' "$SANDBOX_DOCKER_HOST"
}
# sdocker runs docker against the rootless daemon; plain docker is the host's.
sdocker() { DOCKER_HOST="$SANDBOX_DOCKER_HOST" docker "$@"; }
compose() { sdocker compose --project-directory "$STATE" -f "$COMPOSE" --env-file "$STATE/env" "$@"; }

# remove_service <docker|sdocker>: the service's containers, its sandboxes and its database
# on one daemon. Sandboxes and their guards go first: they are containers of the driver,
# not of the compose project, each with the volume that holds its agent.
remove_service() {
  local d="$1" containers leftover
  mapfile -t containers < <($d ps -aq --filter label=loopsandbox.managed=true)
  if [ "${#containers[@]}" -gt 0 ]; then $d rm -f -v "${containers[@]}" >/dev/null; fi
  mapfile -t leftover < <($d ps -aq --filter label=com.docker.compose.project=loop-sandbox)
  if [ "${#leftover[@]}" -gt 0 ]; then $d rm -f -v "${leftover[@]}" >/dev/null; fi
  $d volume rm -f loop-sandbox_postgres-data >/dev/null 2>&1 || true
}

# carry_templates <image>: the template images of the service (<repository>:template-*)
# that the host's daemon has and the rootless one lacks are copied across. The registry
# refuses an anonymous pull, and the templates were loaded on the host's daemon.
carry_templates() {
  local repository="${1%:*}" template
  while read -r template; do
    [ -n "$template" ] || continue
    sdocker image inspect "$template" >/dev/null 2>&1 && continue
    if docker save "$template" | sdocker load --quiet >/dev/null; then
      log "copied $template to the rootless daemon"
    else
      log "warning: could not copy $template to the rootless daemon"
    fi
  done < <(docker images --format '{{.Repository}}:{{.Tag}}' "$repository" | grep ':template-' || true)
}

# from_mirror <image>: an image the host does not have is pulled from the registry mirror
# of REGISTRY_MIRROR_FILE (the file infra/staging/registry-mirror.sh gives the nodes) and
# tagged with the name it was asked for. The host's Docker does not go through the mirror
# of the nodes, and the registry the pin names may refuse the host. Without the file, or
# for an image of another registry, compose pulls the image as before. The login lives in
# a directory removed on return, and the password travels on stdin.
from_mirror() {
  local image="$1" file="${REGISTRY_MIRROR_FILE:-/etc/loop-runtime-staging/registry-mirror.json}"
  local upstream mirror username mirrored config
  sdocker image inspect "$image" >/dev/null 2>&1 && return 0
  [ -f "$file" ] || return 0
  upstream="$(jq -r '.upstream // ""' "$file")"
  mirror="$(jq -r '.mirror // ""' "$file")"
  username="$(jq -r '.username // ""' "$file")"
  [ -n "$upstream" ] && [ -n "$mirror" ] && [ -n "$username" ] || fail "$file lacks upstream, mirror or username"
  case "$image" in "$upstream"/*) ;; *) return 0 ;; esac
  mirrored="$mirror/${image#"$upstream"/}"
  config="$(mktemp -d)"
  if jq -r '.password // ""' "$file" | sdocker --config "$config" login --username "$username" --password-stdin "$mirror" >/dev/null 2>&1 &&
    sdocker --config "$config" pull --quiet "$mirrored" >/dev/null; then
    sdocker tag "$mirrored" "$image"
    log "took $image from $mirror"
  else
    log "warning: $mirrored could not be pulled; compose will try $image"
  fi
  rm -rf "$config"
}

case "${1:-}" in
  address)
    address="$(gateway)"
    printf 'http://%s:%s\n' "$address" "$PORT"
    ;;

  up)
    : "${SANDBOX_GATEWAY_PUBKEY:?SANDBOX_GATEWAY_PUBKEY is not set}"
    image="${SANDBOX_IMAGE:-}"
    if [ -z "$image" ]; then
      env_file="$ROOT/infra/helmfile/environments/staging.yaml"
      tag="$(yq '.platformImages.tags."loopsandbox" // ""' "$env_file")"
      [ -n "$tag" ] || fail "platformImages.tags.loopsandbox is not set in $env_file"
      image="$(yq '.platformImages.registry' "$env_file" | sed 's:/*$::')/loopsandbox:$tag"
    fi
    address="$(gateway)"
    bind="$address:$PORT"
    SANDBOX_DOCKER_HOST="$(sandbox_docker_host)"
    # Before #293 the service ran on the host's root daemon and held the same address.
    remove_service docker

    # The database password and the key that encrypts tenant secrets are made once and
    # live as long as the database's volume: `down` removes the three together.
    install -d -m 0700 "$STATE"
    if [ ! -f "$STATE/secrets" ]; then
      (umask 077; printf 'SANDBOX_DB_PASSWORD=%s\nSANDBOX_SECRETS_KEY=%s\n' \
        "$(openssl rand -hex 24)" "$(openssl rand -hex 32)" >"$STATE/secrets")
    fi
    (umask 077; { cat "$STATE/secrets"
      printf 'SANDBOX_IMAGE=%s\nSANDBOX_GATEWAY_PUBKEY=%s\nSANDBOX_BIND=%s\nSANDBOX_DOCKER_SOCKET=%s\n' \
        "$image" "$SANDBOX_GATEWAY_PUBKEY" "$bind" "${SANDBOX_DOCKER_HOST#unix://}"
    } >"$STATE/env")

    from_mirror "$image"
    carry_templates "$image"
    compose up -d --wait --quiet-pull
    for _ in $(seq 1 60); do
      if curl -fsS --max-time 3 -o /dev/null "http://$bind/v1/readyz"; then
        for warm in $WARM_IMAGES; do sdocker pull --quiet "$warm" >/dev/null || log "warning: could not pull $warm"; done
        log "sandbox API $image ready on $bind"
        exit 0
      fi
      sleep 2
    done
    compose logs --tail 40 api >&2 || true
    fail "the sandbox API did not become ready on $bind"
    ;;

  down)
    SANDBOX_DOCKER_HOST="$(sandbox_docker_host)"
    if [ -f "$STATE/env" ]; then compose down --volumes --remove-orphans >/dev/null 2>&1 || true; fi
    remove_service sdocker
    # The service ran on the host's root daemon before #293; its leftovers there go too.
    remove_service docker
    rm -rf "$STATE"
    log "sandbox service removed"
    ;;

  *)
    echo "usage: $0 up|down|address" >&2
    exit 2
    ;;
esac
