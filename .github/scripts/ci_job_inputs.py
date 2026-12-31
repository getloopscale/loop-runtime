#!/usr/bin/env python3
"""Records what a CI job read, so a later run with the same inputs can reuse its verdict.

A job's verdict is a function of what it read. Declaring that by hand misses reads nobody
wrote down: the tests of operators/internal/celldelivery read
api/internal/manifests/testdata/cell-snapshot/*.json, in another module, and no import graph
shows it (seen on 2026-12-29). So a job records three things, each path with its git object id
at the commit it tested:

  read      every path under the checkout some process of the job opened (files, directories,
            executables), watched by fanotify on the checkout's mount, plus the names in the
            directory of each file opened, so a file added next to one the job read (a stat
            that found nothing, which fanotify cannot see) changes the inputs too;
  go        the packages of `go list -deps -test` for the patterns the job tests, as the trees
            of their directories, and the go.mod, go.sum and go.work files around them;
  static    the job's block in its workflow (comments left out) with the lines above `jobs:`,
            the reusable workflow it calls, and every local action it uses, by tree.

It also records the same object ids for a list of declared paths (DECLARED), so the merge
queue can compare, in shadow mode, a reuse keyed on what the job read with one keyed on what a
person declared it reads, and report every read outside the declaration.

  ci_job_inputs.py watch ROOT OUT
      Bind mount ROOT onto itself, watch that mount and write to OUT every path under ROOT
      opened until SIGTERM.
      OUT.status ends up `complete`, or a reason the record is not: the kernel dropped events,
      fanotify could not start (no privilege, old kernel). Needs CAP_SYS_ADMIN (sudo).
  ci_job_inputs.py start ROOT OUT
      Run `watch` in the background, through sudo, and return once it watches. If it cannot,
      say why and return 0: the record will then not be reusable.
  ci_job_inputs.py stop OUT
      Stop the watcher of OUT and wait for its status.
  ci_job_inputs.py record --job JOB --check-name NAME --root ROOT --observed OUT
                          [--go 'MODULE_DIR|GOWORK|TAGS|PATTERN ...']... --out FILE
      Write the record of one shard of JOB to FILE (JSON). A watch that is not complete
      writes a record that says so, and such a record is never reused.

Every value is computed the same way at the commit tested and at the commit that may reuse it
(values()), so equal values mean equal inputs.
"""

import ctypes
import ctypes.util
import hashlib
import json
import os
import re
import signal
import struct
import subprocess
import sys
import time

FORMAT = 1
ABSENT = "absent"

# What a person declares each job reads: directories, compared by tree. Shadow mode compares
# the reuse they allow with the one the record allows, and lists every recorded read outside
# them (ci_prior_verdict.py).
DECLARED = {
    "tenant-isolation": [
        "api", "pkg", "cmd/loop-runtime-ops", "go.work", "go.work.sum",
        ".github/workflows/ci.yml#jobs.tenant-isolation",
    ],
    "operator-admission": [
        "operators", "pkg", "api/internal/manifests/testdata", "charts", "infra/tools",
        ".github/workflows/ci.yml#jobs.operator-admission",
    ],
    "operator-kind": [
        "operators", "pkg", "api/internal/manifests/testdata", "charts", "infra/helm",
        "infra/helmfile", "infra/tests/kind", "infra/tools", "taskfiles/staging.yml",
        ".github/workflows/operator-apply-kind.yml", ".github/workflows/ci.yml#jobs.operator-kind",
    ],
}

# Where each reusable job lives, what it calls, and the names its shards have in a run's job
# list: `check` exactly, or every name that starts with `check_prefix`.
JOBS = {
    "tenant-isolation": {"workflow": ".github/workflows/ci.yml", "calls": None,
                         "check": "tenant-isolation", "check_prefix": ""},
    "operator-admission": {"workflow": ".github/workflows/ci.yml", "calls": None,
                           "check": "", "check_prefix": "Operator admission (envtest, "},
    "operator-kind": {"workflow": ".github/workflows/ci.yml", "calls": ".github/workflows/operator-apply-kind.yml",
                      "check": "", "check_prefix": "operator-kind / "},
}

LOCAL_ACTION = re.compile(r"uses:\s*\./(?:loop-runtime/)?(\.github/actions/[A-Za-z0-9._-]+)")


class Incomplete(Exception):
    """The record cannot say everything the job read."""


# --------------------------------------------------------------------------------------------
# Object ids at a commit.

class Tree:
    """The paths of one commit, read once with `git ls-tree -r -t`."""

    def __init__(self, repo, commit="HEAD"):
        self.repo = repo
        self.commit = commit
        out = git(repo, "ls-tree", "-r", "-t", "-z", "--full-tree", commit)
        self.entries = {}
        self.children = {}
        for record in out.split("\0"):
            if not record:
                continue
            meta, path = record.split("\t", 1)
            mode, kind, oid = meta.split()
            self.entries[path] = (kind, oid, mode)
            parent = os.path.dirname(path)
            self.children.setdefault(parent, []).append(os.path.basename(path) + ":" + kind)
        self.root_oid = git(repo, "rev-parse", f"{commit}^{{tree}}").strip()

    def blob_text(self, path):
        kind, oid, _ = self.entries.get(path, (None, None, None))
        if kind != "blob":
            return None
        return git(self.repo, "cat-file", "blob", oid)

    def value(self, key):
        """The value of one input key at this commit (see the module docstring)."""
        kind, _, rest = key.partition(":")
        if kind == "p":
            return self.path_value(rest)
        if kind == "t":
            return self.tree_value(rest)
        if kind == "b":
            return self.block_value(rest)
        if kind == "g" and rest == "tags":
            return remote_tags_value()
        raise ValueError(f"unknown input key {key!r}")

    def path_value(self, path):
        """A file's blob id (with its mode), a directory's list of names, or absent."""
        if path in ("", "."):
            return "names:" + names_hash(self.children.get("", []))
        entry = self.entries.get(path)
        if entry is None:
            return ABSENT
        kind, oid, mode = entry
        if kind == "tree":
            return "names:" + names_hash(self.children.get(path, []))
        return f"{mode}:{oid}"

    def tree_value(self, path):
        """A directory's tree id, a file's blob id, or absent."""
        if path in ("", "."):
            return self.root_oid
        entry = self.entries.get(path)
        return ABSENT if entry is None else f"{entry[2]}:{entry[1]}"

    def block_value(self, ref):
        """`<workflow>#jobs.<job>`: the lines above `jobs:` and the job's block, comments left out."""
        path, _, job = ref.partition("#jobs.")
        text = self.blob_text(path)
        if text is None:
            return ABSENT
        block = job_block(text, job)
        return ABSENT if block is None else hashlib.sha256(block.encode()).hexdigest()


_TAGS = []


def remote_tags_value():
    """The repository's tags and their commits, from the remote: the same answer whichever
    checkout asks. Read when a job read git's refs (a tag listing, a ref lookup)."""
    if not _TAGS:
        server = os.environ.get("GITHUB_SERVER_URL", "https://github.com")
        repo = os.environ.get("GITHUB_REPOSITORY", "")
        if not repo:
            raise Incomplete("GITHUB_REPOSITORY is not set, so the remote's tags cannot be read")
        args = ["git"]
        token = os.environ.get("GITHUB_TOKEN")
        if token:
            basic = __import__("base64").b64encode(f"x-access-token:{token}".encode()).decode()
            args += ["-c", f"http.extraheader=Authorization: Basic {basic}"]
        done = subprocess.run(args + ["ls-remote", "--tags", f"{server}/{repo}.git"],
                              capture_output=True, text=True, check=False, timeout=60)
        if done.returncode != 0:
            raise Incomplete(f"git ls-remote --tags: exit {done.returncode}: {done.stderr.strip()[:300]}")
        _TAGS.append(hashlib.sha256("\n".join(sorted(done.stdout.splitlines())).encode()).hexdigest())
    return _TAGS[0]


def names_hash(names):
    return hashlib.sha256("\n".join(sorted(names)).encode()).hexdigest()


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


def git(repo, *args):
    done = subprocess.run(["git", "-C", repo, *args], capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise Incomplete(f"git {' '.join(args)}: exit {done.returncode}: {done.stderr.strip()[:300]}")
    return done.stdout


def values(tree, keys):
    return {key: tree.value(key) for key in keys}


# --------------------------------------------------------------------------------------------
# Static inputs: the job's block, the workflow it calls and the local actions, transitively.

def static_keys(tree, job):
    spec = JOBS[job]
    keys = {f"b:{spec['workflow']}#jobs.{job}"}
    texts = [job_block(tree.blob_text(spec["workflow"]) or "", job) or ""]
    if spec["calls"]:
        keys.add(f"p:{spec['calls']}")
        texts.append(tree.blob_text(spec["calls"]) or "")
    seen = set()
    while texts:
        text = texts.pop()
        for action in LOCAL_ACTION.findall(text):
            if action in seen:
                continue
            seen.add(action)
            keys.add(f"t:{action}")
            for name in ("action.yml", "action.yaml"):
                body = tree.blob_text(f"{action}/{name}")
                if body is not None:
                    texts.append(body)
    return keys


def declared_keys(job):
    keys = set()
    for path in DECLARED[job]:
        keys.add(f"b:{path}" if "#jobs." in path else f"t:{path}")
    return keys


def covered_by_declaration(job, path):
    for declared in DECLARED[job]:
        declared = declared.split("#", 1)[0]
        if path == declared or path.startswith(declared + "/"):
            return True
    return False


# --------------------------------------------------------------------------------------------
# Go inputs: go list -deps -test.

def go_keys(root, spec):
    """spec: 'MODULE_DIR|GOWORK|TAGS|PATTERN ...'. The trees of the packages under root."""
    try:
        module_dir, gowork, tags, patterns = spec.split("|", 3)
    except ValueError as err:
        raise Incomplete(f"--go {spec!r} is not MODULE_DIR|GOWORK|TAGS|PATTERNS") from err
    env = dict(os.environ)
    if gowork == "off":
        env["GOWORK"] = "off"
    args = ["go", "list", "-deps", "-test", "-f", "{{.Dir}}"]
    if tags:
        args += ["-tags", tags]
    done = subprocess.run(args + patterns.split(), cwd=os.path.join(root, module_dir), env=env,
                          capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise Incomplete(f"go list in {module_dir}: exit {done.returncode}: {done.stderr.strip()[:300]}")
    keys = set()
    real_root = os.path.realpath(root)
    for directory in set(done.stdout.split()):
        directory = os.path.realpath(directory)
        if not directory.startswith(real_root + os.sep):
            continue
        rel = os.path.relpath(directory, real_root).replace(os.sep, "/")
        keys.add(f"t:{rel}")
        # The module files a package resolves through: every go.mod, go.sum and go.work above it.
        parts = rel.split("/")
        for depth in range(len(parts) + 1):
            prefix = "/".join(parts[:depth])
            for name in ("go.mod", "go.sum", "go.work", "go.work.sum"):
                keys.add(f"p:{prefix + '/' if prefix else ''}{name}")
    return keys


# --------------------------------------------------------------------------------------------
# Observed inputs: fanotify on the checkout's mount.

FAN_CLASS_NOTIF = 0x00000000
FAN_CLOEXEC = 0x00000001
FAN_NONBLOCK = 0x00000002
FAN_UNLIMITED_QUEUE = 0x00000010
FAN_MARK_ADD = 0x00000001
FAN_MARK_MOUNT = 0x00000010
FAN_OPEN = 0x00000020
FAN_OPEN_EXEC = 0x00001000
FAN_Q_OVERFLOW = 0x00004000
FAN_ONDIR = 0x40000000
FAN_EVENT_ON_CHILD = 0x08000000
AT_FDCWD = -100
METADATA = struct.Struct("=IBBHQii")


def watch(root, out):
    """Write each path under root opened on its mount to out, until SIGTERM."""
    status = out + ".status"
    root = os.path.realpath(root)
    # The checkout gets a mount of its own, a bind mount onto itself, so the watch sees the
    # opens under it and none of the rest of the disk (the Go caches, the tools).
    if not os.path.ismount(root):
        done = subprocess.run(["mount", "--bind", root, root], capture_output=True, text=True, check=False)
        if done.returncode != 0:
            write_status(status, f"mount --bind {root}: {done.stderr.strip()[:300]}")
            return 1
    libc = ctypes.CDLL(ctypes.util.find_library("c") or "libc.so.6", use_errno=True)
    fd = libc.fanotify_init(FAN_CLASS_NOTIF | FAN_CLOEXEC | FAN_NONBLOCK | FAN_UNLIMITED_QUEUE,
                            os.O_RDONLY | os.O_CLOEXEC | getattr(os, "O_LARGEFILE", 0))
    if fd < 0:
        write_status(status, f"fanotify_init: {os.strerror(ctypes.get_errno())}")
        return 1
    mask = FAN_OPEN | FAN_OPEN_EXEC | FAN_ONDIR | FAN_EVENT_ON_CHILD
    if libc.fanotify_mark(fd, FAN_MARK_ADD | FAN_MARK_MOUNT, ctypes.c_uint64(mask), AT_FDCWD, root.encode()) < 0:
        write_status(status, f"fanotify_mark {root}: {os.strerror(ctypes.get_errno())}")
        return 1
    stopping = []
    signal.signal(signal.SIGTERM, lambda *_: stopping.append(True))
    seen, problem = set(), None
    prefix = root + os.sep
    with open(out, "w", encoding="utf-8") as sink:
        # The status file says the watch is on: the step that starts it waits for this line.
        write_status(status, "watching")
        quiet = 0
        while True:
            try:
                buf = os.read(fd, 1 << 16)
            except BlockingIOError:
                buf = b""
            if not buf:
                if stopping:
                    # Drained twice in a row after the stop: whatever the job opened is in.
                    quiet += 1
                    if quiet >= 2:
                        break
                time.sleep(0.05)
                continue
            quiet = 0
            offset = 0
            while offset + METADATA.size <= len(buf):
                event_len, _vers, _res, _mlen, emask, efd, _pid = METADATA.unpack_from(buf, offset)
                if event_len < METADATA.size:
                    problem = "fanotify returned a malformed event"
                    break
                offset += event_len
                if emask & FAN_Q_OVERFLOW:
                    problem = "the kernel dropped events (queue overflow)"
                if efd < 0:
                    continue
                try:
                    path = os.readlink(f"/proc/self/fd/{efd}")
                except OSError:
                    path = None
                finally:
                    os.close(efd)
                if path and path.startswith(prefix) and path not in seen:
                    seen.add(path)
                    sink.write(path[len(prefix):] + "\n")
            if problem:
                break
    write_status(status, problem or "complete")
    return 0 if problem is None else 1


def write_status(path, text):
    with open(path + ".tmp", "w", encoding="utf-8") as f:
        f.write(text + "\n")
    os.replace(path + ".tmp", path)


def watch_status(out):
    try:
        with open(out + ".status", encoding="utf-8") as f:
            return f.read().strip()
    except OSError as err:
        return f"no status: {err.strerror}"


def start(root, out, timeout=30):
    """Start the watcher in the background (through sudo unless already root) and wait until it
    watches or says why it cannot. It never fails the job: a watch that did not start leaves a
    status other than `complete`, and the record then says it cannot be reused."""
    os.makedirs(os.path.dirname(os.path.abspath(out)), exist_ok=True)
    for suffix in ("", ".status", ".pid"):
        try:
            os.remove(out + suffix)
        except FileNotFoundError:
            pass
    command = [sys.executable, os.path.abspath(__file__), "watch", root, out]
    if os.geteuid() != 0:
        command = ["sudo", "-n"] + command
    process = subprocess.Popen(command, start_new_session=True, stdin=subprocess.DEVNULL)
    with open(out + ".pid", "w", encoding="utf-8") as f:
        f.write(f"{process.pid}\n")
    deadline = time.time() + timeout
    while time.time() < deadline:
        state = watch_status(out)
        if state == "watching":
            print(f"watching what the job opens under {root}", file=sys.stderr)
            return 0
        if not state.startswith("no status") or process.poll() is not None:
            break
        time.sleep(0.1)
    if process.poll() is not None and watch_status(out).startswith("no status"):
        write_status(out + ".status", f"the watcher exited {process.returncode} before it watched")
    print(f"::warning::the inputs of this job are not watched, so its verdict will not be reused: {watch_status(out)}",
          file=sys.stderr)
    return 0


def stop(out, timeout=120):
    try:
        with open(out + ".pid", encoding="utf-8") as f:
            pid = int(f.read().strip())
    except (OSError, ValueError) as err:
        print(f"no watcher for {out}: {err}", file=sys.stderr)
        return 1
    try:
        os.kill(pid, signal.SIGTERM)
    except PermissionError:
        subprocess.run(["sudo", "kill", "-TERM", str(pid)], check=False)
    except ProcessLookupError:
        pass
    deadline = time.time() + timeout
    while time.time() < deadline:
        if watch_status(out) not in ("watching",):
            break
        time.sleep(0.2)
    print(f"watch of {out}: {watch_status(out)}", file=sys.stderr)
    return 0


def observed_keys(root, out):
    """The keys of what the watch saw: each path, and the names in each file's directory."""
    state = watch_status(out)
    if state != "complete":
        raise Incomplete(f"the watch is not complete: {state}")
    keys = set()
    with open(out, encoding="utf-8") as f:
        for line in f:
            rel = normalize(line.rstrip("\n"))
            if rel is None:
                continue
            if rel == ".git" or rel.startswith(".git/"):
                # Git's own files. A ref lookup or a tag listing reads refs/tags or packed-refs,
                # and then the verdict can depend on which tags exist (releaseapply's check of
                # the published schemas reads every release tag): the remote's tags become an
                # input. Objects are named by their content, and the rest says nothing a tree
                # id does not.
                if rel.startswith((".git/refs/tags", ".git/packed-refs")):
                    keys.add("g:tags")
                continue
            keys.add(f"p:{rel}")
            keys.add(f"p:{os.path.dirname(rel)}")
    return keys


def normalize(rel):
    rel = rel.strip()
    if not rel or "\n" in rel or rel.startswith("/"):
        return None
    if rel.endswith(" (deleted)"):
        rel = rel[: -len(" (deleted)")]
    parts = []
    for part in rel.split("/"):
        if part in ("", "."):
            continue
        if part == "..":
            return None
        parts.append(part)
    return "/".join(parts)


# --------------------------------------------------------------------------------------------
# The record.

def record(args):
    root = os.path.realpath(args.root)
    tree = Tree(root, "HEAD")
    commit = git(root, "rev-parse", "HEAD").strip()
    body = {"format": FORMAT, "job": args.job, "check_name": args.check_name, "commit": commit,
            "complete": False, "reason": "", "inputs": {}, "declared": {}, "outside_declaration": []}
    try:
        if args.job not in JOBS:
            raise Incomplete(f"{args.job} is not a reusable job")
        if args.not_reusable:
            # The step knows the run cannot stand for the commit (a run scoped to a merge
            # group's changes). It says so here: the watch's status file is the watcher's, which
            # runs as root, and the job may not write it.
            raise Incomplete(args.not_reusable)
        keys = static_keys(tree, args.job)
        for spec in args.go or []:
            keys |= go_keys(root, spec)
        observed = observed_keys(root, args.observed)
        keys |= observed
        body["inputs"] = values(tree, sorted(keys))
        body["declared"] = values(tree, sorted(static_keys(tree, args.job) | declared_keys(args.job)))
        body["outside_declaration"] = sorted(
            k[2:] for k in observed if k.startswith("p:") and not covered_by_declaration(args.job, k[2:]))
        body["complete"] = True
    except Incomplete as err:
        body["reason"] = str(err)
        print(f"::warning::{args.check_name}: no reusable record, a later run will run this job again: {err}",
              file=sys.stderr)
    os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)
    with open(args.out, "w", encoding="utf-8") as f:
        json.dump(body, f, indent=0, sort_keys=True)
    outside = body["outside_declaration"]
    print(f"{args.check_name}: complete={body['complete']} inputs={len(body['inputs'])} "
          f"read outside the declaration={len(outside)}", file=sys.stderr)
    for path in outside[:50]:
        print(f"  outside the declaration: {path}", file=sys.stderr)
    return 0


def main(argv):
    if len(argv) == 4 and argv[1] == "watch":
        return watch(argv[2], argv[3])
    if len(argv) == 4 and argv[1] == "start":
        return start(argv[2], argv[3])
    if len(argv) == 3 and argv[1] == "stop":
        return stop(argv[2])
    if len(argv) >= 2 and argv[1] == "record":
        import argparse
        parser = argparse.ArgumentParser(prog="ci_job_inputs.py record")
        parser.add_argument("--job", required=True)
        parser.add_argument("--check-name", required=True)
        parser.add_argument("--root", required=True)
        parser.add_argument("--observed", required=True)
        parser.add_argument("--go", action="append")
        parser.add_argument("--out", required=True)
        parser.add_argument("--not-reusable", default="",
                            help="the reason the run cannot be reused; the record is then incomplete")
        return record(parser.parse_args(argv[2:]))
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
