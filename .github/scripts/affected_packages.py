#!/usr/bin/env python3
"""Chooses the Go packages a pull request into develop tests (ci.yml, pull request tier).

  affected_packages.py compute BASE
      Prints, as JSON, what the change from BASE to HEAD can break: {"all": true} or
      {"all": false, "dirs": [...]}, the directories of the selected packages relative to the
      repository root. Run from the repository root, in workspace mode (go.work).
  affected_packages.py select FILE PATTERN...
      Prints, one per line, the import paths of the packages PATTERN lists (go list) that FILE
      selects. With no FILE (an empty argument), every package: the merge queue tests all.

A package is selected when it changed or depends on one that changed, through its imports or
its tests' imports, in any module of the workspace (go list over every module, with every build
tag the repository uses). The packages whose tests read files outside their own directory
(READER_MODULES, and any test that climbs out with "../", repoRoot or runtime.Caller) are
always selected: no import graph says which file they read.

Everything else selects every package: a go.mod, go.sum or go.work change, anything under
.github/ or infra/tools/ (how CI and the tools are set up), a Go file in no listed package, a
non-Go file under no package (charts, infra, formal), or a git or go list that fails. Changes to
Markdown files select nothing more than the readers.

The merge queue runs the whole suite whatever this says; a wrong selection here costs a merge
group, never a check.
"""

import json
import os
import re
import subprocess
import sys

BUILD_TAGS = "live,helm_render,kind,envtest,awsemulator,matrixissues"
READER_MODULES = ("cmd/loop-runtime-ops", "infra/tests")
EVERYTHING_PREFIXES = (".github/", "infra/tools/")
EVERYTHING_NAMES = ("go.work", "go.work.sum", "go.mod", "go.sum")
CLIMBS_OUT = re.compile(r'"(\.\./)+|\brepoRoot\(|runtime\.Caller\(')


def run(*args):
    done = subprocess.run(list(args), capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise RuntimeError(f"{' '.join(args)}: exit {done.returncode}: {done.stderr.strip()[:500]}")
    return done.stdout


def go_packages(root):
    """Every package of every workspace module under root: dir -> package."""
    modules = [d for d in run("go", "list", "-m", "-f", "{{.Dir}}").split() if d == root or d.startswith(root + os.sep)]
    if not modules:
        raise RuntimeError("go list -m found no workspace module under the repository")
    patterns = [os.path.relpath(m, root).replace(os.sep, "/") + "/..." for m in modules]
    patterns = ["./" + p if not p.startswith(".") else p for p in patterns]
    fields = "ImportPath,Dir,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles,Error"
    out = run("go", "list", "-e", "-tags", BUILD_TAGS, f"-json={fields}", *patterns)
    decoder, index, packages = json.JSONDecoder(), 0, {}
    while index < len(out):
        while index < len(out) and out[index].isspace():
            index += 1
        if index >= len(out):
            break
        package, index = decoder.raw_decode(out, index)
        packages[os.path.relpath(package["Dir"], root).replace(os.sep, "/")] = package
    return packages


def reads_outside(root, rel, package):
    if any(rel == m or rel.startswith(m + "/") for m in READER_MODULES):
        return True
    for name in (package.get("TestGoFiles") or []) + (package.get("XTestGoFiles") or []):
        with open(os.path.join(root, rel, name), encoding="utf-8", errors="replace") as f:
            if CLIMBS_OUT.search(f.read()):
                return True
    return False


def owning_package(packages, path):
    """The package directory that holds path, or the nearest one above it, or None."""
    current = os.path.dirname(path)
    while True:
        if current in packages:
            return current
        if not current:
            return None
        current = os.path.dirname(current)


def compute(base, root):
    changed = [f for f in run("git", "diff", "--name-only", f"{base}", "HEAD").splitlines() if f]
    packages = go_packages(root)
    seeds = set()
    for path in changed:
        name = os.path.basename(path)
        if path.endswith(".md"):
            continue
        if name in EVERYTHING_NAMES or path.startswith(EVERYTHING_PREFIXES):
            return {"all": True, "reason": f"{path} changes how everything is built or tested"}
        if path.endswith(".go"):
            directory = os.path.dirname(path)
            if directory not in packages:
                return {"all": True, "reason": f"{path} is in no package go list knows"}
            seeds.add(directory)
            continue
        owner = owning_package(packages, path)
        if owner is None:
            return {"all": True, "reason": f"{path} is under no Go package"}
        seeds.add(owner)

    by_import = {p["ImportPath"]: rel for rel, p in packages.items()}
    importers = {}
    for rel, package in packages.items():
        for imported in set((package.get("Imports") or []) + (package.get("TestImports") or []) + (package.get("XTestImports") or [])):
            if imported in by_import:
                importers.setdefault(by_import[imported], set()).add(rel)
    selected, todo = set(), list(seeds)
    while todo:
        rel = todo.pop()
        if rel in selected:
            continue
        selected.add(rel)
        todo.extend(importers.get(rel, ()))
    selected |= {rel for rel, package in packages.items() if reads_outside(root, rel, package)}
    return {"all": False, "changed": sorted(seeds), "dirs": sorted(selected)}


def select(selection_file, patterns, root):
    listed = run("go", "list", "-f", "{{.ImportPath}}\t{{.Dir}}", *patterns).splitlines()
    if not selection_file:
        return [line.split("\t")[0] for line in listed]
    with open(selection_file, encoding="utf-8") as f:
        selection = json.load(f)
    if selection.get("all") is True:
        return [line.split("\t")[0] for line in listed]
    dirs = set(selection["dirs"])
    chosen = []
    for line in listed:
        path, directory = line.split("\t")
        if os.path.relpath(directory, root).replace(os.sep, "/") in dirs:
            chosen.append(path)
    return chosen


def main(argv):
    root = run("git", "rev-parse", "--show-toplevel").strip()
    if len(argv) == 3 and argv[1] == "compute":
        try:
            result = compute(argv[2], root)
        except (RuntimeError, OSError, ValueError, KeyError) as err:
            print(f"::warning::every package is tested: {err}", file=sys.stderr)
            result = {"all": True, "reason": str(err)}
        print(json.dumps(result, indent=1))
        if result["all"]:
            print(f"every package is selected: {result['reason']}", file=sys.stderr)
        else:
            print(f"changed {result['changed']}; {len(result['dirs'])} packages selected", file=sys.stderr)
        return 0
    if len(argv) >= 4 and argv[1] == "select":
        for path in select(argv[2], argv[3:], root):
            print(path)
        return 0
    print(f"usage: {argv[0]} compute BASE | select FILE PATTERN...", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
