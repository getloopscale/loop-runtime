#!/bin/bash -p
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# load-rules.sh, on the metrics store host: reads rule files as a tar on its standard input,
# has promtool check them, puts them in the store's rules directory and reloads Prometheus.
# Rules that promtool or Prometheus refuses leave the previous ones in place.
#
# It is the login shell of the account loop-runtime-rules, so whoever holds the staging host's
# key gets this and no shell: the arguments sshd passes are ignored. The account owns the
# rules directory and nothing else. This file and promtool belong to root.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

DIR=/opt/loop-runtime-metrics-store
PROMETHEUS=http://10.77.0.1:9090
MAX_BYTES=$((5 * 1024 * 1024))
fail() { echo "load-rules.sh: $*; the store keeps the rules it had" >&2; exit 1; }

staged="$(mktemp -d)"
trap 'rm -rf "$staged"' EXIT
mkdir "$staged/new" "$staged/old"
timeout 60 head -c "$MAX_BYTES" | tar -C "$staged/new" --no-same-owner --no-same-permissions -xf - || fail "the input is not a tar of at most $MAX_BYTES bytes sent within 60 seconds"
[[ -z "$(find "$staged/new" -mindepth 1 ! -type f)" ]] || fail "the input holds something that is not a plain file"
compgen -G "$staged/new/*.yml" >/dev/null || fail "the input holds no rule file"
# Listed first and searched after: piped into grep -q, find would get SIGPIPE writing past the
# first bad name, and pipefail would turn the refusal into a pass (#1706).
files="$(find "$staged/new" -type f)" || fail "the input could not be listed"
if grep -qvE '/new/[A-Za-z0-9._-]+\.yml$' <<<"$files"; then fail "the input holds a file that is not a rule file"; fi
"$DIR/promtool" check rules "$staged"/new/*.yml >&2 || fail "promtool refused the rules"

# Taken once the input is read, so a client that sends nothing holds no other load back.
exec 9<"$DIR/rules"
flock -w 60 9 || fail "another load is running"

# put <from>: makes the rules directory hold the files of <from>. The container mounts the
# directory itself, so its files are replaced, each in one rename.
put() {
  local file name
  for file in "$1"/*.yml; do
    name="$(basename "$file")"
    install -m 644 "$file" "$DIR/rules/.$name.tmp"
    mv -f "$DIR/rules/.$name.tmp" "$DIR/rules/$name"
  done
  for file in "$DIR"/rules/*.yml; do
    [[ -e "$1/$(basename "$file")" ]] || rm -f "$file"
  done
}
if compgen -G "$DIR/rules/*.yml" >/dev/null; then cp "$DIR"/rules/*.yml "$staged/old/"; fi
put "$staged/new"
# On a new host the store may still be starting.
for _ in $(seq 60); do
  curl -fs -o /dev/null "$PROMETHEUS/-/ready" && break
  sleep 2
done
if ! curl -fsS -o /dev/null -X POST "$PROMETHEUS/-/reload"; then
  if compgen -G "$staged/old/*.yml" >/dev/null; then put "$staged/old"; fi
  fail "Prometheus did not load the rules"
fi
echo "load-rules.sh: loaded $(find "$DIR/rules" -name '*.yml' | wc -l) rule files"
