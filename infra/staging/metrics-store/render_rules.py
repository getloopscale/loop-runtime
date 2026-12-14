#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# render_rules.py <out-dir>
#
# Writes the rule files the metrics store loads, one Prometheus rule file per source:
#
#   tenant-apps.yml       the per-app series loop-runtime-api reads (a rule file
#                         already: groups)
#   platform-postgres.yml the alerts core evaluated on staging before the store
#   data-plane.yml        existed (PrometheusRule manifests: spec.groups)
#
# The sources stay the single definition; install.sh runs this before it ships the files.
import os
import sys

import yaml

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
MONITORING = os.path.join(ROOT, "infra", "helm", "monitoring")

# out name -> (source relative to MONITORING, path to the rule groups in it)
SOURCES = {
    "tenant-apps.yml": ("tenant-app-recording-rules.yml", ["groups"]),
    "platform-postgres.yml": ("manifests/prometheusrule-platform-postgres.yaml", ["spec", "groups"]),
    "data-plane.yml": ("manifests/prometheusrule-data-plane.yaml", ["spec", "groups"]),
}


def groups_of(source, path):
    with open(os.path.join(MONITORING, source), encoding="utf-8") as f:
        node = yaml.safe_load(f)
    for key in path:
        if not isinstance(node, dict) or key not in node:
            raise SystemExit(f"render_rules: {source} has no {'.'.join(path)}")
        node = node[key]
    if not isinstance(node, list) or not node:
        raise SystemExit(f"render_rules: {source} {'.'.join(path)} is not a non-empty list of groups")
    return node


def main():
    if len(sys.argv) != 2:
        raise SystemExit("usage: render_rules.py <out-dir>")
    out = sys.argv[1]
    os.makedirs(out, exist_ok=True)
    for name, (source, path) in SOURCES.items():
        groups = groups_of(source, path)
        with open(os.path.join(out, name), "w", encoding="utf-8") as f:
            f.write(f"# Rendered from infra/helm/monitoring/{source} by render_rules.py.\n")
            yaml.safe_dump({"groups": groups}, f, sort_keys=False, width=1000)


if __name__ == "__main__":
    main()
