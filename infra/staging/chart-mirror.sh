#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
#
# chart-mirror.sh
#
# The staging helmfiles read every third-party chart from an OCI mirror on the company
# forge (`chartMirror` in infra/helmfile/environments/staging.yaml): one GitHub Pages
# address that stopped answering from the host failed whole rebuilds (#302).
#
#   chart-mirror.sh push    copies every remote chart and version the staging helmfiles
#                           install from its upstream repository to the mirror, skipping
#                           the ones already there. Runs in CI (chart-mirror.yml) with
#                           CHART_MIRROR_USERNAME and CHART_MIRROR_TOKEN, which may push
#                           packages. CHART_MIRROR names the mirror to fill; without it,
#                           the one staging reads.
#   chart-mirror.sh login   logs helm in to the mirror with the read credential the host
#                           keeps for the nodes' image mirror (REGISTRY_MIRROR_FILE), so
#                           the helmfile syncs can pull. Runs on the staging host.
#
# The credential goes to helm on stdin, never on a command line. Run from the repository
# root.
set -euo pipefail

log() { printf 'chart-mirror: %s\n' "$*" >&2; }
fail() { log "error: $*"; exit 1; }

HELMFILES=(core build cell secrets)
STAGING_VALUES=infra/helmfile/environments/staging.yaml

mirror() {
  local m
  m=$(sed -n 's/^chartMirror:[[:space:]]*//p' "$STAGING_VALUES" | tr -d '"' | head -1)
  [ -n "$m" ] || fail "$STAGING_VALUES sets no chartMirror"
  printf '%s\n' "$m"
}

# The helmfiles read these with requiredEnv; listing them renders nothing that uses them.
export LOOP_RUNTIME_DB_PASSWORD="${LOOP_RUNTIME_DB_PASSWORD:-unused}"
export LOOP_RUNTIME_CELL_CONTEXT="${LOOP_RUNTIME_CELL_CONTEXT:-cell-0}"
export LOOP_RUNTIME_CORE_API_ALB_DNS_NAME="${LOOP_RUNTIME_CORE_API_ALB_DNS_NAME:-core.example}"
export OPENBAO_AWS_KMS_KEY_ID="${OPENBAO_AWS_KMS_KEY_ID:-unused}"

# upstream_charts prints "<repository url> <oci true|false> <chart> <version>" for every
# release of a staging helmfile whose chart comes from a repository, read with the mirror
# turned off so the repositories are the upstream ones.
upstream_charts() {
  local h file repos releases
  for h in "${HELMFILES[@]}"; do
    file="infra/helmfile/$h.helmfile.yaml.gotmpl"
    # A selector that matches nothing renders the repositories without pulling a chart;
    # helmfile exits 3 for the empty selection.
    repos=$(helmfile -f "$file" -e staging --state-values-set chartMirror= \
      --selector name=no-release-has-this-name build --skip-deps 2>/dev/null || true)
    releases=$(helmfile -f "$file" -e staging --state-values-set chartMirror= list --output json --skip-charts)
    python3 -c '
import json, sys, yaml
repos = {}
for doc in yaml.safe_load_all(sys.argv[1]):
    for r in (doc or {}).get("repositories") or []:
        repos[r["name"]] = (r["url"], bool(r.get("oci")))
for rel in json.loads(sys.argv[2]):
    chart, version = rel.get("chart", ""), rel.get("version", "")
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

push() {
  local target user dir url oci chart version
  target="${CHART_MIRROR:-$(mirror)}"
  user="${CHART_MIRROR_USERNAME:?CHART_MIRROR_USERNAME is required to push to the mirror}"
  : "${CHART_MIRROR_TOKEN:?CHART_MIRROR_TOKEN is required to push to the mirror}"
  printf '%s' "$CHART_MIRROR_TOKEN" | helm registry login "${target%%/*}" -u "$user" --password-stdin >/dev/null
  dir=$(mktemp -d)
  # The trap runs after push returns, when the local is gone: it gets the path, not the name.
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT
  local copied=0 present=0
  while read -r url oci chart version; do
    if helm show chart "oci://$target/$chart" --version "$version" >/dev/null 2>&1; then
      present=$((present + 1))
      continue
    fi
    rm -rf "${dir:?}/chart" && mkdir "$dir/chart"
    if [ "$oci" = true ]; then
      helm pull "oci://$url/$chart" --version "$version" --destination "$dir/chart" >/dev/null
    else
      helm pull "$chart" --repo "$url" --version "$version" --destination "$dir/chart" >/dev/null
    fi
    helm push "$dir"/chart/*.tgz "oci://$target" >/dev/null
    log "copied $chart $version from $url"
    copied=$((copied + 1))
  done < <(upstream_charts)
  log "$copied copied, $present already in $target"
}

login() {
  local file="${REGISTRY_MIRROR_FILE:-/etc/loop-runtime-staging/registry-mirror.json}" target user
  [ -r "$file" ] || fail "$file is missing: infra/staging/registry-mirror.sh documents it"
  target=$(mirror)
  user=$(jq -r '.username' "$file")
  jq -j '.password' "$file" | helm registry login "${target%%/*}" -u "$user" --password-stdin >/dev/null
  log "helm reads charts from $target"
}

case "${1:-}" in
  push) push ;;
  login) login ;;
  list) upstream_charts ;;
  *) fail "usage: chart-mirror.sh push|login|list" ;;
esac
