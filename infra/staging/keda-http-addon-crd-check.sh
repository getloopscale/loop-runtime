#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# keda-http-addon-crd-check.sh <context>...
#
# Fails when a cluster runs the KEDA HTTP add-on with http.keda.sh CRDs of another add-on
# version than its images. The add-on chart (keda-add-ons-http 0.16.0) and its images
# (0.16.1) come apart, so the CRDs are a release of their own (infra/helm/keda-http-addon-crds)
# and each carries the tag it was vendored from in the annotation
# loopscale.dev/keda-http-addon-version. A CRD older than the images accepts InterceptorRoutes
# the add-on was built to refuse; a newer one refuses what the images still read.
#
# It fails too when the cluster holds an HTTPScaledObject. The add-on 0.16.1 still turns each
# one into a route of its interceptor, and a route with hosts wins over the header routes the
# platform writes. loop-runtime-no-httpscaledobjects refuses new ones; this finds one written
# before the policy.
#
# A cluster without the add-on's Deployments passes: there is nothing to compare. A cluster
# with them must have both CRDs, annotated, every add-on image at that tag, and no
# HTTPScaledObject.
set -euo pipefail

log() { printf 'keda-http-addon-crd-check: %s\n' "$*" >&2; }

(( $# > 0 )) || { log "usage: $0 <context>..."; exit 2; }

namespace="keda"
deployments=(keda-add-ons-http-interceptor keda-add-ons-http-controller-manager keda-add-ons-http-external-scaler)
crds=(interceptorroutes.http.keda.sh httpscaledobjects.http.keda.sh)
annotation='{.metadata.annotations.loopscale\.dev/keda-http-addon-version}'

failed=0
for ctx in "$@"; do
  images=()
  for deployment in "${deployments[@]}"; do
    image="$(kubectl --context "$ctx" -n "$namespace" get deployment "$deployment" --ignore-not-found \
      -o 'jsonpath={.spec.template.spec.containers[0].image}')"
    [[ -n "$image" ]] && images+=("$deployment=$image")
  done
  ctx_failed=0
  if (( ${#images[@]} == 0 )); then
    log "$ctx: the add-on is not installed"
    continue
  fi
  for crd in "${crds[@]}"; do
    version="$(kubectl --context "$ctx" get crd "$crd" --ignore-not-found -o "jsonpath=$annotation")"
    if [[ -z "$version" ]]; then
      log "$ctx: CRD $crd is missing or does not say which add-on version it came from; install it from infra/helm/keda-http-addon-crds"
      ctx_failed=1
      continue
    fi
    for entry in "${images[@]}"; do
      deployment="${entry%%=*}"
      image="${entry#*=}"
      image="${image%%@*}"
      tag="${image##*:}"
      if [[ "v${tag#v}" != "v${version#v}" ]]; then
        log "$ctx: CRD $crd is of add-on $version and $deployment runs $tag"
        ctx_failed=1
      fi
    done
  done
  # Asked only once both CRDs are there: kubectl fails on a resource type the server lacks.
  http_scaled_objects=""
  (( ctx_failed )) || http_scaled_objects="$(kubectl --context "$ctx" get httpscaledobjects.http.keda.sh -A --ignore-not-found \
    -o 'jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}')"
  if [[ -n "$http_scaled_objects" ]]; then
    log "$ctx: HTTPScaledObjects route ahead of the InterceptorRoutes and must be deleted: $(tr '\n' ' ' <<<"$http_scaled_objects")"
    ctx_failed=1
  fi
  if (( ctx_failed )); then
    failed=1
  else
    log "$ctx: the add-on CRDs match its images"
  fi
done
exit "$failed"
