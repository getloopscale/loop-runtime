#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# sandbox-docker.sh
#
# Makes sure the rootless Docker daemon the staging sandbox service runs on is up, and
# prints its DOCKER_HOST. The daemon belongs to a system user of its own, so the sandbox
# API, which drives Docker to run customer code, holds no root on the host: a container
# that escaped would land as that user (#293). Every step is idempotent; `sandbox.sh up`
# runs this on every deploy.
#
# Reads:
#   SANDBOX_DOCKER_USER        optional; default loopsandbox
#   SANDBOX_DOCKER_SUBID_BASE  optional; first subordinate id of the user, default 300000
set -euo pipefail

USER_NAME="${SANDBOX_DOCKER_USER:-loopsandbox}"
SUBID_BASE="${SANDBOX_DOCKER_SUBID_BASE:-300000}"
SUBID_COUNT=65536
HOME_DIR="/var/lib/$USER_NAME"

log() { printf '[staging-sandbox-docker] %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

[ "$(id -u)" -eq 0 ] || fail "run as root: it creates a user and changes systemd and AppArmor"

# newuidmap/newgidmap give the user its id range; slirp4netns is the daemon's network;
# dbus-user-session lets systemd run the user's daemon.
missing=()
for pkg in uidmap slirp4netns dbus-user-session; do
  dpkg -s "$pkg" >/dev/null 2>&1 || missing+=("$pkg")
done
if [ "${#missing[@]}" -gt 0 ]; then
  log "installing ${missing[*]}"
  DEBIAN_FRONTEND=noninteractive apt-get install -y -q "${missing[@]}" >/dev/null
fi
command -v dockerd-rootless-setuptool.sh >/dev/null || fail "docker-ce-rootless-extras is not installed"

if ! id -u "$USER_NAME" >/dev/null 2>&1; then
  useradd --system --create-home --home-dir "$HOME_DIR" --shell /usr/sbin/nologin "$USER_NAME"
  log "created user $USER_NAME"
fi
for file in /etc/subuid /etc/subgid; do
  touch "$file"
  if ! grep -q "^$USER_NAME:" "$file"; then
    # A range that overlaps another user's would let one map the other's files.
    if awk -F: -v b="$SUBID_BASE" -v c="$SUBID_COUNT" '$2 < b + c && b < $2 + $3 { found = 1 } END { exit !found }' "$file"; then
      fail "$file already maps ids in $SUBID_BASE..$((SUBID_BASE + SUBID_COUNT - 1)); set SANDBOX_DOCKER_SUBID_BASE"
    fi
    printf '%s:%s:%s\n' "$USER_NAME" "$SUBID_BASE" "$SUBID_COUNT" >>"$file"
  fi
done

# Ubuntu 24.04 lets an unprivileged process create a user namespace only under an AppArmor
# profile that allows it. This one covers rootlesskit, the daemon's parent, and nothing else.
profile=/etc/apparmor.d/loopsandbox-rootlesskit
if [ -d /etc/apparmor.d ] && [ ! -f "$profile" ]; then
  cat >"$profile" <<'EOF'
abi <abi/4.0>,
include <tunables/global>

/usr/bin/rootlesskit flags=(unconfined) {
  userns,
  include if exists <local/loopsandbox-rootlesskit>
}
EOF
  apparmor_parser -r "$profile"
  log "loaded the AppArmor profile of rootlesskit"
fi

# systemd hands a user's services the memory and pids controllers only. The driver sets a
# CPU limit on every sandbox, which needs the cpu controller too.
delegate=/etc/systemd/system/user@.service.d/delegate.conf
if [ ! -f "$delegate" ]; then
  install -d /etc/systemd/system/user@.service.d
  printf '[Service]\nDelegate=cpu cpuset io memory pids\n' >"$delegate"
  systemctl daemon-reload
  log "delegated the cpu, cpuset and io controllers to user services"
fi

loginctl enable-linger "$USER_NAME"
uid="$(id -u "$USER_NAME")"
runtime_dir="/run/user/$uid"
for _ in $(seq 1 30); do [ -S "$runtime_dir/bus" ] && break; sleep 1; done
[ -S "$runtime_dir/bus" ] || fail "the user manager of $USER_NAME did not start"

as_user() {
  runuser -u "$USER_NAME" -- env HOME="$HOME_DIR" XDG_RUNTIME_DIR="$runtime_dir" \
    DBUS_SESSION_BUS_ADDRESS="unix:path=$runtime_dir/bus" PATH=/usr/bin:/usr/sbin:/bin:/sbin "$@"
}

if ! as_user systemctl --user is-enabled docker.service >/dev/null 2>&1; then
  if ! out="$(as_user dockerd-rootless-setuptool.sh install 2>&1)"; then
    printf '%s\n' "$out" >&2
    fail "dockerd-rootless-setuptool.sh install failed"
  fi
  log "installed the rootless daemon of $USER_NAME"
fi
as_user systemctl --user start docker.service

socket="$runtime_dir/docker.sock"
for _ in $(seq 1 30); do
  if as_user docker --host "unix://$socket" info >/dev/null 2>&1; then
    printf 'unix://%s\n' "$socket"
    exit 0
  fi
  sleep 1
done
fail "the rootless daemon of $USER_NAME did not answer on $socket"
