# Runbooks

Procedures that recover, rotate, upgrade or drain something. Setup and daily workflow are
in [`operations.md`](operations.md).

**Every step here states whether it is automated or manual.** A runbook that describes a
retired automation as if it still runs is worse than no runbook.

The full long-form versions — including the verbatim ceremony scripts — are in git at
`4f728eb7a:docs/operations/` and `4f728eb7a:docs/runbooks/`. Recover one with
`git show 4f728eb7a:docs/operations/<name>.md`.

---

# Secrets and identity

## OpenBao init ceremony (manual, air-gapped)

Generates the Shamir shards and captures the AWS KMS unseal config. **5 shards, quorum 3.**

**Pre-flight — block the ceremony if any fail:** operator machine can be air-gapped;
YubiKey FIDO2 ready for shard 3; LUKS volume mounted at `/mnt/openbao-shard-4`; an offline
printer available for shard 5.

Confirm the current state before starting: with the secrets cluster context, check the
OpenBao pods, port-forward `svc/openbao 8200:8200`, extract the CA from the `openbao-tls`
Secret, and run `bao status`.

1. **Air-gap the machine.** Disconnect WiFi and ethernet — shard material must never
   traverse a network.
2. **Capture init output to a RAMdisk** (`/dev/shm`), never to disk.
3. **`bao operator init`** with 5 shards / quorum 3. With AWS KMS auto-unseal configured
   (production), the flags differ — read the long form.
4. **Parse shards and root token**, asserting exactly 5 shards; write each to
   `/dev/shm/shard-N.b64`, then `chmod 600`.
5. **Compute the shard hashes** into `/dev/shm/shard-hashes.txt` — this is the verification
   basis for step 7.
6. **Distribute the shards** per the custody model below.
7. **Verify before shredding.** Re-read every shard from its storage, hash it, and diff
   against the recorded hash. **Any mismatch aborts the ceremony and redoes distribution.**
   Then have the sponsor retrieve 1+3+5 and the backup person 2+4, confirming all five are
   intact, and only then destroy the RAMdisk copies.

### Custodian map (locations only — never shard content)

| Shard | Storage | Custodian | Access |
|---|---|---|---|
| 1 | 1Password corporate vault | sponsor + 1 backup | login + 2FA |
| 2 | 1Password personal vault | sponsor | master password + 2FA hardware key |
| 3 | YubiKey FIDO2 | sponsor | physical key + PIN |
| 4 | LUKS-encrypted USB, residence safe | sponsor | physical USB + passphrase |
| 5 | paper, tamper-evident envelope, bank safe deposit box | sponsor + bank | appointment + signature |

**Any 3 of the 5 unseal or restore.** No specific combination is required.

## Break-glass recovery (manual — operator + sponsor only)

Recovers OpenBao when the normal AWS KMS auto-unseal path is unavailable. Triggers: KMS key
destroyed, AWS account suspended or in billing hold, AWS unreachable for hours, or a lost
Raft cluster needing a snapshot restore without KMS.

**Phase 1 — decision gate (5 min).** Confirm the `VaultSealedOrDown` alert is firing;
confirm the KMS key state in the AWS console; confirm no other path exists, including simply
waiting; record the decision in `audit_log` with `event_type='vault.breakglass.initiated'`.

**Phase 2 — retrieve 3 shards (15-45 min).** Prefer three *different* storage tiers to
maximise recovery probability; 1 + 2 + 3 is achievable in under 15 minutes when everyone has
laptop access.

**Phase 3 — unseal (10 min).** **Phase 4 — document in `audit_log` (5 min).**
**Phase 5 — restore normal operations (30-60 min).** **Phase 6 — post-incident review within
7 days.**

**Refuse break-glass** when the normal path is merely slow, when fewer than 3 shards can be
assembled, or when the decision gate has not been recorded.

**A quarterly drill is mandatory**, with a broader annual DR exercise.

### No root token left (OpenBao unsealed)

The init ceremony revokes the root token. When an administrator needs one again:

1. Record the decision and retrieve 3 recovery keys, as in phases 1 and 2 above.
2. `infra/scripts/openbao/root-token-from-recovery-keys.sh /dev/shm/root-token`, with the keys
   on standard input, one per line. It needs `kubectl exec` on the active OpenBao pod
   (`OPENBAO_CONTEXT`, `OPENBAO_POD`).
3. Do the work with the token, then `bao token revoke -self` and delete the file.

Every staging deploy runs this with staging's own keys (`infra/staging/openbao-recovery-check.sh`).

## Vault / OpenBao supporting procedures

| Procedure | Shape |
|---|---|
| Transit cutover | the longest procedure in the set (600+ lines). Read the long form before starting. |
| Multi-cluster Kubernetes auth | one auth backend per cell cluster |
| AWS resources | the KMS key, its `protect: true` guard, and the backup bucket |
| Local secrets cluster | `task k3d:secrets:create` + `k3d:secrets:bootstrap`. Installing OpenBao into core is a **topology violation**: the `k3d:secrets:bootstrap-in-core` task was removed on 2026-08-12 (B-047) and the `openbao-bootstrap-in-core-task` gate fails on its existence, or on the same effect under another name. |
| Staging secrets cluster | `task staging:platform` runs `infra/staging/openbao.sh`: OpenBao on the `secrets` EKS cluster, unsealed by the `awskms` seal, initialised with recovery keys after each rebuild (init file on the host, `/var/lib/loop-runtime-staging/openbao-init.json`, mode 0600). Why a dedicated cluster: `docs/decisions/2026-11-25-tenant-secrets-on-openbao.md`. |
| Secret migration | moving existing secrets under Transit |

## Service-auth secret rotation (manual, ~3 min, zero downtime)

Ed25519 keypair for the `loop-console` to engine proxy.

1. Generate a new keypair with `tools/gen-service-auth-ed25519`.
2. Publish the new **public** key alongside the current one — both are accepted.
3. Cut consumers over to the new **private** key.
4. **After a 24h soak**, drop the previous key.

Verify with a signed request before and after each step. Rollback is re-adding the previous
public key. **Anti-pattern:** dropping the old key in the same change that adds the new one —
that is a downtime window, not a rotation.

## Session token rotation (automated, with manual override)

The CLI's `ensureFreshToken` checks expiry before each call, refreshes through Hydra, and
persists the new token atomically. The API keeps a server-side cache.

Manual operator actions: force a refresh, or force-revoke **all** sessions for a user.

## Build cluster SA token rotation (manual)

**Symptom:** loop-runtime-api logs `argo step watcher: build cluster auth failed — rotate
loop-runtime-workflow-submitter token` — a 401/403 from the build cluster.

loop-runtime-api reaches the build cluster through `loop-runtime-cluster-kubeconfigs` (key
`build.kubeconfig`), with a token for `loop-runtime-workflow-submitter` in `argo`. Re-mint it, with
the cell-0 key, through the one minter those keys have:

```bash
CORE_CONTEXT=k3d-loop-runtime-core loop-runtime-ops seed cluster-kubeconfigs   # task k3d:heal runs the same
```

That is `kubectl -n argo create token loop-runtime-workflow-submitter --duration=720h`, rendered with
the build cluster's live CA. Do **NOT** mint `loop-runtime-build-sa` here: it is the workflow
executor, bound only to `workflowtaskresults`, so its token authenticates and is then
Forbidden to list workflows — a readable 401 traded for a silent 403. loop-runtime-api re-reads the
token on its next rejected call; no restart is needed.

**A `ClusterCredential` Secret** is a separate path. Symptom: a cached SA token stops working
*before* its `exp` claim — the SA UID changed because it was recreated during a rollout.

```bash
kubectl create token loop-runtime-system/default --duration=24h
# then patch the ClusterCredential Secret's data.kubeconfig
```

---

# Supply chain

## Cosign signing key rotation (manual, dual-sign window)

1. Generate the new keypair **offline**.
2. Store the new private key in an ESO Secret.
3. Add the new public key to the verification ConfigMap — **both keys now verify**.
4. **Dual-sign for 7 days.**
5. Cut over to the new key only.
6. Destroy the old private key.

A deadline check enforces the cutover so a dual-sign window cannot become permanent. Every
phase writes to the audit trail.

## Offline TUF root ceremony (manual, ~3h, 5 quorum members)

**Prerequisites:** 5 quorum members, per-member hardware, software staged on the air-gapped
machine, and a controlled physical environment.

**Phase 1 — preparation at T-7 days.** **Phase 2 — ceremony execution (~3h).**
**Phase 3 — Kubernetes setup (~30 min, operator only).** **Phase 4 — record the rotation
calendar.**

**Treat TUF root expiry as a scheduled outage**, because that is what it is.

## Keyed to keyless cutover

The M07 cutover sequence and its rollback runbook cover the move from keyed cosign to
keyless (Fulcio + Rekor). They were written as a pair — read the rollback before starting
the cutover.

---

# Platform lifecycle

## Kubernetes upgrade (DOKS) — manual, gated

**Pre-flight: a Pluto deprecated-API check must PASS before any upgrade.** Then run the
upgrade sequence. If Pluto warned and was ignored, or incidents follow, the rollback path is
in the long form.

## Cell drain (manual, SLO-bounded)

Moves every tenant off a cell so it can be retired.

1. Mark the cell as draining.
2. Inventory the tenants pinned to it.
3. Pin each tenant to the destination cell — `loop-runtime admin tenants pin` is the **only** path
   that moves a tenant; it updates the DB and the Tenant CR atomically and writes
   `audit_log`.
4. Monitor evacuation progress.
5. Confirm zero tenants remain on the drained cell.
6. Optionally transition to maintenance.
7. Retire when there is no plan to reactivate.

## Database migration safety and rollback

Migrations are **forward-only** (golang-migrate). A `DROP` requires explicit sign-off. There
is a PITR gate before migrating, a bounded RTO for rollback, and a verification log that
must be filled in.

## Platform PostgreSQL recovery

The platform's PostgreSQL (`platform-postgres` in `loop-runtime-data-plane`, core cluster) keeps
base backups and a continuous WAL archive in the environment's `postgres-backups` bucket,
under a folder named by `platformPostgres.backup.serverName` (default: `platform-postgres`).
A recovery builds a new cluster from that folder. The operator never restores in place.

**What a recovery gives back.** Everything archived. With one instance, commits newer than
the last archived WAL segment are lost: at most `archive_timeout`, which CloudNativePG sets
to 5 minutes, and less under write load. Measured on staging on 2026-11-26: a database of
a few megabytes recovered in 51 seconds, from creating the cluster to healthy. No recovery
of a large database has been measured yet, so that number is a floor.

**Proof that it works.** `loop-runtime-ops drill postgres-restore` writes a marker row, waits
for its WAL to be archived, recovers a temporary cluster (`platform-postgres-restore-drill`)
from the bucket, checks the marker and the table counts, and deletes the temporary cluster.
It only reads the archive and writes one row to the running cluster. Staging runs it after
every nightly rebuild (`infra/staging/restore-drill.sh`) and reports the commit status
`staging/restore-drill` and the alarm `restore-drill`.

**Recover the cluster.** The service is down from step 2 until step 4 completes.

1. In the environment file (`infra/helmfile/environments/<env>.yaml`), under
   `platformPostgres`, set `recovery.serverName` to the folder to recover from (the
   current `backup.serverName`) and `backup.serverName` to a name never used before, such
   as `platform-postgres-r1`. The recovered cluster starts a new archive there, and the
   chart refuses the same name on both. To stop at a moment before a mistake, also set
   `recovery.targetTime` (RFC 3339, UTC); empty replays every archived segment.
2. Delete the cluster and wait for its volume claims to go:
   `kubectl -n loop-runtime-data-plane delete cluster platform-postgres`. The bucket is not
   touched.
3. Deploy the environment. `recovery.*` is read only when the cluster is created.
4. Wait for `Cluster in healthy state`, then check `ContinuousArchiving=True` and that the
   first backup under the new folder completes. Restart the services that use the
   database: their connections died with the old cluster.
5. Leave `backup.serverName` at the new name and clear `recovery.*`.

**Going back.** A recovery never writes to the folder it read, so the previous archive is
intact. To undo a recovery, or to pick another moment, repeat the steps with the original
folder in `recovery.serverName` and one more new name in `backup.serverName`.

**When the drill fails.** Read the log the alarm carries. "no completed backup": see
`LoopRuntimePlatformPostgresBackupStale` under "Platform PostgreSQL alerts". "WAL not archived": see
`LoopRuntimePlatformPostgresWALArchiveFailing`. "recovery timed out": read the logs of the
`platform-postgres-restore-drill-1` pod while the drill runs; a credential error means the
IAM role does not trust the service account `platform-postgres-restore-drill`
(infra-live, `identity/core-platform-postgres`).

## Customer database restore

The clusters of customer databases (`tenant-postgres-<n>` in `loop-runtime-tenant-databases`,
core cluster) keep base backups and a continuous WAL archive in the environment's
`tenant-postgres-backups` bucket, one folder per cluster, apart from the platform's bucket
and role. Retention is `tenantPostgres.backup.retention` (7 days on staging).

Many customers share a cluster, so the cluster never goes back in time for one of them.
`loop-runtime-ops restore database` puts back one database: it recovers a temporary cluster,
`<cluster>-restore`, at the requested time, and copies the database out of it, pod to pod,
into `<db>_restoring` on the running cluster. That database is created closed to everyone
but the superuser. Once the copy is whole it takes the running database's owner, grants,
connection limit and settings, and the two swap names: the running one becomes
`<db>_replaced` and is dropped. The temporary cluster is deleted. The other databases on the
cluster are not touched, and no file holds the customer's data along the way.

**What a restore gives back.** The database as it was at the target time, with its tables,
data, extensions and grants. The roles live in the cluster, not in the database, so the
customer keeps the password and the blocked state it has now. The customer's connections
close only during the swap, a few seconds; the clients reconnect.

**Restores the customer asks for.** The console calls loopdatabases
(`POST /v1/databases/:id/restores`), which creates a `DatabaseRestore` named
`restore-<id>` in `loop-runtime-tenant-databases`. The platform operator runs it as the Job
`dbrestore-restore-<id>`, which runs `loop-runtime-ops restore database` as the cluster's
`<cluster>-database-restore` service account, and copies the result into the object's
status. Restores of one cluster run one at a time; the next one waits as `Pending`. To follow
one:

```
kubectl --context core -n loop-runtime-tenant-databases get databaserestores
kubectl --context core -n loop-runtime-tenant-databases logs job/dbrestore-restore-<id>
```

The Job's last line is the JSON result, also in the pod's termination message. A Job is kept
for a day.

**Restore one database by hand.**

1. Find the database name (`db_<id>`, the customer sees it in the console) and the moment
   to go back to, in UTC. It has to be inside the retention window and after the first base
   backup of the cluster.
2. From a host with the core cluster's kubeconfig and the backup role reachable (on
   staging, the host itself):

   ```
   loop-runtime-ops restore database --context core \
     --database db_<id> --target-time 2026-12-04T10:30:00Z
   ```

3. The JSON result says how long the recovery took and how long the database was closed
   (`swap_time_ns`). `reason` is empty on success.

**Going back.** Restore again, to a time just before the first restore: the archive keeps
recording the database through a restore.

**Proof that it works.** `loop-runtime-ops drill tenant-database-restore` makes a database
shaped like a customer's (owned by a role that may not log in, closed to PUBLIC, with a
connection limit and a setting), writes a row, takes the time, writes a second row,
restores to that time, and checks that only the first row came back, that the database kept
its owner, grants, limit and setting, and that no other database changed. Staging runs it
after the platform drill, in `infra/staging/restore-drill.sh`, under the same status and
alarm.

**When it fails.** "target time outside the backup window": no completed base backup ended
before that time; pick a later time or wait for the first backup of a new cluster. "database
not found ... at <time>": the database did not exist yet at that time. "recovery timed out":
read the logs of the `<cluster>-restore-1` pod; a credential error means the IAM role does
not trust the service account `<cluster>-restore` (infra-live, `identity/core-tenant-postgres`).
"WAL not archived": the commit the restore writes before recovering did not reach the
archive within the timeout; check the cluster's `ContinuousArchiving` condition and the
barman-cloud plugin's logs. A `DatabaseRestore` stuck in `Pending` with no Job: the platform
operator runs restores only with `databaseRestore.enabled` and an image tag, and logs
`database restore` lines in `loop-runtime-system`. "an earlier restore stopped during the swap" (`interrupted_swap`): `<db>_replaced` exists, so
a restore stopped between the two renames. If `<db>` exists too, it is the restored copy:
keep it and drop `<db>_replaced`, or drop it and rename `<db>_replaced` back. If `<db>` does
not exist, rename `<db>_replaced` back and run `ALTER DATABASE <db> WITH ALLOW_CONNECTIONS true`.

## Multi-cell canary

Staged rollout with **halt criteria fixed in advance per stage** — availability SLI, error
budget consumption, P99 latency divergence between cells, and cross-contamination of the
incumbent cell. Stages run dev 1h, dev 24h, prod single tenant 7d, then prod 10% / 50% /
100%, each with a 7-day soak.

When a halt criterion is met, **halt** — the criteria exist precisely so the decision is not
made under pressure.

## Local public dashboard (manual, dev only)

The edge serves `{$LOOP_CONSOLE_DASHBOARD_DIST:../loop-console/dashboard/dist}` — that expression is the
`root *` of the `app-dev` blocks in `infra/local/Caddyfile`, and the `dashboard-root-parity` gate
fails this runbook if the two diverge.

It was an absolute path under one person's home until 2026-09-16, which made the file work on
exactly one machine and published that machine's directory layout to anyone who cloned. The
default is now relative to this repository, and `LOOP_CONSOLE_DASHBOARD_DIST` overrides it for a checkout
laid out differently.

**The obvious path misleads:** the dashboard source moved to the sibling repo `../loop-console` at M4,
so a `dashboard/` under this repository is stale if it exists at all. Build in the sibling, serve the
`dist` it produces.

## PV rebind, CRD conversion, ArgoCD Application identity migration

Three narrow one-off procedures. Read the long form from git before running any of them.

---

# Alert response

## Delivery path

`LoopRuntimeCFTunnelDisconnected` (2m) — the tunnel is down. Check the CF dashboard, then the
tunnel pod.

## Tenant correctness — quiet and expensive

`MisplacedTenantDetected` (5m) · `LoopRuntimeCellPinnerCRPatchDiverged` (2m) ·
`LoopRuntimeTenantDeletionStuck` (5m) · `LoopRuntimeSBOMGenerationStalled` (5m).

These do not page loudly and cost the most when ignored — a misplaced tenant means routing
and the database disagree about where a customer lives.

## Capacity and saturation

| Alert | Fires on | First look |
|---|---|---|
| `TenantReconcileBacklog` (5m) | `workqueue_depth{name=~"tenant\|environment\|application\|exposure"} > 50` | operator logs — a backlog is usually one slow reconcile blocking a queue, not global load |
| `BuildFailureRateHigh` (5m) | >10% of builds FAILED over 5m | recent Argo Workflow failures; check whether one step (clone, sign, push) dominates |
| `LoopRuntimeBuildQueueSlow` (5m) | `loop_runtime_build_queue_depth > 5` | `maxConcurrentBuildsPerCell` is 20 — a depth of 5 is early, not saturated |

## Cell capacity

The API admits every signup, deploy and scale against what the tenant's cell can still
reach: the free CPU and memory of its last usage sample, minus what was admitted after
that sample. A request that does not fit gets `503 CELL_CAPACITY_EXHAUSTED` with
`Retry-After: 120` and a message naming the cell and the shortfall, before anything is
written to GitOps.

| Alert | Fires on | First look |
|---|---|---|
| `LoopRuntimeCellHeadroomLow` (10m) | `max by (cell) (loop_runtime_cell_reachable_cpu_millicores) < 1000` or memory under 1 GiB | which tenants grew on that cell (`environment_demands` by `cell_id`, newest `admitted_at`); raise the NodePool CPU limit of the cell or open a new cell before customers are refused |
| `LoopRuntimeCellCapacityRefusals` | any increase of `loop_runtime_placement_capacity_refusals_total{reason}` in 10m | the API log line `placement: capacity refused` names the cell and the demand; `reason` says whether a signup, a deploy or a scale was refused. Same fix as above |

The gauges come from the usage sampler. When no fresh sample exists, admission lets
requests through and logs a warning, so a silent gauge with no refusals can mean the
sampler stopped: check `loop_runtime_cell_reachable_cpu_millicores` has recent points.

## Sigstore storage

`LoopRuntimeSigstorePVUsageHigh` (>80% for 30m) · `LoopRuntimeSigstorePVUsageCritical` (>95% for 5m).

Rekor and its Trillian backend only ever grow: the transparency log is append-only and
nothing in this repository archives or prunes it. The one remedy is more volume —
`kubectl -n sigstore-system get pvc`, then raise `spec.resources.requests.storage` on the
claim the alert names. That works only when its StorageClass has
`allowVolumeExpansion: true`; otherwise the data has to move to a larger volume (§ PV
rebind). At 100% Rekor stops accepting entries and every signed build stalls.

## Velero backup alerts

`LoopRuntimeVeleroServerDown` (`up{job="velero"} == 0` for 2m) · `LoopRuntimeVeleroBackupStale` (no
successful backup for >12h) · `LoopRuntimeVeleroBackupFailing` (any failure in 6h) ·
`LoopRuntimeVeleroBackupPartial` (completed with partial failures).

**A backup that has never been restored is a hypothesis.** Prove a restore rather than
trusting the success metric.

## Platform PostgreSQL alerts

The platform's own PostgreSQL is the CloudNativePG cluster `platform-postgres` in
`loop-runtime-data-plane` on the core cluster. It holds the databases of the data-plane services.
Start every one of these with the cluster's own view:

```bash
kubectl -n loop-runtime-data-plane get cluster platform-postgres -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason} {.message}{"\n"}{end}'
kubectl -n loop-runtime-data-plane get pods,backup -l cnpg.io/cluster=platform-postgres
```

- `LoopRuntimePlatformPostgresDown`: an instance is not running or not scraped. Read the pod's
  events and the `postgres` container's log. With one instance there is no failover: the
  operator restarts it on the same volume.
- `LoopRuntimePlatformPostgresWALArchiveFailing` and `LoopRuntimePlatformPostgresWALArchiveBacklog`:
  WAL is not reaching the bucket. Read the `plugin-barman-cloud` container's log of the
  primary. The usual causes are the IAM role (the service account's
  `eks.amazonaws.com/role-arn`, and the role's trust of `loop-runtime-data-plane:platform-postgres`)
  and the bucket. Until it is fixed the WAL volume fills and recovery cannot go past the
  last archived segment.
- `LoopRuntimePlatformPostgresBackupStale` and `LoopRuntimePlatformPostgresBackupFailed`: read
  `.status.error` of the latest `Backup`. Ask for one by hand with a `Backup` of
  `method: plugin` once the cause is fixed. A cluster that only just had backups turned on
  fails its first one, asked for before the instance restarted with the plugin; the next
  one succeeds.
- `LoopRuntimePlatformPostgresVolumeFilling`: raise `platformPostgres.storage` or `walStorage` in
  the environment and deploy; the operator expands the volume when the StorageClass allows
  it. A WAL volume fills when the archive is failing: fix that first.
- `LoopRuntimePlatformPostgresReplicaLagging`: a standby is behind. Look for a long transaction
  on the standby or a slow volume; a standby that never catches up is recreated by deleting
  its pod and volume claims.
- `LoopRuntimePlatformPostgresSyncReplicaMissing`: fewer standbys than the quorum requires, so
  commits wait. Bring the standby back. Lowering `synchronous.dataDurability` to `preferred`
  resumes writes and gives up the guarantee that no acknowledged commit is lost.
- `LoopRuntimePlatformPostgresTransactionIDAgeHigh`: vacuum is not freezing rows. Look for a
  transaction open for days (`pg_stat_activity`), an abandoned replication slot
  (`pg_replication_slots`) or a prepared transaction, then run `VACUUM (FREEZE)` on the
  database.
- `LoopRuntimePlatformPostgresConnectionsNearLimit`: read `pg_stat_activity` grouped by
  `usename` and `state` to find the service holding connections.

## Data-plane service alerts

The core Prometheus asks the blackbox exporter for the readiness of the data-plane services in
`loop-runtime-data-plane` (the `data-plane-health` job); each series names its service in the
`service` label.

- `LoopRuntimeLoopmemNotReady`: loopmem's `/v1/health/ready` has not answered 200 for 5 minutes,
  or the probe has not run. The image has no shell, so ask it through a port-forward and read
  the reason in the body:

  ```bash
  kubectl -n loop-runtime-data-plane get pods -l app.kubernetes.io/name=loopmem
  kubectl -n loop-runtime-data-plane port-forward svc/loopmem 8080:8080 &
  curl -s http://127.0.0.1:8080/v1/health/ready
  kubectl -n loop-runtime-data-plane logs deploy/loopmem --tail=100
  ```

  `provider_credential_rejected` means the model provider refuses `OPENAI_API_KEY` (the
  `data-plane-openai-api-key` key of the platform secret): replace the key and restart the
  deployment, since the process reads it at start. A database failure points at
  `platform-postgres` (see Platform PostgreSQL alerts). With no `probe_success` series at all,
  check that the `blackbox-exporter` release in `monitoring` is running.

## VAP delete guardrail

Protects platform resources on the core cluster from deletion.

**The failure mode to watch for:** a `DELETE` policy that stops exempting the cluster
garbage collector **deadlocks namespaces in `Terminating`**. The exempt identities are every
`system:serviceaccount:kube-system:*` account (the namespace controller and the garbage
collector among them), `system:kube-controller-manager`, the `system:masters` group, and the
platform ServiceAccounts listed in `systemActorExemptions.platformServiceAccounts` of the
admission-policies values. All of it is rendered by one helper,
`loop-runtime-admission.systemActorExemptions`, used by every policy that matches UPDATE or DELETE.

Two more traps, both of which make a test pass for the wrong reason:

- **A CEL expression over `object.` in a `DELETE` rule.** `object` is not populated on
  `DELETE` as it is on CREATE/UPDATE. The expression raises an evaluation error, and under
  `failurePolicy: Fail` that becomes a **general block**. Use `oldObject`, or `request.*` to
  decide by identity.
- **An empty exemption list in a negated `matchCondition`.** `!(x in [])` is **always true**,
  so the policy runs for every identity and denies everything, operators included. A minimum
  floor of identities is a gate assertion, not a convention.

**Testing an admission policy with the default e2e kubeconfig proves nothing** — k3d's
kubeconfig is admin and a member of `system:masters`, which is exempt, so the test passes
*because the delete was allowed*. Use `--as=system:serviceaccount:<ns>:<sa>` with a
non-exempt SA **and grant it RBAC**: without RBAC the `Forbidden` comes from RBAC and says
nothing about the policy. The RBAC message reads `cannot delete resource ... at the cluster
scope`; the policy's message names the policy.

Rollback is a values toggle — no rebuild.

## Image-digest admission warnings

`LoopRuntimeImageDigestWarnRatePresent` fires when the `loop-runtime-require-image-digest` policy, still in
warn mode, saw a pod admitted with an image `:tag` instead of `@sha256:<digest>`.

1. Find the workload: `kubectl get events -A --field-selector reason=FailedAdmission` or the
   API-server audit log for `loop-runtime-require-image-digest`.
2. A platform chart, sidecar or operator-rendered manifest using a tag is a defect in that
   source — pin it by digest there.
3. Only when the rate has stayed at zero for the 7-day soak may
   `vaps.requireImageDigestEnforce` be set to `true`; with violations still present the flip
   denies those pods.

Rollback is the same values toggle.

## Security and vault audit alerts

Separate runbooks covered delivery-security alerts and OpenBao audit alerts. Both are in git
at the SHA above.

OpenBao audits every request on two devices: `stdout`, which Promtail ships to Loki as
`{loop_runtime_component="vault-audit"}`, and `file`, at `/openbao/audit/audit.log` on a volume
of its own. It serves while one of them can record, and answers nothing when neither can.
Values and tokens are HMACs in both. Below, `kubectl` means
`kubectl --context <secrets cluster> -n secrets-system`.

### VaultAuditDeviceWriteFailing

1. `kubectl logs openbao-0 -c openbao | grep 'backend failed to log'` names the device.
2. `kubectl exec openbao-0 -c openbao -- df -h /openbao/audit`. On a full volume, read why
   rotation stopped (`kubectl logs openbao-0 -c audit-rotate`), copy the oldest
   `audit.log.<n>` off the volume and delete it. OpenBao writes again on the next request,
   with no restart.

### VaultAuditFileDeviceMissing

1. `kubectl logs openbao-0 -c openbao | grep 'sanity check failed'` says why the file could not
   be opened at start.
2. Make `/openbao/audit` writable by uid 100, then `kubectl delete pod openbao-0`. The KMS seal
   unseals the new pod; requests fail until it has.

### When Promtail ships no audit entry (VaultAuditLogStalled)

1. `kubectl --context <secrets cluster> -n monitoring get pods -l app.kubernetes.io/name=promtail`
   and the log of the one on OpenBao's node.
2. The entries missing from Loki are in `/openbao/audit/audit.log` and its rotated files.

## ArgoCDClusterWithoutController

A cell's ClusterCredential asks Argo CD to manage it, and no application controller reports
`argocd_cluster_info` for its API server: no controller reconciles the cell, and its
Applications have no sync or health status. Deploys to that cell never become active.

1. Each controller's view: `kubectl --context core -n argocd logs argocd-application-controller-<n>
   | grep -E 'shard|Ignoring cluster'`. Every controller should name the same shard for the
   cell, and one of them should not ignore it.
2. The pin: the cell's Secret `argocd/cluster-<cell>` carries `shard`, below the controllers'
   replica count, written from the ClusterCredential's `spec.argoCDShard`.
3. Controllers that started with a split view keep it: `kubectl --context core -n argocd
   rollout restart statefulset/argocd-application-controller`. In preprod, use the
   `preprod-clusters` action `experiment` with `argocd-controller-restart`.

## LoopRuntimeDeployDependencyDown

No loop-runtime-api replica has reached a dependency of the deploy path (`argocd` or
`gitea`) for 5 minutes. Deploys, rollbacks and promotions answer 503
`DEPLOY_DEPENDENCY_UNAVAILABLE`; sign-in, projects, logs and the rest keep serving, because
readiness checks only the database (#1016).

1. What the API saw: `GET /api/v1/health/deep` shows each dependency as `connected`,
   `auth_failed` or `unreachable`.
2. `auth_failed`: the token the API sends was refused. For Argo CD, check the account and
   token in the API's `ARGOCD_TOKEN` against `argocd-cm` and `argocd-secret`; for Gitea, the
   API's `GITEA_TOKEN`.
3. `unreachable`: check the dependency's pods and Service from core, and the network path
   from the API's namespace.
4. The alert clears 30 seconds after the dependency answers again; nothing has to restart.

## Related

- [`operations.md`](operations.md) — setup, tests, gates, credentials
- [`architecture.md`](architecture.md) — what the clusters contain
