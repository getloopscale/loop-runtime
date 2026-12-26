#!/usr/bin/env python3
"""Changelog entries as fragments, one file per entry, folded into CHANGELOG.md at release.

  changelog_fragments.py check BASE
      Checks the change from BASE to HEAD, as ci.yml does on a pull request into develop
      (BASE is the merge commit's first parent there). It refuses a malformed fragment and
      any change to the `## [Unreleased]` section of CHANGELOG.md, except the one `release`
      makes from the fragments the change deletes.

  changelog_fragments.py release [--version X.Y.Z --date YYYY-MM-DD]
      Folds every fragment into `## [Unreleased]` and deletes it. With a version, it also
      moves the section under `## [X.Y.Z] - YYYY-MM-DD` and leaves `## [Unreleased]` empty.

A fragment is changelog.d/<slug>.<type>.md: the slug is lowercase words joined by hyphens,
the type is one of the Keep a Changelog sections (added, changed, deprecated, removed, fixed,
security), and the file holds one line, the entry without its bullet, ending with the issue
or pull request it closes: `(#123)`, or `(#123, #456)`.

Why fragments: every pull request that added its line under `## [Unreleased]` changed the
same lines, so GitHub's merge queue, whose merge runs no merge driver, could take only one
of them per CI round. A fragment is a new file, and two new files never conflict.

Why not towncrier: `towncrier build` inserts a new rendered block at a marker. It cannot fold
entries into the `### Added` or `### Fixed` that `## [Unreleased]` already has, and its
`check` only asks that a fragment exists, not that it has the shape above or that
CHANGELOG.md was left alone. Both halves would be written here anyway, next to a Python
dependency installed in CI and on every release machine.
"""

import argparse
import os
import re
import subprocess
import sys

CHANGELOG = "CHANGELOG.md"
FRAGMENT_DIR = "changelog.d"
# Keep a Changelog's sections, in the order a release lists them.
SECTIONS = ("Added", "Changed", "Deprecated", "Removed", "Fixed", "Security")
TYPES = {name.lower(): name for name in SECTIONS}

FRAGMENT_NAME = re.compile(
    r"^" + re.escape(FRAGMENT_DIR) + r"/([a-z0-9]+(?:-[a-z0-9]+)*)\.(" + "|".join(TYPES) + r")\.md$"
)
FRAGMENT_TEXT = re.compile(r"^[^\s\-#].*\S \(#[0-9]+(?:, #[0-9]+)*\)$")
UNRELEASED = "## [Unreleased]"
VERSION = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$")
DATE = re.compile(r"^[0-9]{4}-[0-9]{2}-[0-9]{2}$")
VERSION_HEADING = re.compile(r"^## \[([^\]]+)\] - ([0-9]{4}-[0-9]{2}-[0-9]{2})$")


class ChangelogError(Exception):
    pass


def fragment_problem(path, text):
    """Why the fragment at path with text is malformed, or None."""
    if not FRAGMENT_NAME.match(path):
        return (
            f"{path}: a fragment is named {FRAGMENT_DIR}/<slug>.<type>.md, with a slug of lowercase "
            f"words joined by hyphens and a type among {', '.join(TYPES)}"
        )
    line = text[:-1] if text.endswith("\n") else text
    if "\n" in line or "\r" in line:
        return f"{path}: a fragment holds one line, the entry, and nothing else"
    if not FRAGMENT_TEXT.match(line):
        return (
            f"{path}: the entry is one line with no leading bullet or space, ending with the issue "
            f"or pull request it closes, as in `(#123)` or `(#123, #456)`: {line!r}"
        )
    return None


def parse_unreleased(changelog):
    """Splits changelog into (head, {section: [entry]}, tail), head ending with UNRELEASED."""
    lines = changelog.split("\n")
    starts = [i for i, line in enumerate(lines) if line == UNRELEASED]
    if len(starts) != 1:
        raise ChangelogError(f"{CHANGELOG} must have exactly one `{UNRELEASED}` line, it has {len(starts)}")
    start = starts[0]
    end = next((i for i in range(start + 1, len(lines)) if lines[i].startswith("## ")), len(lines))
    sections = {}
    current = None
    entry = None
    for number, line in enumerate(lines[start + 1 : end], start + 2):
        if line.startswith("### "):
            name = line[4:].strip()
            if name not in SECTIONS:
                raise ChangelogError(
                    f"{CHANGELOG}:{number}: `{line}` is not a Keep a Changelog section ({', '.join(SECTIONS)})"
                )
            current = sections.setdefault(name, [])
            entry = None
        elif line.startswith("- ") and current is not None:
            entry = [line]
            current.append(entry)
        elif line.startswith((" ", "\t")) and line.strip() and entry is not None and entry[-1].strip():
            entry.append(line)
        elif line.strip():
            raise ChangelogError(f"{CHANGELOG}:{number}: `{line}` is not an entry of a section of `{UNRELEASED}`")
        else:
            entry = None
    head = "\n".join(lines[: start + 1])
    tail = "\n".join(lines[end:])
    return head, {name: ["\n".join(e) for e in entries] for name, entries in sections.items()}, tail


def unreleased_text(changelog):
    """The lines of `## [Unreleased]`, from its heading to the next release's."""
    head, _, tail = parse_unreleased(changelog)
    return changelog[len(head) : len(changelog) - len(tail)]


def render_sections(sections):
    out = ""
    for name in SECTIONS:
        if sections.get(name):
            out += f"### {name}\n\n" + "\n".join(sections[name]) + "\n\n"
    return out


def fold(changelog, fragments, version=None, date=None):
    """changelog with fragments ({path: text}) folded into `## [Unreleased]`, cut as version."""
    problems = [p for p in (fragment_problem(path, text) for path, text in sorted(fragments.items())) if p]
    if problems:
        raise ChangelogError("\n".join(problems))
    head, sections, tail = parse_unreleased(changelog)
    for path in sorted(fragments):
        text = fragments[path]
        section = TYPES[FRAGMENT_NAME.match(path).group(2)]
        sections.setdefault(section, []).append("- " + (text[:-1] if text.endswith("\n") else text))
    body = render_sections(sections)
    if version is not None or date is not None:
        if version is None or date is None:
            raise ChangelogError("a release takes both --version and --date")
        if not VERSION.match(version):
            raise ChangelogError(f"--version {version!r} is not a semantic version such as 0.7.0")
        if not DATE.match(date):
            raise ChangelogError(f"--date {date!r} is not a date such as 2026-12-30")
        released = [m.group(1) for m in map(VERSION_HEADING.match, changelog.split("\n")) if m]
        if version in released:
            raise ChangelogError(f"{CHANGELOG} already has a section for {version}")
        if not body:
            raise ChangelogError(f"there is nothing to release: `{UNRELEASED}` is empty and there are no fragments")
        body = f"## [{version}] - {date}\n\n" + body
    if not tail:
        return head + "\n\n" + body.rstrip("\n") + "\n"
    return head + "\n\n" + body + tail


def git(*args):
    # Bytes, decoded here: text mode would turn a fragment's CRLF into LF before it is checked.
    done = subprocess.run(["git", *args], capture_output=True, check=False)
    if done.returncode != 0:
        raise ChangelogError(f"git {' '.join(args)}: {done.stderr.decode('utf-8', 'replace').strip()}")
    return done.stdout.decode("utf-8")


def show(commit, path):
    return git("show", f"{commit}:{path}")


def check(base):
    git("rev-parse", "--verify", "--quiet", f"{base}^{{commit}}")
    problems = []
    deleted = {}
    status = git("diff", "--name-status", "--no-renames", "-z", base, "HEAD", "--", FRAGMENT_DIR).split("\0")
    for state, path in zip(status[0::2], status[1::2]):
        if state == "D":
            deleted[path] = show(base, path)
        else:
            problem = fragment_problem(path, show("HEAD", path))
            if problem:
                problems.append(problem)

    before, after = show(base, CHANGELOG), show("HEAD", CHANGELOG)
    try:
        unchanged = unreleased_text(before) == unreleased_text(after)
    except ChangelogError as err:
        unchanged = False
        problems.append(str(err))
    if not unchanged and not problems:
        released_before = {m.group(0) for m in map(VERSION_HEADING.match, before.split("\n")) if m}
        cut = [m for m in map(VERSION_HEADING.match, after.split("\n")) if m and m.group(0) not in released_before]
        version, date = (cut[0].group(1), cut[0].group(2)) if cut else (None, None)
        try:
            released = fold(before, deleted, version, date) if deleted else None
        except ChangelogError as err:
            released = None
            problems.append(f"the release this change would be does not fold: {err}")
        if released != after:
            problems.append(
                f"{CHANGELOG}: this change edits `{UNRELEASED}`. Write the entry in "
                f"{FRAGMENT_DIR}/<slug>.<type>.md instead, one line ending with `(#N)`. Only "
                f"`.github/scripts/changelog_fragments.py release` changes that section, from the "
                f"fragments the same change deletes."
            )
    if problems:
        raise ChangelogError("\n".join(problems))
    print(f"changelog: {len(status) // 2} fragment change(s), `{UNRELEASED}` " + ("unchanged" if unchanged else "folded by a release"))


def release(version, date):
    os.chdir(git("rev-parse", "--show-toplevel").strip())
    fragments = {}
    if os.path.isdir(FRAGMENT_DIR):
        for root, _, files in os.walk(FRAGMENT_DIR):
            for name in files:
                path = os.path.join(root, name).replace(os.sep, "/")
                with open(path, encoding="utf-8", newline="") as f:
                    fragments[path] = f.read()
    with open(CHANGELOG, encoding="utf-8", newline="") as f:
        folded = fold(f.read(), fragments, version, date)
    with open(CHANGELOG, "w", encoding="utf-8", newline="") as f:
        f.write(folded)
    for path in sorted(fragments):
        os.remove(path)
        print(f"folded {path}")


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    commands = parser.add_subparsers(dest="command", required=True)
    check_cmd = commands.add_parser("check", help="check the change from BASE to HEAD")
    check_cmd.add_argument("base")
    release_cmd = commands.add_parser("release", help="fold the fragments into CHANGELOG.md")
    release_cmd.add_argument("--version")
    release_cmd.add_argument("--date")
    args = parser.parse_args(argv)
    try:
        if args.command == "check":
            check(args.base)
        else:
            release(args.version, args.date)
    except ChangelogError as err:
        for line in str(err).split("\n"):
            print(f"::error::{line}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
