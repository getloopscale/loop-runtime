#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# bundle.sh <dir>: writes the configuration the metrics store runs with into <dir>:
# prometheus.yml, alertmanager.yml, blackbox.yml and rules/. install.sh sends it when an
# operator sets the store up, and push-config.sh on every deploy.
set -euo pipefail

out="${1:?usage: bundle.sh <dir>}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MONITORING="$HERE/../../helm/monitoring"

mkdir -p "$out"
cp "$HERE/prometheus.yml" "$MONITORING/alertmanager.yml" "$out/"
python3 -I "$HERE/render_rules.py" "$out/rules"
cp "$HERE"/rules/*.yml "$out/rules/"
# The modules are the ones the blackbox exporter on core runs with.
python3 -I -c 'import sys, yaml; yaml.safe_dump(yaml.safe_load(open(sys.argv[1]))["config"], sys.stdout)' \
  "$MONITORING/../blackbox-exporter/values.yaml" >"$out/blackbox.yml"
