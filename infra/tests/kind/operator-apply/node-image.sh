#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# The kind node image of the operator kind cell with every image images.lock pins already in
# its containerd, so the cell's controllers start without a registry. kind-node-image.yml builds
# and publishes it; install.sh boots the cell from it when it exists.
#
#   node-image.sh ref     the image's reference: its tag is derived from kind.yaml's node image,
#                         the pinned lines of images.lock and this script, so a change to any of
#                         them names another image
#   node-image.sh choose  the image install.sh boots: ref when the registry serves it, otherwise
#                         kind.yaml's node image, said on stderr
#   node-image.sh build   builds ref on the local Docker daemon; nothing is pushed
#
# The images are fetched into the node's containerd by the digest images.lock pins, as install.sh
# pulls them, and left unpacked: kind's own node images import their images the same way, and the
# kubelet unpacks each on first use. A digest is the registry's index digest, which docker save
# would lose, so they are fetched by ctr inside the node and not loaded from the Docker daemon.
#
# Environment: KIND_NODE_REPOSITORY (default ghcr.io/<owner>/loopruntime-kind-node, owner from
# GITHUB_REPOSITORY_OWNER or getloopscale).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
images=$here/images.lock

# The node image kind.yaml boots, by digest.
base_image() {
  local image
  image=$(awk '$1 == "image:" { print $2; exit }' "$here/kind.yaml")
  [[ $image =~ ^kindest/node:v[0-9.]+@sha256:[0-9a-f]{64}$ ]] || {
    echo "node-image.sh: kind.yaml's node image '$image' is not kindest/node:<version>@sha256:<digest>" >&2
    exit 1
  }
  printf '%s' "$image"
}

# The repository, tag and digest of every image images.lock pins.
pinned_lines() {
  local lines
  lines=$(awk '$1 !~ /^#/ && NF == 3 { print $1 "\t" $2 "\t" $3 }' "$images")
  [ -n "$lines" ] || { echo "node-image.sh: $images pins no image" >&2; exit 1; }
  printf '%s\n' "$lines"
}

ref() {
  local base version owner repository sum
  base=$(base_image)
  version=${base#kindest/node:}
  version=${version%%@*}
  owner=$(printf '%s' "${GITHUB_REPOSITORY_OWNER:-getloopscale}" | tr '[:upper:]' '[:lower:]')
  repository=${KIND_NODE_REPOSITORY:-ghcr.io/$owner/loopruntime-kind-node}
  sum=$({ printf 'base\t%s\n' "$base"; pinned_lines; cat "$here/node-image.sh"; } | sha256sum | cut -c1-20)
  printf '%s:%s-%s' "$repository" "$version" "$sum"
}

choose() {
  local image
  image=$(ref)
  if docker pull -q "$image" >/dev/null 2>&1; then
    echo "node-image.sh: booting $image, which holds every image images.lock pins" >&2
    printf '%s' "$image"
    return
  fi
  echo "node-image.sh: the registry does not serve $image (not published for this lock yet, or no read access); booting $(base_image), and install.sh pulls the pinned images" >&2
  printf '%s' "$(base_image)"
}

build() {
  local image base repository digest i failed=0
  image=$(ref)
  base=$(base_image)
  docker pull -q "$base" >/dev/null
  # containerd alone, as kind's node image build runs it: no systemd, no kubelet. --init reaps
  # containerd once it stops; sleep, as PID 1, would leave it a zombie.
  cid=$(docker run -d --init --privileged --tmpfs /run --tmpfs /tmp --entrypoint sleep "$base" infinity)
  trap 'docker rm -f "$cid" >/dev/null 2>&1 || true' EXIT
  docker exec "$cid" bash -c 'nohup containerd >/tmp/containerd.log 2>&1 &'
  for _ in $(seq 1 60); do
    docker exec "$cid" ctr version >/dev/null 2>&1 && break
    sleep 1
  done
  docker exec "$cid" ctr version >/dev/null || { docker exec "$cid" cat /tmp/containerd.log >&2; exit 1; }

  local pids=() refs=()
  while IFS=$'\t' read -r repository _ digest; do
    docker exec "$cid" ctr --namespace=k8s.io content fetch --platform linux/amd64 "$repository@$digest" >"/tmp/node-image.fetch.${#pids[@]}.log" 2>&1 &
    pids+=("$!")
    refs+=("$repository@$digest")
  done < <(pinned_lines)
  for i in "${!pids[@]}"; do
    if ! wait "${pids[i]}"; then
      cat "/tmp/node-image.fetch.$i.log" >&2
      echo "node-image.sh: ${refs[i]} did not fetch" >&2
      failed=1
    fi
  done
  (( failed == 0 )) || exit 1

  # Every pinned image is in the store under its digest, pinned so the kubelet's image garbage
  # collection keeps it.
  for i in "${!refs[@]}"; do
    docker exec "$cid" ctr --namespace=k8s.io images label "${refs[i]}" io.cri-containerd.pinned=pinned >/dev/null
  done
  local listed
  listed=$(docker exec "$cid" ctr --namespace=k8s.io images ls -q)
  for i in "${!refs[@]}"; do
    grep -qxF "${refs[i]}" <<<"$listed" || { echo "node-image.sh: ${refs[i]} is not in the node's image store" >&2; exit 1; }
  done

  # containerd stops before the commit, so its database is closed.
  docker exec "$cid" pkill -TERM -x containerd
  for _ in $(seq 1 30); do
    docker exec "$cid" pgrep -x containerd >/dev/null || break
    sleep 1
  done
  ! docker exec "$cid" pgrep -x containerd >/dev/null || { echo "node-image.sh: containerd did not stop" >&2; exit 1; }
  docker commit \
    --change 'ENTRYPOINT ["/usr/local/bin/entrypoint", "/sbin/init"]' \
    --change 'CMD []' \
    "$cid" "$image" >/dev/null

  # The image boots like the one it was built from: same entrypoint, command, environment and
  # stop signal.
  local want got
  want=$(docker image inspect -f '{{json .Config.Entrypoint}} {{json .Config.Cmd}} {{json .Config.Env}} {{.Config.StopSignal}}' "$base")
  got=$(docker image inspect -f '{{json .Config.Entrypoint}} {{json .Config.Cmd}} {{json .Config.Env}} {{.Config.StopSignal}}' "$image")
  [ "$want" = "$got" ] || { echo "node-image.sh: $image boots with '$got', $base with '$want'" >&2; exit 1; }
  echo "node-image.sh: built $image" >&2
  printf '%s' "$image"
}

case "${1:-}" in
  ref) ref ;;
  choose) choose ;;
  build) build ;;
  *) echo "usage: node-image.sh ref|choose|build" >&2; exit 2 ;;
esac
