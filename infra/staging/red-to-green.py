#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""How long a failed staging journey spec takes to be proven fixed on staging.

  red-to-green.py <directory>...

Reads every <sha>.validate.log under the directories (official rounds in
/var/lib/loop-runtime-staging/deploy/logs, dev rounds of dev-loop.sh and batch-proof.sh under
/var/tmp, whose logs sit in a state/logs directory), in the order the rounds ended (the log's
modification time, written as the round ends). A spec failure opens at the time Ginkgo stamps on
its "[FAILED] in" line and is proven by the first round that started after it and in which the spec
passed, official or dev. A round starts at its deadline less its budget where validate.sh planned
one, and otherwise at the first time Ginkgo stamped in it. A failure whose spec no round ran again
is counted apart from the open ones. Prints one line per failure and the median over the proven ones, with the open
ones counted apart: the goal is a candidate fix proven on staging within 30 minutes, at the median.
"""

import datetime
import os
import re
import statistics
import sys

FAILED_AT = re.compile(r"^\s*\[FAILED\] in .* @ (\d\d)/(\d\d)/(\d\d) (\d\d:\d\d:\d\d)")
STAMP = re.compile(r" @ (\d\d)/(\d\d)/(\d\d) (\d\d:\d\d:\d\d)")
PLANNED = re.compile(r"the round is given (\d+)s, until (\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ)")
NODE = re.compile(r" \[(It|BeforeAll|BeforeEach|JustBeforeEach|AfterEach|AfterAll)\] ")
FAILED = re.compile(r"^• \[(FAILED|PANICKED|TIMEDOUT|INTERRUPTED)\]")
PASSED = re.compile(r"^• \[[0-9.]+ seconds\]")
SPEC = re.compile(r"^(.*?) \[live, dogfood")


def utc(ts):
    return datetime.datetime.fromtimestamp(ts, datetime.timezone.utc)


def stamp(found):
    month, day, year, clock = found.groups()
    return datetime.datetime.strptime(f"20{year}-{month}-{day} {clock}", "%Y-%m-%d %H:%M:%S").replace(tzinfo=datetime.timezone.utc)


def parse(path):
    """The specs that failed in the log, with the time each failed, the specs that ran, the specs
    that passed, and when the round started (None when the log does not say)."""
    failed, passed, ran, started = {}, set(), set(), None
    title, failed_at, after_failure = None, None, False
    with open(path, errors="replace") as f:
        for line in f:
            line = line.rstrip("\n")
            if line.startswith("------------------------------"):
                title, after_failure = None, False
                continue
            planned = PLANNED.search(line)
            if planned:
                deadline = datetime.datetime.strptime(planned.group(2), "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=datetime.timezone.utc)
                started = deadline - datetime.timedelta(seconds=int(planned.group(1)))
                continue
            stamped = STAMP.search(line)
            if stamped and (started is None or stamp(stamped) < started):
                started = stamp(stamped)
            found = FAILED_AT.match(line)
            if found:
                failed_at = stamp(found)
                continue
            if FAILED.match(line):
                after_failure = True
                continue
            spec = SPEC.match(line)
            if spec:
                ran.add(NODE.sub(" ", spec.group(1)))
            if spec and after_failure:
                name = NODE.sub(" ", spec.group(1))
                failed.setdefault(name, failed_at)
                after_failure = False
                continue
            if spec and title is None:
                title = spec.group(1)
                continue
            if title and PASSED.match(line):
                passed.add(title)
                title = None
    return failed, passed, ran, started


def rounds(directories):
    found = []
    for top in directories:
        for root, _, files in os.walk(top):
            for name in files:
                if re.fullmatch(r"[0-9a-f]{40}\.validate\.log", name):
                    path = os.path.join(root, name)
                    kind = "official" if os.path.abspath(root) == os.path.abspath(top) else "dev"
                    found.append((os.path.getmtime(path), name[:7], kind, path))
    return sorted(found)


def main(argv):
    if len(argv) < 2:
        print(__doc__.strip().splitlines()[2].strip(), file=sys.stderr)
        return 2
    parsed = []
    for ended, short, kind, path in rounds(argv[1:]):
        failed, passed, ran, started = parse(path)
        parsed.append((utc(ended), started or utc(ended), short, kind, failed, passed, ran))
    # Every failure, in the order it happened; one that comes before the proof of an earlier
    # failure of the same spec belongs to that one.
    failures = sorted((at or ended, spec, short) for ended, _, short, _, failed, _, _ in parsed for spec, at in failed.items())
    proven, still_open, not_run, covered = [], 0, 0, {}
    now = datetime.datetime.now(datetime.timezone.utc)
    for at, spec, where in failures:
        if spec in covered and (covered[spec] is None or at < covered[spec]):
            continue
        proofs = [(ended, short, kind) for ended, started, short, kind, failed, passed, _ in parsed
                  if spec in passed and spec not in failed and started > at]
        if proofs:
            ended, short, kind = min(proofs)
            covered[spec] = ended
            minutes = (ended - at).total_seconds() / 60
            proven.append(minutes)
            print(f"{spec}: failed {at:%Y-%m-%dT%H:%M:%SZ} in {where}, proven {ended:%Y-%m-%dT%H:%M:%SZ} in {short} ({kind}), {minutes:.1f} min")
            continue
        covered[spec] = None
        if any(spec in ran and started > at for _, started, _, _, _, _, ran in parsed):
            still_open += 1
            print(f"{spec}: failed {at:%Y-%m-%dT%H:%M:%SZ} in {where}, still open after {(now - at).total_seconds() / 60:.1f} min")
        else:
            not_run += 1
            print(f"{spec}: failed {at:%Y-%m-%dT%H:%M:%SZ} in {where}, not run again since")
    median = f"median {statistics.median(proven):.1f} min" if proven else "no median"
    print(f"{len(proven)} failures proven, {median}; {still_open} still open; {not_run} not run again")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
