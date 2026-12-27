#!/usr/bin/env python3
"""Says whether ci.yml scans this push, so secret-scan.yml does not scan it twice.

ci.yml runs on a pull request into develop or main that is not a draft, and its `secrets`
shard scans the history of the pushed head. A push to a branch with such a pull request open
is therefore scanned there. Every other push (no pull request, a draft, a pull request into
another branch) is scanned by secret-scan.yml.

Environment: GITHUB_API_URL, GITHUB_REPOSITORY, GITHUB_TOKEN and BRANCH, the pushed branch.
Prints `covered=true` with `pull_request=<number>`, or `covered=false`. Anything that cannot be
read answers false: the scan then runs here, at the cost of a duplicate.
"""

import json
import os
import sys
import urllib.parse
import urllib.request

CI_BASES = ("develop", "main")


def open_pull_requests(env):
    owner = env["GITHUB_REPOSITORY"].split("/")[0]
    query = urllib.parse.urlencode({"head": f"{owner}:{env['BRANCH']}", "state": "open", "per_page": 100})
    url = f"{env['GITHUB_API_URL'].rstrip('/')}/repos/{env['GITHUB_REPOSITORY']}/pulls?{query}"
    request = urllib.request.Request(
        url, headers={"Accept": "application/vnd.github+json", "Authorization": f"Bearer {env['GITHUB_TOKEN']}"}
    )
    with urllib.request.urlopen(request, timeout=20) as response:
        return json.load(response)


def main(env):
    try:
        pulls = open_pull_requests(env)
        covering = [p for p in pulls if p["base"]["ref"] in CI_BASES and not p.get("draft")]
    except (OSError, ValueError, KeyError, TypeError) as err:
        print(f"::warning::cannot tell whether ci.yml scans this push, so it is scanned here: {err!r}", file=sys.stderr)
        covering = []
    if covering:
        number = covering[0]["number"]
        print(f"ci.yml scans this push through pull request #{number}", file=sys.stderr)
        print("covered=true")
        print(f"pull_request={number}")
    else:
        print("covered=false")
        print("pull_request=")
    return 0


if __name__ == "__main__":
    sys.exit(main(os.environ))
