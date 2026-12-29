#!/usr/bin/env python3
"""Chooses the images dev-image.yml builds, from release-artifacts.yml's own lists.

  dev_images.py [component ...]
  dev_images.py --go-cached

With components (`api`, `cell-operator`, or a full image name such as `loopruntime-api`), it
builds those, and the API with the cell operator whenever either is named. Without, it builds every image whose directories (release-artifacts.yml's FILTERS)
changed between the merge base with origin/develop and HEAD. It prints `images=<matrix>` for
$GITHUB_OUTPUT, the same entries release-artifacts.yml builds (image, dockerfile, context), and
fails when the selection is empty or names an image the release does not build.

--go-cached builds every image whose Dockerfile keeps Go's module cache in a cache mount, the
ones whose caches dev-image.yml saves: its daily run on main saves them where every branch reads.

The image list and the filters are read from release-artifacts.yml, so a dev image is built
from the same Dockerfile and context as the image staging runs, and a new image needs no
second list here.
"""

import json
import os
import re
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from artifacts_plan import matches, parse_filters  # noqa: E402

WORKFLOW = ".github/workflows/release-artifacts.yml"
ALL_LINE = re.compile(r"^\s*ALL='(\[.*\])'\s*$", re.M)
FILTERS_BLOCK = re.compile(r"^(\s*)FILTERS: \|\n((?:\1  .*\n)+)", re.M)


def release_lists(text):
    found = ALL_LINE.search(text)
    block = FILTERS_BLOCK.search(text)
    if not found or not block:
        raise ValueError(f"{WORKFLOW} has no ALL matrix or no FILTERS block")
    return json.loads(found.group(1)), parse_filters(block.group(2))


# The API renders the snapshot the cell operator applies, and dev-loop.sh swaps the two together.
TOGETHER = ("loopruntime-api", "loopruntime-cell-operator")


def by_component(images, components):
    names = {i["image"]: i for i in images}
    chosen = []
    wanted = [c if c in names else f"loopruntime-{c}" for c in components]
    if any(w in TOGETHER for w in wanted):
        components = list(TOGETHER) + [c for c, w in zip(components, wanted) if w not in TOGETHER]
    for component in components:
        image = component if component in names else f"loopruntime-{component}"
        if image not in names:
            raise ValueError(f"no image {component!r}: release-artifacts.yml builds {sorted(names)}")
        if names[image] not in chosen:
            chosen.append(names[image])
    return chosen


def by_change(images, filters, changed):
    touched = {name for name, patterns in filters.items() if any(matches(f, p) for f in changed for p in patterns)}
    return [i for i in images if i["image"] in touched]


GO_CACHE_MOUNT = "--mount=type=cache,target=/root/go/pkg/mod"


def go_cached(images):
    chosen = []
    for image in images:
        with open(image["dockerfile"], encoding="utf-8") as f:
            if GO_CACHE_MOUNT in f.read():
                chosen.append(image)
    return chosen


def changed_since_develop():
    base = subprocess.run(["git", "merge-base", "origin/develop", "HEAD"], capture_output=True, text=True, check=True).stdout.strip()
    diff = subprocess.run(["git", "diff", "--name-only", base, "HEAD"], capture_output=True, text=True, check=True).stdout
    return diff.split()


def main(argv):
    with open(WORKFLOW, encoding="utf-8") as f:
        images, filters = release_lists(f.read())
    if argv[1:] == ["--go-cached"]:
        chosen = go_cached(images)
    else:
        components = [c for arg in argv[1:] for c in re.split(r"[\s,]+", arg) if c]
        chosen = by_component(images, components) if components else by_change(images, filters, changed_since_develop())
    if not chosen:
        print("dev_images: nothing to build: no component named and no image's directories changed since develop", file=sys.stderr)
        return 1
    print(f"dev_images: building {[i['image'] for i in chosen]}", file=sys.stderr)
    print("images=" + json.dumps(chosen, separators=(",", ":")))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv))
    except (ValueError, subprocess.CalledProcessError) as err:
        print(f"dev_images: {err}", file=sys.stderr)
        sys.exit(1)
