#!/usr/bin/env python3
"""The comment beside each action pinned by commit names the release tag of that commit.

  action_pins.py verify [ROOT]
      For every `uses: owner/repo@<40-hex sha> # <tag>` under .github/workflows and
      .github/actions, asks GitHub (git ls-remote, no token and no API quota) which tags
      point at the commit. The comment's first word must be one of them, and the most
      specific: v7.1.0, not v7, which moves with the next release. Nothing may follow it on
      the line: Dependabot rewrites `# v7.0.0` to `# v7.0.1` when it bumps the SHA, but left
      `# v7.0.0 (SHA-pin; issue #233)` as it was, which is how a v7.1.0 came to read v5.5.0.

Why: a pin's comment is what a reviewer reads, and nothing checked it. A bump moved
actions/setup-go from v5.5.0 to v7.1.0 under a `# v5.5.0` comment; v6 started exporting
GOTOOLCHAIN=local, and the change looked like a patch bump until the merge queue failed.

Why GitHub and not a lock of the tags in the repository: Dependabot rewrites the SHA and
the comment of a pin but would not touch a lock, so every bump would fail until someone
committed to its branch. Committing there from a workflow means holding a write credential
in a job that runs the actions the bump brings in. The commit that runs is the SHA, which
cannot move; the comment only has to match what GitHub says today, and a tag rewritten
upstream then fails here instead of passing unseen.
"""

import argparse
import glob
import os
import re
import subprocess
import sys

USES = re.compile(r"^\s*(?:-\s*)?uses:\s*([^\s#]+)\s*(?:#\s*(\S+)(.*))?$")
SHA = re.compile(r"^[0-9a-f]{40}$")
VERSION = re.compile(r"^v?\d+(?:\.\d+)*$")


class PinError(Exception):
    pass


def pinned_uses(root):
    """Every third-party `uses:` pinned by commit: (path, line, repo, sha, tag word, text after it)."""
    paths = sorted(
        glob.glob(os.path.join(root, ".github", "workflows", "*.y*ml"))
        + glob.glob(os.path.join(root, ".github", "actions", "**", "action.y*ml"), recursive=True)
    )
    pins = []
    for path in paths:
        with open(path, encoding="utf-8") as f:
            for number, line in enumerate(f, 1):
                match = USES.match(line)
                if not match:
                    continue
                ref, word, rest = match.group(1), match.group(2), (match.group(3) or "").strip()
                if ref.startswith("./") or ref.startswith("docker://") or "@" not in ref:
                    continue
                action, sha = ref.rsplit("@", 1)
                if not SHA.match(sha):
                    continue  # check-workflow-hygiene.sh refuses a pin that is not a commit
                repo = "/".join(action.split("/")[:2])
                pins.append((os.path.relpath(path, root), number, repo, sha, word, rest))
    return pins


def remote_tags(repo):
    """commit sha -> tag names, peeling annotated tags to the commit they name."""
    url = f"https://github.com/{repo}.git"
    result = subprocess.run(["git", "ls-remote", "--tags", url], capture_output=True, text=True)
    if result.returncode != 0:
        raise PinError(f"git ls-remote {url} failed: {result.stderr.strip()}")
    direct, peeled = {}, {}
    for line in result.stdout.splitlines():
        sha, _, ref = line.partition("\t")
        if not ref.startswith("refs/tags/"):
            continue
        name = ref[len("refs/tags/"):]
        if name.endswith("^{}"):
            peeled[name[:-3]] = sha
        else:
            direct[name] = sha
    direct.update(peeled)
    tags = {}
    for name, sha in direct.items():
        tags.setdefault(sha, []).append(name)
    return tags


def most_specific(names):
    """v7.1.0 over v7: the tag that names one release, not the one that moves with the next."""
    versions = [n for n in names if VERSION.match(n)]
    if not versions:
        return None
    return max(versions, key=lambda n: (n.count("."), [int(p) for p in n.lstrip("v").split(".")]))


def verify(root):
    findings = []
    tags_of = {}
    for path, number, repo, sha, word, rest in pinned_uses(root):
        if repo not in tags_of:
            tags_of[repo] = remote_tags(repo)
        release = most_specific(tags_of[repo].get(sha, []))
        if release is None:
            findings.append(f"{path}:{number}: no version tag of {repo} points at {sha}: pin a released commit")
        elif word is None:
            findings.append(f"{path}:{number}: {repo}@{sha} has no comment; write `# {release}`")
        elif word != release:
            findings.append(f"{path}:{number}: the comment says {word}, but {repo}@{sha} is {release}")
        elif rest:
            findings.append(f"{path}:{number}: write the comment as `# {release}` alone; Dependabot rewrites only that form")
    return findings


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=("verify",))
    parser.add_argument("root", nargs="?", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
    args = parser.parse_args()
    try:
        findings = verify(os.path.abspath(args.root))
    except PinError as error:
        print(f"action-pins: {error}", file=sys.stderr)
        return 1
    if findings:
        print("action-pins: the comment beside a pinned action must name the release tag of its commit:", file=sys.stderr)
        for finding in findings:
            print(f"  {finding}", file=sys.stderr)
        return 1
    print("action-pins: every pinned action names the release tag of its commit.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
