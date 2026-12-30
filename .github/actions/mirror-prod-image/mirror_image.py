"""Copy a published image into production's ECR by digest, without building it again.

The mirror-prod-image action (action.yml, beside this file) runs this for a service's publish:
the single host production pulls its private images from ECR in loopscale-prod
(getloopscale/loop-runtime#1910), since GHCR admits only a classic personal access token for a
private package. The source is resolved to its digest first and that digest is copied, so the
target holds the very image the gates passed. After the copy the target's digest is read back and
must match. A target tag that already holds the digest is left alone, and one that holds another
digest fails: ECR tags are immutable. Copied from loop-console's .github/scripts/mirror_image.py,
which the console's publish still runs until it calls this action too.

Usage: mirror_image.py tag                      prints the target tag for GITHUB_REF and GITHUB_SHA
       mirror_image.py copy <source> <target>    copies, then writes digest=<digest> to GITHUB_OUTPUT
"""

import os
import re
import subprocess
import sys

DIGEST = re.compile(r"^sha256:[0-9a-f]{64}$")
RELEASE_REF = re.compile(r"^refs/tags/v([0-9]+\.[0-9]+\.[0-9]+)$")
# What crane prints when the registry has no such manifest. Any other failure is an error.
NOT_FOUND = ("MANIFEST_UNKNOWN", "NAME_UNKNOWN", "manifest unknown")


class MirrorError(Exception):
    pass


def target_tag(ref, sha):
    """The tag the copy gets: the channel tag promote wrote for the same run."""
    if ref == "refs/heads/develop":
        return "develop-" + sha[:7]
    release = RELEASE_REF.match(ref)
    if release:
        return release.group(1)
    raise MirrorError(f"only develop and v* tags are mirrored to production, not {ref}")


def run_crane(args):
    done = subprocess.run(["crane", *args], capture_output=True, text=True, check=False)
    return done.returncode, done.stdout, done.stderr


def _digest(crane, ref):
    """The digest ref points at, or None when the registry has no such manifest."""
    code, out, err = crane(["digest", ref])
    if code == 0:
        digest = out.strip()
        if not DIGEST.match(digest):
            raise MirrorError(f"crane digest {ref} printed {digest!r}, not a sha256 digest")
        return digest
    if any(marker in err for marker in NOT_FOUND):
        return None
    raise MirrorError(f"crane digest {ref} failed: {err.strip()}")


def mirror(source, target, crane=None):
    """Copy source to target by digest and return the digest the target holds."""
    crane = crane or run_crane
    digest = _digest(crane, source)
    if digest is None:
        raise MirrorError(f"the source {source} does not exist")
    existing = _digest(crane, target)
    if existing == digest:
        print(f"{target} already holds {digest}")
        return digest
    if existing is not None:
        raise MirrorError(f"{target} already points at {existing}, not {digest}; ECR tags are immutable")
    name = source.split("@", 1)[0] if "@" in source else source.rsplit(":", 1)[0]
    code, _, err = crane(["copy", f"{name}@{digest}", target])
    if code != 0:
        raise MirrorError(f"crane copy to {target} failed: {err.strip()}")
    landed = _digest(crane, target)
    if landed != digest:
        raise MirrorError(f"after the copy {target} holds {landed}, not the source's {digest}")
    print(f"{target} holds {digest}, the digest of {source}")
    return digest


def main(argv, env):
    try:
        if argv[:1] == ["tag"] and len(argv) == 1:
            print(target_tag(env.get("GITHUB_REF", ""), env.get("GITHUB_SHA", "")))
            return 0
        if argv[:1] == ["copy"] and len(argv) == 3:
            digest = mirror(argv[1], argv[2])
            with open(env["GITHUB_OUTPUT"], "a", encoding="utf-8") as out:
                out.write(f"digest={digest}\n")
            return 0
    except MirrorError as error:
        print(f"::error::{error}", file=sys.stderr)
        return 1
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:], os.environ))
