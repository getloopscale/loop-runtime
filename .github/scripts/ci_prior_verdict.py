#!/usr/bin/env python3
"""Finds the jobs of a ci.yml run whose result is already known, so they are not run twice.

A result is known when a commit whose `CI gate` passed on the full tier (a merge_group or push
run of ci.yml) had byte for byte the same inputs. Inputs are compared by git object id, which is
a hash of the content, so equal ids mean equal files.

  tree    the whole tree. A push to develop lands the commit its merge group already verified,
          with the same SHA, so every job that saves no cache has nothing left to prove.
  formal  formal/, formal.yml, and of ci.yml the formal-models job and what every job inherits
          (the lines above `jobs:`): everything the TLC and Apalache checks read (the scripts
          under formal/ download nothing the directory does not pin). A merge group that does not
          touch them proves what develop's head already proved. Until 2026-12-29 the whole ci.yml
          was in the group, and 3 of 10 merge groups re-ran the models, whose slowest group takes
          25 minutes, for a change elsewhere in ci.yml.

A path written `<file>#jobs.<job>` stands for that file's lines above `jobs:` and the block of
that job, compared by content.

Environment:
  GITHUB_API_URL, GITHUB_REPOSITORY, GITHUB_TOKEN, GITHUB_RUN_ID  as GitHub Actions sets them
  HEAD_SHA     the commit under test
  CANDIDATES   commits to compare with, in order: 40-character SHAs, or branch names such as
               refs/heads/develop, resolved to their head now

Prints `reference=`, `reference_run=`, `tree=` and `formal=` for $GITHUB_OUTPUT, each group
`reused` or `run`. Anything that cannot be read, a candidate without a green full-tier gate, or a
path that differs means `run`: a wrong answer here costs runner minutes, never a check.
"""

import base64
import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

WORKFLOW = "ci.yml"
GATE_JOB = "CI gate"
FULL_TIER_EVENTS = ("merge_group", "push")
GROUPS = {
    "tree": [""],
    "formal": ["formal", ".github/workflows/formal.yml", ".github/workflows/ci.yml#jobs.formal-models"],
}
SHA = re.compile(r"^[0-9a-f]{40}$")


class Unknown(Exception):
    """The answer cannot be read, so nothing is reused."""


class API:
    def __init__(self, env):
        self.base = env["GITHUB_API_URL"].rstrip("/")
        self.repo = env["GITHUB_REPOSITORY"]
        self.token = env["GITHUB_TOKEN"]
        self.trees = {}

    def get(self, path, **query):
        url = f"{self.base}/repos/{self.repo}/{path}"
        if query:
            url += "?" + urllib.parse.urlencode(query)
        request = urllib.request.Request(
            url,
            headers={
                "Accept": "application/vnd.github+json",
                "Authorization": f"Bearer {self.token}",
                "X-GitHub-Api-Version": "2022-11-28",
            },
        )
        try:
            with urllib.request.urlopen(request, timeout=20) as response:
                return json.load(response)
        except (OSError, ValueError) as err:
            raise Unknown(f"GET {url}: {err!r}") from err

    def pages(self, path, key, **query):
        page = 1
        while True:
            body = self.get(path, per_page=100, page=page, **query)
            items = body.get(key) or []
            yield from items
            if len(items) < 100:
                return
            page += 1

    def resolve(self, candidate):
        if SHA.match(candidate):
            return candidate
        branch = candidate.removeprefix("refs/heads/")
        sha = self.get(f"branches/{urllib.parse.quote(branch, safe='')}")["commit"]["sha"]
        if not SHA.match(sha):
            raise Unknown(f"branch {branch} resolved to {sha!r}")
        return sha

    def entries(self, tree):
        if tree not in self.trees:
            self.trees[tree] = {e["path"]: e["sha"] for e in self.get(f"git/trees/{tree}")["tree"]}
        return self.trees[tree]

    def object_id(self, commit, path):
        """The id of the tree or blob at path in commit, or "absent".

        For `<file>#jobs.<job>`, a hash of the file's lines above `jobs:` and of that job's block,
        or "absent" when the file or the job is missing."""
        path, _, job = path.partition("#jobs.")
        if job:
            blob = self.object_id(commit, path)
            if blob == "absent":
                return "absent"
            text = base64.b64decode(self.get(f"git/blobs/{blob}")["content"]).decode()
            block = job_block(text, job)
            return "absent" if block is None else hashlib.sha256(block.encode()).hexdigest()
        current = self.get(f"git/commits/{commit}")["tree"]["sha"]
        for part in [p for p in path.split("/") if p]:
            current = self.entries(current).get(part)
            if current is None:
                return "absent"
        return current

    def green_full_tier_run(self, sha, own_run):
        """The URL of a merge_group or push run of ci.yml at sha whose CI gate passed, or None."""
        runs = self.pages(f"actions/workflows/{WORKFLOW}/runs", "workflow_runs", head_sha=sha)
        for run in runs:
            if run.get("event") not in FULL_TIER_EVENTS or str(run.get("id")) == own_run:
                continue
            if run.get("head_sha") != sha:
                continue
            jobs = self.pages(f"actions/runs/{run['id']}/jobs", "jobs", filter="latest")
            if any(j.get("name") == GATE_JOB and j.get("conclusion") == "success" for j in jobs):
                return run.get("html_url") or str(run["id"])
        return None


def job_block(text, job):
    """The lines of a workflow above `jobs:` and the block of one job under it, or None."""
    lines = text.splitlines()
    try:
        start = lines.index("jobs:")
    except ValueError:
        return None
    header = re.compile(rf"^  {re.escape(job)}:\s*$")
    for i in range(start + 1, len(lines)):
        if header.match(lines[i]):
            end = i + 1
            while end < len(lines) and not re.match(r"^\S|^  \S", lines[end]):
                end += 1
            # Comments change no behaviour, so they change no verdict.
            kept = [l for l in lines[:start] + lines[i:end] if not l.lstrip().startswith("#")]
            return "\n".join(kept)
    return None


def verdict(env, api):
    head = env["HEAD_SHA"]
    if not SHA.match(head):
        raise Unknown(f"HEAD_SHA {head!r} is not a commit SHA")
    for candidate in env.get("CANDIDATES", "").split():
        reference = api.resolve(candidate)
        run = api.green_full_tier_run(reference, env.get("GITHUB_RUN_ID", ""))
        if run is None:
            print(f"{reference} ({candidate}) has no green full-tier CI gate", file=sys.stderr)
            continue
        groups = {}
        for group, paths in GROUPS.items():
            same = all(api.object_id(head, p) == api.object_id(reference, p) for p in paths)
            groups[group] = "reused" if same else "run"
        print(f"compared with {reference}, verified by {run}: {groups}", file=sys.stderr)
        return reference, run, groups
    return "", "", {group: "run" for group in GROUPS}


def main(env):
    try:
        reference, run, groups = verdict(env, API(env))
    except (Unknown, KeyError, TypeError) as err:
        print(f"::warning::no prior verdict is reused, every job runs: {err!r}", file=sys.stderr)
        reference, run, groups = "", "", {group: "run" for group in GROUPS}
    print(f"reference={reference}")
    print(f"reference_run={run}")
    for group in GROUPS:
        print(f"{group}={groups[group]}")
    return 0


if __name__ == "__main__":
    sys.exit(main(os.environ))
