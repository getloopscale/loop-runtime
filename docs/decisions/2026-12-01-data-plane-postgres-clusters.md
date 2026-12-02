# Data-plane PostgreSQL: one shared cluster on staging, one cluster per service in production

Status: accepted, 2026-12-01, by the maintainer.

## Context

The data-plane services (looptrace, loopmem, looprag, loopguardrails, loopprompt, and
loopskills when it lands) keep their data in PostgreSQL on CloudNativePG. Staging runs them
all on one Cluster, `platformPostgres` in `infra/helmfile/environments/staging.yaml`: one
instance, 500m and 512Mi, one database per service, each with an owner role of its own and,
for loopmem and looprag, separate roles for the API and the worker. No service role is a
superuser, and row level security binds the roles that serve requests. `prod.yaml` does not
declare `platformPostgres` yet, so production has no layout to change.

The CloudNativePG FAQ recommends one Cluster (a primary and its standbys) per database,
owned by one microservice. It gives three reasons: PostgreSQL limits CPU and memory per
instance, not per database; backup and recovery are per instance; and a major upgrade is per
instance. The project chose not to manage several databases per Cluster
(cloudnative-pg/cloudnative-pg discussion #497). Read on 2026-12-01 in the FAQ of versions
1.15 and 1.16; the wording of the current version was not checked.

On one shared Cluster, then:

- a service that saturates the instance (an embedding backfill in looprag, a bulk import in
  loopmem) slows every other service;
- restoring one service's data restores all of them to the same point;
- a PostgreSQL major upgrade moves every service at once.

Every Cluster also costs memory: at least one instance with its own request and limit, and
in production three instances spread over zones.

## Options

| Option | Benefit | Cost | Fit |
|---|---|---|---|
| A. One shared Cluster everywhere | least memory, one thing to operate | the three couplings above, in production too | staging only |
| B. One Cluster per service everywhere | isolation on staging as in production | five to six Clusters on a staging that already runs tight on memory, rebuilt every night | production only |
| C. Shared on staging, one Cluster per service in production | staging stays cheap; production gets per-service limits, restore and upgrades | the two environments differ in topology, so a problem that only appears under contention between services shows on staging and not in production, or the other way round | chosen |

A proxy between the services and PostgreSQL was considered as a complement, not an option:
the CloudNativePG `Pooler` (PgBouncer), which `tenantPostgres` already runs in transaction
mode, or Datadog's PG Proxy (open sourced 2026-12-01, not evaluated). Either keeps the
address a service connects to apart from the Cluster serving it, so moving a service to a
Cluster of its own becomes a configuration change instead of a redeploy.

## Decision

1. Staging keeps one shared `platformPostgres` Cluster, one database and owner role per
   service, no superuser among the service roles. A new service adds its database there.
2. Production runs one CloudNativePG Cluster per data-plane service, each with three
   instances over zones and its own backup, as the `platform-postgres` chart already does
   for one Cluster.
3. loopmem and looprag are separated first if production starts with fewer Clusters,
   because they hold vectors and run the heaviest writes.
4. A service reaches its database through the address in its own Secret, never through a
   name shared with another service, so the move in decision 2 does not touch the service.

## Consequences

- Contention between services is not exercised on staging. A load test that matters for
  production runs against a per-service Cluster.
- Every database test also runs as a role without superuser, on both layouts, because a
  superuser ignores row level security.
- Revisit this decision if staging gains the memory for per-service Clusters, or if a
  pooler is introduced in front of the data plane.
