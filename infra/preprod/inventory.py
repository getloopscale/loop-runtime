#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""The AWS resources of an account, before a preprod install and after its destroy.

    inventory.py snapshot --account <id> --out <file>
    inventory.py diff <before> <after>

`snapshot` lists, read only, every resource the preprod stack can create in the account: the
regional ones in us-east-1 (the only region the account's SCPs allow) and the global ones (IAM,
S3, CloudFront, Route 53). It also lists every tagged ARN the Resource Groups Tagging API
returns, so a service missing from the table below still shows up when it carries a tag. A
call that fails, for example on a denied permission, fails the snapshot: a partial inventory
cannot prove that nothing was left.

`diff` exits 1 when the second snapshot holds a resource the first did not (left by the run)
or lacks one the first held (a pre-existing resource the destroy removed). A resource on its
way out (a KMS key pending deletion, a secret scheduled for deletion) is named but does not
fail, and neither is a role AWS made for one of its services (path /aws-service-role/), which
the first use of a service creates and no destroy removes, nor a key AWS manages for one.

It needs boto3 and credentials that may read the account. It never reads a secret's value.
"""

import argparse
import datetime
import json
import sys

REGION = "us-east-1"
SNAPSHOT_VERSION = 1


def _paged(client, operation, result_key, **kwargs):
    """Every item of a paginated List or Describe call."""
    if client.can_paginate(operation):
        for page in client.get_paginator(operation).paginate(**kwargs):
            yield from page.get(result_key, [])
    else:
        yield from getattr(client, operation)(**kwargs).get(result_key, [])


# (kind, service, region or None for a global service, operation, result key, arguments,
#  the identifier of an item, a filter that keeps an item, and the state that marks it as
#  on its way out, or None). Each identifier is what the service names the resource by.
def _sources():
    return [
        ("ec2:instance", "ec2", REGION, "describe_instances", "Reservations", {},
         None, None, None),
        ("ec2:volume", "ec2", REGION, "describe_volumes", "Volumes", {}, lambda v: v["VolumeId"], None, None),
        ("ec2:network-interface", "ec2", REGION, "describe_network_interfaces", "NetworkInterfaces", {},
         lambda n: n["NetworkInterfaceId"], None, None),
        ("ec2:elastic-ip", "ec2", REGION, "describe_addresses", "Addresses", {}, lambda a: a["AllocationId"], None, None),
        ("ec2:nat-gateway", "ec2", REGION, "describe_nat_gateways", "NatGateways", {},
         lambda n: n["NatGatewayId"], lambda n: n["State"] != "deleted", None),
        ("ec2:vpc", "ec2", REGION, "describe_vpcs", "Vpcs", {}, lambda v: v["VpcId"], None, None),
        ("ec2:subnet", "ec2", REGION, "describe_subnets", "Subnets", {}, lambda s: s["SubnetId"], None, None),
        ("ec2:security-group", "ec2", REGION, "describe_security_groups", "SecurityGroups", {}, lambda g: g["GroupId"], None, None),
        ("ec2:route-table", "ec2", REGION, "describe_route_tables", "RouteTables", {}, lambda r: r["RouteTableId"], None, None),
        ("ec2:internet-gateway", "ec2", REGION, "describe_internet_gateways", "InternetGateways", {},
         lambda g: g["InternetGatewayId"], None, None),
        ("ec2:vpc-endpoint", "ec2", REGION, "describe_vpc_endpoints", "VpcEndpoints", {},
         lambda e: e["VpcEndpointId"], lambda e: e["State"].lower() not in ("deleted", "deleting"), None),
        ("ec2:launch-template", "ec2", REGION, "describe_launch_templates", "LaunchTemplates", {},
         lambda t: t["LaunchTemplateId"], None, None),
        ("ec2:key-pair", "ec2", REGION, "describe_key_pairs", "KeyPairs", {}, lambda k: k["KeyPairId"], None, None),
        ("ec2:snapshot", "ec2", REGION, "describe_snapshots", "Snapshots", {"OwnerIds": ["self"]}, lambda s: s["SnapshotId"], None, None),
        ("ec2:image", "ec2", REGION, "describe_images", "Images", {"Owners": ["self"]}, lambda i: i["ImageId"], None, None),
        ("ec2:flow-log", "ec2", REGION, "describe_flow_logs", "FlowLogs", {}, lambda f: f["FlowLogId"], None, None),
        ("elbv2:load-balancer", "elbv2", REGION, "describe_load_balancers", "LoadBalancers", {}, lambda b: b["LoadBalancerArn"], None, None),
        ("elbv2:target-group", "elbv2", REGION, "describe_target_groups", "TargetGroups", {}, lambda g: g["TargetGroupArn"], None, None),
        ("elb:load-balancer", "elb", REGION, "describe_load_balancers", "LoadBalancerDescriptions", {},
         lambda b: b["LoadBalancerName"], None, None),
        ("eks:cluster", "eks", REGION, "list_clusters", "clusters", {}, lambda c: c, None, None),
        ("autoscaling:group", "autoscaling", REGION, "describe_auto_scaling_groups", "AutoScalingGroups", {},
         lambda g: g["AutoScalingGroupARN"], None, None),
        ("rds:instance", "rds", REGION, "describe_db_instances", "DBInstances", {}, lambda d: d["DBInstanceArn"], None, None),
        ("rds:cluster", "rds", REGION, "describe_db_clusters", "DBClusters", {}, lambda d: d["DBClusterArn"], None, None),
        ("rds:subnet-group", "rds", REGION, "describe_db_subnet_groups", "DBSubnetGroups", {}, lambda g: g["DBSubnetGroupArn"], None, None),
        ("rds:snapshot", "rds", REGION, "describe_db_snapshots", "DBSnapshots", {"SnapshotType": "manual"},
         lambda s: s["DBSnapshotArn"], None, None),
        ("rds:cluster-snapshot", "rds", REGION, "describe_db_cluster_snapshots", "DBClusterSnapshots", {"SnapshotType": "manual"},
         lambda s: s["DBClusterSnapshotArn"], None, None),
        ("elasticache:replication-group", "elasticache", REGION, "describe_replication_groups", "ReplicationGroups", {},
         lambda g: g["ARN"], None, None),
        ("elasticache:cluster", "elasticache", REGION, "describe_cache_clusters", "CacheClusters", {}, lambda c: c["ARN"], None, None),
        ("efs:file-system", "efs", REGION, "describe_file_systems", "FileSystems", {}, lambda f: f["FileSystemArn"], None, None),
        ("kms:key", "kms", REGION, "list_keys", "Keys", {}, lambda k: k["KeyArn"], None, None),
        ("kms:alias", "kms", REGION, "list_aliases", "Aliases", {}, lambda a: a["AliasArn"],
         lambda a: not a["AliasName"].startswith("alias/aws/"), None),
        ("logs:log-group", "logs", REGION, "describe_log_groups", "logGroups", {}, lambda g: g["logGroupName"], None, None),
        ("ecr:repository", "ecr", REGION, "describe_repositories", "repositories", {}, lambda r: r["repositoryArn"], None, None),
        ("secretsmanager:secret", "secretsmanager", REGION, "list_secrets", "SecretList", {"IncludePlannedDeletion": True},
         lambda s: s["ARN"], None, lambda s: "scheduled for deletion" if s.get("DeletedDate") else None),
        ("sqs:queue", "sqs", REGION, "list_queues", "QueueUrls", {}, lambda q: q, None, None),
        ("sns:topic", "sns", REGION, "list_topics", "Topics", {}, lambda t: t["TopicArn"], None, None),
        ("dynamodb:table", "dynamodb", REGION, "list_tables", "TableNames", {}, lambda t: t, None, None),
        ("lambda:function", "lambda", REGION, "list_functions", "Functions", {}, lambda f: f["FunctionArn"], None, None),
        ("cloudwatch:alarm", "cloudwatch", REGION, "describe_alarms", "MetricAlarms", {}, lambda a: a["AlarmArn"], None, None),
        ("events:rule", "events", REGION, "list_rules", "Rules", {}, lambda r: r["Arn"], None, None),
        ("acm:certificate", "acm", REGION, "list_certificates", "CertificateSummaryList", {}, lambda c: c["CertificateArn"], None, None),
        ("ssm:parameter", "ssm", REGION, "describe_parameters", "Parameters", {}, lambda p: p["Name"], None, None),
        ("cloudformation:stack", "cloudformation", REGION, "list_stacks", "StackSummaries", {},
         lambda s: s["StackId"], lambda s: s["StackStatus"] != "DELETE_COMPLETE", None),
        ("iam:role", "iam", None, "list_roles", "Roles", {}, lambda r: r["Arn"], None,
         lambda r: "a service-linked role" if r.get("Path", "").startswith("/aws-service-role/") else None),
        ("iam:policy", "iam", None, "list_policies", "Policies", {"Scope": "Local"}, lambda p: p["Arn"], None, None),
        ("iam:instance-profile", "iam", None, "list_instance_profiles", "InstanceProfiles", {}, lambda p: p["Arn"], None, None),
        ("iam:oidc-provider", "iam", None, "list_open_id_connect_providers", "OpenIDConnectProviderList", {}, lambda p: p["Arn"], None, None),
        ("iam:user", "iam", None, "list_users", "Users", {}, lambda u: u["Arn"], None, None),
        ("s3:bucket", "s3", None, "list_buckets", "Buckets", {}, lambda b: b["Name"], None, None),
        ("cloudfront:distribution", "cloudfront", None, "list_distributions", "DistributionList", {}, None, None, None),
        ("route53:hosted-zone", "route53", None, "list_hosted_zones", "HostedZones", {}, lambda z: z["Id"], None, None),
    ]


def _items(client, kind, operation, result_key, kwargs):
    if kind == "ec2:instance":
        for reservation in _paged(client, operation, result_key, **kwargs):
            yield from reservation.get("Instances", [])
        return
    if kind == "cloudfront:distribution":
        if client.can_paginate(operation):
            pages = client.get_paginator(operation).paginate(**kwargs)
        else:
            pages = [getattr(client, operation)(**kwargs)]
        for page in pages:
            yield from (page.get(result_key) or {}).get("Items", [])
        return
    yield from _paged(client, operation, result_key, **kwargs)


def _identifier(kind, item, pick):
    if kind == "ec2:instance":
        return item["InstanceId"]
    if kind == "cloudfront:distribution":
        return item["ARN"]
    return pick(item)


def _keep(kind, item, keep):
    if kind == "ec2:instance":
        return item["State"]["Name"] not in ("terminated", "shutting-down")
    return keep is None or keep(item)


def _kms_draining(client, arns):
    """The KMS keys of arns pending deletion, with their state."""
    draining = {}
    for arn in arns:
        metadata = client.describe_key(KeyId=arn)["KeyMetadata"]
        if metadata.get("KeyManager") == "AWS":
            draining[arn] = "an AWS managed key"
        elif metadata.get("KeyState") in ("PendingDeletion", "PendingReplicaDeletion"):
            draining[arn] = "pending deletion"
    return draining


def _eks_children(client, clusters):
    """The node groups, Fargate profiles and add-ons of each EKS cluster."""
    children = {"eks:nodegroup": [], "eks:fargate-profile": [], "eks:addon": []}
    for cluster in clusters:
        for kind, operation, key in (("eks:nodegroup", "list_nodegroups", "nodegroups"),
                                     ("eks:fargate-profile", "list_fargate_profiles", "fargateProfileNames"),
                                     ("eks:addon", "list_addons", "addons")):
            children[kind] += [f"{cluster}/{name}" for name in _paged(client, operation, key, clusterName=cluster)]
    return children


def snapshot(client_for, account, clock=None):
    """Every resource of the account. client_for(service, region) is a boto3 client; region is
    None for a global service."""
    identity = client_for("sts", REGION).get_caller_identity()
    if identity["Account"] != account:
        raise RuntimeError(f"the credentials are of account {identity['Account']}, not {account}")
    resources, draining = {}, {}
    for kind, service, region, operation, result_key, kwargs, pick, keep, leaving in _sources():
        client = client_for(service, region)
        ids = []
        for item in _items(client, kind, operation, result_key, kwargs):
            if not _keep(kind, item, keep):
                continue
            ident = _identifier(kind, item, pick)
            ids.append(ident)
            if leaving is not None and (why := leaving(item)):
                draining[f"{kind} {ident}"] = why
        resources[kind] = sorted(set(ids))
    for key, why in _kms_draining(client_for("kms", REGION), resources["kms:key"]).items():
        draining[f"kms:key {key}"] = why
    resources.update({k: sorted(v) for k, v in _eks_children(client_for("eks", REGION), resources["eks:cluster"]).items()})
    tagging = client_for("resourcegroupstaggingapi", REGION)
    resources["tagged:us-east-1"] = sorted({r["ResourceARN"] for r in _paged(tagging, "get_resources", "ResourceTagMappingList")})
    now = (clock or (lambda: datetime.datetime.now(datetime.timezone.utc)))()
    return {
        "version": SNAPSHOT_VERSION,
        "account": account,
        "region": REGION,
        "taken_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "resources": resources,
        "draining": dict(sorted(draining.items())),
    }


def diff(before, after):
    """What the run left and what it removed, as two lists of "kind id", and what of the left
    is on its way out and does not count."""
    for name, snap in (("the first", before), ("the second", after)):
        if snap.get("version") != SNAPSHOT_VERSION:
            raise ValueError(f"{name} snapshot is not of version {SNAPSHOT_VERSION}")
    if before["account"] != after["account"]:
        raise ValueError(f"the snapshots are of accounts {before['account']} and {after['account']}")
    missing = sorted(set(before["resources"]) ^ set(after["resources"]))
    if missing:
        raise ValueError(f"the snapshots do not list the same kinds of resource: {', '.join(missing)}")
    draining = after.get("draining", {})
    # The Tagging API lists a resource by its ARN as well, so an ARN that is on its way out
    # under its own kind is on its way out there too.
    draining_arns = {key.split(" ", 1)[1]: why for key, why in draining.items()}
    left, removed, tolerated = [], [], []
    for kind in sorted(before["resources"]):
        was, now = set(before["resources"][kind]), set(after["resources"][kind])
        for ident in sorted(now - was):
            key = f"{kind} {ident}"
            why = draining.get(key) or (draining_arns.get(ident) if kind.startswith("tagged:") else None)
            if why:
                tolerated.append(f"{key} ({why})")
            else:
                left.append(key)
        removed += [f"{kind} {ident}" for ident in sorted(was - now)]
    return left, removed, tolerated


def _boto3_clients():
    import boto3  # only where AWS is read; the tests pass clients of their own

    session = boto3.session.Session()
    cache = {}

    def client_for(service, region):
        key = (service, region or REGION)
        if key not in cache:
            cache[key] = session.client(service, region_name=region or REGION)
        return cache[key]

    return client_for


def main(argv=None, client_for=None, out=sys.stdout, err=sys.stderr):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    snap = sub.add_parser("snapshot")
    snap.add_argument("--account", required=True)
    snap.add_argument("--out", required=True)
    cmp = sub.add_parser("diff")
    cmp.add_argument("before")
    cmp.add_argument("after")
    args = parser.parse_args(argv)

    if args.command == "snapshot":
        taken = snapshot(client_for or _boto3_clients(), args.account)
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump(taken, f, indent=2, sort_keys=True)
            f.write("\n")
        count = sum(len(v) for v in taken["resources"].values())
        print(f"inventory: {count} resources of account {args.account} in {args.out}", file=out)
        return 0

    with open(args.before, encoding="utf-8") as f:
        before = json.load(f)
    with open(args.after, encoding="utf-8") as f:
        after = json.load(f)
    left, removed, tolerated = diff(before, after)
    for line in tolerated:
        print(f"on its way out, not counted: {line}", file=out)
    for line in left:
        print(f"left by the run: {line}", file=err)
    for line in removed:
        print(f"removed, though it was there before the install: {line}", file=err)
    if left or removed:
        print(f"inventory: {len(left)} resources left and {len(removed)} pre-existing resources removed", file=err)
        return 1
    print(f"inventory: the account holds what it held at {before['taken_at']}", file=out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
