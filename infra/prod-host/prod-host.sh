#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# prod-host.sh, run as root on the machine that hosts the single host production
# (`prod-host`, getloopscale/loop-runtime#1910): today the second staging host, which also
# runs a staging cell-1 node and the validate's screens on its Docker engine.
#
# Production runs on k3s, with k3s's own containerd, and never on that Docker engine. The
# staging provisioner reaches the machine only through `docker system dial-stdio`
# (infra/staging/zone-host/zone-host.sh docker-access), and the rebuild and the teardown
# remove only Docker objects that carry their labels, so neither sees a production pod,
# image or volume. Nothing here runs a Docker command that changes anything: the Docker
# engine is only read, to find the subnets production must stay out of.
#
#   prod-host.sh check-cidrs
#       Fails when the pod or the service CIDR overlaps a network of the machine: every
#       Docker network's subnets and the staging ranges in STAGING_RANGES.
#   prod-host.sh disks
#       Production's own fixed-size filesystems, so it can never fill the disk staging runs
#       on, nor staging fill its own (the kubelet's eviction then measures these alone):
#       runtime (RUNTIME_SIZE: k3s with its containerd images, the kubelet, and
#       /var/log/pods bound from it) and storage (STORAGE_SIZE: the volumes). Each is an XFS
#       file in DISKS, allocated in full, loop-mounted by a systemd mount unit that k3s
#       requires. An image that already holds a filesystem is never formatted again. State
#       already in DATA, from an install before the disks, is copied onto them with k3s
#       stopped (prod-host.sh stop) and kept beside them as DATA.pre-disks until
#       drop-pre-disks.
#   prod-host.sh stop
#       Stops the unit and ends its pods' processes, leaving the disks mounted.
#   prod-host.sh drop-pre-disks
#       Removes DATA.pre-disks and /var/log/pods.pre-disks once the disks are mounted.
#   prod-host.sh install
#       check-cidrs, disks, then k3s K3S_VERSION, its binary verified against K3S_SHA256, as the unit
#       loopscale-prod-k3s.service (CPUWeight and MemoryMin over the Docker engine's
#       default), its configuration, and /etc/loopscale-prod/secrets (mode 700) for the
#       files the owner writes.
#   prod-host.sh reserve
#       Production's pods keep PODS_MEMORY_LOW of memory under contention: kubepods.slice, where
#       the kubelet runs them outside the unit's cgroup, gets MemoryLow by a drop-in, for the
#       slice the kubelet makes at its next start, and at once on the running slice. The staging
#       containers on the same machine are capped apart (infra/staging/zone-host/zone-host.sh
#       isolate). install runs it.
#   prod-host.sh firewall
#       HTTPS (443/tcp) from Cloudflare's ranges (cloudflare-ips.txt) alone, each rule
#       commented `loopscale-prod`. Nothing else opens: Traefik completes no handshake without
#       Cloudflare's origin-pull certificate, so the probe checks the site through Cloudflare's
#       hostnames, and the rule an earlier version opened to the probe is removed.
#   prod-host.sh secrets
#       Writes the Secrets the releases read by name (secrets.json) into k3s, from the files
#       the owner wrote in /etc/loopscale-prod/secrets and the values render-secrets.py
#       generates there once (generated.json). Refuses a directory that is not mode 700 or a
#       file that is not mode 600, owned by root, and lists the files missing, by name. No
#       value is printed, and nothing in the directory is replaced or removed.
#   prod-host.sh data-plane-keys
#       Runs the seed Job of data-plane-keys.yaml afresh, after a sync that installs or
#       changes a data-plane service: loop-console gets each service's address and a
#       platform-admin key the service minted. It removes the Job of the last run, applies the
#       file, waits for the Job to complete or fail (its activeDeadlineSeconds bounds the
#       wait), and prints the seed's log, which names services and never a key. A failed
#       seed fails here, with that log.
#   prod-host.sh diff <release>
#       Renders one release of core-selectors.txt from core's helmfile (environment
#       prod-host) and shows what applying it would change in k3s (kubectl diff). Changes
#       nothing.
#   prod-host.sh sync <release>
#       Syncs one release of core-selectors.txt from core's helmfile (environment
#       prod-host). Both run on k3s's kubeconfig and its context, `default`, where the
#       helmfile would otherwise look for the local k3d core, and with the helm, helmfile and
#       kubectl of TOOLS ahead on PATH. A release core-selectors.txt does not name is refused.
#   prod-host.sh uninstall
#       Stops the unit, ends the processes in its cgroup, and removes only what install
#       wrote: the binary, the units, /etc/rancher/{k3s,node}, /run/k3s, the disks and their
#       images (k3s state, kubelet, volumes, pod logs), k3s's own iptables chains and the
#       `loopscale-prod` ufw rules. The secrets the owner wrote stay.
#       The Docker engine, its containers, networks and volumes, and the staging firewall
#       rules stay as they are.
#
# Every command is idempotent. HOST_ROOT prefixes every path, for the tests.
set -euo pipefail

ROOT="${HOST_ROOT:-}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

K3S_VERSION=v1.34.13+k3s1
# sha256sum-amd64.txt of the release, https://github.com/k3s-io/k3s/releases/tag/v1.34.13%2Bk3s1
K3S_SHA256=b9a7c47aab81db66d0253378ddea0d06f8a6dca4dace7a26db3f00fa2f0e3717
K3S_URL="https://github.com/k3s-io/k3s/releases/download/${K3S_VERSION//+/%2B}/k3s"
# The tests, and only they (HOST_ROOT is set), hand in a binary of their own.
if [[ -n $ROOT ]]; then
  K3S_SHA256="${TEST_K3S_SHA256:-$K3S_SHA256}"
fi

POD_CIDR=10.88.0.0/16
SERVICE_CIDR=10.89.0.0/16
CLUSTER_DNS=10.89.0.10
# Ranges the machine uses outside Docker's networks or may route to: the staging VPC
# (10.40.0.0/16, its nodes on this machine), the metrics store tunnel (10.77.0.0/16), the
# tunnel between the hosts (10.78.0.0/16), the staging emulator's network on the staging
# host (172.29.0.0/16, routed through the VPC) and docker0 (172.17.0.0/16).
STAGING_RANGES=(10.40.0.0/16 10.77.0.0/16 10.78.0.0/16 172.29.0.0/16 172.17.0.0/16)

UNIT=loopscale-prod-k3s.service
BIN="$ROOT/usr/local/bin/k3s"
CONFIG_DIR="$ROOT/etc/rancher/k3s"
# Everything k3s keeps lives under DATA: its own state (data-dir), the kubelet's (root-dir)
# and the volumes (local-path). /etc/rancher holds its configuration and node password.
DATA=/var/lib/loopscale-prod
STORAGE="$DATA/storage"
POD_LOGS=/var/log/pods
# The kubelet writes container logs to /var/log/pods, a path it cannot move; nothing else on
# the machine writes there (the staging kind nodes keep theirs inside their containers).
POD_LOGS_SOURCE="$DATA/pod-logs"
DISKS=/var/lib/loopscale-prod-disks
# runtime: about 6 GB of images with every release, twice that while an upgrade's old images
# wait for the kubelet's garbage collection, the kubelet's own state, and the logs capped by
# container-log-max-size and container-log-max-files (about 25 containers of 30 MiB), with
# room left above the kubelet's 15% image and 10% eviction thresholds.
RUNTIME_SIZE=24G
# storage: platform-postgres's volumes (20 GiB of data and 5 GiB of WAL declared, which
# local-path does not enforce), with room for XFS's metadata. WAL that cannot be archived
# fills this filesystem and stops production's database, never staging.
STORAGE_SIZE=32G
STATE_DIRS=("$ROOT$DATA" "$ROOT$DATA.pre-disks" "$ROOT$POD_LOGS.pre-disks" "$ROOT/etc/rancher/k3s" "$ROOT/etc/rancher/node" "$ROOT/run/k3s" "$ROOT$DISKS")
SECRETS="$ROOT/etc/loopscale-prod/secrets"
UNITS="$ROOT/etc/systemd/system"
# The pods' memory production keeps when the machine runs short: with the staging slice's
# 14 GiB at most (zone-host.sh isolate), 8 GiB here leaves 9 of the 31 GiB to everything else.
PODS_SLICE=kubepods.slice
PODS_MEMORY_LOW=8G
CGROUP="$ROOT/sys/fs/cgroup/system.slice/$UNIT/cgroup.procs"
RULE_COMMENT=loopscale-prod
# The rule earlier versions opened to the probe on the ops host, which now goes through
# Cloudflare.
PROBE_RULE_COMMENT="$RULE_COMMENT https from the probe"

# The pinned helm, helmfile and kubectl the owner installed, and helm's own cache and
# configuration, kept apart from staging's.
TOOLS="$ROOT/opt/loopscale-prod/tools"
HELM_HOME="$ROOT/opt/loopscale-prod/helm"

fail() { echo "prod-host.sh: $*" >&2; exit 1; }
[[ $EUID -eq 0 || -n $ROOT ]] || fail "run as root"

# range <cidr>: prints the first and the last address of an IPv4 CIDR as integers.
range() {
  local cidr="$1" ip bits a b c d
  [[ $cidr =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})/([0-9]{1,2})$ ]] || return 1
  a=${BASH_REMATCH[1]} b=${BASH_REMATCH[2]} c=${BASH_REMATCH[3]} d=${BASH_REMATCH[4]} bits=${BASH_REMATCH[5]}
  ((a < 256 && b < 256 && c < 256 && d < 256 && bits <= 32)) || return 1
  ip=$(((a << 24) | (b << 16) | (c << 8) | d))
  local size=$((1 << (32 - bits)))
  local first=$((ip & ~(size - 1) & 0xFFFFFFFF))
  echo "$first $((first + size - 1))"
}

# overlaps <cidr> <cidr>: true when the two IPv4 CIDRs share an address.
overlaps() {
  local r1 r2
  r1=$(range "$1") || fail "'$1' is not an IPv4 CIDR"
  r2=$(range "$2") || fail "'$2' is not an IPv4 CIDR"
  read -r f1 l1 <<<"$r1"
  read -r f2 l2 <<<"$r2"
  ((f1 <= l2 && f2 <= l1))
}

# docker_subnets: the IPv4 subnets of every Docker network on this machine, one per line.
docker_subnets() {
  local network
  command -v docker >/dev/null || return 0
  for network in $(docker network ls --quiet); do
    docker network inspect --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}' "$network" | tr ' ' '\n'
  done | grep -E '^[0-9.]+/[0-9]+$' || true
}

check_cidrs() {
  local taken ours
  mapfile -t taken < <(printf '%s\n' "${STAGING_RANGES[@]}"; docker_subnets)
  overlaps "$POD_CIDR" "$SERVICE_CIDR" && fail "the pod CIDR $POD_CIDR overlaps the service CIDR $SERVICE_CIDR"
  for ours in "$POD_CIDR" "$SERVICE_CIDR"; do
    for net in "${taken[@]}"; do
      if overlaps "$ours" "$net"; then
        fail "$ours overlaps $net, a network of this machine: production would route into staging"
      fi
    done
  done
  echo "prod-host.sh: $POD_CIDR and $SERVICE_CIDR overlap none of: ${taken[*]}"
}

install_binary() {
  if [[ -x $BIN ]] && [[ "$(sha256sum "$BIN" | cut -d' ' -f1)" == "$K3S_SHA256" ]]; then
    return
  fi
  install -d -m 755 "$(dirname "$BIN")"
  curl -fsSL --retry 3 -o "$BIN.new" "$K3S_URL"
  local got
  got="$(sha256sum "$BIN.new" | cut -d' ' -f1)"
  if [[ $got != "$K3S_SHA256" ]]; then
    rm -f "$BIN.new"
    fail "k3s $K3S_VERSION has sha256 $got, want $K3S_SHA256"
  fi
  chmod 755 "$BIN.new"
  mv -f "$BIN.new" "$BIN"
}

write_config() {
  install -d -m 700 "$CONFIG_DIR"
  # host-gw: one node, so no VXLAN device next to staging's vx-vpc. Traefik, the service
  # load balancer and metrics-server come from the prod-host helmfile environment, never
  # from k3s's bundled manifests.
  local content="cluster-cidr: $POD_CIDR
service-cidr: $SERVICE_CIDR
cluster-dns: $CLUSTER_DNS
flannel-backend: host-gw
node-name: loopscale-prod
data-dir: $DATA/k3s
kubelet-arg:
  - root-dir=$DATA/kubelet
  - container-log-max-size=10Mi
  - container-log-max-files=3
default-local-storage-path: $STORAGE
write-kubeconfig-mode: \"0600\"
secrets-encryption: true
disable:
  - traefik
  - servicelb
  - metrics-server"
  (umask 077; printf '%s\n' "$content" >"$CONFIG_DIR/config.yaml.new")
  mv -f "$CONFIG_DIR/config.yaml.new" "$CONFIG_DIR/config.yaml"
}

# mount_unit <path>: the name systemd gives the mount unit of an absolute path.
mount_unit() {
  local path="${1#/}"
  path="${path//-/\\x2d}"
  echo "${path//\//-}.mount"
}

# fs_target <path>: the mount point of the filesystem that holds path.
fs_target() { findmnt --noheadings --output TARGET --target "$1"; }

# image <name> <size>: DISKS/<name>.img, allocated in full and formatted XFS once. An image
# that already holds a filesystem is left as it is: its data is production's.
image() {
  local img="$ROOT$DISKS/$1.img" type
  if [[ ! -e $img ]]; then
    # An XFS label holds 12 characters at most.
    (umask 077; fallocate --length "$2" "$img.new")
    mkfs.xfs -q -L "lsp-$1" "$img.new"
    mv -f "$img.new" "$img"
    return
  fi
  type="$(blkid --output value --match-tag TYPE "$img" || true)"
  [[ $type == xfs ]] || fail "$img exists and holds no XFS filesystem ($type): refusing to format it"
}

# write_mount <where> <what> <type> <options> [<after>]: a mount unit of production's.
write_mount() {
  local where="$1" what="$2" type="$3" options="$4" after="${5:-}" deps=""
  if [[ -n $after ]]; then
    deps="Requires=$after
After=$after
"
  fi
  printf '%s\n' "# One of production's own filesystems (prod-host.sh disks).
[Unit]
Description=LoopScale production: $where
${deps}Before=$UNIT

[Mount]
What=$what
Where=$where
Type=$type
Options=$options

[Install]
WantedBy=multi-user.target" >"$UNITS/$(mount_unit "$where")"
}

# copy_onto_disks: state an install before the disks left in DATA and POD_LOGS, copied onto
# the new filesystems with k3s stopped, the originals kept as *.pre-disks.
copy_onto_disks() {
  systemctl is-active --quiet "$UNIT" && fail "$UNIT is running: stop it first (prod-host.sh stop)"
  # A pod still running writes to the state being copied, and the copy is not consistent.
  [[ -z "$(pod_pids)" ]] || fail "production's pods are still running: stop them first (prod-host.sh stop)"
  local new="$ROOT$DISKS/new"
  install -d -m 700 "$new"
  mount -o loop,noatime "$ROOT$DISKS/runtime.img" "$new"
  install -d -m 700 "$new/storage" "$new/pod-logs"
  mount -o loop,noatime "$ROOT$DISKS/storage.img" "$new/storage"
  rsync -aHAX --numeric-ids --exclude=/storage/ "$ROOT$DATA/" "$new/"
  rsync -aHAX --numeric-ids "$ROOT$STORAGE/" "$new/storage/"
  if [[ -d $ROOT$POD_LOGS ]]; then
    rsync -aHAX --numeric-ids "$ROOT$POD_LOGS/" "$new/pod-logs/"
  fi
  umount "$new/storage"
  umount "$new"
  rmdir "$new"
  mv "$ROOT$DATA" "$ROOT$DATA.pre-disks"
  if [[ -d $ROOT$POD_LOGS ]]; then
    mv "$ROOT$POD_LOGS" "$ROOT$POD_LOGS.pre-disks"
  fi
  echo "prod-host.sh: state copied onto the disks; the originals are in $DATA.pre-disks and $POD_LOGS.pre-disks"
}

disks() {
  install -d -m 700 "$ROOT$DISKS"
  image runtime "$RUNTIME_SIZE"
  image storage "$STORAGE_SIZE"
  if [[ -d $ROOT$DATA ]] && ! mountpoint -q "$ROOT$DATA" && [[ -n "$(ls -A "$ROOT$DATA")" ]]; then
    copy_onto_disks
  fi
  install -d -m 700 "$ROOT$DATA"
  install -d -m 755 "$ROOT$POD_LOGS" "$UNITS"
  local runtime storage logs
  runtime="$(mount_unit "$DATA")"
  storage="$(mount_unit "$STORAGE")"
  logs="$(mount_unit "$POD_LOGS")"
  write_mount "$DATA" "$DISKS/runtime.img" xfs loop,noatime
  write_mount "$STORAGE" "$DISKS/storage.img" xfs loop,noatime "$runtime"
  write_mount "$POD_LOGS" "$POD_LOGS_SOURCE" none bind "$runtime"
  systemctl daemon-reload
  systemctl enable --now --quiet "$runtime"
  install -d -m 700 "$ROOT$STORAGE" "$ROOT$POD_LOGS_SOURCE"
  # The bind is the logs' only way onto the runtime disk: a source on another filesystem
  # would put them back on the machine's.
  [[ "$(fs_target "$ROOT$POD_LOGS_SOURCE")" == "$ROOT$DATA" ]] ||
    fail "$POD_LOGS_SOURCE is not on the runtime disk mounted at $DATA: refusing to bind $POD_LOGS to it"
  systemctl enable --now --quiet "$storage" "$logs"
  [[ "$(fs_target "$ROOT$STORAGE")" == "$ROOT$STORAGE" ]] || fail "$STORAGE is not mounted from its disk"
  echo "prod-host.sh: $DATA ($RUNTIME_SIZE), $STORAGE ($STORAGE_SIZE) and $POD_LOGS on production's own disks"
}

# The pods' processes live in kubepods.slice, outside the unit's cgroup, so stopping the unit
# leaves them running: a database among them keeps writing to its volume. Only production's
# kubelet uses this slice; the staging kind nodes keep theirs inside their containers' scopes.
PODS_CGROUP="$ROOT/sys/fs/cgroup/kubepods.slice"
POD_STOP_SECONDS=90
if [[ -n $ROOT ]]; then
  POD_STOP_SECONDS="${TEST_POD_STOP_SECONDS:-$POD_STOP_SECONDS}"
fi

# pod_pids: every process in production's pod cgroups, one per line.
pod_pids() {
  [[ -d $PODS_CGROUP ]] || return 0
  find "$PODS_CGROUP" -name cgroup.procs -exec cat {} + 2>/dev/null | sort -u
}

# stop_k3s: the unit, then the pods: SIGTERM, which shuts PostgreSQL down cleanly, and
# SIGKILL for what is left after POD_STOP_SECONDS. Last, the containers' shims in the unit's
# cgroup (KillMode=process keeps them running when k3s stops).
stop_k3s() {
  if systemctl is-active --quiet "$UNIT"; then
    systemctl stop "$UNIT"
  fi
  local pids i
  mapfile -t pids < <(pod_pids)
  # env runs kill(1), not the shell's builtin, so the tests' stub sees what is signalled.
  if ((${#pids[@]})); then
    env kill -TERM "${pids[@]}" 2>/dev/null || true
    for ((i = 0; i < POD_STOP_SECONDS; i++)); do
      [[ -z "$(pod_pids)" ]] && break
      sleep 1
    done
    mapfile -t pids < <(pod_pids)
    if ((${#pids[@]})); then
      env kill -KILL "${pids[@]}" 2>/dev/null || true
    fi
  fi
  if [[ -r $CGROUP ]]; then
    local pid
    while read -r pid; do
      [[ -n $pid ]] && kill -9 "$pid" 2>/dev/null || true
    done <"$CGROUP"
  fi
}

# unmount_pods: the mounts k3s's pods left under /run/k3s and the kubelet's root.
unmount_pods() {
  local mount
  for mount in $(findmnt --list --noheadings --output TARGET | grep -E "^($ROOT/run/k3s|$ROOT$DATA/kubelet)/" | sort -r); do
    umount "$mount" || umount --lazy "$mount"
  done
}

stop() {
  stop_k3s
  unmount_pods
  echo "prod-host.sh: $UNIT stopped; the disks stay mounted"
}

drop_pre_disks() {
  mountpoint -q "$ROOT$DATA" || fail "$DATA is not mounted from its disk: keeping $DATA.pre-disks"
  rm -rf "$ROOT$DATA.pre-disks" "$ROOT$POD_LOGS.pre-disks"
  echo "prod-host.sh: removed $DATA.pre-disks and $POD_LOGS.pre-disks"
}

reserve() {
  install -d -m 755 "$UNITS/$PODS_SLICE.d"
  printf '# Written by infra/prod-host/prod-host.sh reserve.\n[Slice]\nMemoryLow=%s\n' "$PODS_MEMORY_LOW" \
    >"$UNITS/$PODS_SLICE.d/50-loopscale-prod-reserve.conf"
  systemctl daemon-reload
  if systemctl is-active --quiet "$PODS_SLICE"; then
    systemctl set-property --runtime "$PODS_SLICE" "MemoryLow=$PODS_MEMORY_LOW"
  fi
  echo "prod-host.sh: production's pods keep $PODS_MEMORY_LOW of memory ($PODS_SLICE)"
}

install_host() {
  check_cidrs
  install_binary
  disks
  write_config
  install -d -m 700 "$ROOT/etc/loopscale-prod" "$SECRETS"
  install -d -m 755 "$UNITS"
  install -m 644 "$HERE/systemd/$UNIT" "$UNITS/$UNIT"
  systemctl daemon-reload
  systemctl enable --quiet "$UNIT"
  systemctl start "$UNIT"
  reserve
  echo "prod-host.sh: k3s $K3S_VERSION runs as $UNIT"
}

firewall() {
  local list="$HERE/cloudflare-ips.txt" cidr count=0
  while read -r cidr; do
    [[ -z $cidr || $cidr == \#* ]] && continue
    ufw allow proto tcp from "$cidr" to any port 443 comment "$RULE_COMMENT https from cloudflare" >/dev/null
    count=$((count + 1))
  done <"$list"
  ((count > 0)) || fail "$list lists no range"
  remove_rules "$PROBE_RULE_COMMENT"
  echo "prod-host.sh: 443/tcp open to $count Cloudflare ranges"
}

# apply_secrets: the Secrets of secrets.json, rendered from SECRETS and applied in one
# request. render-secrets.py writes to the pipe alone, so no value reaches the terminal.
apply_secrets() {
  command -v python3 >/dev/null || fail "secrets needs python3"
  command -v openssl >/dev/null || fail "secrets needs openssl"
  [[ -d $SECRETS ]] || fail "$SECRETS does not exist: run install, then write the owner's files"
  python3 -I "$HERE/render-secrets.py" "$HERE/secrets.json" "$SECRETS" | k3s kubectl apply -f - |
    sed 's/^/prod-host.sh: /'
}

SEED_NAMESPACE=loop-runtime-system
SEED_JOB=loop-runtime-data-plane-keys

data_plane_keys() {
  local conditions
  k3s kubectl -n "$SEED_NAMESPACE" delete job "$SEED_JOB" --ignore-not-found --wait=true >/dev/null
  k3s kubectl apply -f - <"$HERE/data-plane-keys.yaml" | sed 's/^/prod-host.sh: /'
  while :; do
    conditions=$(k3s kubectl -n "$SEED_NAMESPACE" get job "$SEED_JOB" \
      -o jsonpath='{.status.conditions[?(@.status=="True")].type}') ||
      fail "job/$SEED_JOB could not be read"
    [[ " $conditions " == *" Complete "* || " $conditions " == *" Failed "* ]] && break
    sleep 2
  done
  k3s kubectl -n "$SEED_NAMESPACE" logs "job/$SEED_JOB" --all-containers=true | sed 's/^/prod-host.sh: seed: /'
  [[ " $conditions " == *" Complete "* ]] ||
    fail "the data-plane admin keys seed did not complete (job/$SEED_JOB in $SEED_NAMESPACE)"
}

# core_helmfile <release> <helmfile args...>: runs core's helmfile for one release that
# core-selectors.txt names, on k3s.
core_helmfile() {
  local release="$1"
  shift
  local selectors
  selectors=$(grep -v '^#' "$HERE/core-selectors.txt") || fail "infra/prod-host/core-selectors.txt names no release"
  [[ -n $release ]] && grep -qxF -- "$release" <<< "$selectors" ||
    fail "'$release' is not a release prod-host syncs (infra/prod-host/core-selectors.txt)"
  PATH="$TOOLS:$PATH" KUBECONFIG="$CONFIG_DIR/k3s.yaml" LOOP_RUNTIME_CORE_CONTEXT=default \
    HELM_CACHE_HOME="$HELM_HOME/cache" HELM_CONFIG_HOME="$HELM_HOME/config" \
    helmfile -f "$HERE/../helmfile/core.helmfile.yaml.gotmpl" -e prod-host -l "name=$release" "$@"
}

# diff_release <release>: kubectl diff exits 1 when there are differences, more on an error.
diff_release() {
  local rc=0
  core_helmfile "${1:-}" template --skip-deps | k3s kubectl diff -f - || rc=$?
  ((rc <= 1)) || fail "kubectl diff of ${1:-} failed (exit $rc)"
}

# remove_rules [comment]: deletes every ufw rule whose comment starts with the comment
# (RULE_COMMENT by default), from the last number down so the numbers ahead stay valid.
remove_rules() {
  local comment="${1:-$RULE_COMMENT}" numbers n
  mapfile -t numbers < <(ufw status numbered | grep -F "# $comment" | sed -E 's/^\[ *([0-9]+)\].*/\1/' | sort -rn)
  for n in "${numbers[@]}"; do
    [[ -n $n ]] && ufw --force delete "$n" >/dev/null
  done
}

uninstall() {
  stop_k3s
  systemctl disable --quiet "$UNIT" 2>/dev/null || true
  rm -f "$UNITS/$UNIT" "$UNITS/$PODS_SLICE.d/50-loopscale-prod-reserve.conf"
  rmdir "$UNITS/$PODS_SLICE.d" 2>/dev/null || true
  local unit
  for unit in "$(mount_unit "$POD_LOGS")" "$(mount_unit "$STORAGE")" "$(mount_unit "$DATA")"; do
    systemctl disable --now --quiet "$unit" 2>/dev/null || true
    rm -f "$UNITS/$unit"
  done
  systemctl daemon-reload
  local mount
  for mount in $(findmnt --list --noheadings --output TARGET | grep -E "^($ROOT/run/k3s|$ROOT$DATA|$ROOT$POD_LOGS)(/|$)" | sort -r); do
    umount "$mount" || umount --lazy "$mount"
  done
  ip link delete cni0 2>/dev/null || true
  # k3s's own chains only. Docker's chains, ufw's and the zone link's rules stay.
  local save
  for save in iptables ip6tables; do
    "$save-save" | grep -vE 'KUBE-|CNI-|FLANNEL|flannel' | "$save-restore"
  done
  remove_rules
  rm -rf "${STATE_DIRS[@]}" "$BIN"
  echo "prod-host.sh: production removed; the Docker engine was not touched"
}

case "${1:-}" in
  check-cidrs) check_cidrs ;;
  disks) disks ;;
  stop) stop ;;
  drop-pre-disks) drop_pre_disks ;;
  install) install_host ;;
  reserve) reserve ;;
  firewall) firewall ;;
  secrets) apply_secrets ;;
  data-plane-keys) data_plane_keys ;;
  diff) diff_release "${2:-}" ;;
  sync) core_helmfile "${2:-}" sync ;;
  uninstall) uninstall ;;
  *) fail "usage: prod-host.sh check-cidrs|disks|stop|drop-pre-disks|install|reserve|firewall|secrets|data-plane-keys|diff <release>|sync <release>|uninstall" ;;
esac
