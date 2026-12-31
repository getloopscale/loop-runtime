#!/usr/bin/env python3
"""The inputs of a job of formal.yml, so a job whose inputs did not change reuses a result.

A group's result is a function of what its checks read:

  script    the check script, its list of checks, the TLC jar and the files the script itself
            reads (SCRIPT_READS);
  models    for each check of the group, its configuration and the module it checks with
            every module that module EXTENDS or INSTANCEs, transitively, and the names in the
            directory of the models;
  workflow  formal.yml's group job and ci.yml's formal-models job (comments left out), this
            file and ci_job_inputs.py;
  runtime   `java -version`, and the runner image (ImageOS, ImageVersion, RUNNER_ARCH).

The key of a job is the hash of every group's inputs, each path with its git object id. The
job records it in the name of an artifact, formal-inputs-<group>-<key>, only after its checks
passed with fanotify watching every file they opened (ci_job_inputs.py), and only when all of
those files are in the key. A later job with the same key finds that artifact through the API
(by run, never through a cache) and reuses the result of that run.

  formal_group_inputs.py find --script SCRIPT --groups 'G ...' --root ROOT --out FILE --apply BOOL
      Write the inputs of the job (its first group names it) to FILE (JSON), and find the
      newest run of this repository whose job left formal-inputs-G-<key>. Print `key=`,
      `prior=` (the run, or none) and `reused=` (the run when --apply is true, else false).
      Without --apply it says the run it would reuse, and the job runs anyway (shadow).
  formal_group_inputs.py verify --inputs FILE --observed OUT --root ROOT
      Print `recordable=true` when the watch of OUT is complete and every tracked file or
      directory the checks opened is in the key. Exit 1, naming them, when one is not: the key
      misses an input, so it would reuse a result it must not.
  formal_group_inputs.py touched --inputs FILE --changed CHANGES
      Print `touched=true` when the changes ("<status>\t<path>" lines, git's A, M and D) reach an
      input of the job's key: one of its files, the file of a workflow block, or the names of a
      directory in it (a file added or removed right inside it). `touched=false` otherwise: in a
      merge group, such a job checks nothing and records that the lot left it untouched. The
      runtime is no file a lot changes; the nightly run checks every group on the runner of
      the day.
"""

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import urllib.parse
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import ci_job_inputs  # noqa: E402

FORMAT = 1
JAR = "formal/tools/tla2tools.jar"
ARTIFACT_PREFIX = "formal-inputs-"
WORKFLOW_BLOCKS = [".github/workflows/formal.yml#jobs.group", ".github/workflows/ci.yml#jobs.formal-models"]
# The scripts, and the directory they are in: Python lists it to import ci_job_inputs, so the
# names in it are read like a file (run 52640504773).
SELF = [".github/scripts/formal_group_inputs.py", ".github/scripts/ci_job_inputs.py", ".github/scripts"]

# The files each script reads besides the models of its checks. A directory stands for the
# names in it: configs.py --check lists formal/runs to find a configuration nobody wrote.
_RUNS_CONFIGS = ["formal/runs/configs.py", "formal/runs", "formal/runs/runs-checks.txt",
                 "formal/runs/induction-checks.txt", "formal/runs/MCWorkflowRunInduction.tla",
                 "formal/runs/WorkflowRunInduction.tla", "formal/runs/*.cfg"]
SCRIPT_READS = {
    "formal/delivery/check.sh": ["formal/delivery/check.sh", "formal/delivery/apply-design-checks.txt", JAR],
    "formal/runs/check.sh": ["formal/runs/check.sh", "formal/runs/trace-order.sh", JAR] + _RUNS_CONFIGS,
    "formal/runs/induction.sh": ["formal/runs/induction.sh", "formal/runs/WorkflowRun.tla"] + _RUNS_CONFIGS,
    "formal/sources/check.sh": ["formal/sources/check.sh", JAR],
}

_COMMENT_LINE = re.compile(r"\\\*.*$", re.M)
_NAME = r"[A-Za-z_][A-Za-z0-9_]*"
_EXTENDS = re.compile(rf"\bEXTENDS\s+({_NAME}(?:\s*,\s*{_NAME})*)")
_INSTANCE = re.compile(r"\bINSTANCE\s+([A-Za-z_][A-Za-z0-9_]*)")


class Unreadable(Exception):
    """The inputs cannot be computed, so nothing is reused and nothing is recorded."""


def strip_comments(text):
    """TLA+ text without its comments: `\\*` to the end of the line and nested `(* *)`."""
    out, depth, i = [], 0, 0
    while i < len(text):
        if text.startswith("(*", i):
            depth += 1
            i += 2
        elif depth and text.startswith("*)", i):
            depth -= 1
            i += 2
        elif depth:
            i += 1
        else:
            out.append(text[i])
            i += 1
    return _COMMENT_LINE.sub("", "".join(out))


def module_names(text):
    """The modules a TLA+ module names in EXTENDS and INSTANCE."""
    text = strip_comments(text)
    names = []
    for match in _EXTENDS.finditer(text):
        names += re.findall(r"[A-Za-z_][A-Za-z0-9_]*", match.group(1))
    names += _INSTANCE.findall(text)
    return names


def module_closure(tree, directory, root_module):
    """The files of root_module and of every module it reaches through EXTENDS and INSTANCE,
    each looked up next to it, as TLC looks it up first. A name with no file there is a
    standard module of the jar; a file added under that name enters the closure of the commit
    that adds it, and so changes its key."""
    seen, found, pending = set(), [], [root_module]
    while pending:
        name = pending.pop()
        if name in seen:
            continue
        seen.add(name)
        path = f"{directory}/{name}.tla"
        text = tree.blob_text(path)
        if text is not None:
            found.append(path)
            pending += module_names(text)
    return found


def checks_of(root, script, group):
    """[(config or "-", module)] of one group, as the script lists them."""
    env = dict(os.environ, FORMAL_LIST_GROUPS="true", FORMAL_LIST_CHECKS="true")
    done = subprocess.run(["bash", os.path.join(root, script), "quick"], cwd=root, env=env,
                          capture_output=True, text=True, check=False, timeout=120)
    if done.returncode != 0:
        raise Unreadable(f"{script} quick with FORMAL_LIST_CHECKS=true exited {done.returncode}: "
                         f"{(done.stdout + done.stderr).strip()[-300:]}")
    checks = []
    for line in done.stdout.splitlines():
        fields = line.split()
        if len(fields) != 3:
            raise Unreadable(f"{script} listed {line!r}, not '<group> <config> <module>'")
        if fields[0] == group:
            checks.append((fields[1], fields[2]))
    if not checks:
        raise Unreadable(f"{script} lists no check in group {group}")
    return checks


def expand(tree, path):
    """A path of SCRIPT_READS, its `*.cfg` glob expanded against the tree."""
    if not path.endswith("/*.cfg"):
        return [path]
    directory = path[: -len("/*.cfg")]
    return sorted(p for p, (kind, _, _) in tree.entries.items()
                  if kind == "blob" and os.path.dirname(p) == directory and p.endswith(".cfg"))


def group_keys(tree, root, script, group):
    if script not in SCRIPT_READS:
        raise Unreadable(f"{script} is not a script of formal.yml this file knows")
    keys = {f"b:{b}" for b in WORKFLOW_BLOCKS} | {f"p:{p}" for p in SELF}
    for path in SCRIPT_READS[script]:
        keys |= {f"p:{p}" for p in expand(tree, path)}
    directory = os.path.dirname(script)
    # The JVM opens its working directory, the directory of the models, when it starts
    # (strace of TLC on 2026-12-29): the names in it are an input like any file.
    keys.add(f"p:{directory}")
    for config, module in checks_of(root, script, group):
        if config != "-":
            keys.add(f"p:{directory}/{config}.cfg")
        keys |= {f"p:{p}" for p in module_closure(tree, directory, module)}
    return keys


def runtime():
    done = subprocess.run(["java", "-version"], capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise Unreadable(f"java -version exited {done.returncode}: {done.stderr.strip()[:300]}")
    values = {"r:java": done.stderr.strip()}
    for name in ("ImageOS", "ImageVersion", "RUNNER_ARCH"):
        values[f"r:{name}"] = os.environ.get(name, "")
    return values


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def job_inputs(args):
    root = os.path.realpath(args.root)
    tree = ci_job_inputs.Tree(root, "HEAD")
    groups = {}
    for group in args.groups.split():
        inputs = ci_job_inputs.values(tree, sorted(group_keys(tree, root, args.script, group)))
        groups[group] = {"inputs": inputs, "key": digest(inputs)}
    body = {"format": FORMAT, "script": args.script, "groups": groups, "runtime": runtime()}
    body["key"] = digest({"format": FORMAT, "script": args.script, "runtime": body["runtime"],
                          "groups": {g: v["key"] for g, v in groups.items()}})
    with open(args.out, "w", encoding="utf-8") as f:
        json.dump(body, f, indent=0, sort_keys=True)
    print(f"inputs of {args.groups}: {sum(len(v['inputs']) for v in groups.values())} paths, key {body['key']}",
          file=sys.stderr)
    return body["key"]


def api_get(path, **query):
    base = os.environ["GITHUB_API_URL"].rstrip("/")
    url = f"{base}/repos/{os.environ['GITHUB_REPOSITORY']}/{path}"
    if query:
        url += "?" + urllib.parse.urlencode(query)
    request = urllib.request.Request(url, headers={
        "Accept": "application/vnd.github+json",
        "Authorization": f"Bearer {os.environ['GITHUB_TOKEN']}",
        "X-GitHub-Api-Version": "2022-11-28",
    })
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            return json.load(response)
    except (OSError, ValueError) as err:
        raise Unreadable(f"GET {url}: {err!r}") from err


def prior_run(group, key, own_run):
    """The id of the newest run of ci.yml in this repository (never a fork's) where the job of
    group passed and left the artifact of key, or None."""
    name = f"{ARTIFACT_PREFIX}{group}-{key}"
    artifacts = api_get("actions/artifacts", name=name, per_page=100).get("artifacts") or []
    artifacts.sort(key=lambda a: a.get("created_at") or "", reverse=True)
    for artifact in artifacts:
        run = artifact.get("workflow_run") or {}
        if artifact.get("name") != name or artifact.get("expired") or not run.get("id"):
            continue
        if str(run["id"]) == own_run or run.get("head_repository_id") != run.get("repository_id"):
            continue
        detail = api_get(f"actions/runs/{run['id']}")
        if detail.get("path", "").split("@")[0] != ".github/workflows/ci.yml":
            continue
        jobs = api_get(f"actions/runs/{run['id']}/jobs", filter="all", per_page=100).get("jobs") or []
        if any(j.get("name", "").endswith(f"TLC (quick, {group})") and j.get("conclusion") == "success"
               for j in jobs):
            return str(run["id"])
    return None


def find_command(args):
    key = job_inputs(args)
    group = args.groups.split()[0]
    try:
        run = prior_run(group, key, os.environ.get("GITHUB_RUN_ID", ""))
    except (Unreadable, KeyError) as err:
        print(f"::warning::no earlier result of {group} is reused: {err}", file=sys.stderr)
        run = None
    if run is None:
        print(f"no earlier run passed with key {key}", file=sys.stderr)
    elif args.apply == "true":
        print(f"reused result of {run} for key {key}", file=sys.stderr)
    else:
        print(f"would reuse {run} for key {key}", file=sys.stderr)
    print(f"key={key}")
    print(f"prior={run or 'none'}")
    print(f"reused={run if run and args.apply == 'true' else 'false'}")
    return 0


def verify_command(args):
    with open(args.inputs, encoding="utf-8") as f:
        body = json.load(f)
    known = {k[2:] for g in body["groups"].values() for k in g["inputs"] if k.startswith("p:")}
    state = ci_job_inputs.watch_status(args.observed)
    if state != "complete":
        print(f"::warning::the reads of the checks were not watched ({state}), so this result is not recorded",
              file=sys.stderr)
        print("recordable=false")
        return 0
    tree = ci_job_inputs.Tree(os.path.realpath(args.root), "HEAD")
    outside = set()
    with open(args.observed, encoding="utf-8") as f:
        for line in f:
            rel = ci_job_inputs.normalize(line.rstrip("\n"))
            if rel is None or rel == ".git" or rel.startswith(".git/"):
                continue
            # A file the job wrote (a log, Python's cache) is in no commit, so no commit can
            # differ in it.
            if rel in tree.entries and rel not in known:
                outside.add(rel)
    if outside:
        for rel in sorted(outside):
            print(f"::error::the checks read {rel}, which is not in the key of {' '.join(body['groups'])} "
                  "(.github/scripts/formal_group_inputs.py)", file=sys.stderr)
        print("recordable=false")
        return 1
    print("recordable=true")
    print(f"every file the checks read is in the key {body['key']}", file=sys.stderr)
    return 0


def touched_command(args):
    with open(args.inputs, encoding="utf-8") as f:
        body = json.load(f)
    keys = {k for g in body["groups"].values() for k in g["inputs"]}
    paths = {k[2:] for k in keys if k.startswith("p:")} | {k[2:].split("#", 1)[0] for k in keys if k.startswith("b:")}
    with open(args.changed, encoding="utf-8") as f:
        for line in f:
            status, _, path = line.rstrip("\n").partition("\t")
            if not path:
                continue
            if path in paths or (status in ("A", "D") and os.path.dirname(path) in paths):
                print(f"{path} ({status}) is an input of {' '.join(body['groups'])}", file=sys.stderr)
                print("touched=true")
                return 0
    print("touched=false")
    return 0


def main(argv):
    parser = argparse.ArgumentParser(prog="formal_group_inputs.py")
    commands = parser.add_subparsers(dest="command", required=True)
    find = commands.add_parser("find")
    find.add_argument("--script", required=True)
    find.add_argument("--groups", required=True)
    find.add_argument("--root", required=True)
    find.add_argument("--out", required=True)
    find.add_argument("--apply", choices=["true", "false"], required=True)
    verify = commands.add_parser("verify")
    verify.add_argument("--inputs", required=True)
    verify.add_argument("--observed", required=True)
    verify.add_argument("--root", required=True)
    touched = commands.add_parser("touched")
    touched.add_argument("--inputs", required=True)
    touched.add_argument("--changed", required=True)
    args = parser.parse_args(argv[1:])
    try:
        return {"find": find_command, "verify": verify_command, "touched": touched_command}[args.command](args)
    except (Unreadable, ci_job_inputs.Incomplete) as err:
        print(f"::error::{err}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
