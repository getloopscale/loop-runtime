#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""The tests of inventory.py, with clients of their own in place of boto3."""

import datetime
import io
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import inventory  # noqa: E402

ACCOUNT = "111122223333"


class FakeClient:
    """Answers each operation with its pages; an operation it does not know answers no items."""

    def __init__(self, pages=None, calls=None, fail=None, keys=None):
        self.pages, self.calls, self.fail, self.keys = pages or {}, calls, fail, keys or {}

    def can_paginate(self, operation):
        return True

    def get_paginator(self, operation):
        client = self

        class Paginator:
            def paginate(self, **kwargs):
                if client.calls is not None:
                    client.calls.append((operation, kwargs))
                if operation == client.fail:
                    raise RuntimeError(f"AccessDenied: {operation}")
                return client.pages.get(operation, [{}])

        return Paginator()

    def get_caller_identity(self):
        return {"Account": ACCOUNT}

    def describe_key(self, KeyId):
        return {"KeyMetadata": self.keys.get(KeyId, {"KeyManager": "CUSTOMER", "KeyState": "Enabled"})}


def clients(by_service, calls=None, fail=None, keys=None):
    made = {}

    def client_for(service, region):
        if service not in made:
            made[service] = FakeClient(by_service.get(service), calls, fail if service != "sts" else None, keys if service == "kms" else None)
        return made[service]

    return client_for


def at():
    return datetime.datetime(2026, 12, 24, 12, 0, tzinfo=datetime.timezone.utc)


class SnapshotTest(unittest.TestCase):
    def test_lists_each_kind_and_leaves_out_what_is_gone(self):
        calls = []
        snap = inventory.snapshot(clients({
            "ec2": {
                "describe_instances": [{"Reservations": [{"Instances": [
                    {"InstanceId": "i-1", "State": {"Name": "running"}},
                    {"InstanceId": "i-2", "State": {"Name": "terminated"}},
                ]}]}],
                "describe_nat_gateways": [{"NatGateways": [{"NatGatewayId": "nat-1", "State": "available"}, {"NatGatewayId": "nat-2", "State": "deleted"}]}],
                "describe_vpcs": [{"Vpcs": [{"VpcId": "vpc-2"}]}, {"Vpcs": [{"VpcId": "vpc-1"}]}],
            },
            "eks": {
                "list_clusters": [{"clusters": ["core"]}],
                "list_nodegroups": [{"nodegroups": ["system"]}],
                "list_addons": [{"addons": ["vpc-cni"]}],
            },
            "kms": {
                "list_keys": [{"Keys": [{"KeyArn": "arn:key/a"}, {"KeyArn": "arn:key/b"}, {"KeyArn": "arn:key/c"}]}],
                "list_aliases": [{"Aliases": [{"AliasArn": "arn:alias/aws/ebs", "AliasName": "alias/aws/ebs"}, {"AliasArn": "arn:alias/mine", "AliasName": "alias/mine"}]}],
            },
            "secretsmanager": {"list_secrets": [{"SecretList": [{"ARN": "arn:secret/a"}, {"ARN": "arn:secret/b", "DeletedDate": "2026-12-24"}]}]},
            "iam": {"list_roles": [{"Roles": [{"Arn": "arn:role/eks", "Path": "/aws-service-role/eks.amazonaws.com/"}, {"Arn": "arn:role/node", "Path": "/"}]}]},
            "cloudfront": {"list_distributions": [{"DistributionList": {"Items": [{"ARN": "arn:cf/1"}]}}]},
            "cloudformation": {"list_stacks": [{"StackSummaries": [{"StackId": "s-1", "StackStatus": "CREATE_COMPLETE"}, {"StackId": "s-2", "StackStatus": "DELETE_COMPLETE"}]}]},
            "resourcegroupstaggingapi": {"get_resources": [{"ResourceTagMappingList": [{"ResourceARN": "arn:tagged/1"}]}]},
        }, calls=calls, keys={"arn:key/b": {"KeyManager": "CUSTOMER", "KeyState": "PendingDeletion"}, "arn:key/c": {"KeyManager": "AWS"}}),
            ACCOUNT, clock=at)

        r = snap["resources"]
        self.assertEqual(r["ec2:instance"], ["i-1"])
        self.assertEqual(r["ec2:nat-gateway"], ["nat-1"])
        self.assertEqual(r["ec2:vpc"], ["vpc-1", "vpc-2"])
        self.assertEqual(r["eks:cluster"], ["core"])
        self.assertEqual(r["eks:nodegroup"], ["core/system"])
        self.assertEqual(r["eks:addon"], ["core/vpc-cni"])
        self.assertEqual(r["kms:alias"], ["arn:alias/mine"])
        self.assertEqual(r["cloudfront:distribution"], ["arn:cf/1"])
        self.assertEqual(r["cloudformation:stack"], ["s-1"])
        self.assertEqual(r["tagged:us-east-1"], ["arn:tagged/1"])
        self.assertEqual(snap["draining"], {
            "iam:role arn:role/eks": "a service-linked role",
            "kms:key arn:key/b": "pending deletion",
            "kms:key arn:key/c": "an AWS managed key",
            "secretsmanager:secret arn:secret/b": "scheduled for deletion",
        })
        self.assertEqual(snap["taken_at"], "2026-12-24T12:00:00Z")
        self.assertIn(("describe_snapshots", {"OwnerIds": ["self"]}), calls)
        self.assertIn(("list_policies", {"Scope": "Local"}), calls)
        self.assertIn(("list_secrets", {"IncludePlannedDeletion": True}), calls)
        # Only metadata is asked of Secrets Manager.
        self.assertFalse([op for op, _ in calls if "secret_value" in op])

    def test_a_failed_call_fails_the_snapshot(self):
        with self.assertRaisesRegex(RuntimeError, "AccessDenied: describe_volumes"):
            inventory.snapshot(clients({}, fail="describe_volumes"), ACCOUNT)

    def test_credentials_of_another_account_are_refused(self):
        with self.assertRaisesRegex(RuntimeError, "not 999999999999"):
            inventory.snapshot(clients({}), "999999999999")


def snap(resources, draining=None, taken="2026-12-24T10:00:00Z", account=ACCOUNT):
    kinds = {kind: [] for kind in ("ec2:vpc", "iam:role", "kms:key")}
    kinds.update(resources)
    return {"version": 1, "account": account, "taken_at": taken, "resources": kinds, "draining": draining or {}}


class DiffTest(unittest.TestCase):
    def test_the_same_account_passes(self):
        before = snap({"ec2:vpc": ["vpc-default"]})
        self.assertEqual(inventory.diff(before, snap({"ec2:vpc": ["vpc-default"]})), ([], [], []))

    def test_a_resource_the_run_left_fails(self):
        left, removed, _ = inventory.diff(snap({"ec2:vpc": ["vpc-default"]}), snap({"ec2:vpc": ["vpc-default", "vpc-run"]}))
        self.assertEqual(left, ["ec2:vpc vpc-run"])
        self.assertEqual(removed, [])

    def test_a_pre_existing_resource_the_destroy_removed_fails(self):
        left, removed, _ = inventory.diff(snap({"ec2:vpc": ["vpc-default"]}), snap({}))
        self.assertEqual(removed, ["ec2:vpc vpc-default"])
        self.assertEqual(left, [])

    def test_what_is_on_its_way_out_is_named_and_not_counted(self):
        after = snap({"kms:key": ["arn:key/run"], "iam:role": ["arn:role/slr"]},
                     draining={"kms:key arn:key/run": "pending deletion", "iam:role arn:role/slr": "a service-linked role"})
        left, removed, tolerated = inventory.diff(snap({}), after)
        self.assertEqual((left, removed), ([], []))
        self.assertEqual(tolerated, ["iam:role arn:role/slr (a service-linked role)", "kms:key arn:key/run (pending deletion)"])

    def test_the_tagged_arn_of_what_is_on_its_way_out_is_not_counted(self):
        after = snap({"kms:key": ["arn:key/run"], "tagged:us-east-1": ["arn:key/run"]},
                     draining={"kms:key arn:key/run": "pending deletion"})
        before = snap({"tagged:us-east-1": []})
        left, removed, tolerated = inventory.diff(before, after)
        self.assertEqual((left, removed), ([], []))
        self.assertEqual(tolerated, ["kms:key arn:key/run (pending deletion)", "tagged:us-east-1 arn:key/run (pending deletion)"])

    def test_draining_in_the_first_snapshot_does_not_excuse_the_second(self):
        before = snap({}, draining={"kms:key arn:key/run": "pending deletion"})
        left, _, _ = inventory.diff(before, snap({"kms:key": ["arn:key/run"]}))
        self.assertEqual(left, ["kms:key arn:key/run"])

    def test_snapshots_that_cannot_be_compared_are_refused(self):
        with self.assertRaisesRegex(ValueError, "accounts"):
            inventory.diff(snap({}), snap({}, account="999999999999"))
        other = snap({})
        del other["resources"]["kms:key"]
        with self.assertRaisesRegex(ValueError, "same kinds"):
            inventory.diff(snap({}), other)
        old = snap({})
        old["version"] = 0
        with self.assertRaisesRegex(ValueError, "version"):
            inventory.diff(old, snap({}))


class MainTest(unittest.TestCase):
    def run_main(self, argv, client_for=None):
        out, err = io.StringIO(), io.StringIO()
        code = inventory.main(argv, client_for=client_for, out=out, err=err)
        return code, out.getvalue(), err.getvalue()

    def test_snapshot_then_diff(self):
        with tempfile.TemporaryDirectory() as d:
            before, after = os.path.join(d, "before.json"), os.path.join(d, "after.json")
            vpcs = {"ec2": {"describe_vpcs": [{"Vpcs": [{"VpcId": "vpc-default"}]}]}}
            code, out, _ = self.run_main(["snapshot", "--account", ACCOUNT, "--out", before], clients(vpcs))
            self.assertEqual(code, 0)
            self.assertIn("1 resources of account", out)
            with open(before, encoding="utf-8") as f:
                self.assertEqual(json.load(f)["resources"]["ec2:vpc"], ["vpc-default"])

            vpcs["ec2"]["describe_vpcs"] = [{"Vpcs": [{"VpcId": "vpc-default"}, {"VpcId": "vpc-run"}]}]
            self.run_main(["snapshot", "--account", ACCOUNT, "--out", after], clients(vpcs))
            code, _, err = self.run_main(["diff", before, after])
            self.assertEqual(code, 1)
            self.assertIn("left by the run: ec2:vpc vpc-run", err)

            code, out, _ = self.run_main(["diff", before, before])
            self.assertEqual(code, 0)
            self.assertIn("holds what it held", out)


if __name__ == "__main__":
    unittest.main()
