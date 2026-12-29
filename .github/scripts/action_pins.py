#!/usr/bin/env python3
"""The tag beside each action pinned by commit, kept true by a lock of the tags.

  action_pins.py check [ROOT]
      Offline. Every `uses: owner/repo@<40-hex sha> # <tag>` under .github/workflows and
      .github/actions must have its commit in .github/action-pins.lock, and the comment's
      first word must be the tag the lock records for that commit. A lock entry no pin uses
      is refused too, so the lock never vouches for a commit nothing runs.

  action_pins.py verify [ROOT]
      `check`, then asks GitHub (git ls-remote, no API token or quota) that each tag in the
      lock still points at its commit. A tag that moved means the release was rewritten.

  action_pins.py update [ROOT]
      Rewrites the lock from git ls-remote: for every commit pinned under .github, the most
      specific version tag that points at it. Run it after a bump, then correct any comment
      `check` still refuses.

Why: a pin's comment is what a reviewer reads, and nothing checked it. Dependabot moved
actions/setup-go from v5.5.0 to v7.1.0 and left `# v5.5.0`; v6 started exporting
GOTOOLCHAIN=local, and the change looked like a patch bump until the merge queue failed.

Why a lock and not a lookup in every CI run: the check sits in the unit tests, which run
without network on every pull request. Only `verify` and `update` reach GitHub, and they
read tags over git, which needs no token and spends no API quota.
"""

import argparse
import glob
import os
import re
import subprocess
import sys

LOCK = os.path.join(".github", "action-pins.lock")
USES = re.compile(r"^\s*(?:-\s*)?uses:\s*([^\s#]+)\s*(?:#\s*(\S+))?")
SHA = re.compile(r"^[0-9a-f]{40}$")
VERSION = re.compile(r"^v?\d+(?:\.\d+)*$")


class PinError(Exception):
    pass


def pinned_uses(root):
    """Every third-party `uses:` pinned by commit: (path, line, repo, sha, comment word)."""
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
                ref, word = match.group(1), match.group(2)
                if ref.startswith("./") or ref.startswith("docker://") or "@" not in ref:
                    continue
                action, sha = ref.rsplit("@", 1)
                if not SHA.match(sha):
                    continue  # check-workflow-hygiene.sh refuses a pin that is not a commit
                repo = "/".join(action.split("/")[:2])
                pins.append((os.path.relpath(path, root), number, repo, sha, word))
    return pins


def read_lock(root):
    path = os.path.join(root, LOCK)
    if not os.path.exists(path):
        raise PinError(f"{LOCK} does not exist: run action_pins.py update")
    lock = {}
    with open(path, encoding="utf-8") as f:
        for number, line in enumerate(f, 1):
            line = line.rstrip("\n")
            if not line or line.startswith("#"):
                continue
            fields = line.split("\t")
            if len(fields) != 3 or not SHA.match(fields[1]):
                raise PinError(f"{LOCK}:{number}: want repo<TAB>sha<TAB>tag, got {line!r}")
            lock[(fields[0], fields[1])] = fields[2]
    return lock


def check(root):
    lock = read_lock(root)
    findings = []
    used = set()
    for path, number, repo, sha, word in pinned_uses(root):
        key = (repo, sha)
        used.add(key)
        tag = lock.get(key)
        if tag is None:
            findings.append(f"{path}:{number}: {repo}@{sha} is not in {LOCK}: run action_pins.py update")
        elif word is None:
            findings.append(f"{path}:{number}: {repo}@{sha} has no comment; write `# {tag}`")
        elif word != tag:
            findings.append(f"{path}:{number}: the comment says {word}, but {repo}@{sha} is {tag}")
    for repo, sha in sorted(set(lock) - used):
        findings.append(f"{LOCK}: {repo}@{sha} is pinned nowhere; run action_pins.py update")
    return findings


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


def update(root):
    entries = []
    for repo, sha in sorted({(repo, sha) for _, _, repo, sha, _ in pinned_uses(root)}):
        tag = most_specific(remote_tags(repo).get(sha, []))
        if tag is None:
            raise PinError(f"no version tag of {repo} points at {sha}: pin a released commit")
        entries.append(f"{repo}\t{sha}\t{tag}")
    with open(os.path.join(root, LOCK), "w", encoding="utf-8") as f:
        f.write("# The version tag of each action commit pinned under .github: repo, commit, tag.\n")
        f.write("# Written by .github/scripts/action_pins.py update; checked by its check command.\n")
        f.write("\n".join(entries) + "\n")


def verify(root):
    findings = check(root)
    by_repo = {}
    for (repo, sha), tag in read_lock(root).items():
        by_repo.setdefault(repo, []).append((sha, tag))
    for repo, entries in sorted(by_repo.items()):
        tags = remote_tags(repo)
        for sha, tag in entries:
            if tag not in tags.get(sha, []):
                findings.append(f"{LOCK}: GitHub says tag {tag} of {repo} does not point at {sha}")
    return findings


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=("check", "verify", "update"))
    parser.add_argument("root", nargs="?", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
    args = parser.parse_args()
    root = os.path.abspath(args.root)
    try:
        if args.command == "update":
            update(root)
            findings = check(root)
        else:
            findings = check(root) if args.command == "check" else verify(root)
    except PinError as error:
        print(f"action-pins: {error}", file=sys.stderr)
        return 1
    if findings:
        print("action-pins: the comment beside a pinned action must name the tag of its commit:", file=sys.stderr)
        for finding in findings:
            print(f"  {finding}", file=sys.stderr)
        return 1
    print(f"action-pins: every pinned action names the tag of its commit ({LOCK}).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
