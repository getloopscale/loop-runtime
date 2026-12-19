# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""Takes secrets out of the evidence a validation round keeps.

    redact.py --from <dir> --to <dir> [--secret <file>]... [--] <relative path>...

Each relative path is read under --from and written, redacted, under --to (the same directory
redacts in place), mode 0600. Two kinds of value become "[redacted]":

- every value of the --secret files: a JSON file gives each of its strings, any other file its
  whole text, and a value of several lines is searched line by line too, as a log may wrap it.
  Values under 16 characters are left alone: they match ordinary words.
- what has the shape of a credential whatever issued it, since a service's log can print a
  token nobody wrote to a file: JWTs, bearer and basic authorization headers, Kratos sessions,
  GitHub, Stripe, OpenAI and LoopScale keys, and the password of a connection URI.

infra/validate/validate.sh runs it on the service logs of a failed round, and preprod's finish
on everything it keeps as evidence. It runs under the python3 of the preprod runner, 3.9.
"""

import json
import os
import pathlib
import re
import sys

SHAPES = [
    # header.payload.signature, base64url, the header starting {"
    (re.compile(r"eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]+"), "[redacted]"),
    (re.compile(r"(?i)\b(authorization\s*[:=]\s*\"?(?:bearer|basic|token)\s+)[^\s\",;]+"), r"\1[redacted]"),
    (re.compile(r"(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{16,}"), r"\1[redacted]"),
    (re.compile(r"\b(ory_kratos_session=)[^\s;\",]+"), r"\1[redacted]"),
    (re.compile(r"\bory_(?:st|ht|ac|rt|pat)_[A-Za-z0-9]{16,}"), "[redacted]"),
    (re.compile(r"\bgh[pousr]_[A-Za-z0-9]{20,}"), "[redacted]"),
    (re.compile(r"\bgithub_pat_[A-Za-z0-9_]{20,}"), "[redacted]"),
    (re.compile(r"\b(?:sk|rk|pk)_(?:test|live)_[A-Za-z0-9]{8,}"), "[redacted]"),
    (re.compile(r"\bwhsec_[A-Za-z0-9]{8,}"), "[redacted]"),
    (re.compile(r"\bsk-[A-Za-z0-9_-]{20,}"), "[redacted]"),
    # loopscale_live_..., rag_live_...: the keys the console and the services mint.
    (re.compile(r"\b[a-z]+_live_[A-Za-z0-9_-]{8,}"), "[redacted]"),
    (re.compile(r"(\b[a-z][a-z0-9+.-]*://[^:/@\s]+:)[^@\s]+@"), r"\1[redacted]@"),
]


def strings(value):
    if isinstance(value, dict):
        value = list(value.values())
    if isinstance(value, list):
        return [s for v in value for s in strings(v)]
    return [str(value)]


def known_values(paths):
    found = set()
    for path in paths:
        if not path.is_file():
            continue
        text = path.read_text(errors="replace")
        try:
            values = strings(json.loads(text))
        except ValueError:
            values = [text]
        found.update(part.strip() for v in values for part in [v, *v.splitlines()])
    return sorted((s for s in found if len(s) >= 16 and not s.startswith("-----")), key=len, reverse=True)


def redact(text, values):
    for value in values:
        text = text.replace(value, "[redacted]")
    for shape, replacement in SHAPES:
        text = shape.sub(replacement, text)
    return text


def main(argv):
    source = target = None
    secrets, names = [], []
    args = iter(argv)
    for arg in args:
        if arg == "--from":
            source = pathlib.Path(next(args))
        elif arg == "--to":
            target = pathlib.Path(next(args))
        elif arg == "--secret":
            secrets.append(pathlib.Path(next(args)))
        elif arg == "--":
            names.extend(args)
        else:
            names.append(arg)
    if source is None or target is None:
        print("usage: redact.py --from <dir> --to <dir> [--secret <file>]... [--] <relative path>...", file=sys.stderr)
        return 2
    values = known_values(secrets)
    for name in names:
        text = (source / name).read_text(errors="replace")
        out = target / name
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_text(redact(text, values))
        os.chmod(out, 0o600)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
