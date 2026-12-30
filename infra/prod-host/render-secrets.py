#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""Prints the Kubernetes Secrets of prod-host, for `k3s kubectl apply -f -`.

Usage: render-secrets.py <manifest> <secrets directory>

The manifest (secrets.json) names each Secret and its keys. A value is literal text with
`{generated:<name>}`, `{ed25519-public:<name>}` and `{file:<name>}` in it:

- generated values are made here once, with the kind the manifest gives them, and kept in
  <directory>/generated.json. A value there is never replaced, and one the manifest adds is
  appended; nothing else in the directory is written or removed.
- ed25519-public is the public half of a generated ed25519 key, in base64.
- file is the content of <directory>/<name>, a file the owner wrote.

The directory must be mode 700 and every file in it mode 600, both owned by whoever runs
this. Nothing is printed when any check fails, and no value is ever printed to a terminal or
in a message: the output goes only to a pipe.
"""

import base64
import json
import os
import re
import secrets
import stat
import string
import subprocess
import sys
import tempfile

GENERATED_FILE = "generated.json"
MANAGED_BY = "prod-host.sh"
REFERENCE = re.compile(r"\{(generated|ed25519-public|file):([A-Za-z0-9._-]+)\}")
ALPHABET = string.ascii_letters + string.digits


class SecretsError(Exception):
    pass


def check_permissions(directory):
    """Refuses a directory or file someone else could read or write."""
    uid = os.geteuid()
    info = os.stat(directory)
    if stat.S_IMODE(info.st_mode) != 0o700 or info.st_uid != uid:
        raise SecretsError(f"{directory} must be mode 700 and owned by uid {uid}")
    loose = []
    for name in sorted(os.listdir(directory)):
        path = os.path.join(directory, name)
        info = os.lstat(path)
        if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600 or info.st_uid != uid:
            loose.append(name)
    if loose:
        raise SecretsError(f"in {directory}, not a regular file of mode 600 owned by uid {uid}: {', '.join(loose)}")


def ed25519_private_key():
    """A private key as loop-console reads it: base64 of the seed and the public key."""
    pkcs8 = subprocess.run(["openssl", "genpkey", "-algorithm", "ed25519", "-outform", "DER"],
                           check=True, capture_output=True).stdout
    spki = subprocess.run(["openssl", "pkey", "-inform", "DER", "-pubout", "-outform", "DER"],
                          input=pkcs8, check=True, capture_output=True).stdout
    return base64.b64encode(pkcs8[-32:] + spki[-32:]).decode()


def generate(kind):
    if kind == "hex32":
        return secrets.token_hex(32)
    if kind == "alnum32":
        return "".join(secrets.choice(ALPHABET) for _ in range(32))
    if kind == "ed25519":
        return ed25519_private_key()
    raise SecretsError(f"unknown kind of generated value: {kind}")


def load_generated(directory, wanted):
    """Reads generated.json and adds the values the manifest names and it lacks."""
    path = os.path.join(directory, GENERATED_FILE)
    values = {}
    if os.path.exists(path):
        with open(path, encoding="utf-8") as f:
            try:
                values = json.load(f)
            except ValueError as err:
                raise SecretsError(f"{path} is not JSON: {err.msg} at line {err.lineno}") from None
        if not isinstance(values, dict):
            raise SecretsError(f"{path} is not a JSON object")
    missing = [name for name in wanted if not values.get(name)]
    if not missing:
        return values
    for name in missing:
        values[name] = generate(wanted[name])
    descriptor, temporary = tempfile.mkstemp(dir=directory, prefix=".generated-")
    try:
        os.fchmod(descriptor, 0o600)
        with os.fdopen(descriptor, "w", encoding="utf-8") as f:
            json.dump(values, f, indent=2, sort_keys=True)
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        os.replace(temporary, path)
    except BaseException:
        os.unlink(temporary)
        raise
    return values


def ed25519_public(private):
    return base64.b64encode(base64.b64decode(private)[32:]).decode()


def resolve(template, generated, files):
    def value(match):
        kind, name = match.groups()
        if kind == "file":
            return files[name]
        if kind == "ed25519-public":
            return ed25519_public(generated[name])
        return generated[name]

    return REFERENCE.sub(value, template)


def references(manifest):
    for secret in manifest["secrets"]:
        for template in secret["data"].values():
            yield from REFERENCE.findall(template)


def render(manifest, directory):
    wanted = manifest.get("generated", {})
    declared_files = manifest.get("files", [])
    undeclared = sorted({f"{kind}:{name}" for kind, name in references(manifest)
                         if (kind == "file" and name not in declared_files)
                         or (kind != "file" and name not in wanted)})
    if undeclared:
        raise SecretsError(f"the manifest uses values it does not declare: {', '.join(undeclared)}")
    if GENERATED_FILE in declared_files:
        raise SecretsError(f"{GENERATED_FILE} is the generated values' file, not one the owner writes")

    check_permissions(directory)
    absent = [name for name in declared_files if not os.path.isfile(os.path.join(directory, name))]
    if absent:
        raise SecretsError(f"{directory} lacks {', '.join(absent)}: the owner writes these")
    files = {}
    for name in declared_files:
        with open(os.path.join(directory, name), encoding="utf-8") as f:
            files[name] = f.read()
    # A one-line value (a key or a token) is used as it is written, so a newline `echo` or an
    # editor left at its end would reach the Secret and be refused by whoever reads it. Such a
    # value is refused here, naming the file and never the value. A multi-line value (a PEM
    # certificate or key) may end with a newline: its parser ignores it.
    padded = [name for name, value in files.items()
              if "\n" not in value.rstrip("\r\n") and value != value.strip()]
    if padded:
        raise SecretsError(f"in {directory}, a one-line value starts or ends with whitespace (write it "
                           f"with printf '%s', not echo): {', '.join(sorted(padded))}")
    generated = load_generated(directory, wanted)

    labels = {"app.kubernetes.io/managed-by": MANAGED_BY}
    items = [{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": ns, "labels": labels}}
             for ns in sorted({s["namespace"] for s in manifest["secrets"]})]
    for secret in manifest["secrets"]:
        items.append({
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": secret["name"], "namespace": secret["namespace"], "labels": labels},
            "type": secret.get("type", "Opaque"),
            "stringData": {key: resolve(t, generated, files) for key, t in secret["data"].items()},
        })
    return {"apiVersion": "v1", "kind": "List", "items": items}


def main(argv):
    if len(argv) != 3:
        print("usage: render-secrets.py <manifest> <secrets directory>", file=sys.stderr)
        return 2
    if sys.stdout.isatty():
        print("render-secrets.py prints Secret values: pipe it into kubectl apply -f -", file=sys.stderr)
        return 2
    try:
        with open(argv[1], encoding="utf-8") as f:
            manifest = json.load(f)
        rendered = render(manifest, argv[2])
    except (SecretsError, OSError) as err:
        print(f"render-secrets.py: {err}", file=sys.stderr)
        return 1
    except subprocess.CalledProcessError as err:
        print(f"render-secrets.py: {err.cmd[0]} failed with exit {err.returncode}", file=sys.stderr)
        return 1
    json.dump(rendered, sys.stdout)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
