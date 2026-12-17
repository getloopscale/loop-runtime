#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# drill-postgres-pin.sh [--update]
#
# Checks that the PostgreSQL image of the gitea-restore drill
# (cmd/loop-runtime-ops/internal/drill/gitearestore/postgres_image.go) is the newest published
# minor of its major, on Alpine, pinned by the digest that tag names now. Gitea's database moves
# to new minors on its own (RDS upgrades minors), and a pg_dump older than the server cannot dump
# it for a restore (#699).
#
# With --update it moves the pin to that tag and digest, in place.
# .github/workflows/drill-postgres-pin.yml runs it every week and opens the pull request with the
# change through infra/tools/bot-pr.sh.
#
# Needs oras (infra/tools/tools.lock); it reads Docker Hub as anyone can.
set -euo pipefail

update=0
case "${1:-}" in
  "") ;;
  --update) update=1 ;;
  *) printf 'usage: %s [--update]\n' "$0" >&2; exit 2 ;;
esac

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
pin_file="${DRILL_POSTGRES_PIN_FILE:-cmd/loop-runtime-ops/internal/drill/gitearestore/postgres_image.go}"
repository=docker.io/library/postgres

log() { printf 'drill-postgres-pin: %s\n' "$*" >&2; }

line_re='^const PostgresImageDefault = "postgres:([0-9]+)\.([0-9]+)-alpine@(sha256:[0-9a-f]{64})"$'
current=$(grep -E "$line_re" "$pin_file" || true)
if [[ -z $current ]]; then
  log "$pin_file has no PostgresImageDefault of the form postgres:<major>.<minor>-alpine@sha256:<digest>"
  exit 1
fi
[[ $current =~ $line_re ]]
major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} digest=${BASH_REMATCH[3]}

tags=$(oras repo tags "$repository") || { log "cannot list the tags of $repository"; exit 1; }
newest=$(grep -E "^${major}\.[0-9]+-alpine$" <<<"$tags" | sort -t. -k2,2n | tail -n 1 || true)
if [[ -z $newest ]]; then
  log "$repository has no ${major}.<minor>-alpine tag"
  exit 1
fi
newest_digest=$(oras resolve "$repository:$newest") || { log "cannot resolve $repository:$newest"; exit 1; }
if [[ ! $newest_digest =~ ^sha256:[0-9a-f]{64}$ ]]; then
  log "$repository:$newest resolved to $newest_digest, not a digest"
  exit 1
fi

if [[ "${major}.${minor}-alpine@${digest}" == "${newest}@${newest_digest}" ]]; then
  log "postgres:${newest}@${newest_digest} is the newest"
  exit 0
fi
if (( ! update )); then
  log "the drill pins postgres:${major}.${minor}-alpine@${digest}; the newest is postgres:${newest}@${newest_digest}"
  exit 1
fi
sed -i -E "s|^const PostgresImageDefault = \".*\"$|const PostgresImageDefault = \"postgres:${newest}@${newest_digest}\"|" "$pin_file"
log "moved the drill to postgres:${newest}@${newest_digest}"
