"""Tests for mirror_image.py: the copy of a published image into production's ECR by digest.

Run with: python3 -m unittest discover -s .github/actions/mirror-prod-image -p 'test_*.py'
(infra/tests/unit/mirror_prod_image_test.go runs it in CI).
"""

import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import mirror_image as mi  # noqa: E402

DIGEST_A = "sha256:" + "a" * 64
DIGEST_B = "sha256:" + "b" * 64
SOURCE = "ghcr.io/getloopscale/loopconsole:candidate-1"
TARGET = "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-prod-host/loopconsole:develop-abc1234"


class FakeCrane:
    """A registry of tag -> digest that answers crane digest and crane copy as crane does."""

    def __init__(self, images, copy_writes=None):
        self.images = dict(images)
        self.copy_writes = copy_writes
        self.calls = []

    def __call__(self, args):
        self.calls.append(args)
        if args[0] == "digest":
            ref = args[1]
            if ref in self.images:
                return 0, self.images[ref] + "\n", ""
            return 1, "", f"Error: GET https://registry/v2/x/manifests/y: MANIFEST_UNKNOWN: manifest unknown; {ref}"
        if args[0] == "copy":
            src, dst = args[1], args[2]
            name, digest = src.rsplit("@", 1)
            self.images[dst] = self.copy_writes or digest
            return 0, "", ""
        raise AssertionError(f"unexpected crane call {args}")


class TargetTagTest(unittest.TestCase):
    def test_develop_gets_develop_and_the_short_sha(self):
        self.assertEqual(mi.target_tag("refs/heads/develop", "abc1234def5678"), "develop-abc1234")

    def test_a_release_tag_gets_its_version(self):
        self.assertEqual(mi.target_tag("refs/tags/v3.3.2", "abc1234def5678"), "3.3.2")

    def test_any_other_ref_is_refused(self):
        with self.assertRaises(mi.MirrorError):
            mi.target_tag("refs/heads/workspace", "abc1234def5678")


class MirrorTest(unittest.TestCase):
    def test_copies_the_source_digest_and_checks_it_arrived(self):
        crane = FakeCrane({SOURCE: DIGEST_A})
        self.assertEqual(mi.mirror(SOURCE, TARGET, crane), DIGEST_A)
        self.assertIn(["copy", "ghcr.io/getloopscale/loopconsole@" + DIGEST_A, TARGET], crane.calls)

    def test_a_target_that_already_holds_the_digest_is_left_alone(self):
        crane = FakeCrane({SOURCE: DIGEST_A, TARGET: DIGEST_A})
        self.assertEqual(mi.mirror(SOURCE, TARGET, crane), DIGEST_A)
        self.assertFalse([c for c in crane.calls if c[0] == "copy"])

    def test_a_target_tag_on_another_digest_fails_without_a_copy(self):
        crane = FakeCrane({SOURCE: DIGEST_A, TARGET: DIGEST_B})
        with self.assertRaisesRegex(mi.MirrorError, "already points at"):
            mi.mirror(SOURCE, TARGET, crane)
        self.assertFalse([c for c in crane.calls if c[0] == "copy"])

    def test_a_copy_that_lands_another_digest_fails(self):
        crane = FakeCrane({SOURCE: DIGEST_A}, copy_writes=DIGEST_B)
        with self.assertRaisesRegex(mi.MirrorError, "holds " + DIGEST_B):
            mi.mirror(SOURCE, TARGET, crane)

    def test_a_missing_source_fails(self):
        with self.assertRaisesRegex(mi.MirrorError, "source"):
            mi.mirror(SOURCE, TARGET, FakeCrane({}))

    def test_a_registry_error_on_the_target_is_not_taken_for_a_missing_tag(self):
        def crane(args):
            if args == ["digest", SOURCE]:
                return 0, DIGEST_A + "\n", ""
            if args[0] == "digest":
                return 1, "", "Error: GET https://registry/v2/: UNAUTHORIZED: authentication required"
            raise AssertionError(f"no copy may run after an unknown error: {args}")

        with self.assertRaisesRegex(mi.MirrorError, "UNAUTHORIZED"):
            mi.mirror(SOURCE, TARGET, crane)


class MainTest(unittest.TestCase):
    def test_a_failed_mirror_exits_non_zero_and_writes_no_digest(self):
        import tempfile

        with tempfile.NamedTemporaryFile("r", suffix=".out") as out:
            original = mi.run_crane
            mi.run_crane = FakeCrane({SOURCE: DIGEST_A, TARGET: DIGEST_B})
            try:
                code = mi.main(["copy", SOURCE, TARGET], {"GITHUB_OUTPUT": out.name})
            finally:
                mi.run_crane = original
            self.assertEqual(code, 1)
            self.assertEqual(out.read(), "")


if __name__ == "__main__":
    unittest.main()
