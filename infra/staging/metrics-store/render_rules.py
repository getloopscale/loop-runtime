#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# render_rules.py <out-dir>
#
# Writes the rule files a metrics store loads, one Prometheus rule file per source. The
# store is where every rule is evaluated: the Prometheus of each cluster is an agent and
# reads none.
#
#   tenant-apps.yml          the per-app series loop-runtime-api reads (a rule file
#                            already: groups)
#   <name>.yml               every infra/helm/monitoring/manifests/prometheusrule-<name>.yaml
#                            (PrometheusRule manifests: spec.groups), so a file added
#                            there is evaluated without a change here
#   admission-policies.yml   the alerts of charts/loop-runtime-admission-policies, which
#                            are helm templates: rendered with the chart's own values
#
# The sources stay the single definition; write-rules.sh runs this before the files are shipped.
# The store release on core (infra/helm/monitoring/values-metrics-store.yaml.gotmpl) reads
# the same sources itself, since the machine that installs it may have no PyYAML.
import glob
import os
import shutil
import subprocess
import sys

import yaml

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
MONITORING = os.path.join(ROOT, "infra", "helm", "monitoring")
ADMISSION_POLICIES = os.path.join(ROOT, "charts", "loop-runtime-admission-policies")
MANIFEST_PREFIX = "prometheusrule-"


def fail(message):
    raise SystemExit(f"render_rules: {message}")


def groups_at(node, path, source):
    for key in path:
        if not isinstance(node, dict) or key not in node:
            fail(f"{source} has no {'.'.join(path)}")
        node = node[key]
    if not isinstance(node, list) or not node:
        fail(f"{source} {'.'.join(path)} is not a non-empty list of groups")
    return node


def load(source):
    with open(source, encoding="utf-8") as f:
        return yaml.safe_load(f)


def admission_policy_groups():
    helm = shutil.which("helm")
    if helm is None:
        fail("helm is not on PATH; the admission-policies alerts are helm templates")
    rendered = subprocess.run(
        [helm, "template", "admission-policies", ADMISSION_POLICIES],
        check=False, capture_output=True, text=True,
    )
    if rendered.returncode != 0:
        fail(f"helm template {ADMISSION_POLICIES} failed:\n{rendered.stderr}")
    groups = []
    for doc in yaml.safe_load_all(rendered.stdout):
        if isinstance(doc, dict) and doc.get("kind") == "PrometheusRule":
            groups.extend(groups_at(doc, ["spec", "groups"], "admission-policies PrometheusRule"))
    if not groups:
        fail("the admission-policies chart renders no PrometheusRule")
    return groups


def sources():
    """Yields (out name, origin, groups) for every rule file the store loads."""
    tenant = os.path.join(MONITORING, "tenant-app-recording-rules.yml")
    yield "tenant-apps.yml", "infra/helm/monitoring/tenant-app-recording-rules.yml", groups_at(load(tenant), ["groups"], tenant)
    manifests = sorted(glob.glob(os.path.join(MONITORING, "manifests", MANIFEST_PREFIX + "*.yaml")))
    if not manifests:
        fail("no PrometheusRule manifest under infra/helm/monitoring/manifests")
    for manifest in manifests:
        name = os.path.basename(manifest)[len(MANIFEST_PREFIX):-len(".yaml")]
        yield f"{name}.yml", f"infra/helm/monitoring/manifests/{os.path.basename(manifest)}", groups_at(load(manifest), ["spec", "groups"], manifest)
    yield "admission-policies.yml", "charts/loop-runtime-admission-policies (helm template)", admission_policy_groups()


def main():
    if len(sys.argv) != 2:
        raise SystemExit("usage: render_rules.py <out-dir>")
    out = sys.argv[1]
    os.makedirs(out, exist_ok=True)
    for name, origin, groups in sources():
        with open(os.path.join(out, name), "w", encoding="utf-8") as f:
            f.write(f"# Rendered from {origin} by render_rules.py.\n")
            yaml.safe_dump({"groups": groups}, f, sort_keys=False, width=1000)


if __name__ == "__main__":
    main()
