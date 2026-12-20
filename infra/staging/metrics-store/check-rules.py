#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# check-rules.py <rules-dir> <store-url> <seconds>: waits until the metrics store serves
# every rule of the files in <rules-dir>, each in its file and group, for at most <seconds>,
# and fails naming the rules it lacks. A rule added to a group the store already has counts. push-rules.sh runs it after the store loaded the files: a group the store
# does not serve is evaluated by nobody, and on 2026-12-20 staging ran a day without the
# loop-runtime-cells recording rules and the capacity alerts (#1048).
import glob
import json
import os
import sys
import time
import urllib.request

import yaml


def expected(rules_dir):
    want = set()
    for path in sorted(glob.glob(os.path.join(rules_dir, "*.yml"))):
        with open(path, encoding="utf-8") as f:
            doc = yaml.safe_load(f) or {}
        for group in doc.get("groups") or []:
            for rule in group.get("rules") or []:
                want.add((os.path.basename(path), group["name"], rule.get("record") or rule.get("alert")))
    return want


def served(store_url):
    with urllib.request.urlopen(store_url.rstrip("/") + "/api/v1/rules", timeout=15) as answer:
        body = json.load(answer)
    return {
        (os.path.basename(g["file"]), g["name"], r["name"])
        for g in body["data"]["groups"]
        for r in g.get("rules") or []
    }


def main():
    if len(sys.argv) != 4:
        raise SystemExit("usage: check-rules.py <rules-dir> <store-url> <seconds>")
    rules_dir, store_url, seconds = sys.argv[1], sys.argv[2], float(sys.argv[3])
    want = expected(rules_dir)
    if not want:
        raise SystemExit(f"check-rules.py: {rules_dir} holds no rule")
    deadline = time.monotonic() + seconds
    while True:
        try:
            missing = sorted(want - served(store_url))
            error = ""
        except (OSError, ValueError, KeyError) as e:
            missing, error = sorted(want), f" (the store's rules could not be read: {e})"
        if not missing:
            print(f"check-rules.py: the store serves all {len(want)} rules")
            return
        if time.monotonic() >= deadline:
            lines = "\n".join(f"  {file}: {group}: {rule}" for file, group, rule in missing)
            raise SystemExit(
                f"check-rules.py: after {seconds:.0f}s the store at {store_url} does not serve "
                f"{len(missing)} of the {len(want)} rules it was sent{error}:\n{lines}")
        time.sleep(1)


if __name__ == "__main__":
    main()
