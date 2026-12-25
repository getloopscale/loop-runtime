#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# preflight.sh <openbao|platform>
#
# What install.sh needs from outside, checked before it changes anything: the AWS credentials,
# the API of every cluster of the phase and its Kubernetes minor, the Prometheus Operator CRDs it applies, and every
# chart the phase's helmfiles install, downloaded from its repository, and, for the platform
# phase, every image preprod pins, scanned by Trivy. A chart repository that
# did not answer used to show only inside a sync, minutes into an install that had already
# changed the clusters (#644). Every failure is named, all at once, and nothing is written
# anywhere but a temporary directory and the kubeconfig install.sh hands in.
#
# install.sh runs it with KUBECONFIG set and MONITORING_CRDS listing the CRD addresses. The
# variables a sync reads come from the caller, as for sync.sh; the ones only known halfway
# through an install (the monitoring load balancers, the service-auth keys, the cell) get a
# placeholder here, since they change values and not which charts are installed.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

usage="usage: $0 <openbao|platform>"
phase="${1:?$usage}"
case "$phase" in
  openbao) clusters=(secrets) helmfiles=(secrets) ;;
  platform) clusters=(core build cell-0 cell-1 secrets) helmfiles=(core build cell:cell-0 cell:cell-1 secrets) ;;
  *) echo "$usage" >&2; exit 2 ;;
esac
attempts="${PREFLIGHT_ATTEMPTS:-3}"
pause="${PREFLIGHT_PAUSE_SECONDS:-10}"

log() { printf 'preprod-preflight: %s\n' "$*" >&2; }
failures=()
fail() { failures+=("$*"); }

# with_retry <command...>: a download or an API call can fail once and answer the next time.
with_retry() {
  local attempt
  for (( attempt = 1; ; attempt++ )); do
    "$@" && return 0
    (( attempt < attempts )) || return 1
    sleep "$pause"
  done
}

log "AWS credentials"
if identity="$(aws sts get-caller-identity --query Arn --output text 2>&1)"; then
  log "acting as $identity"
else
  fail "the AWS credentials do not work: $identity"
fi

log "cluster APIs: ${clusters[*]}"
for cluster in "${clusters[@]}"; do
  if ! out="$(with_retry aws eks update-kubeconfig --name "loop-runtime-preprod-$cluster" --alias "$cluster" 2>&1)"; then
    fail "cluster $cluster: no kubeconfig: $out"
  elif ! with_retry kubectl --context "$cluster" --request-timeout=30s get namespaces >/dev/null 2>&1; then
    fail "cluster $cluster: its API does not answer"
  fi
done

# The clusters infra-live made run the Kubernetes minor of infra/kubernetes/version.conf, the one
# the kind cell, envtest and the lock's kubectl are held to.
log "cluster versions"
if ! out="$(bash infra/tools/cluster-version-check.sh "${clusters[@]}" 2>&1)"; then
  fail "$out"
fi

log "Prometheus Operator CRDs"
for url in ${MONITORING_CRDS:-}; do
  with_retry curl -fsS --connect-timeout 10 --max-time 60 -o /dev/null "$url" 2>/dev/null ||
    fail "CRD $url cannot be downloaded"
done

# The helmfiles of preprod read every chart from the ECR mirror (#644); the syncs reuse this
# login.
log "chart mirror"
if ! out="$(CHART_MIRROR_ENV=preprod bash infra/staging/chart-mirror.sh login 2>&1)"; then
  fail "helm cannot log in to the chart mirror: $out"
fi

export LOOP_RUNTIME_CORE_CONTEXT=core LOOP_RUNTIME_BUILD_CONTEXT=build
for name in LOOP_RUNTIME_LOKI_ALB_DNS_NAME LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME \
  LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_KEY LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_KEY; do
  [[ -n "${!name:-}" ]] || export "$name=preflight.invalid"
done

charts="$(mktemp -d)"
trap 'rm -rf "$charts"' EXIT
# One line per chart to download: <repository name> <url> <oci> <chart> <version>.
wanted="$charts/wanted"
: >"$wanted"

for entry in "${helmfiles[@]}"; do
  file="${entry%%:*}" cell=""
  [[ "$entry" == *:* ]] && cell="${entry#*:}"
  log "charts of the $file helmfile${cell:+ for $cell}"
  if ! state="$(LOOP_RUNTIME_CELL_CONTEXT="${cell:-${LOOP_RUNTIME_CELL_CONTEXT:-}}" \
    helmfile -f "infra/helmfile/$file.helmfile.yaml.gotmpl" -e preprod build 2>&1)"; then
    fail "the $file helmfile${cell:+ for $cell} does not render: $(tail -n 3 <<<"$state")"
    continue
  fi
  # A chart whose repository the helmfile does not declare fails the sync with "repo <name> not
  # found", as the loopsandbox release did in the preprod cell-0 sync on 2026-12-18. The query
  # below would leave such a chart out of the check, so it is named here.
  # shellcheck disable=SC2016 # yq's own variables
  while read -r release chart; do
    [[ -n "$release" ]] || continue
    fail "release $release reads chart $chart from repository ${chart%%/*}, which the $file helmfile${cell:+ for $cell} does not declare"
  done < <(yq -r '
    [(.repositories // [])[].name] as $names
    | .releases[]
    | select(.installed != false)
    | select(.chart | test("^[.]{0,2}/") | not)
    | select(.chart | split("/") | .[0] as $repo | $names | contains([$repo]) | not)
    | .name + " " + .chart
  ' <<<"$state")
  # Remote charts are <repository>/<chart>; the local ones' dependencies name their repository
  # by address in Chart.yaml.
  # shellcheck disable=SC2016 # yq's own variables
  yq -r '
    (.repositories // []) as $repos
    | .releases[]
    | select(.installed != false)
    | select(.chart | test("^[.]{0,2}/") | not)
    | (.chart | split("/")) as $ref
    | ($repos[] | select(.name == $ref[0])) as $repo
    | [$repo.name, $repo.url, ($repo.oci // false), $ref[1], (.version // "")] | join(" ")
  ' <<<"$state" >>"$wanted"
  while read -r chart; do
    dir="infra/helmfile/$chart"
    [[ -f "$dir/Chart.yaml" ]] || { fail "local chart $chart of the $file helmfile does not exist"; continue; }
    yq -r '
      .dependencies[]?
      | select(.repository | test("^(https?|oci)://"))
      | [.repository, .repository, (.repository | test("^oci://")), .name, .version] | join(" ")
    ' "$dir/Chart.yaml" >>"$wanted"
  done < <(yq -r '.releases[] | select(.installed != false) | select(.chart | test("^[.]{0,2}/")) | .chart' <<<"$state")
done

# pull <number> <repository name> <url> <oci> <chart> [version]: one download, retried; a
# failure leaves its reason in <number>.failed.
pull() {
  local repo="$2" url="$3" oci="$4" chart="$5" version="${6:-}" dest="$charts/$1" out
  local cmd
  mkdir -p "$dest"
  if [[ "$oci" == true && "$version" == *@sha256:* ]]; then
    # A release pinned by digest (#664) is pulled by it, as the sync does.
    cmd=(helm pull "oci://${url#oci://}/$chart@${version#*@}" -d "$dest")
    version=""
  elif [[ "$oci" == true ]]; then
    cmd=(helm pull "oci://${url#oci://}/$chart" -d "$dest")
  else
    cmd=(helm pull "$chart" --repo "$url" -d "$dest")
  fi
  [[ -z "$version" ]] || cmd+=(--version "$version")
  if ! out="$(with_retry "${cmd[@]}" 2>&1)"; then
    printf 'chart %s %s from repository %s (%s) cannot be downloaded: %s\n' \
      "$chart" "${6:-(no version)}" "$repo" "$url" "$(tail -n 1 <<<"$out")" >"$dest.failed"
  fi
}

# The downloads run side by side, PREFLIGHT_PARALLEL at a time: one after the other they took
# more than three minutes.
count=0
while read -r line; do
  [[ -n "$line" ]] || continue
  count=$((count + 1))
  # shellcheck disable=SC2086 # the line is the arguments, split on purpose
  pull "$count" $line &
  while (( $(jobs -rp | wc -l) >= ${PREFLIGHT_PARALLEL:-8} )); do
    wait -n || true
  done
done < <(sort -u "$wanted")
wait
for reason in "$charts"/*.failed; do
  [[ -e "$reason" ]] && fail "$(cat "$reason")"
done
log "$count charts checked"

# The last barrier before AWS: an image preprod pins that has a CRITICAL or HIGH vulnerability
# with a fix is refused, with the policy of the publish gate (the trivy-scan step of
# .github/workflows/build-publish.yml). Pins once ran builds from before a CVE fix (#670). Trivy
# reads ECR with the AWS credentials checked above.
if [[ "$phase" == platform ]]; then
  environment="infra/helmfile/environments/preprod.yaml"
  registry="$(yq -r '.platformImages.registry' "$environment")"
  log "images: CRITICAL and HIGH vulnerabilities with a fix"
  if ! out="$(with_retry trivy image --download-db-only --quiet 2>&1)"; then
    fail "the Trivy vulnerability database cannot be downloaded: $(tail -n 1 <<<"$out")"
  else
    ignore=()
    [[ ! -f .trivyignore ]] || ignore=(--ignorefile .trivyignore)
    scanned=0
    while read -r image tag; do
      ref="$registry$image:$tag"
      scanned=$((scanned + 1))
      status=0
      out="$(trivy image --skip-db-update --quiet --scanners vuln --severity CRITICAL,HIGH \
        --ignore-unfixed --exit-code 4 --format table "${ignore[@]}" "$ref" 2>&1)" || status=$?
      case "$status" in
        0) ;;
        4) fail "image $ref has CRITICAL or HIGH vulnerabilities with a fix: pin a newer build
$out" ;;
        *) fail "image $ref cannot be scanned: $(tail -n 1 <<<"$out")" ;;
      esac
    done < <(yq -r '.platformImages.tags | to_entries[] | .key + " " + .value' "$environment")
    log "$scanned images scanned"
  fi
fi

if (( ${#failures[@]} > 0 )); then
  log "${#failures[@]} problem(s), nothing was changed:"
  printf '  %s\n' "${failures[@]}" >&2
  exit 1
fi
log "ready to install $phase"
