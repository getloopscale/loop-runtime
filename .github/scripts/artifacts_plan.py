#!/usr/bin/env python3
"""Chooses what a push to develop builds in release-artifacts.yml.

  artifacts_plan.py base     the head of the last green develop run of the workflow, or nothing
  artifacts_plan.py select   the images and charts that changed since that commit

`base` prints `base=<sha>` for $GITHUB_OUTPUT, with an empty value when the run cannot be read.
`select` reads ALL (the image matrix as JSON), FILTERS (one `name: ['dir/**', ...]` per line) and
BASE from the environment, and prints `images=<matrix>` and `charts=true|false`.

The base is the last GREEN run, not the commit before the push. A queued develop run is
cancelled when a newer push arrives, and a failed run published nothing, so their changes have
to be built by the next run that succeeds (#406). Without a base, with a base that is not an
ancestor of HEAD, or with one whose workflow cannot be read, every image and chart is built:
a wrong guess costs build minutes and never leaves an image behind its code.

An image that is in ALL now but was not in the matrix at the base commit was never built by that
run, so it is built whatever changed.
"""

import json
import os
import re
import subprocess
import sys
import urllib.request

WORKFLOW = ".github/workflows/release-artifacts.yml"
FILTER_LINE = re.compile(r"^\s*([A-Za-z0-9_-]+):\s*\[(.*)\]\s*$")
MATRIX_IMAGE = re.compile(r'"image"\s*:\s*"([^"]+)"')


def git(*args):
    done = subprocess.run(["git", *args], capture_output=True, text=True, check=False)
    return done.returncode, done.stdout


def base(env):
    url = (
        f"{env['GITHUB_API_URL']}/repos/{env['GITHUB_REPOSITORY']}/actions/workflows/"
        "release-artifacts.yml/runs?branch=develop&event=push&status=success&per_page=1"
    )
    request = urllib.request.Request(
        url, headers={"Accept": "application/vnd.github+json", "Authorization": f"Bearer {env['GITHUB_TOKEN']}"}
    )
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            runs = json.load(response)["workflow_runs"]
        sha = runs[0]["head_sha"] if runs else ""
    except (OSError, ValueError, KeyError, IndexError, TypeError) as err:
        print(f"::warning::no last green run, so every image is built: {err!r}", file=sys.stderr)
        sha = ""
    print(f"base={sha}")


def parse_filters(text):
    filters = {}
    for line in text.splitlines():
        if not line.strip():
            continue
        match = FILTER_LINE.match(line)
        if not match:
            raise ValueError(f"filter line not understood: {line!r}")
        patterns = [p.strip().strip("'\"") for p in match.group(2).split(",") if p.strip()]
        for pattern in patterns:
            if "*" in (pattern[:-3] if pattern.endswith("/**") else pattern):
                raise ValueError(f"only 'dir/**' and exact file patterns are supported, got {pattern!r}")
        filters[match.group(1)] = patterns
    return filters


def matches(path, pattern):
    """A 'dir/**' pattern matches every path under dir/; any other names one file."""
    if pattern.endswith("/**"):
        return path.startswith(pattern[:-2])
    return path == pattern


def everything(images, why):
    print(f"building every image and chart: {why}", file=sys.stderr)
    return images, True


def select(images, filters, base_sha):
    if not base_sha:
        return everything(images, "no green develop run to compare with")
    if git("merge-base", "--is-ancestor", base_sha, "HEAD")[0] != 0:
        return everything(images, f"{base_sha} is not an ancestor of HEAD")
    status, old_workflow = git("show", f"{base_sha}:{WORKFLOW}")
    if status != 0:
        return everything(images, f"{WORKFLOW} cannot be read at {base_sha}")
    status, diff = git("diff", "--name-only", base_sha, "HEAD")
    if status != 0:
        return everything(images, f"git diff {base_sha} HEAD failed")
    changed = diff.split()
    touched = {name for name, patterns in filters.items() if any(matches(f, p) for f in changed for p in patterns)}
    built_then = set(MATRIX_IMAGE.findall(old_workflow))
    chosen = [i for i in images if i["image"] in touched or i["image"] not in built_then]
    print(f"{len(changed)} files changed since {base_sha}; building {[i['image'] for i in chosen]}", file=sys.stderr)
    return chosen, "charts" in touched


def main(argv, env):
    if argv[1:] == ["base"]:
        base(env)
        return 0
    if argv[1:] != ["select"]:
        print(f"usage: {argv[0]} base|select", file=sys.stderr)
        return 2
    chosen, charts = select(json.loads(env["ALL"]), parse_filters(env["FILTERS"]), env.get("BASE", ""))
    print("images=" + json.dumps(chosen, separators=(",", ":")))
    print("charts=" + ("true" if charts else "false"))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv, os.environ))
