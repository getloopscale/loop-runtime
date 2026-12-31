#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# chart-mirror.sh
#
# An environment's helmfiles read every third-party chart from an OCI mirror (`chartMirror`
# in infra/helmfile/environments/<env>.yaml): one GitHub Pages address that stopped answering
# from the staging host failed whole rebuilds (#302), and slow answers from github.com failed
# pre-prod install rounds (#644). CHART_MIRROR_ENV names the environment, staging by default;
# staging's mirror is on GHCR, pre-prod's in the account's own ECR.
#
#   chart-mirror.sh push    copies every remote chart and version the environment's helmfiles
#                           install from its upstream repository to the mirror, skipping
#                           the ones already there. Runs in CI (chart-mirror.yml) with
#                           CHART_MIRROR_USERNAME and CHART_MIRROR_TOKEN, which may push
#                           packages. CHART_MIRROR names the mirror to fill; without it,
#                           the environment's. Outside staging every package must match the
#                           sha256 infra/helmfile/environments/<env>.charts.lock records.
#                           A version the lock records ahead of the helmfiles is copied
#                           too, so its digest is in git before a release moves to it.
#   chart-mirror.sh lock    writes that lock from the upstream packages, for review in git.
#   chart-mirror.sh digests pulls every locked chart back from the mirror, checks its sha256
#                           against the lock, and writes the OCI manifest digest of each to
#                           infra/helmfile/environments/<env>.charts.digests.yaml
#                           (CHART_MIRROR_DIGESTS), which the helmfiles pin the charts by
#                           (#664). Needs helm logged in to the mirror (login, or push
#                           before it); for a chart copied by digest it logs oras in to the
#                           ECR mirror itself, with the caller's AWS identity.
#   chart-mirror.sh login   logs helm in to the environment's mirror: on GHCR with the read
#                           credential the staging host keeps (GHCR_PULL_FILE, {"username",
#                           "password"}), on ECR with `aws ecr get-login-password`.
#   chart-mirror.sh share   copies the third-party charts the environment's lock pins by their
#                           source digest (the ones from an OCI registry, versions staged ahead
#                           included) to CHART_MIRROR as they are, under that digest, after
#                           checking each package against the lock, and then reads each copy
#                           without a login. CI renders the helmfiles from these copies, on
#                           GHCR, instead of pulling from public ECR and the other upstream
#                           registries (#1191). CHART_MIRROR must not be staging's mirror, whose
#                           tags helm push wrote under other digests. Our own charts
#                           (ghcr.io/getloopscale) are private and are not copied. Runs in CI
#                           (chart-mirror.yml) with CHART_MIRROR_USERNAME and CHART_MIRROR_TOKEN.
#   chart-mirror.sh fetch <dir>
#                           writes every third-party package the staging and preprod helmfiles
#                           install to <dir>, read from our public mirrors and checked against
#                           preprod.charts.lock, for the chart tests, which never download.
#   chart-mirror.sh list    prints the upstream charts.
#
# The credential goes to helm on stdin, never on a command line. Run from the repository
# root.
set -euo pipefail

log() { printf 'chart-mirror: %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

HELMFILES=(core build cell secrets)
ENV="${CHART_MIRROR_ENV:-staging}"
ENV_VALUES="infra/helmfile/environments/$ENV.yaml"
LOCK="${CHART_MIRROR_LOCK:-infra/helmfile/environments/$ENV.charts.lock}"
DIGESTS="${CHART_MIRROR_DIGESTS:-infra/helmfile/environments/$ENV.charts.digests.yaml}"
# How long a copy waits for the manifest it pushed to be readable in the mirror, in seconds.
READ_DEADLINE="${CHART_MIRROR_READ_DEADLINE:-120}"
[[ "$READ_DEADLINE" =~ ^[1-9][0-9]*$ ]] || fail "CHART_MIRROR_READ_DEADLINE must be a positive number of seconds, not $READ_DEADLINE"
# The lock whose versions ahead of the helmfiles push copies too. Staging has no lock of its
# own and takes preprod's: CI renders the staging helmfiles from staging's mirror, so a release
# that moves to a new version needs it there before its own merge (#678).
if [ "$ENV" = staging ]; then
  AHEAD_LOCK="${CHART_MIRROR_AHEAD_LOCK:-infra/helmfile/environments/preprod.charts.lock}"
else
  AHEAD_LOCK="$LOCK"
fi
[ -f "$ENV_VALUES" ] || fail "no environment $ENV: $ENV_VALUES does not exist"

mirror() {
  local m
  m=$(sed -n 's/^chartMirror:[[:space:]]*//p' "$ENV_VALUES" | tr -d '"' | head -1)
  [ -n "$m" ] || fail "$ENV_VALUES sets no chartMirror"
  printf '%s\n' "$m"
}

# pull_upstream <url> <oci> <chart> <version> <dir>: the upstream package, into <dir>.
pull_upstream() {
  if [ "$2" = true ]; then
    helm pull "oci://$1/$3" --version "$4" --destination "$5" >/dev/null
  else
    helm pull "$3" --repo "$1" --version "$4" --destination "$5" >/dev/null
  fi
}

# The helmfiles read these with requiredEnv; listing them renders nothing that uses them.
export LOOP_RUNTIME_CELL_CONTEXT="${LOOP_RUNTIME_CELL_CONTEXT:-cell-0}"
export LOOP_RUNTIME_CORE_API_ALB_DNS_NAME="${LOOP_RUNTIME_CORE_API_ALB_DNS_NAME:-core.example}"
export LOOP_RUNTIME_CELL_ORIGINS="${LOOP_RUNTIME_CELL_ORIGINS:-cell-0=origin.example}"
export LOOP_RUNTIME_DB_PORT="${LOOP_RUNTIME_DB_PORT:-5432}" LOOP_RUNTIME_CACHE_PORT="${LOOP_RUNTIME_CACHE_PORT:-6379}"
for name in LOOP_RUNTIME_DB_PASSWORD OPENBAO_AWS_KMS_KEY_ID LOOP_RUNTIME_DB_HOST \
  LOOP_RUNTIME_DB_NAME LOOP_RUNTIME_DB_MASTER_SECRET LOOP_RUNTIME_CACHE_HOST \
  LOOP_RUNTIME_CACHE_AUTH_SECRET LOOP_RUNTIME_VPC_ID LOOP_RUNTIME_EDGE_KVS_ARN \
  LOOP_RUNTIME_CONSOLE_CERTIFICATE_ARN LOOP_RUNTIME_ORIGIN_CERTIFICATE_ARN \
  LOOP_RUNTIME_CORE_API_INTERNAL_CERTIFICATE_ARN LOOP_RUNTIME_CORE_API_INTERNAL_URL \
  LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY \
  LOOP_RUNTIME_GITHUB_APP_SLUG LOOP_RUNTIME_GITHUB_APP_CLIENT_ID LOOP_RUNTIME_LOKI_ALB_DNS_NAME \
  LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME; do
  [ -n "${!name:-}" ] || export "$name=unused"
done

# upstream_charts prints "<repository url> <oci true|false> <chart> <version>" for every
# release of a staging helmfile whose chart comes from a repository, read with the mirror
# turned off so the repositories are the upstream ones.
upstream_charts() {
  local h file repos releases
  for h in "${HELMFILES[@]}"; do
    file="infra/helmfile/$h.helmfile.yaml.gotmpl"
    # A selector that matches nothing renders the repositories without pulling a chart;
    # helmfile exits 3 for the empty selection.
    local status=0
    repos=$(helmfile -f "$file" -e "$ENV" --state-values-set chartMirror= \
      --selector name=no-release-has-this-name build --skip-deps 2>/dev/null) || status=$?
    [ "$status" -eq 0 ] || [ "$status" -eq 3 ] || fail "rendering the repositories of $file for $ENV: helmfile exited $status"
    releases=$(helmfile -f "$file" -e "$ENV" --state-values-set chartMirror= list --output json --skip-charts) ||
      fail "listing the releases of $file for $ENV"
    python3 -c '
import json, sys, yaml
repos = {}
for doc in yaml.safe_load_all(sys.argv[1]):
    for r in (doc or {}).get("repositories") or []:
        repos[r["name"]] = (r["url"], bool(r.get("oci")))
for rel in json.loads(sys.argv[2]):
    chart, version = rel.get("chart", ""), rel.get("version", "").split("@")[0]
    if "/" not in chart or chart.startswith((".", "/")):
        continue
    name, _, base = chart.partition("/")
    if name not in repos:
        continue
    if not version:
        sys.exit(f"{chart} has no pinned version")
    url, oci = repos[name]
    print(url, "true" if oci else "false", base, version)
' "$repos" "$releases" || fail "reading the charts of $file"
  done | sort -u
}

# mirrored_charts prints the lines of upstream_charts and one more for every version
# $AHEAD_LOCK records that no release installs yet, with the repository of that chart's
# installed version, or "-" when no helmfile installs the chart. A version enters the lock
# first: the mirror then holds it, and its digest reaches git, before a release moves to it.
# On staging a chart no staging helmfile installs is preprod's alone, and is left out.
mirrored_charts() {
  local installed
  installed=$(upstream_charts) || return 1
  [ -z "$installed" ] || printf '%s\n' "$installed"
  [ -f "$AHEAD_LOCK" ] || return 0
  SKIP_UNINSTALLED=$([ "$ENV" = staging ] && echo 1 || echo 0) python3 -c '
import os, sys
installed = [l.split() for l in sys.argv[1].splitlines() if l.strip()]
repos = {c: (u, o) for u, o, c, v in installed}
have = {(c, v) for u, o, c, v in installed}
for line in open(sys.argv[2]):
    f = line.split()
    if not f or f[0].startswith("#") or (f[0], f[1]) in have:
        continue
    url, oci = repos.get(f[0], ("-", "-"))
    if url == "-" and os.environ["SKIP_UNINSTALLED"] == "1":
        continue
    print(url, oci, f[0], f[1])
' "$installed" "$AHEAD_LOCK"
}

# locked_sha256 <chart> <version>: the sha256 the lock records for the package, if any.
locked_sha256() {
  awk -v c="$1" -v v="$2" '$1 == c && $2 == v { print $3 }' "$LOCK" 2>/dev/null
}

# ahead_sha256 <chart> <version>: the sha256 $AHEAD_LOCK records for the package, if any.
ahead_sha256() {
  awk -v c="$1" -v v="$2" '$1 == c && $2 == v { print $3 }' "$AHEAD_LOCK" 2>/dev/null
}

# locked_source_digest <chart> <version>: for a chart from an OCI registry, the manifest digest
# the lock records at the source, if any (#696).
locked_source_digest() {
  awk -v c="$1" -v v="$2" '$1 == c && $2 == v { print $4 }' "$LOCK" 2>/dev/null
}

# copy_by_digest <url> <chart> <version> <source digest> <sha256> <target> <dir>: copies the
# source manifest and its blobs to the mirror as they are, so the mirror's digest is the
# source's and the source's signature still names it. helm push would build a new manifest
# with the time of the push in it (#696).
copy_by_digest() {
  local url=$1 chart=$2 version=$3 src=$4 want=$5 target=$6 dir=$7 held got
  if held=$(oras resolve "$target/$chart:$version" 2>/dev/null); then
    [ "$held" = "$src" ] || fail "$target holds $chart $version as $held, but its source is $src: it was repackaged before the copy by digest, and the tag is immutable. Remove the tag from the mirror and run again"
    return 1
  fi
  # Called as an if condition, where set -e does not stop it: every step fails explicitly.
  helm pull "oci://$url/$chart:$version@$src" --destination "$dir" >/dev/null || fail "$chart $version cannot be pulled from $url@$src"
  got=$(sha256sum "$dir"/*.tgz | awk '{ print $1 }') || fail "no package of $chart $version was pulled"
  [ "$got" = "$want" ] || fail "$chart $version from $url@$src has sha256 $got, but $LOCK records $want; nothing of it was copied"
  # By digest, untagged, then tagged once the manifest can be fetched: a registry may answer 404
  # to a read right after the push (GHCR did, #1209), and oras resolves with a HEAD request but
  # tags after a GET. A run that failed after the push left the manifest without its tag, and
  # this one only tags it.
  if ! oras resolve "$target/$chart@$src" >/dev/null 2>&1; then
    oras cp "$url/$chart@$src" "$target/$chart" >/dev/null || fail "$chart $version could not be copied to $target"
  fi
  wait_for oras manifest fetch "$target/$chart@$src" >/dev/null || fail "$chart $version was copied to $target, but its manifest $src could not be fetched there within $READ_DEADLINE s"
  oras tag "$target/$chart@$src" "$version" >/dev/null || fail "$chart $version could not be tagged in $target"
  held=$(wait_for oras resolve "$target/$chart:$version") || fail "$chart $version was tagged in $target, but the tag could not be read there within $READ_DEADLINE s"
  [ "$held" = "$src" ] || fail "$target holds $chart $version as $held after the copy, but its source is $src"
}

# wait_for <command...>: runs the read until it succeeds, for up to $READ_DEADLINE seconds in
# all, a read that hangs included, and prints what the successful one printed.
wait_for() {
  local deadline=$((SECONDS + READ_DEADLINE)) left
  while left=$((deadline - SECONDS)); [ "$left" -gt 0 ]; do
    timeout "$left" "$@" 2>/dev/null && return 0
    [ $((deadline - SECONDS)) -gt 1 ] || return 1
    sleep 1
  done
  return 1
}

push() {
  local target user dir url oci chart version want got
  target="${CHART_MIRROR:-$(mirror)}"
  user="${CHART_MIRROR_USERNAME:?CHART_MIRROR_USERNAME is required to push to the mirror}"
  : "${CHART_MIRROR_TOKEN:?CHART_MIRROR_TOKEN is required to push to the mirror}"
  if [ "$ENV" != staging ] && [ ! -f "$LOCK" ]; then
    fail "$LOCK is missing: outside staging every package is checked against it (chart-mirror.sh lock)"
  fi
  printf '%s' "$CHART_MIRROR_TOKEN" | helm registry login "${target%%/*}" -u "$user" --password-stdin >/dev/null
  if [ "$ENV" != staging ]; then
    printf '%s' "$CHART_MIRROR_TOKEN" | oras login "${target%%/*}" -u "$user" --password-stdin >/dev/null
  fi
  dir=$(mktemp -d)
  # The trap runs after push returns, when the local is gone: it gets the path, not the name.
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT
  local copied=0 present=0 charts src
  # Read before the loop: a failure inside a process substitution would not stop the push.
  charts=$(mirrored_charts) || exit 1
  # Every package is checked against the lock before the first one is pushed.
  if [ "$ENV" != staging ]; then
    while read -r url oci chart version; do
      [ -n "$chart" ] || continue
      [ -n "$(locked_sha256 "$chart" "$version")" ] || fail "$chart $version is not in $LOCK: run chart-mirror.sh lock and review the change"
      [ "$url" != - ] || fail "$chart $version is in $LOCK, but no helmfile installs $chart: its repository is unknown"
    done <<<"$charts"
  fi
  while read -r url oci chart version; do
    [ -n "$chart" ] || continue
    want=""
    if [ "$ENV" != staging ]; then
      want=$(locked_sha256 "$chart" "$version")
      [ -n "$want" ] || fail "$chart $version is not in $LOCK: run chart-mirror.sh lock and review the change"
    else
      # Staging checks what the lock records, the versions staged ahead among them.
      want=$(ahead_sha256 "$chart" "$version")
    fi
    src=""
    [ "$ENV" = staging ] || [ "$oci" != true ] || src=$(locked_source_digest "$chart" "$version")
    if [ -n "$src" ]; then
      rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
      if copy_by_digest "$url" "$chart" "$version" "$src" "$want" "$target" "$dir/chart"; then
        log "copied $chart $version from $url@$src"
        copied=$((copied + 1))
      else
        present=$((present + 1))
      fi
      continue
    fi
    if helm show chart "oci://$target/$chart" --version "$version" >/dev/null 2>&1; then
      present=$((present + 1))
      continue
    fi
    rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
    pull_upstream "$url" "$oci" "$chart" "$version" "$dir/chart"
    if [ -n "$want" ]; then
      got=$(sha256sum "$dir"/chart/*.tgz | awk '{ print $1 }')
      [ "$got" = "$want" ] || fail "$chart $version from $url has sha256 $got, but $AHEAD_LOCK records $want; nothing of it was pushed"
    fi
    helm push "$dir"/chart/*.tgz "oci://$target" >/dev/null
    log "copied $chart $version from $url"
    copied=$((copied + 1))
  done <<<"$charts"
  log "$copied copied, $present already in $target"
}

share() {
  local target user dir url oci chart version want src charts copied=0 present=0
  target="${CHART_MIRROR:?CHART_MIRROR names the mirror to copy the charts to}"
  user="${CHART_MIRROR_USERNAME:?CHART_MIRROR_USERNAME is required to push to the mirror}"
  : "${CHART_MIRROR_TOKEN:?CHART_MIRROR_TOKEN is required to push to the mirror}"
  [ -f "$LOCK" ] || fail "$LOCK is missing: share copies only the charts it pins by their source digest"
  printf '%s' "$CHART_MIRROR_TOKEN" | oras login "${target%%/*}" -u "$user" --password-stdin >/dev/null
  dir=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT
  printf '{}' >"$dir/anonymous.json"
  charts=$(mirrored_charts) || exit 1
  while read -r url oci chart version; do
    [ -n "$chart" ] || continue
    [ "$url" != - ] || fail "$chart $version is in $LOCK, but no helmfile installs $chart: its repository is unknown"
    [ "$oci" = true ] || continue
    case "$url" in ghcr.io/getloopscale/*) continue ;; esac
    want=$(locked_sha256 "$chart" "$version")
    src=$(locked_source_digest "$chart" "$version")
    [ -n "$want" ] && [ -n "$src" ] || fail "$chart $version comes from $url, and $LOCK records no sha256 and source digest for it: run chart-mirror.sh lock and review the change"
    rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
    if copy_by_digest "$url" "$chart" "$version" "$src" "$want" "$target" "$dir/chart"; then
      log "copied $chart $version from $url@$src"
      copied=$((copied + 1))
    else
      present=$((present + 1))
    fi
    oras resolve --registry-config "$dir/anonymous.json" "$target/$chart@$src" >/dev/null ||
      fail "$target/$chart@$src cannot be read without a login: make the package public"
  done <<<"$charts"
  log "$copied copied, $present already in $target"
}

# lock writes the sha256 of every upstream package to $LOCK, one "<chart> <version> <sha256>"
# per line, followed, for a chart from an OCI registry, by its source manifest digest. A change of the file is a change of what the environment installs: review it.
lock() {
  local dir url oci chart version tmp charts
  # Read before the loop: a failure inside a process substitution would not stop the lock.
  charts=$(upstream_charts) || exit 1
  dir=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT
  tmp="$dir/lock"
  {
    printf '# The sha256 of every third-party chart package the %s helmfiles install, which\n' "$ENV"
    printf '# infra/staging/chart-mirror.sh push checks before it copies one to the mirror.\n'
    printf '# Written by CHART_MIRROR_ENV=%s infra/staging/chart-mirror.sh lock.\n' "$ENV"
  } >"$tmp"
  local src
  while read -r url oci chart version; do
    [ -n "$chart" ] || continue
    rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
    src=""
    if [ "$oci" = true ] && [ "$ENV" != staging ]; then
      src=$(oras resolve "$url/$chart:$version") || fail "$chart $version cannot be resolved at $url"
      helm pull "oci://$url/$chart:$version@$src" --destination "$dir/chart" >/dev/null
    else
      pull_upstream "$url" "$oci" "$chart" "$version" "$dir/chart"
    fi
    printf '%s %s %s%s\n' "$chart" "$version" "$(sha256sum "$dir"/chart/*.tgz | awk '{ print $1 }')" "${src:+ $src}" >>"$tmp"
  done <<<"$charts"
  mv "$tmp" "$LOCK"
  log "wrote $LOCK"
}

# digests writes $DIGESTS: under chartDigests.<chart>.<version>, "@sha256:<manifest digest>" of
# the package in the mirror, the suffix the helmfiles append to the release's version. Nothing is
# written unless every package matches the lock.
digests() {
  local target dir chart version want got digest tmp out
  target=$(mirror)
  [ -f "$LOCK" ] || fail "$LOCK is missing"
  dir=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT
  tmp="$dir/digests"
  {
    printf '# The OCI manifest digest of every chart in the %s mirror, which the helmfiles pin
' "$ENV"
    printf '# each release by (#664). Written by CHART_MIRROR_ENV=%s infra/staging/chart-mirror.sh
' "$ENV"
    printf '# digests after every package was checked against %s.
' "$(basename "$LOCK")"
    printf 'chartDigests:\n'
  } >"$tmp"
  # A chart copied by digest is resolved in the mirror with oras (#696), which login leaves
  # out: its callers read charts with helm alone.
  if grep -v '^#' "$LOCK" | awk 'NF >= 4 { found = 1 } END { exit !found }'; then
    oras_login_ecr "$target"
  fi
  local previous=""
  local src held
  while read -r chart version want src; do
    rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
    out=$(helm pull "oci://$target/$chart" --version "$version" --destination "$dir/chart" 2>&1) ||
      fail "$chart $version cannot be pulled from $target: $out"
    got=$(sha256sum "$dir"/chart/*.tgz | awk '{ print $1 }')
    [ "$got" = "$want" ] || fail "$chart $version in $target has sha256 $got, but $LOCK records $want"
    digest=$(sed -n 's/^Digest: \(sha256:[0-9a-f]\{64\}\)$/\1/p' <<<"$out")
    [ -n "$digest" ] || fail "helm printed no digest for $chart $version: $out"
    if [ -n "$src" ]; then
      # A chart copied by digest is pinned by its source digest, which the mirror must hold.
      held=$(oras resolve "$target/$chart:$version") || fail "$chart $version cannot be resolved in $target"
      [ "$held" = "$src" ] || fail "$target holds $chart $version as $held, but $LOCK records its source as $src"
      digest=$src
    fi
    [ "$chart" = "$previous" ] || printf '  %s:\n' "$chart" >>"$tmp"
    printf '    "%s": "@%s"\n' "$version" "$digest" >>"$tmp"
    previous=$chart
  done < <(grep -v '^#' "$LOCK" | sort -k1,1 -k2,2)
  mv "$tmp" "$DIGESTS"
  log "wrote $DIGESTS"
}

# fetch <dir> fills <dir> with every third-party chart package the staging and preprod helmfiles
# install, as <chart>-<version>.tgz, for the chart tests, which download nothing
# (third_party_charts_render_test.go). A chart from a Helm repository is read from staging's
# GHCR mirror, one from an OCI registry from CHART_COPIES (the copies share writes) by the
# source digest the lock records. Each package must match the sha256 of FETCH_LOCK
# (preprod.charts.lock, the lock staging's mirror is checked against too), so the mirror's tag
# only names a package and cannot swap it. One already in <dir> with that sha256 is kept, and
# nothing is read for it. No login: both mirrors are public.
fetch() {
  local dest=${1:?usage: chart-mirror.sh fetch <dir>} lock source copies charts tmp
  local url oci chart version want src got pkg fetched=0 kept=0
  lock="${FETCH_LOCK:-infra/helmfile/environments/preprod.charts.lock}"
  copies="${CHART_COPIES:-ghcr.io/getloopscale/charts-by-digest}"
  [ -f "$lock" ] || fail "$lock is missing: every package fetch writes is checked against it"
  source=$(ENV_VALUES=infra/helmfile/environments/staging.yaml mirror) || exit 1
  # Read before the loop: a failure inside a process substitution would not stop the fetch.
  charts=$(ENV=staging upstream_charts) || exit 1
  charts+=$'\n'$(ENV=preprod upstream_charts) || exit 1
  charts=$(sort -u <<<"$charts")
  mkdir -p "$dest"
  tmp=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  while read -r url oci chart version; do
    [ -n "$chart" ] || continue
    # Our own charts are not third-party, and the chart tests do not render them.
    case "$url" in ghcr.io/getloopscale/*) continue ;; esac
    want=$(awk -v c="$chart" -v v="$version" '$1 == c && $2 == v { print $3 }' "$lock")
    [ -n "$want" ] || fail "$chart $version is not in $lock: run CHART_MIRROR_ENV=preprod chart-mirror.sh lock and review the change"
    pkg="$dest/$chart-$version.tgz"
    if [ -f "$pkg" ] && [ "$(sha256sum "$pkg" | awk '{ print $1 }')" = "$want" ]; then
      kept=$((kept + 1))
      continue
    fi
    rm -rf "${tmp:?}/chart" && mkdir "$tmp/chart"
    if [ "$oci" = true ]; then
      src=$(awk -v c="$chart" -v v="$version" '$1 == c && $2 == v { print $4 }' "$lock")
      [ -n "$src" ] || fail "$chart $version comes from $url, and $lock records no source digest for it: run CHART_MIRROR_ENV=preprod chart-mirror.sh lock and review the change"
      helm pull "oci://$copies/$chart:$version@$src" --destination "$tmp/chart" >/dev/null ||
        fail "$chart $version cannot be pulled from $copies@$src"
    else
      helm pull "oci://$source/$chart" --version "$version" --destination "$tmp/chart" >/dev/null ||
        fail "$chart $version cannot be pulled from $source"
    fi
    got=$(sha256sum "$tmp"/chart/*.tgz | awk '{ print $1 }') || fail "no package of $chart $version was pulled"
    [ "$got" = "$want" ] || fail "$chart $version has sha256 $got, but $lock records $want; it was not written"
    mv "$tmp"/chart/*.tgz "$pkg"
    fetched=$((fetched + 1))
  done <<<"$charts"
  log "$fetched fetched, $kept already in $dest"
  # The OCI references the helmfiles name, which helmfile build and template pull: staging's
  # mirror by tag, the copies by tag and by source digest, our own charts by source digest.
  local recorded=0
  while read -r url oci chart version; do
    [ -n "$chart" ] || continue
    want=$(awk -v c="$chart" -v v="$version" '$1 == c && $2 == v { print $3 }' "$lock")
    src=$(awk -v c="$chart" -v v="$version" '$1 == c && $2 == v { print $4 }' "$lock")
    [ -n "$want" ] || fail "$chart $version is not in $lock: run CHART_MIRROR_ENV=preprod chart-mirror.sh lock and review the change"
    case "$url" in
      ghcr.io/getloopscale/*)
        [ -n "$src" ] || continue
        record_oci "$dest" "$url/$chart" "$src" "$want" ;;
      *)
        # Staging's mirror holds the charts staging installs; one only preprod installs is not there.
        if registry_read "$source/$chart" "manifests/$version" /dev/null 2>/dev/null; then
          record_oci "$dest" "$source/$chart" "$version" "$want"
        fi
        if [ "$oci" = true ]; then
          record_oci "$dest" "$copies/$chart" "$src" "$want"
          record_oci "$dest" "$copies/$chart" "$version" "$want"
        fi ;;
    esac
    recorded=$((recorded + 1))
  done <<<"$charts"
  log "recorded the OCI references of $recorded charts under $dest/oci"
}

# registry_read <repository> <manifests/<ref> or blobs/<digest>> <file>: one anonymous read of the
# OCI distribution API of the repository's registry (GHCR), with the pull token it hands out to
# anyone for a public package. curl only: the job image of the heavy gate has no oras.
registry_read() {
  local host=${1%%/*} name=${1#*/} token
  token=$(curl -fsS "https://$host/token?scope=repository:$name:pull" | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["token"])') || return 1
  curl -fsSL -o "$3" -H "Authorization: Bearer $token" \
    -H "Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json" \
    "https://$host/v2/$name/$2"
}

# record_oci <dir> <repository> <tag or sha256:digest> <sha256>: writes the manifest of the
# reference to <dir>/oci/<repository without its host>/manifests/, under the reference and under
# its digest, and its config and chart layer to <dir>/oci/blobs/<hex>, which the chart tests
# serve as the registry (chart_registry_proxy_test.go). The chart layer must be the package the
# lock records.
record_oci() {
  local dir=$1 repo=$2 ref=$3 want=$4 path manifest digest config layer blob
  path="$dir/oci/${repo#*/}/manifests"
  mkdir -p "$path" "$dir/oci/blobs"
  manifest=$(mktemp -p "$dir")
  registry_read "$repo" "manifests/$ref" "$manifest" || fail "the manifest of $repo $ref cannot be read"
  read -r config layer < <(python3 -I -c '
import json, sys
m = json.load(open(sys.argv[1]))
layers = [l["digest"] for l in m.get("layers", []) if l.get("mediaType") == "application/vnd.cncf.helm.chart.content.v1.tar+gzip"]
print(m["config"]["digest"], layers[0] if len(layers) == 1 else "-")
' "$manifest") || fail "the manifest of $repo $ref cannot be decoded"
  [ "$layer" = "sha256:$want" ] || fail "$repo $ref holds the chart layer $layer, but the lock records sha256:$want; nothing of it was recorded"
  digest="sha256:$(sha256sum "$manifest" | awk '{ print $1 }')"
  [[ "$ref" != sha256:* ]] || [ "$digest" = "$ref" ] || fail "$repo answered $ref with a manifest whose digest is $digest"
  for blob in "$layer" "$config"; do
    [ -f "$dir/oci/blobs/${blob#sha256:}" ] && continue
    registry_read "$repo" "blobs/$blob" "$dir/oci/blobs/${blob#sha256:}" || fail "the blob $blob of $repo $ref cannot be read"
    [ "sha256:$(sha256sum "$dir/oci/blobs/${blob#sha256:}" | awk '{ print $1 }')" = "$blob" ] || fail "the blob $blob of $repo $ref is not what its digest names"
  done
  cp "$manifest" "$path/$digest"
  mv "$manifest" "$path/$ref"
}

# oras_login_ecr <mirror>: logs oras in to an ECR mirror with the caller's own AWS identity.
oras_login_ecr() {
  local host="${1%%/*}"
  [[ "$host" =~ ^[0-9]+\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com$ ]] ||
    fail "$host is not an ECR registry: only an ECR mirror holds charts copied by digest"
  aws ecr get-login-password --region "${BASH_REMATCH[1]}" | oras login "$host" -u AWS --password-stdin >/dev/null
}

login() {
  local target host region user file
  target=$(mirror)
  host="${target%%/*}"
  if [[ "$host" =~ ^[0-9]+\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com$ ]]; then
    region="${BASH_REMATCH[1]}"
    aws ecr get-login-password --region "$region" | helm registry login "$host" -u AWS --password-stdin >/dev/null
  else
    file="${GHCR_PULL_FILE:-/etc/loop-runtime-staging/ghcr-pull.json}"
    [ -r "$file" ] || fail "$file is missing: taskfiles/staging.yml documents it"
    user=$(jq -r '.username' "$file")
    jq -j '.password' "$file" | helm registry login "$host" -u "$user" --password-stdin >/dev/null
  fi
  log "helm reads charts from $target"
}

case "${1:-}" in
  push) push ;;
  login) login ;;
  lock) lock ;;
  digests) digests ;;
  share) share ;;
  fetch) fetch "${2:-}" ;;
  list) upstream_charts ;;
  *) fail "usage: chart-mirror.sh push|share|lock|digests|login|list|fetch <dir>" ;;
esac
