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
# The operations boto3 has no paginator for, by service, called by name.
UNPAGINATED = {("ec2", "describe_key_pairs"), ("ec2", "describe_addresses"), ("iam", "list_open_id_connect_providers"),
               ("route53", "get_hosted_zone"), ("cloudfront", "list_functions"), ("ec2", "get_subnet_cidr_reservations"),
               ("secretsmanager", "describe_secret"), ("events", "list_event_buses")}


class NotFound(Exception):
    """A botocore ClientError for a resource that is gone."""
    response = {"Error": {"Code": "ResourceNotFoundException"}}


class FakeClient:
    """Answers each operation with its pages, or with what a function of the arguments returns; an
    operation it does not know answers no items. Every call is recorded with its arguments."""

    def __init__(self, service, pages, calls, fail):
        self.service, self.pages, self.calls, self.fail = service, pages, calls, fail

    def _answer(self, operation, kwargs):
        self.calls.append((self.service, operation, kwargs))
        if operation == self.fail:
            raise RuntimeError(f"AccessDenied: {operation}")
        answer = self.pages.get(operation, [{}])
        return answer(kwargs) if callable(answer) else answer

    def can_paginate(self, operation):
        return (self.service, operation) not in UNPAGINATED

    def get_paginator(self, operation):
        client = self

        class Paginator:
            def paginate(self, **kwargs):
                return client._answer(operation, kwargs)

        return Paginator()

    def get_caller_identity(self):
        return {"Account": ACCOUNT}

    def __getattr__(self, operation):
        if operation.startswith("_"):
            raise AttributeError(operation)

        def call(**kwargs):
            pages = self._answer(operation, kwargs)
            return pages[0] if isinstance(pages, list) else pages

        return call


def clients(by_service, calls=None, fail=None):
    calls = [] if calls is None else calls
    made = {}

    def client_for(service, region):
        if service not in made:
            made[service] = FakeClient(service, by_service.get(service, {}), calls, fail if service != "sts" else None)
        return made[service]

    return client_for


def at():
    return datetime.datetime(2026, 12, 24, 12, 0, tzinfo=datetime.timezone.utc)


def take(by_service, calls=None):
    return inventory.snapshot(clients(by_service, calls), ACCOUNT, clock=at)


def key_metadata(kw):
    return {"KeyMetadata": {
        "arn:key/b": {"KeyManager": "CUSTOMER", "KeyState": "PendingDeletion"},
        "arn:key/c": {"KeyManager": "AWS", "KeyState": "Enabled"},
        "arn:key/d": {"KeyManager": "CUSTOMER", "KeyState": "PendingReplicaDeletion"},
    }.get(kw["KeyId"], {"KeyManager": "CUSTOMER", "KeyState": "Enabled"})}


def functions(kw):
    if kw.get("Marker") == "m":
        return {"FunctionList": {"Items": [{"FunctionMetadata": {"FunctionARN": "arn:fn/2"}}]}}
    return {"FunctionList": {"Items": [{"FunctionMetadata": {"FunctionARN": "arn:fn/1"}}], "NextMarker": "m"}}


DB_ALIAS = {"DNSName": "original.elb.amazonaws.com.", "HostedZoneId": "Z1", "EvaluateTargetHealth": False}


def records(kw):
    if kw["HostedZoneId"] == "/hostedzone/ZPRIV":
        return [{"ResourceRecordSets": [{"Name": "db.example.", "Type": "A", "AliasTarget": DB_ALIAS},
                                        {"Name": "w.example.", "Type": "A", "SetIdentifier": "blue", "TTL": 60, "ResourceRecords": [{"Value": "10.0.0.1"}]}]}]
    return [{"ResourceRecordSets": [{"Name": "example.", "Type": "NS", "TTL": 172800, "ResourceRecords": [{"Value": "ns-1."}]}]}]


def secret(kw):
    if kw["SecretId"] == "arn:secret/gone":
        raise NotFound(kw["SecretId"])
    return {"ARN": kw["SecretId"], **({"DeletedDate": "2026-12-24"} if kw["SecretId"] == "arn:secret/b" else {})}


def rules(kw):
    return [{"Rules": [{"Arn": f"arn:rule/{kw.get('EventBusName', 'none')}/r"}]}]


ACCOUNT_PAGES = {
    "ec2": {
        "describe_instances": [{"Reservations": [{"Instances": [
            {"InstanceId": "i-1", "State": {"Name": "running"}},
            {"InstanceId": "i-2", "State": {"Name": "terminated"}},
        ]}]}],
        "describe_nat_gateways": [{"NatGateways": [{"NatGatewayId": "nat-1", "State": "available"}, {"NatGatewayId": "nat-2", "State": "deleted"}]}],
        "describe_vpcs": [{"Vpcs": [{"VpcId": "vpc-2"}]}, {"Vpcs": [{"VpcId": "vpc-1"}]}],
        "describe_key_pairs": [{"KeyPairs": [{"KeyPairId": "key-1"}]}],
        "describe_subnets": [{"Subnets": [{"SubnetId": "subnet-1"}]}],
        "get_subnet_cidr_reservations": lambda kw: (
            {"SubnetIpv4CidrReservations": [{"SubnetCidrReservationId": "scr-2", "Cidr": "10.0.0.16/28"}], "SubnetIpv6CidrReservations": []}
            if kw.get("NextToken") == "p2" else
            {"SubnetIpv4CidrReservations": [{"SubnetCidrReservationId": "scr-1", "Cidr": "10.0.0.0/28"}], "SubnetIpv6CidrReservations": [],
             "NextToken": "p2"}),
        "describe_security_group_rules": [{"SecurityGroupRules": [{"SecurityGroupRuleId": "sgr-1", "GroupId": "sg-1", "IsEgress": False,
                                                                   "IpProtocol": "tcp", "FromPort": 5432, "ToPort": 5432, "CidrIpv4": "10.0.0.0/16"}]}],
        "describe_network_acls": [{"NetworkAcls": [{"NetworkAclId": "acl-1"}]}],
        "describe_fleets": [{"Fleets": [{"FleetId": "fleet-live", "FleetState": "active"},
                                        {"FleetId": "fleet-old", "FleetState": "deleted"}]}],
    },
    "rolesanywhere": {
        "list_profiles": [{"profiles": [{"profileArn": "arn:aws:rolesanywhere:us-east-1:111122223333:profile/p-1"}]}],
        "list_trust_anchors": [{"trustAnchors": [{"trustAnchorArn": "arn:aws:rolesanywhere:us-east-1:111122223333:trust-anchor/t-1"}]}],
    },
    "eks": {
        "list_clusters": [{"clusters": ["core"]}],
        "list_nodegroups": [{"nodegroups": ["system"]}],
        "list_addons": [{"addons": ["vpc-cni"]}],
    },
    "kms": {
        "list_keys": [{"Keys": [{"KeyArn": "arn:key/a"}, {"KeyArn": "arn:key/b"}, {"KeyArn": "arn:key/c"}, {"KeyArn": "arn:key/d"}]}],
        "list_aliases": [{"Aliases": [{"AliasArn": "arn:alias/aws/ebs", "AliasName": "alias/aws/ebs"},
                                      {"AliasArn": "arn:alias/mine", "AliasName": "alias/mine", "TargetKeyId": "key-a"}]}],
        "describe_key": key_metadata,
    },
    # The list lags: it still names arn:secret/gone, and not yet arn:secret/new, which the Tagging
    # API names. DescribeSecret answers for each.
    "secretsmanager": {"list_secrets": [{"SecretList": [{"ARN": "arn:secret/a"}, {"ARN": "arn:secret/b", "DeletedDate": "2026-12-24"},
                                                        {"ARN": "arn:secret/gone"}]}],
                       "describe_secret": secret},
    "logs": {"describe_log_groups": [{"logGroups": [{"logGroupName": "/aws/eks/core/cluster", "creationTime": 1766570000000}]}]},
    "ecr": {"describe_repositories": [{"repositories": [{"repositoryArn": "arn:ecr/r", "createdAt": datetime.datetime(2026, 12, 1, tzinfo=datetime.timezone.utc)}]}]},
    # Without a paginator: the second bus is on the page NextToken names.
    "events": {"list_event_buses": lambda kw: {"EventBuses": [{"Name": "custom"}]} if kw.get("NextToken") == "p2"
               else {"EventBuses": [{"Name": "default"}], "NextToken": "p2"},
               "list_rules": rules},
    "iam": {"list_roles": [{"Roles": [
        {"Arn": "arn:role/eks", "RoleId": "AROA1", "Path": "/aws-service-role/eks.amazonaws.com/"},
        {"Arn": "arn:role/node", "RoleId": "AROA2", "Path": "/"},
    ]}]},
    "rds": {
        "describe_db_instances": [{"DBInstances": [{"DBInstanceArn": "arn:db/x", "DbiResourceId": "db-ABC"}]}],
        "describe_db_parameter_groups": [{"DBParameterGroups": [{"DBParameterGroupArn": "arn:rds-pg/default", "DBParameterGroupName": "default.postgres17"},
                                                                {"DBParameterGroupArn": "arn:rds-pg/mine", "DBParameterGroupName": "loop-runtime"}]}],
        "describe_db_cluster_parameter_groups": [{"DBClusterParameterGroups": [
            {"DBClusterParameterGroupArn": "arn:rds-cpg/default", "DBClusterParameterGroupName": "default.aurora-postgresql17"}]}],
    },
    "cloudfront": {
        "list_distributions": [{"DistributionList": {"Items": [{"ARN": "arn:cf/1"}]}}],
        "list_functions": functions,
        "list_key_value_stores": [{"KeyValueStoreList": {"Items": [{"ARN": "arn:kvs/1"}]}}],
    },
    "cloudformation": {"list_stacks": [{"StackSummaries": [{"StackId": "s-1", "StackStatus": "CREATE_COMPLETE"}, {"StackId": "s-2", "StackStatus": "DELETE_COMPLETE"}]}]},
    "elasticache": {"describe_cache_parameter_groups": [{"CacheParameterGroups": [
        {"ARN": "arn:pg/default", "CacheParameterGroupName": "default.valkey8"},
        {"ARN": "arn:pg/mine", "CacheParameterGroupName": "loop-runtime-preprod"},
    ]}]},
    "scheduler": {
        "list_schedules": [{"Schedules": [{"GroupName": "loopscale-preprod", "Name": "cost-guard", "CreationDate": "2026-12-24T09:00:00Z"}]}],
        "list_schedule_groups": [{"ScheduleGroups": [{"Name": "default"}, {"Name": "loopscale-preprod"}]}],
    },
    "route53": {
        "list_hosted_zones": [{"HostedZones": [
            {"Id": "/hostedzone/ZPRIV", "Config": {"PrivateZone": True}},
            {"Id": "/hostedzone/ZPUB", "Config": {"PrivateZone": False}},
        ]}],
        "list_resource_record_sets": records,
        "get_hosted_zone": [{"VPCs": [{"VPCRegion": "us-east-1", "VPCId": "vpc-1"}]}],
    },
    "budgets": {"describe_budgets": [{"Budgets": [{"BudgetName": "loopscale-preprod-daily"}]}]},
    "cloudwatch": {"describe_alarms": [{"MetricAlarms": [{"AlarmArn": "arn:alarm/m"}], "CompositeAlarms": [{"AlarmArn": "arn:alarm/c"}]}]},
    "resourcegroupstaggingapi": {"get_resources": lambda kw: tagged_pages(kw)},
}

TAGGED = [{"ResourceTagMappingList": [
        # Gone, and still in the Tagging API: a fleet Karpenter created for one launch, a pod of a
        # deleted cluster and an ended session. Their own kinds, or their parent's, answer.
        {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:fleet/fleet-gone"},
        {"ResourceARN": "arn:aws:eks:us-east-1:111122223333:pod/gone-cluster/kube-system/aws-node-1/uid"},
        {"ResourceARN": "arn:aws:ssm:us-east-1:111122223333:session/runner-abc"},
        {"ResourceARN": "arn:aws:rolesanywhere:us-east-1:111122223333:profile/p-1"},
        # Deleted, and still in the Tagging API: ec2:instance answers for it.
        {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:instance/i-2"},
        {"ResourceARN": "arn:aws:sns:us-east-1:111122223333:topic"},
        # Deleted by the teardown, and still in the Tagging API: their own kinds answer.
        {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:network-acl/acl-9"},
        {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:security-group-rule/sgr-9"},
        {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:subnet-cidr-reservation/scr-9"},
        {"ResourceARN": "arn:aws:secretsmanager:us-east-1:111122223333:secret:arn:secret/new"},
    ]}]


def tagged_pages(kw):
    """The Tagging API's pages, by the resource types asked for."""
    wanted = kw.get("ResourceTypeFilters")
    if not wanted:
        return TAGGED
    return [{"ResourceTagMappingList": [m for p in TAGGED for m in p["ResourceTagMappingList"]
                                        if any(m["ResourceARN"].split(":")[2] == t.split(":")[0] for t in wanted)]}]


class SnapshotTest(unittest.TestCase):
    def test_lists_each_kind_and_leaves_out_what_is_gone(self):
        calls = []
        r = take(ACCOUNT_PAGES, calls)["resources"]
        self.assertEqual(r["ec2:instance"], ["i-1"])
        self.assertEqual(r["ec2:nat-gateway"], ["nat-1"])
        self.assertEqual(r["ec2:vpc"], ["vpc-1", "vpc-2"])
        self.assertEqual(r["ec2:key-pair"], ["key-1"])
        self.assertEqual(r["eks:nodegroup"], ["core/system"])
        self.assertEqual(r["eks:addon"], ["core/vpc-cni"])
        self.assertEqual(r["kms:alias"], ["arn:alias/mine#key-a"])
        self.assertEqual(r["logs:log-group"], ["/aws/eks/core/cluster#1766570000000"])
        self.assertEqual(r["ecr:repository"], ["arn:ecr/r#2026-12-01 00:00:00+00:00"])
        self.assertEqual(r["rds:parameter-group"], ["arn:rds-pg/mine"])
        self.assertEqual(r["rds:cluster-parameter-group"], [])
        self.assertEqual(r["ec2:subnet-cidr-reservation"], ["subnet-1/scr-1 10.0.0.0/28", "subnet-1/scr-2 10.0.0.16/28"])
        self.assertEqual(r["ec2:network-acl"], ["acl-1"])
        self.assertEqual(len(r["ec2:security-group-rule"]), 1)
        self.assertTrue(r["ec2:security-group-rule"][0].startswith("sg-1/sgr-1#"), r["ec2:security-group-rule"])
        self.assertEqual(r["events:rule"], ["arn:rule/custom/r", "arn:rule/default/r"])
        self.assertEqual(r["secretsmanager:secret"], ["arn:aws:secretsmanager:us-east-1:111122223333:secret:arn:secret/new", "arn:secret/a", "arn:secret/b"])
        self.assertEqual(r["iam:role"], ["arn:role/eks#AROA1", "arn:role/node#AROA2"])
        self.assertEqual(r["rds:instance"], ["arn:db/x#db-ABC"])
        self.assertEqual(r["cloudfront:distribution"], ["arn:cf/1"])
        self.assertEqual(r["cloudfront:function"], ["arn:fn/1", "arn:fn/2"])
        self.assertEqual(r["cloudfront:key-value-store"], ["arn:kvs/1"])
        self.assertEqual(r["cloudformation:stack"], ["s-1"])
        self.assertEqual(r["elasticache:parameter-group"], ["arn:pg/mine"])
        self.assertEqual(r["scheduler:schedule"], ["loopscale-preprod/cost-guard#2026-12-24T09:00:00Z"])
        self.assertEqual(r["scheduler:schedule-group"], ["loopscale-preprod"])
        self.assertEqual([i.split("#")[0] for i in r["route53:record"]],
                         ["/hostedzone/ZPRIV db.example. A", "/hostedzone/ZPRIV w.example. A blue", "/hostedzone/ZPUB example. NS"])
        self.assertEqual(r["route53:vpc-association"], ["/hostedzone/ZPRIV us-east-1 vpc-1"])
        self.assertEqual(r["budgets:budget"], ["loopscale-preprod-daily"])
        self.assertEqual(r["cloudwatch:alarm"], ["arn:alarm/c", "arn:alarm/m"])
        self.assertEqual(r["ec2:fleet"], ["fleet-live"])
        self.assertEqual(r["rolesanywhere:profile"], ["arn:aws:rolesanywhere:us-east-1:111122223333:profile/p-1"])
        self.assertEqual(r["rolesanywhere:trust-anchor"], ["arn:aws:rolesanywhere:us-east-1:111122223333:trust-anchor/t-1"])
        # Every tagged ARN is answered for by a kind; none is kept as it came from the Tagging API.
        self.assertNotIn("tagged:us-east-1", r)
        self.assertFalse([i for ids in r.values() for i in ids if "fleet-gone" in i or ":pod/" in i or ":session/" in i], r)

    def test_names_what_is_on_its_way_out_and_what_aws_owns(self):
        self.assertEqual(take(ACCOUNT_PAGES)["states"], {
            "iam:role arn:role/eks#AROA1": {"state": "exempt", "why": "a service-linked role"},
            "kms:key arn:key/b": {"state": "draining", "why": "pending deletion"},
            "kms:key arn:key/c": {"state": "exempt", "why": "an AWS managed key"},
            # arn:key/d waits in PendingReplicaDeletion for as long as its replicas live.
            "kms:key arn:key/d": {"state": "awaiting-replicas", "why": "pending deletion of its replicas"},
            "secretsmanager:secret arn:secret/b": {"state": "draining", "why": "scheduled for deletion"},
        })

    def test_asks_each_service_for_everything_it_holds(self):
        calls = []
        snap = take(ACCOUNT_PAGES, calls)
        self.assertEqual(snap["taken_at"], "2026-12-24T12:00:00Z")
        asked = {(service, op): kw for service, op, kw in calls}
        self.assertEqual(asked[("ec2", "describe_snapshots")], {"OwnerIds": ["self"]})
        # Automated snapshots, disabled images and rules on every bus are resources too.
        self.assertEqual(asked[("ec2", "describe_images")], {"Owners": ["self"], "IncludeDisabled": True})
        self.assertEqual(asked[("rds", "describe_db_snapshots")], {})
        self.assertEqual(asked[("rds", "describe_db_cluster_snapshots")], {})
        self.assertIn(("events", "list_rules", {"EventBusName": "custom"}), calls)
        self.assertIn(("ec2", "get_subnet_cidr_reservations", {"SubnetId": "subnet-1"}), calls)
        self.assertEqual(asked[("iam", "list_policies")], {"Scope": "Local"})
        self.assertEqual(asked[("secretsmanager", "list_secrets")], {"IncludePlannedDeletion": True})
        self.assertEqual(asked[("sqs", "list_queues")], {"MaxResults": 1000})
        self.assertEqual(asked[("acm", "list_certificates")]["Includes"]["keyTypes"], inventory.ACM_KEY_TYPES)
        self.assertEqual(set(asked[("cloudwatch", "describe_alarms")]["AlarmTypes"]), {"MetricAlarm", "CompositeAlarm", "LogAlarm"})
        self.assertEqual(asked[("budgets", "describe_budgets")], {"AccountId": ACCOUNT})
        self.assertIn(("route53", "get_hosted_zone", {"Id": "/hostedzone/ZPRIV"}), calls)
        self.assertNotIn(("route53", "get_hosted_zone", {"Id": "/hostedzone/ZPUB"}), calls)
        # Only metadata is asked of Secrets Manager.
        self.assertFalse([op for _, op, _ in calls if "secret_value" in op])

    def test_a_record_pointed_elsewhere_is_another_record(self):
        before = take(ACCOUNT_PAGES)["resources"]["route53:record"]
        DB_ALIAS["DNSName"] = "replacement.elb.amazonaws.com."
        try:
            after = take(ACCOUNT_PAGES)["resources"]["route53:record"]
        finally:
            DB_ALIAS["DNSName"] = "original.elb.amazonaws.com."
        self.assertEqual(len(set(before) ^ set(after)), 2, (before, after))

    def test_the_order_of_a_records_values_does_not_count(self):
        def record(values):
            return {"route53": {"list_hosted_zones": [{"HostedZones": [{"Id": "/hostedzone/Z", "Config": {"PrivateZone": False}}]}],
                                "list_resource_record_sets": [{"ResourceRecordSets": [
                                    {"Name": "a.example.", "Type": "A", "TTL": 60, "ResourceRecords": [{"Value": v} for v in values]}]}]}}
        self.assertEqual(take(record(["10.0.0.1", "10.0.0.2"]))["resources"]["route53:record"],
                         take(record(["10.0.0.2", "10.0.0.1"]))["resources"]["route53:record"])

    def test_the_tagging_api_is_read_once_for_secrets_and_the_rest(self):
        calls = []
        take(ACCOUNT_PAGES, calls)
        self.assertEqual(len([op for service, op, _ in calls if op == "get_resources"]), 1, calls)

    def test_a_failed_describe_secret_fails_the_snapshot(self):
        pages = dict(ACCOUNT_PAGES)
        pages["secretsmanager"] = {"list_secrets": [{"SecretList": [{"ARN": "arn:secret/a"}]}], "describe_secret": lambda kw: (_ for _ in ()).throw(RuntimeError("AccessDenied: describe_secret"))}
        with self.assertRaisesRegex(RuntimeError, "AccessDenied: describe_secret"):
            take(pages)

    def test_a_tagged_arn_of_a_type_no_kind_confirms_fails_the_snapshot(self):
        pages = dict(ACCOUNT_PAGES)
        unknown = [{"ResourceTagMappingList": [
            {"ResourceARN": "arn:aws:apigateway:us-east-1::/restapis/abc"},
            {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:transit-gateway/tgw-1"},
            {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:transit-gateway/tgw-2"},
            {"ResourceARN": "arn:aws:ec2:us-east-1:111122223333:fleet/fleet-gone"},
        ]}]
        pages["resourcegroupstaggingapi"] = {"get_resources": unknown}
        with self.assertRaises(RuntimeError) as raised:
            take(pages)
        message = str(raised.exception)
        self.assertIn("apigateway:/restapis (1, e.g. arn:aws:apigateway:us-east-1::/restapis/abc)", message)
        self.assertIn("ec2:transit-gateway (2, e.g. arn:aws:ec2:us-east-1:111122223333:transit-gateway/tgw-1)", message)
        self.assertNotIn("fleet", message)

    def test_a_failed_call_fails_the_snapshot(self):
        with self.assertRaisesRegex(RuntimeError, "AccessDenied: describe_volumes"):
            inventory.snapshot(clients({}, fail="describe_volumes"), ACCOUNT)

    def test_credentials_of_another_account_are_refused(self):
        with self.assertRaisesRegex(RuntimeError, "not 999999999999"):
            inventory.snapshot(clients({}), "999999999999")


def snap(resources, states=None, taken="2026-12-24T10:00:00Z", account=ACCOUNT):
    kinds = {kind: [] for kind in ("ec2:vpc", "iam:role", "kms:key")}
    kinds.update(resources)
    return {"version": 3, "account": account, "taken_at": taken, "resources": kinds,
            "states": {k: {"state": s, "why": w} for k, (s, w) in (states or {}).items()}}


PENDING = ("draining", "pending deletion")
REPLICAS = ("awaiting-replicas", "pending deletion of its replicas")


class DiffTest(unittest.TestCase):
    def test_the_same_account_passes(self):
        self.assertEqual(inventory.diff(snap({"ec2:vpc": ["vpc-default"]}), snap({"ec2:vpc": ["vpc-default"]})), ([], [], []))

    def test_a_resource_the_run_left_fails(self):
        left, removed, _ = inventory.diff(snap({"ec2:vpc": ["vpc-default"]}), snap({"ec2:vpc": ["vpc-default", "vpc-run"]}))
        self.assertEqual((left, removed), (["ec2:vpc vpc-run"], []))

    def test_a_pre_existing_resource_the_destroy_removed_fails(self):
        left, removed, _ = inventory.diff(snap({"ec2:vpc": ["vpc-default"]}), snap({}))
        self.assertEqual((left, removed), ([], ["ec2:vpc vpc-default"]))

    def test_a_pre_existing_resource_scheduled_for_deletion_fails(self):
        before = snap({"kms:key": ["arn:key/original"]})
        after = snap({"kms:key": ["arn:key/original"]}, {"kms:key arn:key/original": PENDING})
        self.assertEqual(inventory.diff(before, after)[1], ["kms:key arn:key/original (pending deletion since the install)"])

    def test_a_deletion_cancelled_during_the_run_fails(self):
        before = snap({"kms:key": ["arn:key/old"]}, {"kms:key arn:key/old": PENDING})
        self.assertEqual(inventory.diff(before, snap({"kms:key": ["arn:key/old"]}))[0], ["kms:key arn:key/old (its deletion was cancelled)"])

    def test_a_pre_existing_key_set_to_wait_for_its_replicas_fails(self):
        before = snap({"kms:key": ["arn:key/p"]})
        after = snap({"kms:key": ["arn:key/p"]}, {"kms:key arn:key/p": REPLICAS})
        self.assertEqual(inventory.diff(before, after)[1], ["kms:key arn:key/p (pending deletion of its replicas since the install)"])
        self.assertEqual(inventory.diff(after, before)[0], ["kms:key arn:key/p (its deletion was cancelled)"])
        self.assertEqual(inventory.diff(snap({}), after)[0], ["kms:key arn:key/p"])

    def test_a_key_set_back_to_wait_for_replicas_fails(self):
        before = snap({"kms:key": ["arn:key/p"]}, {"kms:key arn:key/p": PENDING})
        after = snap({"kms:key": ["arn:key/p"]}, {"kms:key arn:key/p": REPLICAS})
        self.assertEqual(inventory.diff(before, after)[0], ["kms:key arn:key/p (its deletion now waits for its replicas)"])

    def test_a_key_that_waited_for_its_replicas_may_go_on_with_its_deletion(self):
        before = snap({"kms:key": ["arn:key/p"]}, {"kms:key arn:key/p": REPLICAS})
        after = snap({"kms:key": ["arn:key/p"]}, {"kms:key arn:key/p": PENDING})
        self.assertEqual(inventory.diff(before, after)[:2], ([], []))
        self.assertEqual(inventory.diff(before, snap({}))[:2], ([], []))

    def test_a_role_replaced_under_the_same_name_fails(self):
        left, removed, _ = inventory.diff(snap({"iam:role": ["arn:role/db#OLD"]}), snap({"iam:role": ["arn:role/db#NEW"]}))
        self.assertEqual((left, removed), (["iam:role arn:role/db#NEW"], ["iam:role arn:role/db#OLD"]))

    def test_a_new_resource_on_its_way_out_is_named_and_not_counted(self):
        after = snap({"kms:key": ["arn:key/run"]}, {"kms:key arn:key/run": PENDING})
        self.assertEqual(inventory.diff(snap({}), after), ([], [], ["kms:key arn:key/run (pending deletion)"]))

    def test_an_earlier_deletion_that_finished_is_not_counted(self):
        before = snap({"kms:key": ["arn:key/old"]}, {"kms:key arn:key/old": PENDING})
        self.assertEqual(inventory.diff(before, snap({})), ([], [], ["kms:key arn:key/old (its deletion finished)"]))

    def test_exempt_resources_never_count(self):
        slr = {"iam:role arn:role/slr#X": ("exempt", "a service-linked role")}
        self.assertEqual(inventory.diff(snap({}), snap({"iam:role": ["arn:role/slr#X"]}, slr)),
                         ([], [], ["iam:role arn:role/slr#X (a service-linked role)"]))
        self.assertEqual(inventory.diff(snap({"iam:role": ["arn:role/slr#X"]}, slr), snap({})),
                         ([], [], ["iam:role arn:role/slr#X (a service-linked role)"]))

    def test_draining_in_the_first_snapshot_does_not_excuse_a_live_resource_in_the_second(self):
        before = snap({}, {"kms:key arn:key/run": PENDING})
        self.assertEqual(inventory.diff(before, snap({"kms:key": ["arn:key/run"]}))[0], ["kms:key arn:key/run"])

    def test_snapshots_that_cannot_be_compared_are_refused(self):
        with self.assertRaisesRegex(ValueError, "accounts"):
            inventory.diff(snap({}), snap({}, account="999999999999"))
        other = snap({})
        del other["resources"]["kms:key"]
        with self.assertRaisesRegex(ValueError, "same kinds"):
            inventory.diff(snap({}), other)
        old = snap({})
        old["version"] = 1
        with self.assertRaisesRegex(ValueError, "version"):
            inventory.diff(old, snap({}))


class TaggedTest(unittest.TestCase):
    def test_only_types_no_kind_lists_stay_in_the_tagged_list(self):
        listed = [
            "arn:aws:ec2:us-east-1:111122223333:instance/i-1",
            "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/x/1",
            "arn:aws:autoscaling:us-east-1:111122223333:autoScalingGroup:uuid:autoScalingGroupName/g",
            "arn:aws:logs:us-east-1:111122223333:log-group:/aws/eks/x",
            "arn:aws:sns:us-east-1:111122223333:topic",
            "arn:aws:s3:::bucket",
            "arn:aws:kms:us-east-1:111122223333:key/k",
            "arn:aws:scheduler:us-east-1:111122223333:schedule-group/loopscale-preprod",
            "arn:aws:ec2:us-east-1:111122223333:network-acl/acl-1",
            "arn:aws:ec2:us-east-1:111122223333:security-group-rule/sgr-1",
            "arn:aws:rds:us-east-1:111122223333:pg:loop-runtime",
            "arn:aws:rds:us-east-1:111122223333:cluster-pg:loop-runtime",
            "arn:aws:ec2:us-east-1:111122223333:fleet/fleet-1",
            "arn:aws:rolesanywhere:us-east-1:111122223333:profile/p-1",
            "arn:aws:rolesanywhere:us-east-1:111122223333:trust-anchor/t-1",
            # Answered for by their parent: a pod lives in a cluster, a session in its instance.
            "arn:aws:eks:us-east-1:111122223333:pod/core/ns/pod-1/uid",
            "arn:aws:ssm:us-east-1:111122223333:session/user-abc",
        ]
        for arn in listed:
            self.assertTrue(inventory._listed_by_a_kind(arn), arn)
        for arn in ("arn:aws:apigateway:us-east-1::/restapis/abc", "arn:aws:ec2:us-east-1:111122223333:transit-gateway/tgw-1",
                    "arn:aws:wafv2:us-east-1:111122223333:regional/webacl/x/1"):
            self.assertFalse(inventory._listed_by_a_kind(arn), arn)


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
