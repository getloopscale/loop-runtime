#!/usr/bin/env python3
"""Decides which CI work a run can leave out because another run answers for it.

  ci_scope.py docs-only     pull request: does it change Markdown files only?
  ci_scope.py proven-tree   push to develop: did the merged pull request's own green run check
                            exactly this tree?
  ci_scope.py pr-scans      push to another branch: is a pull request run of ci.yml scanning this
                            same commit for secrets?
  ci_scope.py record-tree   pull request: write the proof `proven-tree` looks for

The first three print `true` or `false`, with the reason on stderr. `false` means "run the work",
and it is the answer whenever something cannot be read: a failed API call costs runner minutes and
never a check. `record-tree` prints nothing; when it fails, develop runs the whole tier.

The proof of a tree is a commit status that `CI gate` writes on the head of the pull request once
every job of the run passed. Its description is the hash of the tree the run checked out and its
target is the run. GitHub builds the merge commit of a pull request from the head and the tip of
the base, so when develop did not move in between, the commit merged into develop has that same
tree, and the same tests over the same files would run again.
"""

import json
import os
import re
import subprocess
import sys
import time
import urllib.request

PROOF_CONTEXT = "ci/proven-tree"
CI_WORKFLOW = ".github/workflows/ci.yml"
# The Go cache scopes the skipped shards own. A pull request restores only what develop saved, so
# while one of them is missing from develop the shards run there and save it.
CACHE_SCOPES = ("build", "ops", "infra")
# GitHub lists at most this many files of a pull request.
MAX_LISTED_FILES = 3000


class Unknown(Exception):
    """Something needed for the answer could not be read."""


def call(url, env, body=None):
    request = urllib.request.Request(
        url,
        data=None if body is None else json.dumps(body).encode(),
        headers={
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {env['GITHUB_TOKEN']}",
        },
    )
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            return json.load(response), response.headers.get("Link", "")
    except (OSError, ValueError) as err:
        raise Unknown(f"{url}: {err}") from err


def api(env, path, body=None):
    return call(f"{env['GITHUB_API_URL']}/{path}", env, body)[0]


def api_pages(env, path):
    url = f"{env['GITHUB_API_URL']}/{path}"
    entries = []
    while url:
        page, link = call(url, env)
        entries += page
        following = re.search(r'<([^>]+)>; rel="next"', link)
        url = following.group(1) if following else None
    return entries


def docs_only(repo, env):
    files = api_pages(env, f"repos/{repo}/pulls/{env['PR_NUMBER']}/files?per_page=100")
    if not files or len(files) >= MAX_LISTED_FILES:
        return False, f"{len(files)} files listed, not a complete list"
    for entry in files:
        # A rename counts by both names: code renamed to .md is a change to the code.
        for name in (entry["filename"], entry.get("previous_filename")):
            if name and not name.endswith(".md"):
                return False, f"{name} is not Markdown"
    return True, f"all {len(files)} changed files are Markdown"


def is_green_pull_request_run(run, repo, head):
    return (
        run["path"].split("@")[0] == CI_WORKFLOW
        and run["event"] == "pull_request"
        and run["status"] == "completed"
        and run["conclusion"] == "success"
        and run["head_sha"] == head
        and (run.get("head_repository") or {}).get("full_name") == repo
    )


def missing_cache(repo, env):
    for scope in CACHE_SCOPES:
        script = os.path.join(os.path.dirname(os.path.abspath(__file__)), "go-cache-key.sh")
        done = subprocess.run([script, scope], capture_output=True, text=True, check=False)
        if done.returncode != 0:
            raise Unknown(f"go-cache-key.sh {scope}: {done.stderr.strip()}")
        key = done.stdout.strip()
        found = api(env, f"repos/{repo}/actions/caches?ref=refs/heads/develop&key={key}")["actions_caches"]
        if key not in [entry["key"] for entry in found]:
            return key
    return None


def proven_tree(repo, env):
    commit = api(env, f"repos/{repo}/git/commits/{env['GITHUB_SHA']}")
    tree = commit["tree"]["sha"]
    # The second parent of a merge is the head of the pull request.
    for parent in [entry["sha"] for entry in commit["parents"][1:]]:
        for status in api(env, f"repos/{repo}/commits/{parent}/statuses?per_page=100"):
            if status["context"] != PROOF_CONTEXT or status["description"] != tree:
                continue
            if (status.get("creator") or {}).get("login") != "github-actions[bot]":
                continue
            run_id = re.search(r"/actions/runs/(\d+)$", status["target_url"] or "")
            if not run_id or not is_green_pull_request_run(
                api(env, f"repos/{repo}/actions/runs/{run_id.group(1)}"), repo, parent
            ):
                continue
            key = missing_cache(repo, env)
            if key:
                return False, f"tree {tree} is proven, but develop has no Go cache {key} and has to save it"
            return True, f"tree {tree} passed in {status['target_url']}"
    return False, f"no green pull request run checked tree {tree}"


def pr_scans(repo, env, attempts=4, pause=5):
    sha = env["GITHUB_SHA"]
    covered = [
        pull["number"]
        for pull in api(env, f"repos/{repo}/commits/{sha}/pulls")
        if pull["state"] == "open" and pull["head"]["sha"] == sha and pull["base"]["ref"] in ("develop", "main")
    ]
    if not covered:
        return False, "no open pull request into develop or main has this commit as its head"
    # A pull request in conflict gets no run, so the run itself has to exist. It is created next to
    # this one, hence the short wait.
    for attempt in range(attempts):
        if attempt:
            time.sleep(pause)
        runs = api(env, f"repos/{repo}/actions/workflows/ci.yml/runs?event=pull_request&head_sha={sha}")["workflow_runs"]
        if runs:
            return True, f"{runs[0]['html_url']} scans this commit"
    return False, f"pull request #{covered[0]} has no CI run for this commit"


def record_tree(repo, env):
    tree = api(env, f"repos/{repo}/git/commits/{env['GITHUB_SHA']}")["tree"]["sha"]
    run = f"{env['GITHUB_SERVER_URL']}/{repo}/actions/runs/{env['GITHUB_RUN_ID']}"
    proof = {"state": "success", "context": PROOF_CONTEXT, "description": tree, "target_url": run}
    api(env, f"repos/{repo}/statuses/{env['HEAD_SHA']}", proof)
    print(f"tree {tree} recorded on {env['HEAD_SHA']}", file=sys.stderr)


COMMANDS = {"docs-only": docs_only, "proven-tree": proven_tree, "pr-scans": pr_scans}


def main(argv, env):
    if len(argv) != 2 or argv[1] not in (*COMMANDS, "record-tree"):
        print(f"usage: {argv[0]} {'|'.join(COMMANDS)}|record-tree", file=sys.stderr)
        return 2
    if argv[1] == "record-tree":
        try:
            record_tree(env["GITHUB_REPOSITORY"], env)
        except (Unknown, KeyError, TypeError) as err:
            print(f"::warning::tree not recorded, so develop will run the whole tier: {err!r}", file=sys.stderr)
        return 0
    try:
        answer, reason = COMMANDS[argv[1]](env["GITHUB_REPOSITORY"], env)
    except (Unknown, KeyError, TypeError) as err:
        answer, reason = False, f"cannot tell, so the work runs: {err!r}"
        print(f"::warning::{argv[1]}: {reason}", file=sys.stderr)
    print(f"{argv[1]}: {reason}", file=sys.stderr)
    print("true" if answer else "false")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv, os.environ))
