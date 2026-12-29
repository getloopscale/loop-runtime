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

PER JOB, in a merge group (and in a dispatch with reuse_audit, which only reports): each job of
ci_job_inputs.JOBS (tenant-isolation, operator-admission, operator-kind) records, in an artifact
per shard, what it read and the object id of each input at the commit it tested
(.github/scripts/ci_job_inputs.py). Its verdict is reused from the newest run of ci.yml in which
every shard of the job passed and left a complete record whose every input has the same value at
the merge group's head: a merge group, a push, or a pull request run of the pull request this
merge group merges (never another pull request's run, never a fork's, whose workflow nobody
reviewed). Two answers are computed: `recorded`, from what the job read, and `declared`, from
the directories ci_job_inputs.DECLARED says it reads; shadow mode compares them. Only `recorded`
can skip a job, and only when CI_JOB_REUSE is `on`. With it off every job runs and the answers
are only reported, so each merge group checks them (the reuse-audit job of ci.yml).

Environment:
  GITHUB_API_URL, GITHUB_REPOSITORY, GITHUB_TOKEN, GITHUB_RUN_ID  as GitHub Actions sets them
  HEAD_SHA     the commit under test
  CANDIDATES   commits to compare with, in order: 40-character SHAs, or branch names such as
               refs/heads/develop, resolved to their head now

  MERGE_GROUP_HEAD_REF  the merge group's head ref (gh-readonly-queue/<base>/pr-<n>-<sha>), whose
               pull request's own run may be a reference; empty outside a merge group
  JOB_REUSE    `on` to skip the jobs whose verdict is reused, anything else to only report
  REPO_DIR     a checkout of HEAD_SHA with .github (its trees and workflow files are read)

Prints `reference=`, `reference_run=`, `tree=` and `formal=` for $GITHUB_OUTPUT, each group
`reused` or `run`, and for each job of ci_job_inputs.JOBS, its name with `_` for `-`:
`<job>=reused|run` and `shadow_<job>=recorded:<answer> declared:<answer> reference:<run url>`. Anything that cannot be read, a candidate without a green full-tier gate, or a
path that differs means `run`: a wrong answer here costs runner minutes, never a check.
"""

import base64
import hashlib
import io
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
import zipfile

import ci_job_inputs

WORKFLOW = "ci.yml"
GATE_JOB = "CI gate"
FULL_TIER_EVENTS = ("merge_group", "push")
GROUPS = {
    "tree": [""],
    # formal.yml runs the two scripts that key each of its jobs (formal_group_inputs.py).
    "formal": ["formal", ".github/workflows/formal.yml", ".github/workflows/ci.yml#jobs.formal-models",
               ".github/scripts/formal_group_inputs.py", ".github/scripts/ci_job_inputs.py"],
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


    def ci_runs(self):
        """The newest runs of ci.yml, newest first (one page)."""
        if not hasattr(self, "_ci_runs"):
            self._ci_runs = self.get(f"actions/workflows/{WORKFLOW}/runs", per_page=40).get("workflow_runs") or []
        return self._ci_runs

    def pr_runs(self, sha):
        return [r for r in self.pages(f"actions/workflows/{WORKFLOW}/runs", "workflow_runs", head_sha=sha)
                if r.get("event") == "pull_request"]

    def run_jobs(self, run_id):
        return list(self.pages(f"actions/runs/{run_id}/jobs", "jobs", filter="latest"))

    def run_artifacts(self, run_id):
        return list(self.pages(f"actions/runs/{run_id}/artifacts", "artifacts"))

    def pull_head(self, number):
        sha = self.get(f"pulls/{number}")["head"]["sha"]
        if not SHA.match(sha):
            raise Unknown(f"pull request {number} has head {sha!r}")
        return sha

    def artifact_json(self, artifact, name):
        """The file `name` of an artifact's zip. The download redirects to storage that must
        not receive the token."""
        url = f"{self.base}/repos/{self.repo}/actions/artifacts/{artifact['id']}/zip"
        request = urllib.request.Request(url, headers={"Authorization": f"Bearer {self.token}",
                                                       "Accept": "application/vnd.github+json"})
        opener = urllib.request.build_opener(NoRedirect)
        try:
            with opener.open(request, timeout=30) as response:
                body = response.read()
        except urllib.error.HTTPError as err:
            if err.code not in (301, 302, 303, 307, 308) or not err.headers.get("Location"):
                raise Unknown(f"GET {url}: {err!r}") from err
            try:
                with urllib.request.urlopen(err.headers["Location"], timeout=60) as response:
                    body = response.read()
            except (OSError, ValueError) as err2:
                raise Unknown(f"download of artifact {artifact['id']}: {err2!r}") from err2
        except (OSError, ValueError) as err:
            raise Unknown(f"GET {url}: {err!r}") from err
        try:
            with zipfile.ZipFile(io.BytesIO(body)) as archive:
                return json.loads(archive.read(name))
        except (zipfile.BadZipFile, KeyError, ValueError) as err:
            raise Unknown(f"artifact {artifact['id']} holds no readable {name}: {err!r}") from err


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


RECORD_FILE = "record.json"
ARTIFACT_PREFIX = "ci-inputs-"


def job_block(text, job):
    """The lines of a workflow above `jobs:` and the block of one job under it, or None."""
    return ci_job_inputs.job_block(text, job)


def verdict(env, api):
    if env.get("GITHUB_EVENT_NAME") == "workflow_dispatch":
        # A dispatch is the run without reuse (the nightly reuse audit): it only reports.
        return "", "", {group: "run" for group in GROUPS}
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


def matches(job, name):
    """Whether a job of a run's job list is a shard of job."""
    spec = ci_job_inputs.JOBS[job]
    return name == spec["check"] or (bool(spec["check_prefix"]) and name.startswith(spec["check_prefix"]))


def reference_runs(env, api):
    """The runs whose records may answer, newest first: full-tier runs of ci.yml, and the pull
    request runs of this merge group's own pull request."""
    own = env.get("GITHUB_RUN_ID", "")
    runs = [r for r in api.ci_runs() if r.get("event") in FULL_TIER_EVENTS and str(r.get("id")) != own]
    match = re.search(r"/pr-(\d+)-[0-9a-f]{40}$", env.get("MERGE_GROUP_HEAD_REF", ""))
    if match:
        head = api.pull_head(match.group(1))
        runs += api.pr_runs(head)
    repo = env["GITHUB_REPOSITORY"]
    kept = []
    for run in runs:
        if (run.get("head_repository") or {}).get("full_name", repo) != repo:
            continue
        if run.get("path", f".github/workflows/{WORKFLOW}").split("@")[0] != f".github/workflows/{WORKFLOW}":
            continue
        kept.append(run)
    kept.sort(key=lambda r: r.get("created_at") or "", reverse=True)
    return kept


def job_answer(api, run, job, head_tree):
    """(recorded, declared) for one job against one run: reused, or run with the reason."""
    jobs = [j for j in api.run_jobs(run["id"]) if matches(job, j.get("name", ""))]
    if not jobs:
        return None
    if any(j.get("conclusion") != "success" for j in jobs):
        return None
    artifacts = {a["name"]: a for a in api.run_artifacts(run["id"])
                 if a.get("name", "").startswith(ARTIFACT_PREFIX + job + "--") and not a.get("expired")}
    records = [api.artifact_json(a, RECORD_FILE) for a in artifacts.values()]
    by_name = {}
    for record in records:
        if record.get("format") != ci_job_inputs.FORMAT or record.get("job") != job:
            return ("run: a record of another format or job", "run: a record of another format or job")
        by_name[record.get("check_name", "")] = record
    for j in jobs:
        name = j["name"]
        if not any(name == n or name.endswith(" / " + n) for n in by_name):
            return (f"run: {name} left no record", f"run: {name} left no record")
    recorded = declared = "reused"
    declared_keys = ci_job_inputs.static_keys(head_tree, job) | ci_job_inputs.declared_keys(job)
    for record in by_name.values():
        if not record.get("complete"):
            recorded = f"run: incomplete record ({record.get('reason', '')[:120]})"
        elif recorded == "reused":
            for key, value in record.get("inputs", {}).items():
                if head_tree.value(key) != value:
                    recorded = f"run: {key} differs"
                    break
        if declared == "reused":
            stored = record.get("declared") or {}
            if set(stored) != declared_keys:
                declared = "run: the declaration changed"
            else:
                for key, value in stored.items():
                    if head_tree.value(key) != value:
                        declared = f"run: {key} differs"
                        break
    return (recorded, declared)


def per_job(env, api):
    """{job: (recorded, declared, reference run url)}."""
    answers = {job: ("run: no run passed it with a record", "run: no run passed it with a record", "") for job in ci_job_inputs.JOBS}
    if env.get("GITHUB_EVENT_NAME") not in ("merge_group", "workflow_dispatch"):
        return answers
    head_tree = ci_job_inputs.Tree(env.get("REPO_DIR", "."), env["HEAD_SHA"])
    pending = set(ci_job_inputs.JOBS)
    for run in reference_runs(env, api)[:25]:
        for job in sorted(pending):
            try:
                answer = job_answer(api, run, job, head_tree)
            except ci_job_inputs.Incomplete as err:
                answer = (f"run: {err}", f"run: {err}")
            if answer is None:
                continue
            url = run.get("html_url") or str(run["id"])
            answers[job] = (answer[0], answer[1], url)
            pending.discard(job)
        if not pending:
            break
    return answers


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
    try:
        answers = per_job(env, API(env))
    except (Unknown, ci_job_inputs.Incomplete, KeyError, TypeError, ValueError) as err:
        print(f"::warning::no job verdict is reused, every job runs: {err!r}", file=sys.stderr)
        answers = {job: (f"run: {err!r}"[:200], f"run: {err!r}"[:200], "") for job in ci_job_inputs.JOBS}
    apply = env.get("JOB_REUSE") == "on" and env.get("GITHUB_EVENT_NAME") == "merge_group"
    for job, (recorded, declared, url) in answers.items():
        key = job.replace("-", "_")
        print(f"{key}={'reused' if apply and recorded == 'reused' else 'run'}")
        print(f"shadow_{key}=recorded:{short(recorded)} declared:{short(declared)} reference:{url or '-'}")
        print(f"reuse {job}: recorded {recorded}; declared {declared}; reference {url or 'none'}", file=sys.stderr)
    return 0


def short(answer):
    return "reused" if answer == "reused" else "run"


if __name__ == "__main__":
    sys.exit(main(os.environ))
