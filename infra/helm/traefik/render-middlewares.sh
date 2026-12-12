#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Prints middlewares.yaml for one environment, for `kubectl apply -f -`.
#
# Usage: render-middlewares.sh <helmfile environment values file>
#
# The rate-limit middleware counts per client (#393). Where the environment trusts peers
# for forwarded headers (traefik.forwardedHeadersTrustedIPs, the websecure entry point in
# values-alb.yaml.gotmpl), Traefik keeps X-Forwarded-For from them and drops it from
# anyone else. The middleware then keys on the rightmost address of that header that is
# none of those peers: the address the edge wrote. Whatever a client put in the header sits
# to the left of it and never becomes the key.
#
# With no trusted peer Traefik drops the header, and an ipStrategy over it would put every
# client in one bucket with an empty key, so the middleware keeps keying on the remote
# address there.
set -euo pipefail

env_file=${1:?usage: render-middlewares.sh <environment values file>}
[[ -r "$env_file" ]] || { echo "render-middlewares.sh: cannot read $env_file" >&2; exit 1; }
command -v yq >/dev/null || { echo "render-middlewares.sh needs yq (mikefarah/yq v4)" >&2; exit 1; }

middlewares="$(dirname "$0")/middlewares.yaml"
trusted=$(yq -o=json -I=0 '.traefik.forwardedHeadersTrustedIPs // []' "$env_file")

if [[ "$trusted" == "[]" ]]; then
  cat "$middlewares"
  exit 0
fi
TRUSTED="$trusted" yq '
  (select(.kind == "Middleware" and .metadata.name == "rate-limit")
    | .spec.rateLimit.sourceCriterion.ipStrategy.excludedIPs) = (strenv(TRUSTED) | from_json)
' "$middlewares"
