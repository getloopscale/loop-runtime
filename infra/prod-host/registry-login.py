#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""Trade a Roles Anywhere session for an ECR login and print it as image pull Secrets.

registry-credentials.sh pipes aws_signing_helper's credential-process JSON into this script.
It signs ECR's GetAuthorizationToken with that session (Signature Version 4, standard library
only: the host has no AWS CLI), and prints a kubernetes.io/dockerconfigjson Secret for the
registry on stdout, one in each namespace named, as a List: the same login for every
namespace whose pods pull from the registry. It fails, printing no credential, when the session is incomplete, ECR
refuses it, or the token ECR returns is malformed or ends within the next hour.

Usage: registry-login.py <region> <registry host> <namespaces, separated by spaces> <secret name>
Environment: ECR_ENDPOINT overrides https://api.ecr.<region>.amazonaws.com/ (tests only).
"""

import base64
import datetime
import hashlib
import hmac
import json
import os
import sys
import urllib.error
import urllib.request

TARGET = "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken"
# The timer runs every 6 hours and a token lasts 12: one that ends sooner cannot bridge a run.
MIN_VALIDITY = datetime.timedelta(hours=1)


def fail(message):
    sys.exit(f"registry-login.py: {message}")


def _hmac(key, text):
    return hmac.new(key, text.encode(), hashlib.sha256).digest()


def signed_request(endpoint, region, session, body, now):
    """A POST to ECR's JSON API signed with the session (SigV4, service ecr)."""
    host = urllib.request.urlparse(endpoint).netloc
    stamp = now.strftime("%Y%m%dT%H%M%SZ")
    day = stamp[:8]
    headers = {
        "content-type": "application/x-amz-json-1.1",
        "host": host,
        "x-amz-date": stamp,
        "x-amz-security-token": session["SessionToken"],
        "x-amz-target": TARGET,
    }
    names = ";".join(sorted(headers))
    canonical = "\n".join(
        ["POST", "/", "", *[f"{k}:{headers[k]}" for k in sorted(headers)], "", names, hashlib.sha256(body).hexdigest()]
    )
    scope = f"{day}/{region}/ecr/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = _hmac(_hmac(_hmac(_hmac(("AWS4" + session["SecretAccessKey"]).encode(), day), region), "ecr"), "aws4_request")
    signature = hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest()
    headers["authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={session['AccessKeyId']}/{scope}, SignedHeaders={names}, Signature={signature}"
    )
    return urllib.request.Request(endpoint, data=body, headers=headers, method="POST")


def login(endpoint, region, session, now):
    """The authorization token ECR returns, checked; never printed."""
    request = signed_request(endpoint, region, session, b"{}", now)
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            answer = json.load(response)
    except urllib.error.HTTPError as error:
        # ECR's error body names the code (ExpiredTokenException, AccessDeniedException...) and
        # carries no credential.
        try:
            code = json.load(error).get("__type", "")
        except ValueError:
            code = ""
        fail(f"ECR refused the session: HTTP {error.code} {code}".rstrip())
    except (urllib.error.URLError, OSError, ValueError) as error:
        fail(f"ECR did not answer: {type(error).__name__}")
    try:
        data = answer["authorizationData"][0]
        token = data["authorizationToken"]
        expires = datetime.datetime.fromtimestamp(float(data["expiresAt"]), datetime.timezone.utc)
        user = base64.b64decode(token, validate=True).decode().split(":", 1)[0]
    except (KeyError, IndexError, TypeError, ValueError):
        fail("ECR returned no usable authorization token")
    if user != "AWS":
        fail("ECR returned a token for an unexpected user")
    if expires - now < MIN_VALIDITY:
        fail(f"ECR returned a token that ends at {expires.isoformat()}, within the hour")
    return token


def main(argv):
    if len(argv) != 4:
        fail("usage: registry-login.py <region> <registry host> <namespaces, separated by spaces> <secret name>")
    region, registry, namespaces, name = argv
    namespaces = namespaces.split()
    if not namespaces:
        fail("no namespace to write the pull Secret to")
    try:
        session = json.load(sys.stdin)
        for field in ("AccessKeyId", "SecretAccessKey", "SessionToken"):
            if not isinstance(session[field], str) or not session[field]:
                raise KeyError(field)
    except (ValueError, KeyError, TypeError):
        fail("the signing helper returned no complete session")
    endpoint = os.environ.get("ECR_ENDPOINT") or f"https://api.ecr.{region}.amazonaws.com/"
    token = login(endpoint, region, session, datetime.datetime.now(datetime.timezone.utc))
    config = json.dumps({"auths": {registry: {"auth": token}}}, sort_keys=True)
    data = {".dockerconfigjson": base64.b64encode(config.encode()).decode()}
    secrets = [
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "type": "kubernetes.io/dockerconfigjson",
            "metadata": {"name": name, "namespace": namespace, "labels": {"app.kubernetes.io/managed-by": "registry-credentials"}},
            "data": data,
        }
        for namespace in namespaces
    ]
    json.dump({"apiVersion": "v1", "kind": "List", "items": secrets}, sys.stdout, sort_keys=True)


if __name__ == "__main__":
    main(sys.argv[1:])
