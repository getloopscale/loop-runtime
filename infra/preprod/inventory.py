#!/usr/bin/env python3
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
"""The AWS resources of an account, before a preprod install and after its destroy.

    inventory.py snapshot --account <id> --out <file>
    inventory.py diff <before> <after>

`snapshot` lists, read only, every resource the preprod stack and its pipelines can create in
the account: the regional ones in us-east-1 (the only region the account's SCPs allow) and the
global ones (IAM, S3, CloudFront, Route 53, Budgets). It also reads every ARN the Resource Groups
Tagging API returns. That API keeps the ARN of a deleted resource for days, so an ARN counts only
through the kind that lists its type, or its parent's; an ARN of a type no kind confirms fails the
snapshot, with the type in the error, until a kind for it is added. A call that fails, for example
on a denied permission, fails the snapshot too: a partial inventory cannot prove that nothing was
left.

Each resource has a state. It is live, draining (a KMS key pending deletion, a secret scheduled
for deletion: AWS deletes it later by itself), awaiting replicas (a KMS primary key scheduled for
deletion, which starts draining once its replicas are gone) or exempt (a role AWS made for one of its
services, a key AWS manages: AWS creates them on first use and no destroy removes them). An
identifier holds the resource's immutable id where its service has one (an IAM role's RoleId, an
RDS instance's DbiResourceId), or its creation time, or a digest of what it holds (a DNS record's
values, a security group rule, the key an alias points at), so a resource replaced or changed
under the same name counts as a change.

`diff` exits 1 when the second snapshot holds a live resource the first did not (left by the
run), lacks a live resource the first held, holds as scheduled for deletion a resource the first held as live
(both removed by the run), or holds as live one the first held as scheduled (its deletion was
cancelled). A new draining resource is named and does not fail, and neither does a draining
resource that is gone; exempt resources are named and never fail.

It needs boto3 and credentials that may read the account. It never reads a secret's value.
"""

import argparse
import datetime
import hashlib
import json
import sys

REGION = "us-east-1"
SNAPSHOT_VERSION = 3
LIVE, DRAINING, EXEMPT = "live", "draining", "exempt"
# A KMS primary key scheduled for deletion waits here for its replicas, then starts draining.
AWAITING_REPLICAS = "awaiting-replicas"
SCHEDULED = (DRAINING, AWAITING_REPLICAS)

# ACM lists RSA 2048 certificates alone unless it is asked for every key type.
ACM_KEY_TYPES = ["RSA_1024", "RSA_2048", "RSA_3072", "RSA_4096", "EC_prime256v1", "EC_secp384r1", "EC_secp521r1"]
# CloudWatch lists metric alarms alone unless it is asked for every alarm type.
CLOUDWATCH_ALARM_TYPES = ["MetricAlarm", "CompositeAlarm", "LogAlarm"]

# The ARN types the kinds below confirm through their own service, by service and resource type
# ("" for an ARN with no type, like an SNS topic's). The Tagging API keeps a deleted resource's
# ARN for a while; for these types the service's own answer is the one that counts. An EKS pod
# exists only inside its cluster (eks:cluster) and an SSM session only on its instance
# (ec2:instance), so the parent's kind answers for them: listing sessions would count the ones
# operators open and close on machines the run never made.
LISTED_ARN_TYPES = {
    "ec2": {"instance", "volume", "network-interface", "elastic-ip", "natgateway", "vpc", "subnet", "security-group",
            "route-table", "internet-gateway", "vpc-endpoint", "launch-template", "key-pair", "snapshot", "image",
            "vpc-flow-log", "network-acl", "security-group-rule", "subnet-cidr-reservation", "fleet"},
    "elasticloadbalancing": {"loadbalancer", "targetgroup"},
    "eks": {"cluster", "nodegroup", "addon", "fargateprofile", "pod"},
    "autoscaling": {"autoScalingGroup"},
    "rds": {"db", "cluster", "subgrp", "snapshot", "cluster-snapshot", "pg", "cluster-pg"},
    "elasticache": {"replicationgroup", "cluster", "subnetgroup", "parametergroup"},
    "elasticfilesystem": {"file-system"},
    "kms": {"key", "alias"},
    "logs": {"log-group"},
    "ecr": {"repository"},
    "sqs": {""},
    "sns": {""},
    "dynamodb": {"table"},
    "lambda": {"function"},
    "cloudwatch": {"alarm"},
    "events": {"rule"},
    "acm": {"certificate"},
    "ssm": {"parameter", "session"},
    "rolesanywhere": {"profile", "trust-anchor"},
    "cloudformation": {"stack"},
    "scheduler": {"schedule", "schedule-group"},
    "s3": {""},
    "cloudfront": {"distribution", "function", "key-value-store"},
    "route53": {"hostedzone"},
    "budgets": {"budget"},
    "iam": {"role", "policy", "instance-profile", "oidc-provider", "user"},
}


def _call(client, operation, kwargs):
    """A call by its name, for the operations that have no paginator."""
    return getattr(client, operation)(**kwargs)


def _pages(client, operation, **kwargs):
    """Every page of a List or Describe call, through its paginator when it has one, and
    following its NextToken when it has none."""
    if client.can_paginate(operation):
        yield from client.get_paginator(operation).paginate(**kwargs)
        return
    token = None
    while True:
        page = _call(client, operation, {**kwargs, **({"NextToken": token} if token else {})})
        yield page
        token = page.get("NextToken")
        if not token:
            return


def _paged(client, operation, result_key, **kwargs):
    for page in _pages(client, operation, **kwargs):
        yield from page.get(result_key) or []


def _simple(service, region, operation, result_key, ident, kwargs=None, keep=None, state=None):
    """A kind listed by one call. ident names an item, keep drops one, and state says why it is
    draining or exempt, or None for live."""
    def lister(client_for, account):
        client = client_for(service, region)
        return [(ident(item), state(item) if state else None)
                for item in _paged(client, operation, result_key, **(kwargs or {}))
                if keep is None or keep(item)]
    return lister


def _ec2_instances(client_for, account):
    client = client_for("ec2", REGION)
    return [(i["InstanceId"], None)
            for r in _paged(client, "describe_instances", "Reservations")
            for i in r.get("Instances", [])
            if i["State"]["Name"] not in ("terminated", "shutting-down")]


def _kms_keys(client_for, account):
    client = client_for("kms", REGION)
    out = []
    for key in _paged(client, "list_keys", "Keys"):
        metadata = client.describe_key(KeyId=key["KeyArn"])["KeyMetadata"]
        if metadata.get("KeyManager") == "AWS":
            state = (EXEMPT, "an AWS managed key")
        elif metadata.get("KeyState") == "PendingDeletion":
            state = (DRAINING, "pending deletion")
        elif metadata.get("KeyState") == "PendingReplicaDeletion":
            # Scheduled for deletion, and unusable, while its replicas live: its countdown
            # starts once they are gone.
            state = (AWAITING_REPLICAS, "pending deletion of its replicas")
        else:
            state = None
        out.append((key["KeyArn"], state))
    return out


def _alarms(client_for, account):
    client = client_for("cloudwatch", REGION)
    return [(a["AlarmArn"], None)
            for page in _pages(client, "describe_alarms", AlarmTypes=CLOUDWATCH_ALARM_TYPES)
            for key in ("MetricAlarms", "CompositeAlarms", "LogAlarms")
            for a in page.get(key) or []]


def _cloudfront_functions(client_for, account):
    # ListFunctions has no paginator: its Marker is followed here.
    client = client_for("cloudfront", None)
    out, marker = [], None
    while True:
        page = _call(client, "list_functions", {"Marker": marker} if marker else {}).get("FunctionList") or {}
        out += [(f["FunctionMetadata"]["FunctionARN"], None) for f in page.get("Items") or []]
        marker = page.get("NextMarker")
        if not marker:
            return out


def _cloudfront_list(operation, result_key):
    def lister(client_for, account):
        client = client_for("cloudfront", None)
        return [(item["ARN"], None) for page in _pages(client, operation)
                for item in (page.get(result_key) or {}).get("Items") or []]
    return lister


def _digest(item, drop=()):
    """A short digest of what an item holds, so an item changed under its id counts as another.
    A DNS record's values have no order."""
    kept = {k: v for k, v in item.items() if k not in drop}
    if "ResourceRecords" in kept:
        kept["ResourceRecords"] = sorted(kept["ResourceRecords"], key=lambda r: json.dumps(r, sort_keys=True))
    return hashlib.sha256(json.dumps(kept, sort_keys=True, default=str).encode()).hexdigest()[:16]


def _secrets(client_for, account, tagged_arns):
    """Every secret, asked one by one: ListSecrets can lag five minutes behind a change, so a
    secret only it names may be gone, and one it does not name yet may exist. The Tagging API's
    scan of the snapshot names the rest."""
    client = client_for("secretsmanager", REGION)
    arns = {s["ARN"] for s in _paged(client, "list_secrets", "SecretList", IncludePlannedDeletion=True)}
    arns |= {arn for arn in tagged_arns if arn.split(":")[2:3] == ["secretsmanager"]}
    out = []
    for arn in sorted(arns):
        try:
            described = client.describe_secret(SecretId=arn)
        except Exception as e:  # botocore's ClientError: only a secret that is gone is skipped
            if getattr(e, "response", {}).get("Error", {}).get("Code") != "ResourceNotFoundException":
                raise
            continue
        out.append((arn, (DRAINING, "scheduled for deletion") if described.get("DeletedDate") else None))
    return out


def _cidr_reservations(client_for, account):
    client = client_for("ec2", REGION)
    out = []
    for subnet in _paged(client, "describe_subnets", "Subnets"):
        for page in _pages(client, "get_subnet_cidr_reservations", SubnetId=subnet["SubnetId"]):
            for key in ("SubnetIpv4CidrReservations", "SubnetIpv6CidrReservations"):
                out += [(f"{subnet['SubnetId']}/{r['SubnetCidrReservationId']} {r['Cidr']}", None) for r in page.get(key) or []]
    return out


def _event_rules(client_for, account):
    client = client_for("events", REGION)
    return [(rule["Arn"], None)
            for bus in _paged(client, "list_event_buses", "EventBuses")
            for rule in _paged(client, "list_rules", "Rules", EventBusName=bus["Name"])]


def _hosted_zones(client_for):
    return list(_paged(client_for("route53", None), "list_hosted_zones", "HostedZones"))


def _zone_records(client_for, account):
    client = client_for("route53", None)
    out = []
    for zone in _hosted_zones(client_for):
        for record in _paged(client, "list_resource_record_sets", "ResourceRecordSets", HostedZoneId=zone["Id"]):
            name = f"{zone['Id']} {record['Name']} {record['Type']}"
            if record.get("SetIdentifier"):
                name += f" {record['SetIdentifier']}"
            # Its values, alias target and routing: a record pointed elsewhere is another record.
            out.append((f"{name}#{_digest(record, drop=('Name', 'Type', 'SetIdentifier'))}", None))
    return out


def _zone_vpcs(client_for, account):
    client = client_for("route53", None)
    return [(f"{zone['Id']} {vpc['VPCRegion']} {vpc['VPCId']}", None)
            for zone in _hosted_zones(client_for) if zone.get("Config", {}).get("PrivateZone")
            for vpc in client.get_hosted_zone(Id=zone["Id"]).get("VPCs") or []]


def _budgets(client_for, account):
    client = client_for("budgets", None)
    return [(b["BudgetName"], None) for b in _paged(client, "describe_budgets", "Budgets", AccountId=account)]


def _eks_children(operation, result_key):
    def lister(client_for, account):
        client = client_for("eks", REGION)
        return [(f"{cluster}/{name}", None)
                for cluster in _paged(client, "list_clusters", "clusters")
                for name in _paged(client, operation, result_key, clusterName=cluster)]
    return lister


def _service_linked(role):
    return (EXEMPT, "a service-linked role") if role.get("Path", "").startswith("/aws-service-role/") else None


def _sources():
    """Every kind, by name, with the function that lists its (identifier, state) pairs."""
    r, g = REGION, None
    return {
        "ec2:instance": _ec2_instances,
        "ec2:volume": _simple("ec2", r, "describe_volumes", "Volumes", lambda v: v["VolumeId"]),
        "ec2:network-interface": _simple("ec2", r, "describe_network_interfaces", "NetworkInterfaces", lambda n: n["NetworkInterfaceId"]),
        "ec2:elastic-ip": _simple("ec2", r, "describe_addresses", "Addresses", lambda a: a["AllocationId"]),
        "ec2:nat-gateway": _simple("ec2", r, "describe_nat_gateways", "NatGateways", lambda n: n["NatGatewayId"],
                                   keep=lambda n: n["State"] != "deleted"),
        "ec2:vpc": _simple("ec2", r, "describe_vpcs", "Vpcs", lambda v: v["VpcId"]),
        "ec2:subnet": _simple("ec2", r, "describe_subnets", "Subnets", lambda s: s["SubnetId"]),
        "ec2:security-group": _simple("ec2", r, "describe_security_groups", "SecurityGroups", lambda s: s["GroupId"]),
        "ec2:security-group-rule": _simple("ec2", r, "describe_security_group_rules", "SecurityGroupRules",
                                           lambda x: f"{x['GroupId']}/{x['SecurityGroupRuleId']}#{_digest(x, drop=('Tags',))}"),
        "ec2:network-acl": _simple("ec2", r, "describe_network_acls", "NetworkAcls", lambda a: a["NetworkAclId"]),
        "ec2:subnet-cidr-reservation": _cidr_reservations,
        "ec2:route-table": _simple("ec2", r, "describe_route_tables", "RouteTables", lambda t: t["RouteTableId"]),
        "ec2:internet-gateway": _simple("ec2", r, "describe_internet_gateways", "InternetGateways", lambda i: i["InternetGatewayId"]),
        "ec2:vpc-endpoint": _simple("ec2", r, "describe_vpc_endpoints", "VpcEndpoints", lambda e: e["VpcEndpointId"],
                                    keep=lambda e: e["State"].lower() not in ("deleted", "deleting")),
        "ec2:launch-template": _simple("ec2", r, "describe_launch_templates", "LaunchTemplates", lambda t: t["LaunchTemplateId"]),
        "ec2:key-pair": _simple("ec2", r, "describe_key_pairs", "KeyPairs", lambda k: k["KeyPairId"]),
        "ec2:snapshot": _simple("ec2", r, "describe_snapshots", "Snapshots", lambda s: s["SnapshotId"], {"OwnerIds": ["self"]}),
        "ec2:image": _simple("ec2", r, "describe_images", "Images", lambda i: i["ImageId"], {"Owners": ["self"], "IncludeDisabled": True}),
        "ec2:flow-log": _simple("ec2", r, "describe_flow_logs", "FlowLogs", lambda f: f["FlowLogId"]),
        # A deleted fleet's instances, if any still run, are listed by ec2:instance.
        "ec2:fleet": _simple("ec2", r, "describe_fleets", "Fleets", lambda f: f["FleetId"],
                             keep=lambda f: not f["FleetState"].startswith("deleted")),
        "elbv2:load-balancer": _simple("elbv2", r, "describe_load_balancers", "LoadBalancers", lambda b: b["LoadBalancerArn"]),
        "elbv2:target-group": _simple("elbv2", r, "describe_target_groups", "TargetGroups", lambda t: t["TargetGroupArn"]),
        "elb:load-balancer": _simple("elb", r, "describe_load_balancers", "LoadBalancerDescriptions", lambda b: b["LoadBalancerName"]),
        "eks:cluster": _simple("eks", r, "list_clusters", "clusters", lambda c: c),
        "eks:nodegroup": _eks_children("list_nodegroups", "nodegroups"),
        "eks:fargate-profile": _eks_children("list_fargate_profiles", "fargateProfileNames"),
        "eks:addon": _eks_children("list_addons", "addons"),
        "autoscaling:group": _simple("autoscaling", r, "describe_auto_scaling_groups", "AutoScalingGroups", lambda a: a["AutoScalingGroupARN"]),
        "rds:instance": _simple("rds", r, "describe_db_instances", "DBInstances", lambda d: f"{d['DBInstanceArn']}#{d['DbiResourceId']}"),
        "rds:cluster": _simple("rds", r, "describe_db_clusters", "DBClusters", lambda d: f"{d['DBClusterArn']}#{d['DbClusterResourceId']}"),
        "rds:subnet-group": _simple("rds", r, "describe_db_subnet_groups", "DBSubnetGroups", lambda s: s["DBSubnetGroupArn"]),
        "rds:snapshot": _simple("rds", r, "describe_db_snapshots", "DBSnapshots", lambda s: s["DBSnapshotArn"]),
        "rds:cluster-snapshot": _simple("rds", r, "describe_db_cluster_snapshots", "DBClusterSnapshots", lambda s: s["DBClusterSnapshotArn"]),
        "rds:parameter-group": _simple("rds", r, "describe_db_parameter_groups", "DBParameterGroups", lambda p: p["DBParameterGroupArn"],
                                       keep=lambda p: not p["DBParameterGroupName"].startswith("default.")),
        "rds:cluster-parameter-group": _simple("rds", r, "describe_db_cluster_parameter_groups", "DBClusterParameterGroups",
                                               lambda p: p["DBClusterParameterGroupArn"],
                                               keep=lambda p: not p["DBClusterParameterGroupName"].startswith("default.")),
        "elasticache:replication-group": _simple("elasticache", r, "describe_replication_groups", "ReplicationGroups", lambda e: e["ARN"]),
        "elasticache:cluster": _simple("elasticache", r, "describe_cache_clusters", "CacheClusters", lambda e: e["ARN"]),
        "elasticache:subnet-group": _simple("elasticache", r, "describe_cache_subnet_groups", "CacheSubnetGroups", lambda e: e["ARN"]),
        "elasticache:parameter-group": _simple("elasticache", r, "describe_cache_parameter_groups", "CacheParameterGroups", lambda e: e["ARN"],
                                               keep=lambda e: not e["CacheParameterGroupName"].startswith("default.")),
        "efs:file-system": _simple("efs", r, "describe_file_systems", "FileSystems", lambda f: f["FileSystemArn"]),
        "kms:key": _kms_keys,
        "kms:alias": _simple("kms", r, "list_aliases", "Aliases", lambda a: f"{a['AliasArn']}#{a.get('TargetKeyId', '')}",
                             keep=lambda a: not a["AliasName"].startswith("alias/aws/")),
        "logs:log-group": _simple("logs", r, "describe_log_groups", "logGroups", lambda lg: f"{lg['logGroupName']}#{lg.get('creationTime', '')}"),
        "ecr:repository": _simple("ecr", r, "describe_repositories", "repositories", lambda e: f"{e['repositoryArn']}#{e.get('createdAt', '')}"),
        "ecr:creation-template": _simple("ecr", r, "describe_repository_creation_templates", "repositoryCreationTemplates", lambda t: t["prefix"]),
        # snapshot() fills it in with the Tagging API's scan.
        "secretsmanager:secret": None,
        # Without MaxResults, SQS returns its first 1000 queues and no NextToken.
        "sqs:queue": _simple("sqs", r, "list_queues", "QueueUrls", lambda q: q, {"MaxResults": 1000}),
        "sns:topic": _simple("sns", r, "list_topics", "Topics", lambda t: t["TopicArn"]),
        "dynamodb:table": _simple("dynamodb", r, "list_tables", "TableNames", lambda t: t),
        "lambda:function": _simple("lambda", r, "list_functions", "Functions", lambda f: f["FunctionArn"]),
        "cloudwatch:alarm": _alarms,
        "events:rule": _event_rules,
        "scheduler:schedule": _simple("scheduler", r, "list_schedules", "Schedules", lambda s: f"{s['GroupName']}/{s['Name']}#{s.get('CreationDate', '')}"),
        "scheduler:schedule-group": _simple("scheduler", r, "list_schedule_groups", "ScheduleGroups", lambda s: s["Name"],
                                            keep=lambda s: s["Name"] != "default"),
        "acm:certificate": _simple("acm", r, "list_certificates", "CertificateSummaryList", lambda c: c["CertificateArn"],
                                   {"Includes": {"keyTypes": ACM_KEY_TYPES}}),
        "ssm:parameter": _simple("ssm", r, "describe_parameters", "Parameters", lambda p: p["Name"]),
        "cloudformation:stack": _simple("cloudformation", r, "list_stacks", "StackSummaries", lambda s: s["StackId"],
                                        keep=lambda s: s["StackStatus"] != "DELETE_COMPLETE"),
        "iam:role": _simple("iam", g, "list_roles", "Roles", lambda x: f"{x['Arn']}#{x['RoleId']}", state=_service_linked),
        "iam:policy": _simple("iam", g, "list_policies", "Policies", lambda x: f"{x['Arn']}#{x['PolicyId']}", {"Scope": "Local"}),
        "iam:instance-profile": _simple("iam", g, "list_instance_profiles", "InstanceProfiles", lambda x: f"{x['Arn']}#{x['InstanceProfileId']}"),
        "iam:oidc-provider": _simple("iam", g, "list_open_id_connect_providers", "OpenIDConnectProviderList", lambda x: x["Arn"]),
        "iam:user": _simple("iam", g, "list_users", "Users", lambda x: f"{x['Arn']}#{x['UserId']}"),
        "rolesanywhere:profile": _simple("rolesanywhere", r, "list_profiles", "profiles", lambda p: p["profileArn"]),
        "rolesanywhere:trust-anchor": _simple("rolesanywhere", r, "list_trust_anchors", "trustAnchors", lambda t: t["trustAnchorArn"]),
        "s3:bucket": _simple("s3", g, "list_buckets", "Buckets", lambda b: b["Name"]),
        "cloudfront:distribution": _cloudfront_list("list_distributions", "DistributionList"),
        "cloudfront:function": _cloudfront_functions,
        "cloudfront:key-value-store": _cloudfront_list("list_key_value_stores", "KeyValueStoreList"),
        "route53:hosted-zone": _simple("route53", g, "list_hosted_zones", "HostedZones", lambda z: z["Id"]),
        "route53:record": _zone_records,
        "route53:vpc-association": _zone_vpcs,
        "budgets:budget": _budgets,
    }


def _arn_type(arn):
    """The service and resource type of an ARN, as LISTED_ARN_TYPES spells them."""
    parts = arn.split(":", 5)
    if len(parts) < 6:
        return None, None
    service, resource = parts[2], parts[5]
    cut = min([i for i in (resource.find("/"), resource.find(":")) if i >= 0], default=-1)
    return service, resource[:cut] if cut >= 0 else ""


def _listed_by_a_kind(arn):
    """Whether a kind above confirms the resource of this ARN through its own service."""
    service, resource_type = _arn_type(arn)
    return resource_type in LISTED_ARN_TYPES.get(service, set())


def _refuse_unconfirmed(tagged_arns):
    """Fails on the tagged ARNs no kind confirms, by type. Such an ARN may name a live resource
    or one deleted days ago, and the Tagging API cannot tell which; counting it either way would
    let a resource left by the run pass, or fail every round on a ghost. Secrets are read one by
    one by their own kind."""
    unconfirmed = {}
    for arn in tagged_arns:
        service, resource_type = _arn_type(arn)
        if service == "secretsmanager" or _listed_by_a_kind(arn):
            continue
        if service is None:
            label = arn
        else:
            resource = arn.split(":", 5)[5]
            label = resource_type or ("/" + resource.split("/")[1] if resource.startswith("/") else resource)
            label = f"{service}:{label}"
        unconfirmed.setdefault(label, []).append(arn)
    if unconfirmed:
        types = "; ".join(f"{label} ({len(arns)}, e.g. {sorted(arns)[0]})" for label, arns in sorted(unconfirmed.items()))
        raise RuntimeError(f"the Tagging API names resources of types no kind here confirms: {types}. "
                           "Add a kind that lists each type through its own service.")


def snapshot(client_for, account, clock=None):
    """Every resource of the account. client_for(service, region) is a boto3 client; region is
    None for a global service."""
    identity = client_for("sts", REGION).get_caller_identity()
    if identity["Account"] != account:
        raise RuntimeError(f"the credentials are of account {identity['Account']}, not {account}")
    # One scan of the Tagging API, first: what it names is checked by the kinds read after it.
    tagging = client_for("resourcegroupstaggingapi", REGION)
    tagged_arns = [m["ResourceARN"] for m in _paged(tagging, "get_resources", "ResourceTagMappingList")]
    _refuse_unconfirmed(tagged_arns)
    sources = _sources()
    sources["secretsmanager:secret"] = lambda c, a: _secrets(c, a, tagged_arns)
    resources, states = {}, {}
    for kind, lister in sources.items():
        found = dict(lister(client_for, account))
        resources[kind] = sorted(found)
        for ident, state in found.items():
            if state is not None:
                states[f"{kind} {ident}"] = {"state": state[0], "why": state[1]}
    now = (clock or (lambda: datetime.datetime.now(datetime.timezone.utc)))()
    return {
        "version": SNAPSHOT_VERSION,
        "account": account,
        "region": REGION,
        "taken_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "resources": resources,
        "states": dict(sorted(states.items())),
    }


def _state(snap, key):
    entry = snap.get("states", {}).get(key)
    return (entry["state"], entry["why"]) if entry else (LIVE, "")


def diff(before, after):
    """What the run left, what it removed, and what changed without counting, each a list of
    "kind id" lines with the reason where there is one."""
    for name, snap in (("the first", before), ("the second", after)):
        if snap.get("version") != SNAPSHOT_VERSION:
            raise ValueError(f"{name} snapshot is not of version {SNAPSHOT_VERSION}")
    if before["account"] != after["account"]:
        raise ValueError(f"the snapshots are of accounts {before['account']} and {after['account']}")
    missing = sorted(set(before["resources"]) ^ set(after["resources"]))
    if missing:
        raise ValueError(f"the snapshots do not list the same kinds of resource: {', '.join(missing)}")
    left, removed, tolerated = [], [], []
    for kind in sorted(before["resources"]):
        was, now = set(before["resources"][kind]), set(after["resources"][kind])
        for ident in sorted(was | now):
            key = f"{kind} {ident}"
            old, old_why = _state(before, key) if ident in was else (None, "")
            new, new_why = _state(after, key) if ident in now else (None, "")
            if old == new:
                continue
            if EXEMPT in (old, new):
                tolerated.append(f"{key} ({new_why or old_why})")
            elif old is None:
                if new == DRAINING:
                    tolerated.append(f"{key} ({new_why})")
                else:
                    left.append(key)
            elif new is None:
                if old in SCHEDULED:
                    tolerated.append(f"{key} (its deletion finished)")
                else:
                    removed.append(key)
            elif old == LIVE:
                removed.append(f"{key} ({new_why} since the install)")
            elif new == LIVE:
                left.append(f"{key} (its deletion was cancelled)")
            elif old == DRAINING and new == AWAITING_REPLICAS:
                # Its countdown stopped: it may wait for replicas for as long as they live.
                left.append(f"{key} (its deletion now waits for its replicas)")
            else:
                tolerated.append(f"{key} ({new_why}, as its deletion goes on)")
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
        print(f"not counted: {line}", file=out)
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
