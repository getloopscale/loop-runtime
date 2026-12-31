#!/usr/bin/env python3
"""Chooses the Go packages a pull request into develop tests (ci.yml, pull request tier).

  affected_packages.py compute BASE
      Prints, as JSON, what the change from BASE to HEAD can break: {"all": true} or
      {"all": false, "dirs": [...]}, the directories of the selected packages relative to the
      repository root. Run from the repository root, in workspace mode (go.work).
  affected_packages.py fast CHANGED
      Prints the plan of the fast heavy-run gate (infra/tools/heavy-gate) for the files CHANGED
      lists, one part per line, from the root of the tree in the current directory (see fast).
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
# A test climbs out with "../" in a literal, with filepath.Join("..", ...), or from the root.
CLIMBS_OUT = re.compile(r'"(\.\./)+|"\.\."|\brepoRoot\(|runtime\.Caller\(')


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


# The fast gate (heavy-gate.sh start without --full) tests what a head can break, with no mutants,
# no TLC and no base side; the merge queue and the nightly run run those. Its plan, one part per
# line, with "# " lines that say why:
#
#   build                       every module built and vetted, each build tag apart: always
#   ops                         cmd/loop-runtime-ops and the secret scan: always, as its repository
#                               invariants read every area of the tree
#   infra                       the infra suites and their Docker tests: when a file outside Go
#                               changes, or a Go file an infra test names, or an infra/ module
#   api-db                      ci.yml's tenant-isolation suite without its mutants: when the head
#                               reaches the integration tests or a database package
#   affected-<module> <module> <pattern>...
#                               go test of those packages of that module, "./..." for all of it
#
# A path in a module that no package holds, or a Go file in no package go list knows, selects
# the whole module: no change passes untested. A path outside every module is read by the infra
# suites. What changes how everything is built or tested selects every module whole.
FAST_ALWAYS = ("build", "ops")
# Modules the fast gate tests with parts of their own: ops always, infra/ through the infra suites.
FAST_OWN_PARTS = ("cmd/loop-runtime-ops", "infra/tests", "infra/scripts")
FAST_DB = ("api/tests/integration", "api/internal/db", "api/internal/lock", "api/internal/gitops")
SKIPPED_FILES = ("changelog.d/",)
INFRA_TESTS = "infra/tests"
QUOTED = re.compile(r'"([^"\n]+)"')


def infra_names(root):
    """Every string literal of the infra tests: a Go file they name is read by them."""
    names = set()
    for directory, _, files in os.walk(os.path.join(root, INFRA_TESTS)):
        for name in files:
            if name.endswith("_test.go"):
                with open(os.path.join(directory, name), encoding="utf-8", errors="replace") as f:
                    names.update(QUOTED.findall(f.read()))
    return names


def named_by(names, path):
    """Whether a literal of names is path, ends it after a slash, or is its base name."""
    base = os.path.basename(path)
    return any(n == path or n == base or path.endswith("/" + n) for n in names if n.endswith(".go"))


JOIN_CALL = re.compile(r'filepath\.Join\(')
STRING = re.compile(r'\s*"([^"\\]*)"\s*')


def join_args(text, start):
    """The arguments of the call whose "(" ends at start, split at commas outside brackets."""
    args, depth, current, i, quoted = [], 0, "", start, False
    while i < len(text):
        c = text[i]
        if quoted:
            current += c
            if c == "\\":
                current += text[i + 1:i + 2]
                i += 1
            elif c == '"':
                quoted = False
        elif c == '"':
            quoted = True
            current += c
        elif c in "([{":
            depth += 1
            current += c
        elif c in ")]}":
            if depth == 0:
                args.append(current)
                return args
            depth -= 1
            current += c
        elif c == "," and depth == 0:
            args.append(current)
            current = ""
        else:
            current += c
        i += 1
    return args


def reader_paths(root, rel, package):
    """What a package's tests read outside their directory, as paths relative to root, or None
    when a test reaches outside by a path the gate cannot resolve: repoRoot, runtime.Caller, a
    filepath.Join("..", ...) whose climb is not all literals, or ".." used otherwise."""
    paths = []
    for name in (package.get("TestGoFiles") or []) + (package.get("XTestGoFiles") or []):
        with open(os.path.join(root, rel, name), encoding="utf-8", errors="replace") as f:
            text = f.read()
        if re.search(r'\brepoRoot\(|runtime\.Caller\(', text):
            return None
        for literal in re.findall(r'"((?:\.\./)+[^"]*)"', text):
            paths.append(re.split(r'[%{]', literal)[0])
        consumed = 0
        for call in JOIN_CALL.finditer(text):
            args = join_args(text, call.end())
            literals = []
            for arg in args:
                m = STRING.fullmatch(arg)
                if not m:
                    break
                literals.append(m.group(1))
            if not literals or literals[0] != "..":
                continue
            consumed += literals.count("..")
            if len(literals) < len(args) and all(part == ".." for part in literals):
                return None
            paths.append("/".join(literals))
        # ".." anywhere but in the literal climb of a filepath.Join: a path the gate cannot read.
        if text.count('".."') > consumed:
            return None
    resolved = []
    for path in paths:
        target = os.path.normpath(os.path.join(rel, path)).replace(os.sep, "/")
        if not target.startswith(".."):
            resolved.append("" if target == "." else target)
    return resolved


def reads_a_change(paths, changed):
    return any(p == "" or c == p or c.startswith(p.rstrip("/") + "/") for p in paths for c in changed)


def default_build(patterns):
    """The package directories go test builds without a build tag."""
    out = run("go", "list", "-e", "-f", "{{.Dir}}\t{{len .GoFiles}}{{len .TestGoFiles}}{{len .XTestGoFiles}}", *patterns)
    return {line.split("\t")[0] for line in out.splitlines() if line.split("\t")[1].strip("0")}


def fast(changed, root):
    modules = sorted(os.path.relpath(d, root).replace(os.sep, "/") for d in run("go", "list", "-m", "-f", "{{.Dir}}").split()
                     if os.path.realpath(d) == root or os.path.realpath(d).startswith(root + os.sep))
    if not modules:
        raise RuntimeError("go list -m found no workspace module under the tree")
    packages = go_packages(root)

    def module_of(path):
        found = None
        for m in modules:
            if m == "." or path.startswith(m + "/"):
                if found is None or len(m) > len(found):
                    found = m
        return found

    reasons, seeds, whole, infra = [], set(), set(), False
    names = None
    for path in changed:
        name = os.path.basename(path)
        if path.endswith(".md") or path.startswith(SKIPPED_FILES):
            continue
        if name in EVERYTHING_NAMES or path.startswith(EVERYTHING_PREFIXES):
            reasons.append(f"{path} changes how everything is built or tested: every module whole and the infra suites")
            whole.update(modules)
            infra = True
            continue
        module = module_of(path)
        if module is None:
            if not infra:
                reasons.append(f"{path} is outside every Go module: the infra suites read it")
            infra = True
            continue
        if module.startswith("infra/"):
            infra = True
        if not path.endswith(".go"):
            if not infra:
                reasons.append(f"{path} is not Go: the infra suites read the files of every module")
            infra = True
        elif not infra:
            if names is None:
                names = infra_names(root)
            if named_by(names, path):
                reasons.append(f"{path} is named by an infra test")
                infra = True
        directory = os.path.dirname(path) if path.endswith(".go") else None
        if directory is not None and directory in packages:
            seeds.add(directory)
            continue
        owner = None if directory is not None else owning_package(packages, path)
        if owner is not None and module_of(owner + "/x") == module:
            seeds.add(owner)
            continue
        if module not in whole:
            reasons.append(f"{path} is in module {module} and in no package of it: the whole module")
        whole.add(module)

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
    # A test that reads a file outside its directory runs when what it reads changed, or always
    # when the path it reads cannot be resolved.
    relevant = [p for p in changed if not p.endswith(".md") and not p.startswith(SKIPPED_FILES)]
    for rel, package in packages.items():
        if module_of(rel + "/x") in FAST_OWN_PARTS or rel in selected or not reads_outside(root, rel, package):
            continue
        paths = reader_paths(root, rel, package)
        if paths is None or reads_a_change(paths, relevant) or whole.intersection({module_of(rel + "/x")}):
            selected.add(rel)
    # Without a build tag go test builds no file of a package whose files are all behind one
    # (kind, envtest): the job that sets the tag runs it, as --full's go test ./... leaves it.
    buildable = {os.path.relpath(os.path.realpath(d), root).replace(os.sep, "/") for d in
                 default_build(["./" + m + "/..." for m in modules if m not in FAST_OWN_PARTS and m != "."])}
    selected &= buildable
    if any(module_of(rel + "/x") == INFRA_TESTS for rel in selected):
        infra = True

    plan = list(FAST_ALWAYS)
    if infra:
        plan.append("infra")
    if "api" in whole or any(rel == d or rel.startswith(d + "/") for rel in selected for d in FAST_DB):
        plan.append("api-db")
    for module in modules:
        if module in FAST_OWN_PARTS:
            continue
        if module in whole:
            patterns = ["./..."]
        else:
            patterns = sorted("./" + (os.path.relpath(rel, module).replace(os.sep, "/") + "/").removeprefix("./")
                              for rel in selected if module_of(rel + "/x") == module)
        if patterns:
            plan.append(f"affected-{module.replace('/', '-')} {module} " + " ".join(patterns))
    return ["# " + r for r in reasons] + plan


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
    if len(argv) >= 2 and argv[1] == "fast":
        root = None
    else:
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
    if len(argv) == 3 and argv[1] == "fast":
        # Not from git: the gate plans an archive of the head, which has no .git.
        with open(argv[2], encoding="utf-8") as f:
            changed = [line.strip() for line in f if line.strip()]
        for line in fast(changed, os.path.realpath(os.getcwd())):
            print(line)
        return 0
    if len(argv) >= 4 and argv[1] == "select":
        for path in select(argv[2], argv[3:], root):
            print(path)
        return 0
    print(f"usage: {argv[0]} compute BASE | fast CHANGED | select FILE PATTERN...", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
