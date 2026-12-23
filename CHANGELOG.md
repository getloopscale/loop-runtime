# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/) and this project adheres
to [Semantic Versioning](https://semver.org/).

> **History before 2026-09-11 is in git, not in this file.** The previous `CHANGELOG.md`
> held 4,802 lines and was removed in `4f728eb7a`. Recover it with
> `git show 4f728eb7a~1:CHANGELOG.md`, or read the release history with
> `git log --oneline`.

## [Unreleased]

### Added

- `LoopRuntimeEnvironmentNamespaceHeld` warns when a namespace of a deleted environment stays terminating for 15 minutes, and kube-state-metrics exports the environment label of namespaces. (#1180)
- The delivery outbox binds the pair a cell's agent read back, the `EnvironmentRelease` UID and the `EnvironmentStatusRecord` UID, and is the only authority on that binding (migration 000099, #1094). An acknowledgement carries `record_uid` next to `resource_uid`; whatever pair it names is bound at the next binding generation, and the UID or record it replaces is retired for good. A status carries `record_uid` too, and is judged on its pair before its sequence: a status of a pair the outbox has not bound is refused with `409 pair_not_bound` and, when nothing is pending for the environment in the cell and neither UID is retired, issues a `rebind` command in the same transaction. The agent carries a rebind without writing the release: it reads back the release and the record, creates the record when there is none, and acknowledges them under the rebind's claim, as it does an apply. A new record counts its statuses from 1 again.
- `EnvironmentStatusRecord`, the cell's durable count of the statuses its delivery agent reports for one environment, kept outside the `EnvironmentRelease` so the count goes on when the release is deleted and created again. One record per environment, named by its UID, in `loop-runtime-system`. The `loop-runtime-crds` chart installs it on cells only. Its name is its `environmentUID`, its `environmentUID` and `cellID` never change, and its `sequence` never goes back. The agent may get, create and update records in the platform namespace, and may not patch or delete them. `deliveryagent.StatusRecords` reserves each sequence by an update conditional on the UID and `resourceVersion` it read, or by creating the record at 1 when none was read; any change since the read is `ErrRecordContended`, and nothing is reserved. A record of another environment, another cell or another namespace is `ErrRecordForeign`, on read and on reservation. The agent starts using it when it reports statuses (#1094).
- The cell operator keeps a workload's replicas within the bounds of its canonical ScaledObject (#1071). An admission webhook (`scalebounds.Webhooks`) admits a Deployment created, under the name it is stored with, or its replicas changed through the Deployment or its `/scale` subresource, only within those bounds, whoever writes it, the operator included. The bounds hold every count KEDA 2.16 writes for the ScaledObject's configuration and every count of the HPA it derives: from the lowest of `minReplicaCount` (0 when unset), `idleReplicaCount` and a non-zero `fallback.replicas`, to the higher of `maxReplicaCount` (100 when unset) and that fallback count. While the ScaledObject carries `autoscaling.keda.sh/paused-replicas`, the bounds are that count. While the ScaledObject is there, the webhook refuses to delete the Deployment, by name, by collection or by removing its last finalizer, so a create admitted under an older configuration cannot land later: the ScaledObject goes first. The deletion of the ScaledObject ends its bounds. Before the ScaledObject exists, the replicas do not change. The webhook applies in the namespaces of the environments, fails closed, and refuses the change when the ScaledObject cannot be listed, answers 404 or holds a bound it cannot read. The resourceVersion of a write does not stop an autoscaler's decision made under an older configuration: the HPA controller retries a conflicting write with the same decision on a fresh read. The operator certifies a pause (`scalebounds.Chain.CertifyPause`) only when the guard is registered as expected, at the operator's address, and refuses a dry-run change in the Deployment's namespace with a refusal the API server reports as the guard's, when one read of the ScaledObject shows it targets the Deployment, paused at 0, with KEDA's `Paused=True`, and when the Deployment's scale, read after the Deployment, is at 0. After a mode change, it certifies the new floor (`scalebounds.Chain.CertifyFloor`), the lower bound of the ScaledObject, under the same registration and probe checks and only once the Deployment's scale is at that floor or above. Both certifications refuse a Deployment being deleted, then write the Deployment conditional on that read and check that the write moved its resourceVersion, so a write admitted under the older configuration conflicts and its retry meets the current bounds. They then read the ScaledObject again and fail if its UID or resourceVersion changed during the certification. `scalebounds.Chain.CreateRoot` creates a root's Deployment, at 0 replicas during a pause, and then its ScaledObject, and fails when the ScaledObject already exists, when either is stored other than sent during a pause, or when the Deployment was replaced before its ScaledObject was created. The kind cell now runs KEDA 2.16.1. The operator binary does not serve the guard yet.
- One chain scales each workload of an environment: its canonical ScaledObject and the HPA KEDA derives from it (#1071). The webhook of the scale guard (`scalebounds.Webhooks`, registered as `scale-chain.runtime.getloopscale.com`) admits a ScaledObject only under the name of the Deployment it targets (`scalebounds.ScaledObjectName`), and an HPA only under the name KEDA gives the HPA of that ScaledObject (`scalebounds.HPAName`) with the ScaledObject as its controller. A second ScaledObject or an HPA of its own for a workload, a ScaledObject or an HPA pointed at another workload or at anything but a Deployment of `apps/v1`, a ScaledObject that names its HPA and a ScaledObject whose name is longer than the 63 characters KEDA copies into a label are refused. An update that only takes owner references away from an HPA is admitted, so the garbage collector can release it. The owners of an HPA are judged through its `/status` too, whose strategy takes the request's metadata; only status writes that change the owners reach the webhook. `scalebounds.Chain.CreateRoot` refuses such a name before it creates the Deployment. A mode change is a new configuration of the same ScaledObject. The webhook applies in the namespaces of the environments and fails closed. The operator binary does not serve it yet, and it is not registered until the renderer emits the canonical ScaledObject in every mode.
- The exclusion webhook (`exclusive.runtime.getloopscale.com`) now refuses any change of a namespace's environment label by the operator and the fenced controllers too, and counts an empty value as a label (#1071). Before, only other users were refused, so the operator could turn an existing namespace into an environment, with ScaledObjects or HPAs in it that the chain admission would have refused. The label is set when the namespace is created and does not change.
- The cell operator also holds the retirement of a Service root while a request is in flight on one of its pods (#1071). Each pod a route reaches can run an in-flight sidecar (`routes.NewSidecar`): Envoy v1.40.2, a native sidecar that holds the pod's named port, proxies HTTP/1.1, h2c (as HTTP/2 to the app) and websocket upgrades to the app on the pod's loopback with no timeout of its own, and counts every request it holds open, a websocket for its whole life. After every router has dropped the root, the operator reads that count on each pod the root's Service selects, terminating pods included, with a GET to the sidecar's stats port at the pod's address; that port answers the stats and nothing else of Envoy's admin. A pod with no address, a pod that does not report, a Service with no selector, a Service port that does not target the sidecar, a pod whose app also holds the sidecar's port name, or a Service that is not the root's own object fails closed. `routes.SidecarStatsPolicy` is the NetworkPolicy that lets only the operator's pods reach that port. No rendered release carries the sidecar or the policy yet (#1153), and the operator gains no new permission.
- The `loopruntime-cell-operator` image: the binary every cell runs for delivery. `--controller=delivery-agent` runs the cell's delivery agent with leader election, reading the cell's key pair and the gateway's CA bundle from a mounted Secret. The `loop-runtime-admission-policies` chart deploys it as `loop-runtime-delivery-agent` when `cellDelivery.agent.enabled` is set, with the cell ID, the gateway URL and the credentials Secret; it is off by default until the cells get their certificates (#1094).
- The cell's delivery agent (`operators/internal/deliveryagent`): it claims the cell's commands from the cell gateway, writes each revision as the environment's `EnvironmentRelease` under its own ServiceAccount, reads it back from the API server and acknowledges what it read, so the outbox compares the cell's content with the command's. It writes only a newer revision, and only over the release it read; a refusal of the API server's admission gives the command back, a refusal of its content fails it. The agent finds the release's namespace and epoch in the cell's `EnvironmentRegistration`, which its ServiceAccount may now read in `loop-runtime-system`. Not deployed yet: the binary and chart follow (#1094).
- `EnvironmentRelease` carries the revision's snapshot as the outbox holds it (`spec.snapshot`, required). The agent acknowledges its SHA-256, and the admission policy refuses a changed snapshot under the same revision (#1094).
- `pkg/cellapi`, the contract of the cell API in one place: its routes, bodies, answer codes and the client a cell's delivery agent calls the gateway with. The gateway serves the same types. The client sends each reply as one JSON object of the contract's fields, does not follow redirects, reads a claim's answer up to a configured size, and tells a refusal (with the code the agent acts on) from an answer it cannot know, which it reports as `ErrUnavailable` so the agent sends the same request again. The cell's key pair and the gateway's CA bundle are files, read again when one changes, so the issuer rotates them by replacing the files; TLS 1.3 only (#1094).
- Team invites for an address with no LoopScale user yet (`team_invites`, migration 000097). `POST /api/v1/teams/members` with such an e-mail address answers 202 with the invite instead of `USER_NOT_FOUND`; a username that names no user is still `USER_NOT_FOUND`. Inviting the same address again refreshes its one pending invite. An invite lasts seven days and holds a seat until it is accepted, revoked or expires: the seat limit now counts members plus pending, unexpired invites, so a team cannot hand out more invites than seats. The limit is checked in the transaction that takes the seat, under a lock per team, so two requests never both take the last one; refreshing an invite, or adding the person an invite was for, takes no new seat. A request names the person by username or by e-mail address, not both (400). Inviting an address whose person signed in and accepted the invite while the request ran answers 409 `ALREADY_MEMBER`, and a seat limit or a seat count that cannot be read answers 503 `PLATFORM_DEGRADED`, as the plan limit middleware did. loop-console accepts an invite under the same seat lock (getloopscale/loop-console#885). `GET /api/v1/teams/members` lists the pending invites (`invites`, expired ones marked `expired`), and `DELETE /api/v1/teams/invites/{inviteID}` revokes one (admin, 404 `INVITE_NOT_FOUND` when the team has no such pending invite). Adding a person who has a user drops the pending invite to their address. loop-console accepts an invite when the invitee first signs in with that address verified (getloopscale/loop-console#880).
- The loop-console chart sets `EARLY_ACCESS_FIRST_WAVE` from `config.earlyAccessFirstWave`, the early access wave whose new accounts get the first wave's limits (getloopscale/loop-console#879). Staging and production name `2027-01-first`. The schema refuses a name the console would refuse.
- An Account can hold a limit above its plan for one metric (`account_limit_overrides`, migration 000096): `tenants`, `projects`, `environments` or `seats`, with a reason, a source (`operator` or `wave:<name>`) and an optional expiry. Every plan check of the engine and `GET /internal/v1/tenants/{tenantID}/plan-limits` use the larger of the plan's limit and the active override, so an override never lowers a plan or caps an unlimited one (getloopscale/loop-console#879).
- The cell gateway's reply routes: `POST /v1/cell/commands/{id}/acknowledge`, `/defer` and `/fail`, and `POST /v1/cell/statuses`. Each one acts as the cell of the client certificate, on the command of the path and the claim of the body; a body that names a cell is refused. A deferral waits 0 to 3600 seconds, and a deferral or failure gives a reason of 1 to 1024 bytes. Every answer of the cell API carries a `code` the agent acts on: `claim_not_current` (drop the command; it comes back in a later claim if still due), `status_ahead_of_ack` (keep the status and report it after the acknowledgement), `status_stale` (drop it), `digest_diverged`, `uid_not_bound`, `uid_retired` and `operation_not_supported` (refused for good), `invalid_request` (malformed; sending it again cannot succeed) and `unavailable` (the outcome is unknown; send the same request again, which every route makes safe). An acknowledgement whose answer was lost is accepted again. The outbox's refusals of a malformed request now wrap `ErrDeliveryInvalidRequest`, and the outbox refuses text PostgreSQL cannot hold (a NUL character, invalid UTF-8) as malformed instead of failing on it. Any error the database returns every time for the same arguments (a data exception, a check violation, or the functions' own refusal of an argument) also counts as malformed, so the agent never resends what cannot pass. A resource UID is at most 128 bytes (a Kubernetes UID is a 36-byte UUID; migration 000095 bounds the tables too): a longer UID could be bound and then never retired, because the key of the retired UIDs holds it and a B-tree key is at most 2704 bytes (#1094).
- A cell gateway in the API that serves the cells' delivery agents over mutual TLS (`LOOP_RUNTIME_CELL_GATEWAY_*`; off when no address is set). A cell is known only by its client certificate: a leaf sent alone and issued directly by a CA in the configured bundle, naming the clientAuth extended key usage, not a CA and unable to sign certificates or CRLs, still valid, with one URI SAN `spiffe://<trust domain>/cell/<cell ID>`. Every request, not only every handshake, verifies the certificate again against the bundle on disk, so a certificate that expired or whose CA left the bundle is refused on a connection opened before, and the answer to the first request at or past `LOOP_RUNTIME_CELL_GATEWAY_MAX_CONNECTION_AGE` (5 minutes by default) closes the connection, so the next request makes a new handshake. Every request also checks that the cell's status is one the gateway serves: active, draining or maintenance (a cell in maintenance takes no new placement, but its environments still need rollbacks and deletions); any other status, including one added later, is refused (migration 000094 updates the comment on `cells.status`). `POST /v1/cell/commands/claim` hands the authenticated cell its due commands under a new claim, on the worker pool; nothing in a request can name another cell. The key pair and the CA bundle are files the gateway reloads when they change, so the cell identity issuer rotates them in place, and credentials that do not load refuse every handshake (#1094).
- Verified acknowledgements and statuses of the delivery outbox (migration 000093). A cell's agent acknowledges a command only under the command's current, unexpired claim, judged on the database's clock with the command's row locked, and with the resource UID, generation and snapshot digest it read back after the write. A read-back digest other than the command's blocks the command, which nothing delivers again. The same reply sent again after a lost response is recognised and changes nothing. The first acknowledgement of an environment in a cell binds the UID it read back (`delivery_cell_states`). A later one must name that UID, unless it names the bound UID as gone; then the old UID is retired for good (`delivery_retired_uids`), the status taken from it is forgotten, and a retired UID is never bound again. A reply sent again is recognised only with the same UID named as gone. A status is accepted only from the bound UID, for the acknowledged epoch, for a revision whose command the cell acknowledged under that UID with the status's digest, and with a sequence above the last one accepted, which the cell keeps outside the resource so it never restarts. A status whose acknowledgement can still come is refused until it arrives; the status of a blocked or unknown revision is refused for good. Acknowledgements and statuses are functions of the migration that only the worker role may call, each one statement that commits before it returns, and they refuse a NULL or malformed argument. No serving role writes the new tables directly; the request role reads cell states in its tenant's scope (#1094).
- The delivery outbox of the cell delivery path, in the API's database (migration 000092). Each environment gets an immutable UUID (`delivery_environments`) whose revision and placement epoch counters outlive its deletion. A delivery revision, its normalized snapshot and the command that carries it to the environment's cell (`delivery_revisions`, `delivery_commands`) commit in one transaction, numbered one after the other under the environment's row lock. An operation ID that already recorded a revision gets it back when its kind and request digest match, and is refused otherwise. One operation per environment is in flight until its terminal decision settles it. Compensations, deletions and moves are refused for now: a compensation must restore the content that was active before the operation it cancels, and the outbox does not record activation yet. A cell's agent claims its due commands under a lease measured on the database's clock, each claim with its own identity; a command is claimed again only once its claim has expired, and then behind the commands that waited. Only the current, unexpired claim of a pending command of that cell can give it back for a later attempt or fail it, and a claim found expired loses its identity for good. A new revision supersedes the older pending command of the same environment and cell, so a cell is only ever handed the newest one recorded for it. The request and worker roles write none of these tables directly: they read the rows their policies show and call the migration's functions, which run as the schema's owner and hold the rules of each transition, and only the worker role can call the ones that claim, give back and fail. Every function refuses a NULL argument, and every rule that grants a claim authority fails closed. Those three run only on the worker pool, as statements the database commits, so no caller's rollback brings a dropped claim back. A trigger holds the same order under the functions: a command that left pending never changes again, a command keeps its key and its attempts only grow, a superseded or failed command loses its claim, and an environment's revision counter and placement epoch only grow. Nothing serves these commands to a cell yet (#1094).
- The delivery contract of a cell, ahead of the cell operator: the CRDs EnvironmentRegistration, CellEnvironment and EnvironmentRelease, which each cell installs in its own release, `loop-runtime-delivery-crds`, before its admission policies (chart `loop-runtime-crds` with `values-cell.yaml`; core installs its own CRDs with `values-core.yaml`), and in `loop-runtime-admission-policies` (on cells, `vaps.cellDelivery`) the ServiceAccounts and ClusterRoles of the delivery agent and the cell operator with the ValidatingAdmissionPolicies that bind every write of theirs to the namespace's CellEnvironment. A missing parameter denies every write, an EnvironmentRelease must name the namespace's tenant, project, environment and epoch and raise its revision, the agent never touches finalizers or status, the operator never changes a release spec and writes only labelled, digest-pinned, unprivileged objects in delivery namespaces. The registration also carries the environment's execution profile (ServiceAccount and PriorityClass), its limits (replicas and per-container CPU, memory and ephemeral storage) and the Secrets its objects may reference, and the operator's writes are held to them. Only the tenant controller writes the registration and the parameters. The tenant controller has to hold each CellEnvironment with a finalizer until its namespace is empty: the API server resolves the parameter before anything else, so a namespace whose parameter went first cannot finish terminating. The CI job `operator-admission` runs these checks against a Kubernetes 1.34 API server (#1066).
- The validation of staging and preprod deploys an app on every cell. The `every-cell` journey lists the cells of the ClusterCredentials on core, signs up one account per cell, pins its team to the cell through `POST /api/v1/admin/tenants/pin`, deploys the probe app, and waits for an ACTIVE release that answers. It checks that the Tenant resource names the cell and that the app's Rollout runs there alone, then removes the project, the team and the account. A cell that cannot deploy fails the run. Before, every validation tenant landed on cell-0, and preprod's cell-1 went unreconciled for hours unnoticed. Staging and preprod turn the admin routes on (`loopRuntimeAdminApi`). Their operator secret, `api-admin-service-auth-secret`, is made once by `seed-aws-platform-secret.sh` and reaches the API through the new ExternalSecret `loop-runtime-api-admin` (#1002).
- The alert `ArgoCDClusterWithoutController` (critical) fires when a cell whose ClusterCredential asks Argo CD to manage it has had no application controller reporting it for 10 minutes. loop-runtime-api publishes `loop_runtime_cluster_credential_argocd_server{cell,server}` for every such cell, and the alert compares it with Argo CD's `argocd_cluster_info`, which only the controller that owns a cluster reports. Its runbook is in `docs/runbooks.md` (#1002).
- The preprod capacity run keeps, for each step, the placement decisions the platform made during it by rule (`steps[].placement_rules`, from `loop_runtime_placement_decisions_total` in the metrics store), so a run shows whether the load rule placed its tenants or the tenant-count fallback did. A step during which an API replica restarted keeps none (#980).
- The preprod capacity run keeps, after each step, the run's tenants and their active app pods on each cell with the cell's free CPU, in `capacity.json` (`cells`) and as a table in the summary. It stops and fails with `placement imbalance` when at least two of its tenants all run on one cell while another cell had more free CPU both when the run began and at the end of the step: such a run measures one cell, not the platform (#980).
- Load-aware tenant placement. The metrics store records, per cell, from the cell's kube-state-metrics: the CPU and pod slots of its Ready, schedulable nodes, the CPU its active pods request (scheduled or still pending), its scheduled pods and the time of its latest sample (group `loop-runtime-cells` of `tenant-app-recording-rules.yml`). The API reads those series every 30 seconds and places a new tenant on the eligible cell with the most free CPU, then the most free pod slots, then the fewest tenants. Each tenant placed after a cell's sample reserves 500m there until the next sample sees its pods, so a burst of signups spreads over the cells. A cell's sample missing or older than three minutes makes the decision fall back to the tenant count; `loop_runtime_placement_decisions_total{rule}` counts `usage`, `tenant_count` and `tenant_count_fallback`, and the fallback is logged with its reason. Placement sends no request to a cell's API server (#980).
- `POST /internal/v1/tenants` creates a customer tenant on the cell the placement engine picks, with its owner membership and, when asked, the account's subscription, in one transaction under the placement lock. It answers the owner's existing team on a repeated signup and the same tenant on a retried request, and refuses a team past the account's limit (409 `tenant_limit_reached`). Only the service accounts in `LOOP_RUNTIME_TENANT_PROVISIONERS` may call it, with a projected token for `loop-runtime-api`; the helmfiles allow loop-console wherever it is installed, and the `loop-console` chart mounts that token and sets `ENGINE_IDENTITY_TOKEN_FILE` (#980)
- The preprod capacity run keeps, for each step, the deploy path's numbers over the step from the metrics store: the most Applications waiting in Argo CD's reconciliation and operation queues, the reconcile p95, the repo server's git request p95 and most pending requests, and the syncs that failed, in `capacity.json` (`deploy_path`) and as a table in the summary. A series the store does not have reads "no series", not zero. The repo server's metrics Service carries the `prometheus.io` scrape annotations, as the controller's already did, so the store has its series (#969).
- Preprod: a read-only identity for infra-live's `diagnose` action. The stage middlewares binds the group `loopscale:diagnose` on core, build and the cells to get, list and watch on pods, workloads, Services, events, nodes, ingresses, Traefik routes, Argo CD applications, Karpenter node pools and claims and HPAs, and on core to a GET of the metrics store's query API through the service proxy on `metrics-store:9090` alone. It gets no Secret, ConfigMap, log, exec, attach or port-forward, and nothing on the secrets cluster.
- Preprod: Karpenter 1.15.5 on every cluster (core, build, cell-0, cell-1, secrets), with its CRDs, at the `loop-runtime-platform` PriorityClass, and the `karpenter-nodes` chart that turns infra-live's `LOOP_RUNTIME_AUTOSCALING` into one EC2NodeClass and one NodePool per pool. The chart refuses a pool without a CPU or memory limit, with GPU or accelerated types, sizes of 8xlarge and up, or reserved capacity. `infra/preprod/sync.sh` requires the variable, and the secrets phase installs Karpenter before OpenBao. The charts are mirrored and pinned by digest like the others. Staging, on the emulator, installs none (getloopscale/infra-modules#81).
- `loop-runtime-api` chart: `autoscaling` adds a HorizontalPodAutoscaler on CPU and leaves the Deployment's replica count to it. Preprod turns it on, from 2 to 4 replicas at 70% of the CPU request (getloopscale/infra-modules#81).
- `infra/preprod/capacity.sh` measures how many apps the platform installed on preprod holds, run by the action `capacity` of getloopscale/infra-live's `preprod-clusters`. It signs tenants up and deploys apps through the public API in steps (10, 25, 50, 100, 200 by default), puts an open-loop HTTP load on every running app, and records per step the deploy success rate, time to ACTIVE and edge latency percentiles, the edge error rate, nodes and requested CPU, memory and pod slots per cluster, an estimated cost and the first saturated resource. It stops at the first step that breaches an objective or a cost, time or node cap, each a `LOOP_RUNTIME_CAPACITY_*` parameter with a safe default, and deletes everything it created, also on failure (#948).
- A validation round whose journeys failed keeps the logs of the services they go through before it ends: loop-runtime-api, loop-console, loopdatabases, everything in `loop-runtime-tenant-databases`, and every pod in the namespaces of the failed groups' tenants on every cluster, since the round started, with what a restarted container printed before. On staging they sit next to the validate log in `<sha>.services/` on the host, so they outlive the nightly rebuild that empties Loki; on preprod they go into the run's evidence with the same secrets taken out as from the log (#926).

- `POST /internal/v1/events` records an event a platform service posts for a tenant, and the console delivers it to the tenant's webhooks like a deploy event (getloopscale/loop-databases#18). The caller is authenticated by a projected service account token for `loop-runtime-api`, checked by TokenReview, and may post only the event types `LOOP_RUNTIME_PLATFORM_EVENT_SOURCES` lists for its account (chart `config.platformEventSources`); deploy types stay the API's own. An event is recorded once per caller and `idempotency_key`: the same key again answers 200 with `"created": false`. A new event answers 201, a type the caller may not post 403, an unknown tenant 404, and a body over 16 KiB 413. Its `payload` is the webhook body and names its own `event`.
- Tenant app routes cap the request body at the plan's `app_request_body_mb`, 32 MiB on every plan (migration 000082, with the sources of the number). The API renders the cap beside each route as a Traefik buffering middleware, `<app>-body-limit` in the app's namespace, so it reaches the cell with the route. A body over the cap gets `413` from the edge before it reaches the app; the response is not held, so Server-Sent Events and token streams reach the client as the app writes them. Every render path reads the plan and its cap from `manifests.ResolveTenantPlan`, and a plan without the row fails the render instead of guessing. The probe app answers `POST /size` and `GET /stream`, and step 1d of the app lifecycle journey checks the 413, a 1 MiB body that arrives whole, and a stream that arrives event by event. (#678)
- `GET /internal/v1/tenants/{tenantID}/plan-limits` answers a tenant's plan and every limit of it (hard and soft, `null` for none) to the platform services that enforce one themselves, loopdatabases first (getloopscale/loop-databases#18). The caller authenticates by workload identity: a projected service account token for the audience `loop-runtime-api`, checked with a Kubernetes TokenReview, from an account listed in `LOOP_RUNTIME_PLAN_LIMITS_READERS` (chart `config.planLimitsReaders`, which also binds the API's service account to `system:auth-delegator`). No token or an invalid one is 401, another account 403, a review that cannot run 503. Staging and preprod allow `loop-runtime-data-plane:loopdatabases`.
- Every plan caps the size of a customer database (`database_size_mb`): starter 512 MiB, pro 1 GiB, team 2 GiB, enterprise 3 GiB. The enterprise cap is what the 5 GiB tenant cluster volume holds after its WAL, and the others are set against Neon's, Supabase's and Render's published plans; the migration gives every source (getloopscale/loop-databases#18).
- Every plan caps the size of the image a build pushes (migration 000080, metric `image_size_mb`): Hobby (starter) 1 GiB, Pro and Team 4 GiB, Enterprise 6 GiB, in compressed layers as ECR reports them. When a build completes, the API measures each of its images, the image inside BuildKit's OCI index without the attestation. A built image over the cap is deleted from the tenant repository with its cosign signature and SBOM attestation, and the build fails before any release, with the image's size, the cap and the plan; the app keeps serving its current release. A reused image over the cap, after a move to a smaller plan, fails the build too and is kept, since a release may run it. With `config.tenantRegistryEcr` on, the API's role needs `ecr:BatchGetImage` and `ecr:BatchDeleteImage` on the tenant repositories, besides `ecr:DescribeImages` (#681).
- Preprod has a console account, `admin@getloopscale.com`: the validation seeds it from the secret `loop-runtime/preprod/console-admin`, the console-admin journey runs on preprod, and a person can sign in afterwards to look at what a run left (#882).

- The database entry journey (`db-entry`) checks that one tenant's credential is refused on another tenant's database, both ways, with a second tenant validate.sh seeds (`$IDENTITY-peer@getloopscale.com`). Preprod runs `db-entry`, its app lifecycle journey reaches the entry from an app on the cells, and a preprod run refuses to start when its machine cannot open TCP 5432 to the entry (#732).
- The tenant and preview operators read `TENANT_DATABASE_INTERNAL_CIDRS` (chart value `config.tenantDatabaseInternalCidrs`): private ranges no wider than /24, where the database entry's internal load balancer sits, which tenant apps may reach on TCP 5432 alone. Preprod sets the two ranges infra-live reserves for it, 10.50.143.240/28 and 10.50.159.240/28 (#732).
- Preprod: customers reach their databases at `<id>.db.preprod.getloopscale.app` through an internet-facing network load balancer in front of loopdatabases-proxy (tag `loopscale:edge=databases`), and the apps on the cells through an internal one at 10.50.143.250 and 10.50.159.250, in the ranges infra-live reserves (tag `loopscale:edge=databases-internal`). Both send TCP 5432 with a PROXY v2 header; the proxy trusts and admits only those balancers, and presents a certificate cert-manager issues from Let's Encrypt by DNS-01 on Cloudflare, checked through public resolvers because the VPC's private zone answers for the database names. The tenant pooler admits the proxy alone. The loopdatabases-proxy chart takes `service.annotations`, `service.loadBalancerClass`, `internalService`, `networkPolicy` and `certificate` (#732).
- A `PostgresParameterGrant` keeps one role of a tenant database cluster allowed to SET one parameter. `platform-postgres` declares one per `parameterGrants` entry, and the platform operator checks it every ten minutes, and at once when the spec changes, with a Job of `loop-runtime-ops grant parameter` under the cluster's restore account, granting it again when it is missing. Ready, `lastCheckedAt` and `lastCorrectedAt` give the result, and `loop_runtime_postgres_parameter_grant_ready`, `_failures_total` and `_corrections_total` count it. staging and preprod keep `loopscale.read_only_reason` settable by `loopdatabases_provisioner` (#736).
- Tenant app pods run at the PriorityClass of their tenant's plan: `loop-runtime-tenant-starter` (100), `loop-runtime-tenant-growth` (500, pro and team) or `loop-runtime-tenant-enterprise` (1000). Under node pressure the scheduler keeps a paid app before a free one. The cell helmfile's `tenant-priority-classes` release installs all three on every cell, and adopts the ones the tenant operator created before. The deploy, the domain provisioner, the scaler, promotion and rollback all read the plan from `manifests.ResolvePlan`, so a scale or a domain change keeps the deployed pod template and restarts no pod. A build whose tenant plan cannot be read fails instead of deploying at the wrong priority. The first render after this change restarts each running app once (#682).
- `infra/preprod/preflight.sh platform` scans every image preprod pins with Trivy, with the publish gate's policy (CRITICAL and HIGH, fixed only), and refuses the install when one has a finding or cannot be scanned. `infra/tools/tools.lock` adds trivy and oras (#670).
- After each publish on develop, `release-artifacts.yml` opens a pull request that moves preprod's pins of this repository's images to the newest builds (`infra/preprod/pins-pr.sh`, branch `preprod-image-pins`), with the GitHub App's token; later publishes update the same pull request. `infra/preprod/images.sh --update` does the move. `CI gate` now requires the pin check on a pull request that changes the pins, and only there (#670).
- `infra/preprod/install.sh platform --stage <secrets|core|build|cell-0|cell-1|middlewares|verify>` runs one stage of the install alone, so a pipeline can give each stage a job and retry only the one that failed; without `--stage` every stage runs, as before. `core` and `build` write `LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME` and `LOOP_RUNTIME_LOKI_ALB_DNS_NAME` to `$INSTALL_OUTPUTS_FILE` as `KEY=value`, and a stage that needs them reads them from the environment or finds them in the clusters. (#660)
- `infra/tools/tools.lock` pins kubectl, helm, helmfile, cosign, yq, jq and the AWS CLI for linux/amd64 and linux/arm64, each with its sha256, and `infra/tools/install-tools.sh <tools.lock> <destination> [platform]` installs them, checks every download before it installs any and writes `<destination>/tools.lock.sha256`, so a destination that already holds the lock is left alone. The staging host installs its tools with it; kubectl stays at v1.35.0 there until the staging clusters move from Kubernetes 1.34 to 1.37 (#658). (#647)
- `infra/preprod/install.sh` runs `infra/preprod/preflight.sh` before it changes anything: it checks the AWS credentials, the API of every cluster of the phase, the Prometheus Operator CRD downloads, and downloads every chart the phase installs, with the remote dependencies of the local charts. It names every problem in one run, so a chart repository that does not answer stops the install before the first sync and not inside it. (#652)
- Migration 000078 adds `early_access_grants`, the hashed addresses allowed to create an account while loop-console's early access gate is on, and the chart's `config.earlyAccessGate` sets `EARLY_ACCESS_GATE`. The staging and prod overlays turn the gate on. (getloopscale/loop-console#844)

### Changed
- The API and the controller refuse to start with `LOOP_RUNTIME_PROGRESSIVE_DELIVERY=false` (#1212). Without progressive delivery an app that had an HPA of its own cannot move to its canonical ScaledObject through the current delivery path: the KEDA admission webhook refuses the ScaledObject while the HPA exists, and Argo CD prunes the HPA only at the end of the sync. The refusal goes when the cell operator prunes the conflicting autoscaler before it creates the new one.
- Without progressive delivery, the renderer scales an autoscaled app with its canonical KEDA ScaledObject in every mode, named `<deployment>-scaledobject` and targeting the Deployment, and emits no HorizontalPodAutoscaler of its own (#1071). KEDA derives the only HPA, so the chain admission of the cell operator admits the release. The minimum is the configured one, at least 1, or 0 to scale to zero; the cooldown is set only for scale to zero. With progressive delivery the renderer still emits the Argo Rollout and its HPA until the canary pull requests replace the Rollout.
- The cell API's acknowledgement no longer takes `replaces_uid`, and the answer code `uid_not_bound` is gone: a cell no longer proves that a UID it read is gone. The outbox binds the pair the agent read after its claim and retires the one it replaces (#1094).
- Staging and the AWS emulator e2e workflow run aws-emulator v0.5.4, with the SHA-256 of both binaries from the release. On v0.5.3 the emulated ECR held every layer in the emulator's memory, which held 9.4 GiB of resident memory on the staging host after one validation run, and the image size cap journey failed with 413 on 7ca64afd5. From v0.5.4 the layers are files under `EMULATOR_ECR_BLOB_DIR`, which `infra/staging/systemd/aws-emulator.service` sets to `/var/lib/aws-emulator/registry` and creates as its `StateDirectory`, since the emulator refuses to start without a directory it can write, and `EMULATOR_ECR_MAX_STORED_BYTES` is a budget on disk. It reaches the host at the next nightly rebuild (paulohenriquevn/aws-emulator#68).
- The cell operator holds the retirement of a Service root while anything in the cell may still route to it (#1071). It reads each Traefik replica's runtime configuration and matches the Kubernetes Service every service was built from, whatever Traefik named it. It refuses while a routing object of any namespace names the root, a replica does not answer, a replica still builds a service from the root, or a replica has not built exactly the Services that the routing objects of the root's namespace lead to, a TraefikService no route uses included. Each read of a replica is bounded (30 seconds by default), and its connections close with it. The barrier also refuses an operator write of a route, an error page or a tap destination that leads to a retiring or gone root, to a Service of another namespace other than the scale-to-zero interceptor, or to another provider's service by name. Traefik serves its API on an entry point that listens on the pod's loopback only (127.0.0.1:9001, `/api` alone), which the operator reaches through a port forward: the cell delivery roles grant it `create` on `pods/portforward` in the `traefik` namespace (`cellDelivery.routerNamespace`) and nothing else, and the cell installs the admission policies after Traefik.
- `infra/staging/grant-early-access.sh` takes the wave as its second argument: `grant-early-access.sh <context> <wave> <email>...`. It checks the name as the console does before it reaches the cluster. The validation grants its identities in `validate`, as before.
- cert-manager names a Certificate as the owner of the Secret it writes (`enableCertificateOwnerRef`), on every cluster. Deleting a Certificate now deletes its Secret, and the cell operator can tell which root a Secret write depends on (#1071).
- The staging validation runs in a unit of its own, `loop-runtime-staging-validate.service`, which the deploy starts after a successful deploy, under the same platform lock; no timer starts it. Its time limit, 62 minutes, is the 300 s it may wait for the lock plus the budget `infra/staging/journey-plan.sh` works out from the group durations staging records in `infra/validate/environments/staging-journey-durations.json`: the slowest of the groups' total over the two places, the longest-first schedule and the screen pass after the validation identity's groups, plus 15%, plus the preamble. The groups start longest first by that file, and a group that would end past the round's deadline is not started and says why, where the deploy unit's 60 minutes used to stop the round halfway. A group that takes more than 20% over its recorded time is named in a warning. A head whose deploy succeeded and that has no `staging/validate` at all, because the rebuild took the lock first or the unit did not start, is handed to its validation again by the next run of the deploy timer, and a deploy installs the commit's own `deploy.sh` so the timer has that check. The file changes by pull request only, citing the rounds it comes from. `task staging:deploy` installs the new unit and `validate-deployed.sh`, and with `STAGING_DEPLOY_TIMER=stopped` leaves the timer as it is (#1123).
- Staging and the AWS emulator e2e workflow run aws-emulator v0.5.3, with the SHA-256 of both binaries from the release. On v0.5.2 `BatchDeleteImage` freed only the manifest of a deleted image, so its layer blobs kept counting against `EMULATOR_ECR_MAX_STORED_BYTES` and, once a day of builds had spent the 8 GiB budget, every blob upload to the emulated ECR got 413, which failed the image size cap journey on bc38e777a. A delete now frees the blobs no image left in the repository references (paulohenriquevn/aws-emulator#68).
- A build receives its source as one verified archive and runs no Git. An upload, a GitHub push and a preview each pack the source into a canonical tar.gz (entries in lexical order, fixed owner, mode and time), store it under a key of its own, `<tenant>/source/sha256/<digest>/<object id>.tar.gz`, in the source bucket, and record the reference a deploy names in `source_archives` with the id of the object it resolves to (migration 000091). Every store writes a new key, named after its publish attempt, and is never written over; a second reference of an archive reuses the object an earlier one resolves to. A reference resolves only once its object is stored: a failed store leaves nothing a deploy can name. A deploy resolves its reference again once its build row exists, under the build lock, and the build names the exact object, so a collection between the first check and the build cannot leave the build without its source. The reference is the commit for a push or a preview and `ch-<digest>` for an upload, whose answer now also carries `source_digest` and `source_size`; `api/openapi/engine.yaml` states that answer, with `commit_sha`, `source_digest`, a positive `source_size` and `apps` required. A deploy whose reference has no archive is refused before a build exists with 404 `SOURCE_NOT_FOUND`. A source whose canonical archive, with the directories an upload only implied, has more entries than the clone step accepts is refused before it is published. The clone step downloads the archive and runs `source-unpack`, which checks its length and SHA-256 before it writes a file, and extracts from the same open file into a private directory of the workspace: no links, devices or FIFOs, no absolute paths, no path leaving the workspace, and a budget on entries, bytes per file, total bytes and the decompressed stream. An archive whose bytes differ from the recorded digest fails the clone step and no build step runs. The digest proves the object is the one recorded at upload, not that its content is safe; the extraction rules above apply to every archive. The clone-runner image carries `source-unpack` and no longer carries Git, and is built from the repository root (#1072).
- The builds bucket keeps a source as long as a build references it: the API deletes an archive only when no build names its reference and nothing recorded or resolved it in the last 7 days, hourly, in batches of 500 (`source-archive-collector`). It queues the removal of each object in `source_archive_deletions`, by its object id, in the transaction that drops the references, under the lock a publish and a resolution take, and removes that exact key afterwards, so a removal cut short finishes on a later run. Each run reads every page of the queue in key order, and a removal that fails stays queued with its failure count, its last error and the time it is due again (a minute after the first failure, doubling up to a day), so one row that keeps failing no longer holds back the rows behind it; a run that left work after a failure reports it. A publish of the same archive while a removal is queued writes another object, and a removal is refused while a reference still names its object, so a late delete, one whose database connection dropped while it was in flight, never reaches an object a later publish stored. A publish runs in two transactions, each under a key share lock on its team's row and then the archive's lock: the first records the reference as not resolvable and one attempt (`source_publications`); the second checks the team, the reference and the attempt again, stores the object with both locks held and confirms the reference with the attempt's object id, deleting only its own attempt. A publish whose team or attempt is gone stores nothing. A publish retried after its answer was lost stores nothing new, and its provenance adds no row when it matches the latest one recorded for the reference. Deleting a team locks its row first and queues the removal of every object the team's references name and every object its unfinished attempts may have stored; collecting a reference does the same for the attempts it drops. A store request already sent when the database connection drops may still land later: the `source-archive-reconciler` loop, every 6 hours, drops attempts unfinished for 2 hours with their reservation, under the archive's lock, so a write that resumes later finds its attempt gone and stores nothing; then it reads the bucket one page of 1000 keys at a time, accounts for each page in one query and removes under the archive's lock, after checking again, each object, the objects of deleted teams included, that no reference, attempt or queued removal accounts for. The 2 hours only schedule that recovery; no step relies on a write finishing in time. It reports `loop_runtime_source_reconcile_duration_seconds`, `loop_runtime_source_reconcile_objects_examined_total`, `loop_runtime_source_reconcile_orphans_removed_total`, `loop_runtime_source_publications_pending` and `loop_runtime_source_publication_oldest_age_seconds`. So an object nothing accounts for is removed by a later run of the reconciler; it is not removed at once. With the MinIO store the reconciler also aborts multipart uploads under a source prefix that started more than 2 hours before; with the AWS store, whatever its endpoint (an emulator or a gateway included), it aborts none and relies on the bucket's lifecycle rule for incomplete multipart uploads (#1088). The separate controller binary runs the collector and the reconciler too, on the worker database pool, and refuses to start with no object store or with a pool that cannot cross tenants. A redeploy of a retained build needs no new upload, however old the build is. Builds made before this release have no stored source and there is no migration for them: a redeploy of one is refused with 404 `SOURCE_NOT_FOUND`, and the message says the source of that build is not stored and to deploy the project again with `loopscale deploy` or a push. `infra:install:core` no longer applies a MinIO lifecycle job, and the Pulumi buckets no longer expire `loop-runtime-builds`: sources are removed only by reference, never by age. In the MinIO profile the dependency cache moves to a bucket of its own, `loop-runtime-build-cache`, which has no expiry yet (#1095). The 30-day rule an earlier job added to `loop-runtime-builds` stays on an existing MinIO until it is removed by hand (`mc ilm rule ls`, then `mc ilm rule rm --id <id>`). A tenant's MinIO policy covers its prefix in both buckets, read only in the source bucket and read and write in the cache bucket, so only the API publishes and removes sources, and every reconcile rewrites it. `tools/admin-evict-tenants.sh` deletes tenants through the API eviction, so their source objects are queued in the same transaction, and the background pool guard checks its cross-tenant reach on the source tables too. The reconciler removes an orphan under its team's key share lock as well, so a team deletion waits for a removal in flight; a run that keeps an orphan after a failure, or cannot tell whether an old multipart upload still belongs to a publish, reports itself incomplete, and an upload whose object a publish in flight still accounts for is never aborted, whatever its age. A finished Job of the same name is deleted by its UID before the new one is created. The background pool guard also requires that the worker can run each command the source loops run on every row of `builds`, `source_archives`, `source_publications`, `source_archive_deletions` (SELECT, INSERT, UPDATE and DELETE) and `tenants` (SELECT, and UPDATE for the key share lock), through a permissive policy whose USING and WITH CHECK admit every row, and that no restrictive policy applies to it, directly, through `public` or through a role whose privileges it inherits (a membership without inheritance does not apply a policy). A retried eviction that finds the tenants already gone answers 200 with nothing queued, and each run of `tools/admin-evict-tenants.sh` names its pod apart. (#1072).
- A build records the digest and size of the source archive its reference resolved to. The source is resolved again after the build row is committed: another object of the same archive is accepted, other bytes fail the build with `SOURCE_CHANGED`, and a reference collected in between fails it with `SOURCE_NOT_FOUND`, with no workflow submitted. A redeploy builds the archive of the build it repeats. Signed images are reused only from builds of the same archive, and the collector keeps an archive only for builds recorded with it. A submission whose build was reaped or cancelled while it waited starts no workflow, and emits `build.started` or fails the build only when its own transition wins. The clone step publishes the unpacked tree by one rename into its own directory of the workspace volume, records the archive beside it, resumes after a crash before or after the rename, and every other step mounts only that directory as `/workspace`. A push and a preview hand the digest and size of the archive they packed to the build, so its first resolution already refuses other bytes. A submission that cannot read its build back before the workflow fails the build instead of leaving it QUEUED. Two clone attempts on one workspace take a lock on the destination and run one after the other, so one never publishes a tree the other is still extracting, and the private directories of the attempts live in `.source-unpack` beside the destination, which no destination may be or sit in, so an attempt removes only its own destination's leftovers and never a published tree. (#1072).
- An upload may name the commit it was taken from and whether the tree had local changes (`source_commit`, `source_tree_modified` form parts, before `bundle`). They are kept in `source_uploads`, apart from the archive's identity, as a history of distinct consecutive provenances in the order they were recorded (not one row per request), and answered back; an invalid value is refused with 422 `VALIDATION_FAILED` (#1072).
- The `loop-runtime-build-cwts` release checks the clone-runner image before it changes the clone template: a pre-install and pre-upgrade hook runs `source-unpack --self-check` in the selected image, and an image without the command fails the release, leaving the template in place. Staging and preprod run the same check on the pinned runner before every sync that upgrades the API (in preprod inside `infra/preprod/sync.sh`, for the core and middlewares stages), then sync the clone templates alone and check them installed before the API moves: the release is deployed, the clone, cache-save and cache-restore templates run exactly the pinned runner image, and the whole spec of each installed template is the one the chart renders with the release's values. A failure stops the sync before the API moves. Between the template sync and the API sync, an API of the previous release submits builds the new templates cannot run: the upgrade drains submissions and running builds by hand first (#1096). Only a missing `argo` namespace counts as a build cluster with no release yet, and then no template is synced or checked before the API. The API and controller binaries answer `--source-self-check` by packing, verifying and unpacking an archive, and CI runs it in their final image as UID 1000 on a read-only root (#1072).
- `POST /api/v1/source/upload` accepts only a gzip-compressed tar of the project. A Git bundle, a gzip stream whose trailer does not match, a truncated archive, a link, a device or FIFO, an absolute path, a path leaving the project, an archive past the limits or one with no file is refused with 400 `SOURCE_ARCHIVE_REJECTED`, and nothing is stored. The body may carry a 500 MiB archive with services.json, the provenance and the multipart framing; the archive part alone is bounded at 500 MiB. Object storage is required: with no object store or no database the upload route is not mounted. The `body-limit` middleware at the edge admits the same 524615936 bytes, so the largest upload the handler accepts reaches it. The clients in this repository (the MCP `deploy_from_source` tool, `pkg/sourceupload`, the journeys, the screen pass, the load suite and the staging scripts) submit a build only from an upload answer whose `commit_sha` is `ch-` and its `source_digest` (a string of 64 hex), with a positive whole `source_size` and `apps` a list of names, as the CLI does. (#1072).
- Staging and preprod run the loop-console backend of 3651554, whose `/engine` proxy answers 404 to the API's admin routes without forwarding them (getloopscale/loop-console#875), and the dashboard of 3b0d4f8, which follows an environment deletion until it is done (getloopscale/loop-console#878, #1031).
- `DELETE /api/v1/projects/{name}` and `DELETE /api/v1/projects/{name}/environments/{env}` answer `202` at once with the deletion, and a `Location` header to `GET /api/v1/project-deletions/{id}` (#1011). A worker on the API leader carries the deletion out and retries a failing step with backoff until it finishes: it stops the deploys, takes the environments off the Tenant spec, removes their GitOps paths, unlinks the repository and the scaling settings, deletes the project's image repositories, then deletes the project row. The deletion shows its `state` (`deleting` or `deleted`), `step`, `attempts` and `last_error`, and stays readable after it finishes. A DELETE repeated while it runs answers the same deletion. `GET /api/v1/projects` and `GET /api/v1/projects/{name}` carry `deletion` for a project being deleted, and a deploy to it answers `409 PROJECT_BEING_DELETED`. The deleter no longer asks Argo CD for a prune sync: before, a cell whose Argo CD did not start it failed the request after the GitOps paths were gone, and the app kept running. Metrics: `loop_runtime_project_deletions_completed_total`, `loop_runtime_project_deletion_attempt_failures_total{step}`, `loop_runtime_project_deletions_in_progress` and `loop_runtime_project_deletion_oldest_age_seconds`. Clients that read the old `200` answer (`deleted_environments`, `cancelled_builds`) must follow the deletion instead.
- Load-aware placement counts the capacity a cell can reach, not only the nodes it has now (#988). A cell's free CPU is the allocatable of its app nodes plus what its Karpenter NodePools can still add before their limits, less what its pods request and what waits for a node; free memory breaks a tie on CPU. App nodes are Ready, not cordoned and carry no NoSchedule or NoExecute taint, so the sandbox node and a control plane node no longer add room. Before, the cell that had already grown looked emptiest: on preprod's capacity run, cell-0 showed 8.3 cores free on four nodes and cell-1 0.17 on one, so every tenant went to cell-0 and cell-1's pool never grew. The NodePool limits come from the NodePool objects, which each cell's kube-state-metrics now exports (`kube_nodepool_spec_limit`, `kube_nodepool_status_resources`, `kube_nodepool_spec_template_taint_info`, with list and watch on `karpenter.sh` nodepools), and the metrics store records `loop_runtime_cell_resource:kube_nodepool_headroom:sum`. The requests series is now `loop_runtime_cell_state_resource:kube_pod_container_resource_requests:sum`, by `resource` and `state`, in place of `loop_runtime_cell_state:kube_pod_container_resource_requests_cpu_cores:sum`. A cell missing its node or request series stays unmeasured and placement falls back to the tenant count. The capacity run's `placement imbalance` guard compares the same reachable CPU (`cpu_reachable_free_cores`), and its capacity model states apps per cell from the pool limit.
- The `loop-runtime-api` chart has no default for `config.customDomainTLS`. Unset, it leaves `LOOP_RUNTIME_CUSTOM_DOMAIN_TLS` out, and the API refuses to start, so an install outside the helmfile has to choose `edge` or `cell` (#991).
- `tenants.cell_id` has no default (migration 000087). Since 000061 it defaulted to `cell-0`, and every tenant written without a cell landed there whatever placement would have chosen. A tenant is placed by the engine or named with its cell by a seed; an INSERT without a cell now fails with a NOT NULL violation on `cell_id`. `loop-runtime-ops sql bootstrap-user` takes `--cell-id`, which the local and drill seeds set from `SEED_CELL_ID` (default `cell-0`) (#980).
- The preprod capacity run names as its first saturated resource only one the load moved: a cluster whose CPU, memory or pod slots are no higher than before the first app was full of the platform's own pods, and is passed over. On preprod the secrets cluster sits at 16 of 17 pod slots with no tenant, and was named at every step while deploys broke. The capacity model printed with each run now says what preprod configures: Karpenter's node pools and their limits, 2 to 4 API replicas behind an HPA, and pod slots per instance type, and a test fails when it drifts from the API values or the environment's autoscaling switch. `capacity.sh` keeps in the evidence, redacted, the logs since the run started of the API, the tenant and app operators and Argo CD's application controller, repo server and server, failed run or not (#970).
- Staging and the AWS emulator e2e workflow run aws-emulator v0.5.2, with the SHA-256 of both binaries from the release. Its `--version` now prints the release, its date and its commit, where v0.5.1 printed `0.1.0-dev`, `unreleased` and `unknown`, and the published binaries are the files its acceptance run tested, built with a pinned Rust (paulohenriquevn/aws-emulator#62, paulohenriquevn/aws-emulator#64).
- The cells and the core cluster run Traefik v3.8.2 (chart 43.3.0) instead of v3.0.2 (chart 28.3.0), and its CRDs are a release of their own, `traefik-crds`, vendored from that chart, because Helm never upgrades the CRDs a chart ships. Staging's deploy and preprod's core stage install them on the cells with `infra/staging/traefik-crds.sh` before they sync the API, and stop while a cell's Middleware CRD lacks `disableResponseBuffer`, which an older CRD drops without an error. What an app's clients can see change, from Traefik's migration notes: the request path is sanitized before it reaches the app (`//`, `/./` and `/../` collapse, `%2E` is decoded, dot-segments with path parameters such as `/a/.;b/c` resolve to `/a/c`); a request with more than 500 header values gets `431`; a `CONNECT` request gets `501` and a rootless request target `400`; `Upgrade: h2c` and `HTTP2-Settings` are no longer forwarded; `X-Forwarded-Prefix` from a client is removed like the other `X-Forwarded-*` headers; TLS offers post-quantum hybrid key exchange. Header names that alias others, such as `X_Forwarded_For`, are forwarded as before (`aliasHeadersStrategy: keep`), and every request is still in the access log. The Traefik dashboard route is no longer created. (#678)
- `PlanLimiter.CheckValue` no longer lets every value through on the Enterprise plan: Enterprise is held to its `plan_limits` row like any plan. Its rows for replicas and secrets per environment are NULL and stay unlimited, custom domains keep 999999, and a missing row denies (#681).
- `chart-mirror.sh push` on staging also copies the versions preprod's lock records ahead of the helmfiles, checked against the lock's sha256, and leaves out the lock lines of charts staging does not install (`CHART_MIRROR_AHEAD_LOCK`). CI renders the staging helmfiles from staging's mirror, so a pull request that moves a chart to a version locked ahead finds it there before its own merge. (#678)
- The tenant operator no longer creates PriorityClasses. It checks that the tenant's cell holds the class of the tenant's plan and stops the tenant's reconcile when it does not. Its ClusterRole and the scoped cell identity drop write access to PriorityClasses (#682).
- `chart-mirror.sh push` also copies a chart version the preprod lock records before any helmfile installs it, from the repository of that chart's installed version, so the version is mirrored and its digest is in git before a release moves to it. A locked chart that no helmfile installs fails the push before anything is copied (#670).
- Preprod runs loopsandbox 88e395d, image and chart, and preprod and staging run loopskills f5ca693, loopconsole and loopconsole-dashboard 04ce762, looprag 52f5cd6, loopguardrails 763d9c5 and loopdatabases ecbf196, none with a CRITICAL or HIGH vulnerability with a fix (#670).
- Preprod pins every chart it reads from its ECR mirror by the chart's OCI manifest digest (`infra/helmfile/environments/preprod.charts.digests.yaml`, written by `chart-mirror.sh digests` and brought to git by a pull request from `chart-mirror.yml`), so a package replaced in the mirror fails the install. `infra/preprod/sync.sh` pulls charts into a cache of its own each run (#664).
- The pull requests the pipeline opens itself, preprod's image pins and chart digests, use a GitHub App of their own. Its client id is the variable `PR_BOT_APP_CLIENT_ID` and its key the secret `PR_BOT_APP_PRIVATE_KEY`, both in the `pr-bot` environment, which only develop can use. Without them the jobs pass with a warning in the run's summary. The chart digests pull request is now the job `preprod-digests-pr` of `chart-mirror.yml` (#670, #664).
- Preprod pins this repository's images to the newest builds of develop (cbb0231, a9eacd4, and 05c1996 for loopedge), all with golang.org/x/net v0.64.0 (#670).
- Preprod pins this repository's images to the newest builds of develop (cbb0231 and a9eacd4), all with golang.org/x/net v0.64.0 (#670).
- Every app route, on its platform host and on each custom domain, counts requests per client with the cells' shared Traefik `rate-limit` middleware: a burst of 200 and 100 a second after it, then 429. Before, an app route had no rate limit. A request body limit on app routes waits for a Traefik release that can stream responses through it. (#677, #678)
- Customer PostgreSQL sessions are bounded where the customer cannot lift the bound: the pooler of every tenant cluster cancels a query after 300 seconds (`query_timeout`) and ends a transaction left idle for 60 seconds (`idle_transaction_timeout`), and the cluster caps the temporary files of one process at 1GB (`temp_file_limit`). The helmfile sets them for every environment with a tenant cluster; an environment's own values still win. (#680)
- `infra/staging/retry.sh` runs a failed step again only when its error is transient (a timeout, a refused connection, HTTP 429 or 5xx, a webhook not answering yet, a CRD still being installed); any other failure ends the step at once instead of costing two more syncs. Every leaf release of the helmfiles sets `continueOnError: true`, so a sync tries every independent release and reports every failure in one round, and still exits non-zero. CI and the chart mirror install helmfile 1.8.7 from `infra/tools/tools.lock`, as staging and preprod do. (#659)
- Apps and builds have a disk bound. An app's `/tmp` holds at most 512Mi and its container declares 64Mi requested and 1Gi limit of ephemeral storage; the BuildKit and Syft steps declare 1Gi and 10Gi. The kubelet evicts the pod that passes its bound instead of filling the node. Environment and preview quotas now count pods, limits of CPU and memory, and ephemeral storage, at the ceilings their CPU and memory requests already implied (40 pods, 20 CPU, 32Gi and 40Gi of ephemeral storage for the 4 CPU and 8Gi of every tenant); build namespaces count 14Gi requested and 144Gi limit of ephemeral storage; the LimitRanges default ephemeral storage to 64Mi and 1Gi. (#671)
- The cells refuse a pod in a tenant namespace without a CPU, memory or ephemeral storage limit even when the admission policy cannot be evaluated: `loop-runtime-require-resource-limits` now has `failurePolicy: Fail` and requires the ephemeral storage limit too. The operator's LimitRange still fills in missing limits first. (#674)
- Preprod reads every third-party chart from an OCI mirror in its own account's ECR, `<account>.dkr.ecr.<region>.amazonaws.com/loopscale-charts`, so a slow answer from github.com no longer fails an install round. `chart-mirror.yml` fills it on develop through the `loopscale-chart-mirror` role by OIDC, once the repository variable `PREPROD_CHART_MIRROR_ROLE_READY` is `true`, and `infra/staging/chart-mirror.sh push` refuses any package whose sha256 differs from `infra/helmfile/environments/preprod.charts.lock`. The preflight logs helm in to the mirror. (#644)
- Tenant apps can reach the internet over HTTP and HTTPS; mail ports, cluster, VPC and metadata addresses stay blocked. The operators' `allow-egress` policy opens TCP 80 and 443 to `0.0.0.0/0` and `::/0` except 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 169.254.0.0/16, fc00::/7 and fe80::/10, and drops its rule to the `default` namespace, which matched no pod. (#665)
- The custom domain checks of staging and preprod use the test zone usetheo.dev: `staging-validate.usetheo.dev` and `preprod-validate.usetheo.dev`, the Domains screen of the screen pass and journey j11's default. Preprod verifies in usetheo.dev; staging still verifies through getloopscale.com.
- Preprod pins this repository's images to 5df88fa, which has the promotion and rollback fixes (#620, #624, #627), and the console to loopconsole 31794eb and loopconsole-dashboard 920d385. Staging runs the same console builds.

- Staging's certificates for the tenant apps and the database host are issued over DNS-01 through Cloudflare, where the getloopscale.app zone moved on 2026-12-13. The renewal timers read a Cloudflare token scoped to that zone from `/etc/loop-runtime-edge/cloudflare-dns-token` instead of the Hostinger API token. (#500)
- Preprod's validation restores a customer database to a past moment, from a backup on Amazon S3, and checks that only the rows from before it are there. It connects through the pooler of the database's cluster, since preprod has no public database entry. (#613)
- The journeys and the console screen pass run against preprod as well as staging: `infra/preprod/validate.sh <sha>` runs from a machine inside its VPC, and exits 0 only when both passed. `infra/validate/environments/` holds what differs between the two, and lists each journey preprod cannot run with the reason. The billing journey runs there by itself, with `VALIDATE_BILLING=only`. No address falls back to staging any more. (#68)

- Gitea's repositories are backed up, and the nightly restore drill proves they come back. On staging and preprod Gitea's volume is an encrypted EBS volume (StorageClass `gitea-encrypted`), and the daily Velero backup takes a snapshot of it through the EBS CSI driver. `loop-runtime-ops drill gitea-restore` deletes a marker repository after a backup, restores the snapshot into a namespace of its own, runs `git fsck` and `gitea doctor` on the copy and reads the marker back. Gitea stops while it restarts on these two environments, because one node at a time can attach the volume (#530)
- `LoopRuntimeServiceAuthNonceStoreDown` pages when loop-runtime-api refuses signed service requests because its shared nonce store does not answer. (#579)
- `infra/preprod/install.sh` installs the platform on the preprod clusters in two phases: `openbao`, the vault alone and not initialised, and `platform`, which goes from the generated secrets to every Deployment ready and can run again after a failure. `platform` stops before it changes anything while OpenBao is not initialised and unsealed. (#68)
- `infra/preprod/network-check.sh` fails the preprod sync when the secrets cluster cannot reach Loki or the metrics store, when core cannot reach OpenBao, or when a cell can. (#68)
- Preprod delivers its alerts to the same inbox and phone as staging. Each one carries the label `environment` and its summary starts with `[preprod]`. (#68)
- `infra/preprod/openbao-init.sh` initialises OpenBao on real AWS, once: the KMS key unseals it, its recovery keys go to Secrets Manager and are never read back, `loop-runtime-api` gets its AppRole and the root token is revoked, on a failure too. It refuses an initialised vault; `--recreate-vault` starts over when a run stopped halfway. (#68)
- A pull request that changes the images preprod pins fails when a public one does not exist, and names the private ones, which it does not check. getloopscale/infra-live copies the images to Amazon ECR (#68).
- preprod runs LoopSandbox on the KVM node of cell-0, each sandbox in a Firecracker microVM. The console and the platform MCP server reach it at `https://sandbox.preprod.getloopscale.com`, an internal load balancer, and sign what they send. `seed-aws-platform-secret.sh` generates its database password and its two keys. (#549)
- The warning `LoopRuntimePlatformContainerOOMKilled`, for a platform container that restarts twice in 2 hours, the last time killed over its memory limit. It is ready again within seconds, so no other alert saw it. (#594)
- Every cell runs an edge canary, a small web server outside any tenant, and staging's metrics store host asks for it every 30 seconds through public DNS, TLS and the edge. The critical alert `LoopRuntimeTenantURLUnreachable` fires when a canary does not answer for 3 minutes. The environment key `edgeCanary` turns it on, and `LOOP_RUNTIME_EDGE_CANARY_CELLS` names the cells whose routes the API publishes. (#557)
- A staging rebuild that fails, is killed or still runs after 45 minutes is pushed to the phone straight from the staging host, as well as opening its issue, because Alertmanager holds the other alerts back during the rebuild. (#552)
- Staging's alerts wait while the nightly rebuild runs, from 06:00 to 07:15 UTC, and the ones still firing are delivered when it ends (`infra/staging/metrics-store/rules/staging-rebuild.yml`). (#552)
- CI refuses an alert or recording rule that reads a range shorter than four scrapes, which can hold a single sample. `LoopRuntimeServiceAuthSignatureNoTrustedKeys` now reads 5 minutes instead of 1. (#552)
- Every staging validation checks that something exports the series each critical alert reads, following recording rules to their source, and fails on an alert that could never fire (`alert-signals` in `infra/staging/validate.sh`). (#552)
- Prometheus scrapes the four operators, the Argo CD application controllers, the Sigstore policy-controller and the OpenTelemetry collector. (#552)
- CI makes every critical alert fire under `promtool test rules`, the Sloth burn rates and the admission-policies alerts included, each against the labels and annotations it must carry, and keeps each silent on healthy series (`infra/tests/charts/testdata/critical_alerts`). A critical rule that can no longer fire, one that pages on healthy series, or a new critical alert without both cases fails the infra shard. (#526)
- OpenBao records every request. The secrets helmfile declares two audit devices: the pod log, and a file on an `audit` volume of its own, rotated by a sidecar (`openbao.auditStorage.size` and `.filesKept`). OpenBao serves while either can record, and secret values and tokens are HMACs in both. The secrets cluster gets Promtail, non-root like the others, and a Prometheus agent, so the trail reaches Loki as `{cluster="secrets", loop_runtime_component="vault-audit"}` and the series the audit alerts and the OpenBao Audit dashboard read exist. Two warnings cover a lost copy, `VaultAuditDeviceWriteFailing` and `VaultAuditFileDeviceMissing`, and the critical `VaultAuditLogStalled` covers a trail that stops reaching Loki. On staging, `infra/staging/openbao.sh` replaces the server's pod when its StatefulSet changed, and `infra/staging/openbao-audit-check.sh` proves on every deploy that a marker's read reaches Loki and its value does not. (#553)
- A `Watchdog` alert that always fires reaches an external dead man's switch every minute, so a stopped metrics store, Alertmanager or store host raises a notice from outside the platform. `install.sh` reads the switch's ping address from the staging host's `/etc/loop-runtime-staging/deadmans-switch-url`. (#525)
- `infra/preprod/sync.sh` syncs the preprod clusters in the order they need each other: OpenBao, core, build, the cells, then the releases that read the Loki and metrics store load balancers the earlier syncs created, the secrets cluster's among them. It refuses when an infra-live output is missing or OpenBao is not initialised. (#68)
- A `preprod` helmfile environment for the platform on real AWS (account 697741969364, us-east-1), with the same charts as staging and none of its emulator shims. Nodes pull every platform image from ECR with their node role, so no release names the `ghcr-pull` Secret, and volumes use the `ebs-csi-default-sc` StorageClass. The core, build and cell helmfiles and the secrets helmfile all know the environment. Each cluster's AWS Load Balancer Controller tags every load balancer with `loopscale:env=preprod`. The load balancers that need a DNS name also carry `loopscale:edge`: `console` on core's public ALB, `origin` on each cell's public ALB, `secret-fetch` on core's internal ALB and `custom-domains` on loop-edge's NLB. infra-live finds them by that tag to write their records. The public ALBs listen on HTTPS with the ACM certificates named by `LOOP_RUNTIME_CONSOLE_CERTIFICATE_ARN` and `LOOP_RUNTIME_ORIGIN_CERTIFICATE_ARN`. An environment turns these on with `loadBalancers.defaultTags`, `loadBalancers.edgeTags` and `loadBalancers.acmListeners`, and the loop-runtime-api chart takes `secretFetchLoadBalancer.tags` for its internal ALB. (#68)
- CI makes every critical alert fire under `promtool test rules`, 56 of them with the Sloth burn rates and the admission-policies alerts, each against the labels and annotations it must carry, and keeps each silent on healthy series (`infra/tests/charts/testdata/critical_alerts`). A critical rule that can no longer fire, one that pages on healthy series, or a new critical alert without both cases fails the infra shard. (#526)
- OpenBao is snapshotted every hour and the nightly restore drill proves the snapshots restore. The `openbao-snapshot-agent` chart now runs a CronJob whose `bao` container saves a Raft snapshot, logged in through the `kubernetes` auth mount as role `bao-snapshot`, and whose AWS CLI container uploads it to the `openbao-backups` bucket under the IRSA role `<namePrefix>-secrets-openbao-snapshot`; old snapshots expire by the bucket's lifecycle rule. Staging installs it, and `infra/staging/openbao.sh` writes the `kubernetes` auth mount's config. `loop-runtime-ops drill openbao-restore` writes a marker secret, runs the CronJob once, restores the uploaded snapshot into a scratch server that unseals with the running server's seal and reads the marker back; `infra/staging/restore-drill.sh` runs it after the two PostgreSQL drills. The chart no longer reads static S3 keys from `openbao-snapshot-s3-creds`, and `infra/scripts/openbao/enable-vault-backup.sh`, which wrote that Secret, is gone (#529).
- The `loop-console` chart takes `config.stripeMode` (`test` or `live`), rendered as `STRIPE_MODE`; the console refuses to boot when its Stripe key belongs to the other mode. Staging sets `test` and pins the console build that enforces it, `develop-c0ce60c` (getloopscale/loop-console#847).
- Staging serves Grafana at `https://grafana.staging.getloopscale.com`, behind Grafana's own login. Anonymous access and sign-up are off, the session cookie is HTTPS only, and the admin login, email and password are `grafana-admin-user`, `grafana-admin-email` and `grafana-admin-password` of the platform secret, which the seed generates and a staging host can pin in `platform-issued-keys.json`. Grafana takes the email as a login too, so it is no longer its default `admin@localhost`. An environment turns this on with `grafana.publicHost`; the route leaves out Grafana's `/metrics`, and the metrics store stays without a public host. (#516, #517, #518)
- Grafana has a Clusters Overview dashboard (`loop-runtime-clusters-overview`) with a `cluster` filter: node count and readiness, CPU and memory used against allocatable, pods by phase, container restarts and OOM kills over 1h and 24h, the five busiest namespaces by CPU and memory, and how each cluster's Prometheus agent is keeping up with remote_write to the metrics store. (#520)
- Staging's alerts reach someone. An Alertmanager runs beside the metrics store (`infra/staging/metrics-store/compose.yaml`, configured by `infra/helm/monitoring/alertmanager.yml`) and emails every warning and critical alert to admin@getloopscale.com through Resend, and pushes every critical one to the phone through ntfy, each with its resolved notice. `install.sh` copies the Resend key and the ntfy topic from the staging host's `/etc/loop-runtime-staging/resend.json` and `ntfy-alert-topic`, without printing them. (#525)

### Changed

- The deploy events outbox is now `platform_events` (migration 000083), which holds the deploy events and the events services post. `deploy_events` became it in place, with its rows, grants and row security, so no second table holds events. For one release `deploy_events` stays as a view of the deploy events with the old columns, so the pods of the release before keep working through a rollout or a rollback of the console alone: an old console may read it but its drain is refused and marks nothing, and an old API's deploy events land in `platform_events` through it. A later release drops the view (#731). `transition_id` is now `idempotency_key`, a new `source` column names the writer (`loop-runtime-api` for deploy events), and `project_id` and `deploy_id` are gone: they stay in each deploy event's payload. The console's drain must read `platform_events` from this release on.
- loop-runtime-api reaches the nonce store at `LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR` over TLS only and verifies the server's certificate. `LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE` names the authority when it is not a public one, and an installation with a plain Redis there must turn TLS on. (#579)
- Preprod's API runs without a CPU limit. The chart's 500m paused it in the middle of bursts while the node was idle. Its CPU request and its memory limit stay. (#577)
- Alerts on a customer's own app no longer send email: `LoopRuntimeAppCrashLoop`, `LoopRuntimeAppImagePullFailed`, `LoopRuntimeAppReplicaMismatch` and `LoopRuntimeAppDeployStuck` are now `info`. An app that crashes for 30 minutes still raises the critical `LoopRuntimeAppCrashLoopCritical`. (#556)
- Every environment keeps its metrics, not only staging. Where an environment names no store outside the clusters (`metricsStore:`), core runs one, the `metrics-store` release: a Prometheus server with the per-app recording rules and every alert of `infra/helm/monitoring/manifests`, answering at `monitoring/metrics-store:9090` like staging's store. The Prometheus of core, of the build cluster and of each cell is an agent in every environment and writes there with its `cluster` label, so core's series carry `cluster="core"` too. The other clusters write through core's internal ALB on AWS (`monitoring-addresses.sh metrics-store`, `LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME`) or at the environment's `metricsStoreWriteUrl`. The store's Alertmanager uses `alertmanager.yml` and runs where the environment names `aws.resendSecret` and `aws.alertingSecret` (`{"ntfy-url"}`). Grafana, OpenCost, the wiring ConfigMap and the chaos runner query `metrics-store` instead of `prometheus-server`. (#524)
- The staging metrics store evaluates every alert of the repository, 125 instead of 11: every `infra/helm/monitoring/manifests/prometheusrule-*.yaml`, the Sloth SLO burn rates included, and the alerts of the admission-policies chart. A rule file added to that directory is loaded without a change to `render_rules.py`. (#525)
- Staging keeps its metrics in a Prometheus on a host of its own, reached from the staging host through a WireGuard tunnel (`infra/staging/metrics-store`, installed and updated by its `install.sh`). The Prometheus of core, of the build cluster and of each cell runs in agent mode and writes there with a `cluster` label, so core no longer federates the other clusters or keeps a 15 day TSDB on the host the clusters share. The store evaluates the tenant app recording rules and the platform-postgres and data-plane alerts, and Grafana, OpenCost and loop-runtime-api query it through the `monitoring/metrics-store` Service on core. The tenant app recording rules keep `cluster` in every aggregation and join, and moved to `infra/helm/monitoring/tenant-app-recording-rules.yml`. `values-prometheus-federation.yaml`, `LOOP_RUNTIME_METRICS_ALB_DNS_NAMES` and `monitoring-addresses.sh metrics` are removed. (#514)

- The k6 load suite holds every level to the same targets as the Sloth SLOs: deploy p95 under 300 s, builds at 99% SUCCEEDED, deploys at 99.5% live and API 5xx at 0.1% or less. It used to pass a run at a 600 s deploy p95, and each level's p99 override silently dropped the p95 limit. L2 runs the nominal load of 50 tenants pushing every 10 minutes. (#528)

### Removed

- The `build_apps` table (migration 000100), which nothing wrote, and the `build_apps` count of the admin tenant eviction response. (#1018)
- The Gitea source store. An upload no longer pushes to a Gitea repository and a GitHub commit is no longer turned into a Git bundle; the `deploy_events` view of migration 000083 is dropped (migration 000090). The API and operator images staging and preprod run read and write `platform_events`; an API built before `a5cf819e8` still inserts into `deploy_events` and must be drained before the migration runs (#1072).
- The build cluster no longer installs the CI proof of concept of 2026-05: the `argo-ci-namespace`, `argo-events` and `argo-events-bus` releases and their charts are gone. Nothing ever used them: no Sensor, EventSource or WorkflowTemplate existed, and nothing submitted to `argo-ci`. Once preprod enforces NetworkPolicy, the `argo-ci` policy would have cut a workflow off the private API server, and its Gitea rule pointed at a cluster where Gitea does not run. The unused `defaultStorageClass` value and the `argo-events` log scrape went with them (#712).
- Warning alerts with no signal behind them: `GiteaAuthLatencyHigh`, `LoopRuntimeDBSlowQueries`, `LoopRuntimeMinIODown`, `LoopRuntimeOTelSpanDropRate`, `LoopRuntimeWorkqueueTerminalWriteFailed`, `AdmissionDeniedRateHigh_OutsideChaos` and `ChaosWindowStuckOpen`, and `LoopRuntimeMisplacedTenant`, which duplicated `MisplacedTenantDetected`. The info alert `LoopRuntimePolicyControllerVerificationFailuresPresent` goes too: it read the metric policy-controller does not have. (#556)
- The `tenant` label of `loop_runtime_domain_cname_check_failures_total`. The API log names the domain and the tenant of each failed check. (#556)
- Seven critical alerts that could never fire. (#552)
  - The code or exporter they read does not exist: `MultiCellRouterErrorRate`, `LoopRuntimeCosignSignSlow`, `Phase6RollbackLatencyExceeds705ms`, `LoopRuntimePostgresDown` and `LoopRuntimePostgresBackupStale`. The platform PostgreSQL alerts cover the in-cluster database.
  - `CellUnhealthy` duplicated `ClusterCredentialDisconnected`.
  - `LoopRuntimeTenantAvailabilityBudgetBurn` and its SLO need a probe of tenant URLs, which does not exist yet (#557).
- The `dogfood-gate:open` and `dogfood-gate:close` tasks and the Dogfood SLO Gate dashboard, which served the removed rollback gate alert. (#552)

### Fixed
- A deploy no longer refuses scale to zero on a cluster with KEDA. The build orchestrator of the API server and of the controller never got `LOOP_RUNTIME_KEDA_ENABLED`, so it answered 400 `SCALE_TO_ZERO_UNAVAILABLE` to a deploy with `min: 0` and to the deploy of an app saved at scale to zero, while the scale request accepted it. KEDA is off in every environment today, so no tenant met it. Each binary now builds the settings of its orchestrator in one function, and a test checks that every setting of the configuration reaches it. A deploy with `min: 0` now also needs the Pro plan, as the scale request does, and answers 402 `PLAN_UPGRADE_REQUIRED` below it (#1229).
- Deleting a project now deletes its ECR repositories. The deletion named them from `build_apps`, a table nothing wrote, so it found none and ended done with every repository left behind; it now reads the apps from `builds.apps_spec`, as do the team purge queue and the registry sweep. A deletion whose project has a succeeded build that names no app fails and keeps the project row instead of ending done. (#1018)
- A deploy or a scale request that scales an app to zero, or without progressive delivery autoscales it at all, is refused with 400 `SCALED_OBJECT_NAME_TOO_LONG` when the app's ScaledObject name (`<project>-<app>-scaledobject`) would be longer than 63 characters, before the build or the scaling config is stored, and the message says how much to shorten the app or project name. KEDA copies that name into a label, which holds 63 characters, so it stored such a ScaledObject, never reconciled it and made no HPA: the app never scaled. The check reads the scaling the release will render, the saved one included, and asks the renderer whether it makes a ScaledObject (`manifests.RendersScaledObject`), so an HPA of its own under progressive delivery or fixed replicas are not refused (#1214).
- An environment whose namespace went before the cell operator released its hold, with the hold or another write stored under the gone name, now ends instead of staying undeleted. The operator creates that namespace again, marked only for cleanup, and deletes it so the namespace controller collects what was left. It may create and delete only such namespaces: a policy refuses any namespace with the environment label, and the barrier checks each name against the closed environment record. Nothing can be written in a namespace marked for cleanup except finalizer removals. (#1202)
- An environment is no longer marked deleted while the cell operator's CREATE of one of its namespaces, sent again for cleanup, can still be stored. The cleanup admission puts that CREATE on the environment's record as a pending write, so a second pass cannot send another and the namespace a late CREATE stores is still deleted. (#1236)
- The cell operator no longer releases the hold of a namespace that was finalized and created again while it was cleaning up the old one: it checks the namespace UID again after reading the hold. (#1238)
- A transaction of the worker role that ran one delivery call and then another could deadlock with a new revision, and so could one acknowledgement and one revision with a call each; PostgreSQL aborted one of them (#1194). Migration 000098 refuses any delivery call of the worker in a transaction that already wrote or locked a row, with `LD007` (`ports.ErrDeliveryWorkerCallNotAlone`), and a revision now locks the environment's row `FOR NO KEY UPDATE`, which an acknowledgement never waits for. The request role's write path still runs inside its business transaction (#1094).
- The cell delivery RBAC of `loop-runtime-admission-policies` grants the operator what the barrier, the retirement of roots and the scale pause run on (#1134): the write record's ConfigMaps in `loop-runtime-system` (get, create, update), the environments' namespaces (get, list), the creation of AnalysisRuns, the scale of Deployments (get, update) and the read of a ValidatingWebhookConfiguration (the scale pause checks its guard is installed). The cell's operator-namespaces admission policy also lets it create and update its record, `barrier-<environment>` in `loop-runtime-system`, and nothing else outside the delivery namespaces. A new ClusterRole, `loop-runtime-delivery-operator-inventory`, bound cluster-wide, lets it list every resource, so it can prove a root has no dependent and a namespace no object, a namespace already gone included. It lists only: it reads no object by name and writes nothing. Listing Secrets returns their data; narrowing that is #1180.
- A cert-manager write that fails after admission no longer stays pending in the barrier for good and blocks the retirement of its root (#1131). The controllers' webhook names each attempt it admits in an audit annotation of its own (`controllers.barrier.runtime.getloopscale.com/attempt.<attempt>`), and the operator finds the request by that annotation in the audit log (`barrier.AuditLog.Annotated`) and ends the attempt on the request's definite end. This ends a CREATE answered 409 because cert-manager sent it twice, a CREATE whose object was deleted while the deletions webhook missed the DELETE, and the CREATE of an apply that lost the race for its name and was stored as an update. An `AuditLog` now implements `Annotated` too.
- The namespace exclusion webhook of the cell operator also refuses an update, by anyone but the operator, the controllers the barrier fences and the control plane users it lists, that makes an object of an environment name an owner it did not name (#1132). Such an update reached no barrier, so it could hang a dependent from a root after the root was retired and gone. The fenced controllers (`exclusion.Admission.Controllers`, the same list as `barrier.WebhookConfig.Controllers`) now write there like the operator, CREATEs included. Updates that keep or drop owners still pass, and the API server calls the webhook only for CREATEs and for updates that add an owner. A control plane controller left out of the lists cannot adopt an orphan in an environment.
- A build no longer fails on an image tag an earlier build of the same commit already holds. App images were tagged with the commit alone and tenant repositories have immutable tags, so a build that could not reuse the earlier image (another source archive under the same commit, as after the source archive change, an image never signed, or two environments building the commit at once) rebuilt it and got `400 Bad Request` on the manifest push. Each build now pushes under `<commit>-<build ID>` and keeps its SBOM under its own key, so two builds of one commit no longer share one SBOM object. A reused image is still found by its digest, and the release records it by digest (#1106, #781, #782).
- The `loopruntime-api` image builds again. The API required `github.com/getloopscale/argo-workflows-go` v0.8.0, whose tag on GitHub was moved by a history rewrite: the module proxy stopped serving that version, the build fetched it from GitHub, and `go mod download` stopped with `checksum mismatch` against `api/go.sum`. The API now requires v0.8.1, which the proxy, sum.golang.org and GitHub serve with the same checksum (getloopscale/argo-workflows-go#40).
- The canary analysis template no longer carries an `inconclusive` field, which Argo Rollouts does not have and the API server dropped without a word. A canary with no samples now always pauses its rollout as Inconclusive and never promotes: series without traffic (NaN) already did, but an empty result (no request series yet) was an evaluation error on every measurement until the error limit ended the analysis. A canary that answers only with errors now scores 0 and fails: its query divided by an absent successful-response series, which Prometheus answers with an empty result, and took the same error path (#1066).
- A canary analysis with three measurements below 90% now fails its rollout. With `count: 3` and `failureLimit: 3`, Rollouts fails a metric only when the failures exceed the limit, so three failed measurements reached the count and passed the run. The limit is now 0: the first measurement below 90% fails the run (#1066).
- The canary analysis of an app counts only its own canary Service. Its query selected Traefik services with `<namespace>-<project>-<app>-canary.*`, which also matched the stable and canary Services of another app whose name starts with `<app>-canary`, so that app's traffic entered the success rate. Both operands now name the full Traefik service, `<namespace>-<project>-<app>-canary-<port>@kubernetescrd` (#1070).
- Two server apps of one environment no longer share an AnalysisTemplate. Each server's canary analysis now has its own template (`<project>-<app>-canary-analysis`), which queries that app's canary Service. Before, the last app rendered overwrote the others' query. The renderer also refuses a release that names the same object twice before anything is written (#1066).
- The preprod capacity run reads the Karpenter NodePools of every cluster it has a context for when it begins (CPU and memory limits and capacity types), keeps them in `capacity.json` (`node_pools`), and its capacity model states them in the nodes, app pods per cell and build pool rows. Before, those rows printed limits written into the code: run 50695365009 measured cells of 24 vCPU on Spot and its summary said 6 vCPU on demand. A cluster whose NodePools cannot be read is named in the rows, with no number in its place (#1053).
- Traefik no longer restarts both replicas at once on a busy host (#1050). Every Traefik release has no CPU limit, a memory limit equal to its request, a liveness probe that waits 5 s and six misses, a readiness probe that takes three misses, and replicas spread across nodes (required on clusters with several nodes, preferred on staging's single-node clusters). Before, a 2 s probe and three misses restarted both core replicas together and the console and the API lost their ingress for seconds.
- `loop_runtime_placement_capacity_refusals_total` is exported at zero for `signup`, `deploy` and `scale` from boot. Before, it had no series until the first refusal, so `LoopRuntimeCellCapacityRefusals` read nothing on an API that had not refused anything (#1028).
- The validation's screen pass no longer reads the `staging-validate` project of the journeys, which the app lifecycle journey deletes at its end. It creates its own project, `screens-<run>`, deploys the journeys' probe app to its production environment before the first screen and deletes the project after the last one, failed screens included. A deploy that does not become the active release within 15 minutes fails the pass on that setup step. The Project overview, Deployments and Domains screens failed whenever app lifecycle ran to the end (#1038).
- The screen pass runs every screen again after one fails. Its project is set up once for the whole pass, in Playwright's global setup, and deleted once at its end. Playwright starts a new worker after a failed screen, and the setup that ran there again got 409 `project-exists` and stopped the 75 screens after it. A setup that finds the pass's project already made keeps it and deploys only when it has no active release. The Projects screen's throwaway project is `screens-<run>-p`, whose namespace fits the 63 characters the API allows; `screens-<run>-new` needed 64 and failed with 503 (#1058).
- The screen pass's Playwright container runs as the runner's user, with `/work` as its home, so a validation run can remove everything the pass wrote. Files the container wrote as root made the run exit 1 with "the run could not clean up after itself" (#1039).
- The API's readiness probe, `GET /api/v1/health/ready`, checks only the database. Argo CD or Gitea failing no longer takes every replica out of its Service: deploys, rollbacks and promotions answer 503 `DEPLOY_DEPENDENCY_UNAVAILABLE` naming the dependency and what the check saw (`auth_failed` or `unreachable`), and the rest of the API keeps serving. Each replica checks them every 30 seconds into `loop_runtime_deploy_dependency_up`, the critical alert `LoopRuntimeDeployDependencyDown` fires after 5 minutes down, and `GET /api/v1/health/deep` keeps every check for operators (#1016).
- Deleting a project deletes the tenant image repositories its builds pushed to, `<prefix>/<tenant>/<project>-<app>`, with their images (#1018). A repository already gone counts as deleted, and one a build of another live project also pushed to is kept. An admin team purge queues its teams' repositories in the purge's transaction. A sweep every hour finds repositories of projects the database shows deleted; it only logs and counts them (`result="would_delete"`) until `config.registrySweepDryRun` is `false`, which staging sets. `loop_runtime_registry_repository_deletions_total{reason,result}` counts each one. Before, no repository was ever deleted: on staging they filled the emulated registry until every new account's build was refused with 413, and on AWS they would keep their storage. With `config.tenantRegistryEcr` on, the API's role needs `ecr:DeleteRepository` on the tenant repositories.
- A cell no longer takes more pods than it can schedule (#1027). Every signup, deploy and scale is checked against the CPU and memory its cell can still reach before anything is written to GitOps, and one that does not fit is refused with `503 CELL_CAPACITY_EXHAUSTED`, a `Retry-After` of 120 seconds and a message naming the cell and the shortfall. A deploy is measured from the manifests it renders, and a new tenant reserves one default app (2 × 100m and 2 × 128Mi) instead of a fixed 500m. A refused scale saves nothing and leaves the running app as it was. What was admitted is kept in the new `environment_demands` table, so every API replica sees it until the next usage sample, and deleting an environment or a project forgets it. In the preprod capacity run, two tenants of 1125m each landed on a cell with 2225m free, 3 pods stayed unschedulable and 2 of 10 deploys failed only after the 5 minute sync timeout. New metrics `loop_runtime_cell_reachable_cpu_millicores`, `loop_runtime_cell_reachable_memory_bytes` and `loop_runtime_placement_capacity_refusals_total{reason}`, and the warnings `LoopRuntimeCellHeadroomLow` and `LoopRuntimeCellCapacityRefusals`.
- A build Workflow whose image step, or any other required step, failed is now Failed in Argo, not Succeeded (#1019). The build DAG names every task as a target: with Argo's default, the leaves, the SBOM step that tolerates failure was the only target, and a failed step before it was graded as a success. The SBOM's own failure still leaves the build Succeeded.
- OpenBao's liveness probe restarts the vault only after a minute without an answer: six failures 10 seconds apart, each allowed 5 seconds (#1021). With the chart's defaults, ten seconds of slow answers under load restarted it, five times on staging in one day and once in the middle of a deploy's recovery check. Readiness still takes a slow vault out of its Service after ten seconds.
- A failed image build now puts its error in the build's log: the image step writes the same start, completion and failure markers as every other step, and on failure its last 50 output lines, such as a push the registry refused (#1020). The log of one step (`?step=`) selects the label Promtail writes, `loop_runtime_step`, and each line names its step instead of the container, `main`.
- preprod: Argo CD's `argocd-secret` comes from the platform secret through External Secrets, before Argo CD starts, and the argo-cd chart no longer writes it (`aws.argocdSecretFromStore`). The chart wrote it without `server.secretkey`, which argocd-server adds at its first start, so an application controller that started first could not initialise its sharding. `seed-aws-platform-secret.sh` makes `argocd-server-secretkey`, `argocd-admin-password` and, through the new `loop-runtime-ops argocd-admin-hash`, the password's bcrypt hash and the time it was set, once, and rehashes a rotated password. `argocd-initial-admin-secret` comes from the same password. Staging keeps the chart's Secret until it moves with a migration (#1002).
- Preprod: External Secrets now merges its keys into `argocd/argocd-secret` instead of owning the Secret. Owning it, a refresh deleted the Argo CD account tokens stored there, so the API's Argo CD token stopped authenticating and every API replica went unready. `bootstrap-aws-clusters.sh` now creates the Secret without an owner before the core sync. After the token seed, it forces a refresh and fails the install unless the token still authenticates (#1002).
- Argo CD: every cluster is pinned to one application controller. `ClusterCredential` gains `spec.argoCDShard`, which the platform operator writes to the `shard` key of the cluster's Argo CD Secret, and `bootstrap-aws-clusters.sh` gives build shard 0 and each cell the next, mod the controllers' replica count (`ARGOCD_SHARD` in `argocd-register.sh` and `clustercredential-create.sh`). The operator also stops rewriting that Secret on every reconcile when nothing changed. Two controllers had disagreed on cell-1's shard after such an update, so none reconciled it and no deploy on cell-1 became active (#1002).
- Projects created at once for one team no longer fail with 503 `platform-degraded`. Each project create wrote the team's Tenant CR with a version-checked update, also when nothing changed, and gave up after about 50 ms of conflicts with the other creates and the operator's status writes. The API now writes nothing when the spec it owns already matches, changes it by server-side apply (field manager `loop-runtime-api-tenant-spec`, no resourceVersion), and retries the shared environment list for up to about 5 s (#996).
- Automatic placement skips cells whose `cells.status` is `draining`, `maintenance` or `retired`, the rule the admin pin already applied; before, a cell being drained kept receiving new tenants (#784).
- The core Prometheus scrapes the API metrics from every replica, each labelled with its pod. It scraped the Service address, which reached one replica, so the build, deploy and release counters of the others never reached the metrics store and the alerts that read them could not fire (#963).
- The API requires `LOOP_RUNTIME_CUSTOM_DOMAIN_TLS` (`edge` or `cell`) and refuses to start without it; the helmfile sets it for every environment from `customDomainEdge.enabled`. Where loop-edge terminates TLS for custom domains (`edge`, staging and preprod today), the cell no longer asks cert-manager for a certificate for the customer's name, and the domain's IngressRoute serves with Traefik's default certificate. The name resolves to the edge, so a real ACME issuer on the cell could never issue it, and Traefik drops a route whose Secret is missing: every custom domain would have answered 404 (#991).
- A custom domain serves its app once it is active. Caddy 2.11 sends an HTTPS upstream its own address as Host, so loop-edge asked each cell for its origin name instead of the visitor's host, and the cell answered 404 to every custom domain. With `upstream.hostHeader: viewer` the edge now sends the visitor's host (#962).
- A custom domain reaches `active` again. The provisioner asked Argo CD for the health of a workload named after the app alone (`app`), while the renderer names it after the project and the app (`staging-validate-app`), so no workload ever matched and every new domain stayed in `provisioning` (#962).
- A custom domain goes `active` only once the Argo CD sync that carries its host has landed on the cell, not when the sync is requested: an operation started after the request succeeded, the Application is synced and the Deployment of the app that serves the host is healthy. Argo CD can hold a sync in its queue for minutes, and on preprod a domain went active while its host answered 404 for the next 3 minutes. The provisioner does not wait inside its loop: it records the request and reads it once a tick, so domains waiting for their syncs hold no other domain. A sync that fails or has not landed after 5 minutes is pushed and requested again, and a status that cannot be read is never taken for landed. A removed domain keeps its row the same way until the sync that takes its host off has landed (#962).
- Deleting or deploying several projects of one tenant at once no longer fails on the tenant's GitOps repository. Each write cloned the repository and pushed, and a refused push was retried twice with no wait, so with five writers at once all but one could run out of retries: on preprod three project deletes answered 500 and left their pods running. An API replica now runs its writes to one repository one at a time, and a refused push is retried up to eight times after a random wait that doubles up to 2 seconds, for the writers of the other replicas (#968).
- Edge routes: a route write that Amazon CloudFront refuses because another API replica moved the KeyValueStore on ("Pre-Condition failed", a ValidationException) is now retried with the store's fresh ETag, as the emulator's ConflictException already was. With two replicas, about one write in three waited for the next refresh, and a custom domain could stay unrouted for minutes (#961).

- Every staging deploy loads its commit's alert rules into the metrics store, and fails when the store refuses them or does not serve every rule it was sent (#1048). They were loaded only when an operator ran `install.sh` by hand, so a merged alert could stay unevaluated with nothing reporting it. (#599)
- The AWS emulator e2e workflow runs the emulator and kind releases staging runs. It pinned aws-emulator v0.2.0 and kind v0.31.0 of its own and was left behind when staging moved to v0.5.1 and v0.33.0 (#956). Its first step now reads `EMULATOR_REPOSITORY`, `EMULATOR_VERSION`, `EMULATOR_SHA256`, `KIND_VERSION` and `KIND_SHA256` from `taskfiles/staging.yml`, kind is checked against its SHA-256 before it runs, and a change to that taskfile triggers the workflow. A unit test runs that step against the taskfile and fails when the workflow sets a pin, a release URL or a SHA-256 of its own (#957).
- Staging runs aws-emulator v0.5.1, with the SHA-256 of both binaries from the release. On v0.5.0 every database of the emulated RDS for PostgreSQL inherited a schema `rdsadmin` that the master user cannot read, so the nightly `drill gitea-restore` failed in `pg_dump` with `permission denied for schema rdsadmin`; v0.5.1 keeps nothing of the emulator's own in any database (paulohenriquevn/aws-emulator#58). The host's kind moves to v0.33.0, the release the emulator's EKS provisioner is built with, and the nightly rebuild now installs it: `staging:emulator` runs the new `staging:host:kind`, where before only `staging:host` installed kind (#745, #694).
- Preprod and staging run loop-sandbox `4d1f326` (chart `0.5.0-sha-4d1f326`, image and firecracker assets at the same commit). The firecracker root filesystem had no CA bundle, so `curl` and Python's `urllib` inside a preprod sandbox could not verify any server, and an HTTPS fetch of a host the egress rules allow failed on the certificate (only `pip`, which carries its own bundle, worked). The guest now has one at `/etc/ssl/certs/ca-certificates.crt` (getloopscale/loop-sandbox#80, fixed in getloopscale/loop-sandbox#110). The chart differs from `0.5.0-sha-8a47a9e` only in `version` and `appVersion`. (#952)
- The console's sandbox screens and the k6 `sandbox-churn.js` scenario create their sandboxes the way the deployment allows. They read `images.supported` from `GET /v1/capabilities` and name `python:3.12-slim` only where it is true, because the firecracker driver boots its own root filesystem and answers 400 to a create that names an image. The k6 command runs `python3`, which both drivers have. (#946)
- Gitea, Kratos and Hydra name the environment's database. Where the environment does not install the in-cluster PostgreSQL (`inClusterPostgres: false`), Gitea in dev and prod, and Kratos and Hydra in dev, pointed at `postgresql.loop-runtime-system`, a Service no release installs there. They now use the managed database at `LOOP_RUNTIME_DB_HOST` and `LOOP_RUNTIME_DB_PORT` with `sslmode=require`, as staging and preprod already did, and the render stops with the variable's name when it is not set. (#939)

- Core's Grafana and loop-runtime-api read Loki where it runs, on the build cluster. Grafana's Loki datasource named `loki.monitoring.svc.cluster.local` in every environment, a Service core does not have, so its log panels and Explore answered with errors; on staging the name did not resolve. dev, drill and prod also gave loop-runtime-api that address. Both now get one address from the core helmfile: the build cluster's Loki ALB on staging and preprod (added by the second core sync, which now also syncs Grafana), the published node port in the k3d topologies, and the environment's `loki.pushUrl` elsewhere. The helmfile `needs` check also fails on a `.svc` address into a namespace no release of that cluster installs. (#938)

- Preprod and staging run loop-sandbox `8a47a9e` (chart `0.5.0-sha-8a47a9e`, image and firecracker assets at the same commit). On preprod's firecracker driver a sandbox created with an image used to boot the driver's own root filesystem without the image's programs, so the sandbox and MCP platform journeys failed on `python` and `pip`; the service now refuses the image with 400, answers a missing program with exit 127, and reports in `GET /v1/capabilities` under `images` whether it runs images (getloopscale/loop-sandbox#107). Both journeys read that block, send `python:3.12-slim` only where it is supported, and run `python3`. On firecracker the root filesystem has no pip, so the journey runs Python there and leaves the pandas install to templates built from an image (getloopscale/loop-sandbox#109) (#931).

- Preprod scrapes the blackbox probes its alerts read, so `VaultSealedOrDown`, `LoopRuntimeTenantURLUnreachable` and `LoopRuntimeTLSCertExpiring` can fire there. Core's Prometheus probes OpenBao's health at the address the API uses, each cell's edge canary at `https://edge-canary-<cell>.apps.preprod.getloopscale.app`, and the certificate of each public host of the console entry (job `public-tls`, blackbox module `tls_certificate`). Preprod now installs an edge canary on each cell and the API publishes its route. The jobs come from `edgeCanaryProbe.targets` and `publicTLS.targets` in `values/<env>/prometheus.yaml.gotmpl`; staging's store keeps probing the canaries from its host. A chart test reads the probe jobs and certificates the alerts read from the rules, and fails when staging or preprod scrapes none (#927).
- opencost starts once on a first install. Its release now needs `monitoring/metrics-store`, the store it queries, where that release exists; before, it needed only `prometheus`, so it could start before the `metrics-store` Service resolved and exited on its first query, 5 times on preprod (#932). `metrics-store` no longer sets `continueOnError`, since a release now waits for it.
- The MCP gateway starts once on a first install. The `mcp-gateway` release now needs `ory-hydra`, whose public Service serves the JWKS of its JWT policy. The agentgateway controller leaves a remote JWKS provider out of the policy until it has fetched the keys, the gateway NACKs a policy with no provider, and it stayed unready until Hydra answered, so its startup probe killed it 6 times on preprod (#933).
- The prod overlay of loop-console calls Kratos at `ory-kratos-public.loop-runtime-auth.svc.cluster.local:80`, the Service the ory-kratos release creates, as preprod does. It named a `kratos` Service that no release installs.
- `LoopRuntimeTraefikHighErrorRate` also needs at least 10 5xx in its 5 minute window, besides more than 5% of the requests. At staging's 0.046 requests per second, two 5xx a few minutes apart kept the ratio above 5% for the whole `for:` and warned a person (#928).
- Project metrics, `replicas_ready` and the readiness badges work on preprod. Its API queried `prometheus-server` on core, a Prometheus agent since the metrics store came in, which answers no query, so every `GET /projects/{name}/metrics` answered `502 prometheus_invalid_response`. `core.helmfile` now sets the one address the API's `dataPlanePoller.prometheusUrl` and OpenCost query, `monitoring/metrics-store` at the environment's store port, in every environment, and the API's NetworkPolicy opens egress to it whenever that address is set, not only when the poller runs. A failed metrics query is logged with its reason (the upstream status and the start of its body with the query redacted, or the connection error), and a Prometheus that cannot be reached now answers `502 prometheus_unreachable` instead of `prometheus_invalid_response` (#919).
- The s3-upload journey passes on preprod. Its presigned GET carried an `X-Amz-Target` header the URL does not sign, and Amazon S3 refuses such a request with `403 AccessDenied` (`HeadersNotSigned: x-amz-target`), so the download a browser makes was never shown to work there. The journey now reads the file back with a plain presigned GET on every environment, and checks the request that names Secrets Manager apart, against what serves the S3 host (`LOOP_RUNTIME_DOGFOOD_S3_ORIGIN`): on staging the emulator behind the edge must serve the file, and on preprod Amazon S3 must refuse the unsigned header (#888).
- The sandbox journey runs on preprod. It required the `container` driver, and preprod runs `firecracker`, so it failed on its first check and every sandbox spec after it was skipped. Each environment now names the driver it deploys (`LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER`: `container` on staging, `firecracker` on preprod), a unit test ties that name to the staging compose file and the preprod chart values, and the journey checks the reported driver and its capabilities against it (#889).
- A rollback to a release that cannot be made active again, CANCELLED or ARCHIVED, is refused with `409 INVALID_TRANSITION` before anything changes. Before, it answered `202`, delivered the target's manifests to GitOps and triggered the sync, and only then failed and delivered the active release again. Named by `to_release_id` or by `build_id`, the target must now be SUPERSEDED or ROLLED_BACK (#914).
- `loop_runtime_api_rate_limit_store_errors_total` exports a series at 0 for each rate limit counter over the shared store as soon as the counter exists. Before, a counter's series appeared only at its first store failure, so `LoopRuntimeRateLimitStoreFailing` read nothing on a platform whose store had never failed, and the `alert-signals` journey failed on preprod (#556).
- A project created under the name of a deleted project no longer lists the deleted project's rollbacks, and a rollback of the new project can no longer name a build or a release of the deleted one. Before, `POST /projects/{name}/rollback` with such a `build_id` or `to_release_id` answered 202 and delivered the deleted project's manifests until the state change refused the target and the active release was delivered again. Releases and rollbacks now reference the project row they were made under (`releases.project_ref` and `rollbacks.project_ref`, migration 000086, backfilled from the build and from the release rolled back from), the rollback list and the release lookups by environment read by it, and a rollback refuses a target release of another project row before it delivers anything. Deleting a project detaches its releases and rollbacks and keeps the rows (#909).
- A project created under the name of a deleted project starts with no builds. Builds now reference the project row they were submitted under (`builds.project_ref`, migration 000085), and deleting the project detaches them: the build list, its environment filter and the project list's last deploy no longer show the deleted project's builds, which stay in the database for the monthly build count and the release history (#908).
- Staging's emulated ECR takes an image layer of up to 2 GiB (`EMULATOR_MAX_BODY_BYTES` in `infra/staging/systemd/aws-emulator.service`), up from 1 GiB. The image-size-cap journey pushes a layer of 1100 MiB, which the emulator refused with 413 before the API could measure the image, so the build failed in `build-image-app` instead of with the cap's refusal. ECR takes a layer of up to 52,000 MiB; the new ceiling reaches the host at the next nightly rebuild (#898).
- Step 1d of the app lifecycle journey sends the 64 MiB body it announces while it waits for the answer, instead of sending 64 KiB and waiting. Traefik's body-limit middleware answers 413 on the Content-Length at once, but on staging the emulated load balancer in front of the cells reads the whole body before passing the request on, so the probe waited 30 seconds for an answer that comes only after the last byte. With a body streamed in full the 413 comes back after the body on staging and before it where the load balancer streams (#899).
- Tenant pods no longer preempt the platform's pods on a cell. The cell's controllers ran at priority 0 below the paid tenant classes, so on a full cell tenant pods evicted argo-rollouts, keda, a traefik replica and the policy webhook, and no release on that cell activated. Each cell now holds the PriorityClass `loop-runtime-platform` (1000000, above every tenant class), and cert-manager, traefik, external-secrets, keda, argo-rollouts, the Prometheus agent and its node exporter, kube-state-metrics, promtail, cloudflared, the edge canary, static-assets and the registry token minter run at it. The cosign policy-controller (#895) and LoopSandbox (loop-sandbox#105) follow once their charts can take a class. (#893)
- LoopSandbox's pods on its cell (the API, its PostgreSQL and NATS) run at `loop-runtime-platform`, so tenant pods no longer preempt them. Preprod moves to the loopsandbox chart and image of loop-sandbox `44bc848`, whose only change from `88e395d` is the chart's `priorityClassName` value (loop-sandbox#105). (#893)

- The cosign policy-controller webhook and its leases-cleanup Job run at `loop-runtime-platform` on the cells, so tenant pods no longer preempt the webhook that admits them. The cells move to policy-controller chart 0.10.1 (policy-controller v0.12.0), the first whose chart can name a PriorityClass; its CRDs are unchanged, and its values only add optional keys. (#895)

- Tenant pods no longer preempt the platform's pods on a cell. The cell's controllers ran at priority 0 below the paid tenant classes, so on a full cell tenant pods evicted argo-rollouts, keda, a traefik replica and the policy webhook, and no release on that cell activated. Each cell now holds the PriorityClass `loop-runtime-platform` (1000000, above every tenant class), and cert-manager, traefik, external-secrets, keda, argo-rollouts, the Prometheus agent and its node exporter, kube-state-metrics, promtail, cloudflared, the edge canary, static-assets and the registry token minter run at it. (#893)

- Validation: before any journey, `infra/validate/validate.sh` deletes every project the validation's identities hold, the fixture's `sample` included, each disconnected from its repository first, and stops before the journeys when a delete fails. Preprod, which nothing rebuilds between rounds, had started a round from the earlier round's `sample` and its failed deploy, and the nine `sample` journeys failed on it. The end of a run still deletes nothing (#894).
- A release becomes active again after migration 000083: the cross-tenant role that appends the deploy event may now read `platform_events`, which the append needs to return the new event id. Until then every activation failed with `permission denied for table platform_events` (#886).

- The preprod validation's alert rules check runs on the runner's Python 3.9: it counts without `Counter.total`, and a check that stops without printing names itself and its error instead of an empty item (#884).

- The preprod console starts: its values set `stripeMode: "test"`, which the console requires in its production mode since loop-console#847, as staging already did (#772).

- The preprod cell-0 sync installs LoopSandbox from the chart mirror: the cell helmfile declares the `loopsandbox` repository there too, and the preprod preflight fails naming any release whose chart repository is not declared, instead of leaving that chart out of its check (#770).
- An Active preview gets its NetworkPolicies applied on every reconcile, as an environment does. A preview created before an operator upgrade now picks up the owner label that the cells' admission policy protects, and a policy changed or deleted in the cell is restored within five minutes (#740).
- A pull request the PR bot left open no longer lingers once develop has its change: `infra/tools/bot-pr.sh` closes it with a comment and deletes its branch when a later run finds nothing to change, for the image pins and the chart digests alike (#670).
- The preprod chart mirror copies a chart published to an OCI registry by its digest, so the digest in ECR equals the source digest and the source signature still names it. The lock records that digest, and preprod pins it (#696).
- `loop-runtime-ops drill gitea-restore` dumps Gitea's database with `postgres:16.16-alpine`, pinned by digest, and refuses to dump with a pg_dump older than the database server, naming both versions. It dumped with pg_dump 16.10, which writes the `pg_attver` column option of a PostgreSQL 16.16 server into the dump, and the restore refused it, so the nightly drill failed. `drill-postgres-pin.yml` opens a pull request each week that moves the pin to the newest published minor (#699)
- A scale sent while another Argo CD operation of the environment runs is applied once that operation ends, without sending it again. The API waits for the operation for up to 15 seconds; past that it answers 202 with status `queued` and a background loop syncs the environment when the operation ends. A 503 now means the scale could not be delivered at all (#686).
- The loopedge image builds with Go 1.27.5 and golang.org/x/net v0.64.0, which fix seven HIGH vulnerabilities the preprod preflight found (#670).
- Tenant apps reach the platform's database entry. The tenant and preview operators take `TENANT_DATABASE_EGRESS_CIDRS` (chart value `config.tenantDatabaseEgressCidrs`), the entry's public addresses, and open TCP 5432 to those alone; they refuse to start on a private, shared or catch-all range. Staging sets the address of `db.staging.getloopscale.app`. (#666)
- Preprod network check: reads each probe's verdict from the pod's exit code instead of an attach. A pod that ended before kubectl attached printed its verdict twice, and an open path was reported as `openopen` and counted as a failure (#648).
- Preprod install: checks every tool it uses, yq included, before it touches a cluster, and names each missing one. A missing tool used to show only at the step that needed it (#645).
- `database-bootstrap` runs on a managed database whose master user is not a superuser, such as RDS. The roles SQL no longer names SUPERUSER and BYPASSRLS in `ALTER ROLE`, which Postgres allows only to a superuser, and stops instead when one of its roles holds either (#642).

- The k6 load suite runs against a real environment again. Its tenants are real signups through Kratos and loop-console, so each one gets its team and Tenant CR, and every call carries the account's session cookie; the SQL seed and the service-auth Secret, which no environment has, are gone. The Job reaches the API Service on port 3001, writes `k6_*` series to `monitoring/metrics-store`, runs a k6 archive that keeps the scripts' imports and the app bundle together, and deletes its tenants through the API at the end. New `sandbox-churn.js` and `rag-ingest.js` scenarios load sandboxes and RAG ingest, and CI type checks and lints the scripts without running load. (#527)
- A promoted release reads the secrets of the environment it was promoted to. It kept pointing at the Secrets of the environment it came from, so an app started without its secrets, or did not start when it declares them. A promote also writes the target's stored secrets to its cluster and waits for them before any pod starts, as a deploy does, and answers 503 without changing the target when they do not arrive. An app promoted before this keeps the old reference until it is promoted, deployed or scaled again. (#618)
- A promote keeps the target environment's custom domains and saved scale. It used to copy the manifests of the source, so the target's domains lost their route and it got the source's domains, certificates and replica count. The manifests of a promoted release are now rendered for the target, as a deploy's are. (#621)
- A rollback keeps the environment's custom domains and saved scale. It used to push the manifests recorded when the older release was deployed, so a domain added since then stopped serving, and stayed down when no scale was saved. The older release is now rendered for the environment as it is today: the image, port, health path and secret names come back, and the domains, the saved scale and the secrets' values stay. (#625)
- A rollback to a release that did not record the image of one of its apps answers 409 `RELEASE_IMAGE_NOT_RECORDED` and changes nothing. It used to push the manifests recorded with that release. The message says to deploy the version wanted or choose another release. A promote from such a release answers the same. (#625)
- A custom domain can be added to an environment whose running release came from a promote. The release did not record its image digest, which the domain needs. (#622)
- The canary analysis of a promoted release measures the target environment's traffic. Its queries still named the environment the release came from. (#618)
- Preprod installs the API and operator images staging tested. Their pins had stayed at builds from 12 and 15 December, so charts of today would have run an API without the shared nonce store and without the metrics the alerts read. The `preprod-images` check now fails when a newer build of an image exists, and it can be dispatched before a round. (#619)
- The `preprod-images` check no longer reports an image as behind when develop published it again from the same sources, as it did on the merge of #631. It counts a build as newer only when a path `release-artifacts.yml` builds the image from changed since the pinned commit. (#619)
- loop-runtime-api no longer answers 503 to a validly signed request when the connection to its nonce store was closed. It sends the claim again on a new connection, and a replayed request is still refused. (#610)
- The metrics store of preprod, production and the local topologies evaluates the alerts of the admission-policies chart, which only staging loaded: two critical ones about the policy-controller and the page for a Tenant in the wrong namespace were among the six left out. `PlatformDeleteGuardrailDenied` (critical) and `PlatformDeleteGuardrailTriggered` (now info, since routine teardowns set it off) were loaded nowhere and now are everywhere. `LoopRuntimeImageDigestWarnRatePresent` read a metric Kubernetes does not export and could never fire. (#600)
- An upgrade of loop-runtime-api no longer fails with `failed to create patch` when the shared nonce store is on. `values-bootstrap.yaml` declared `LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD` a second time, from the Secret `loop-runtime-service-auth-redis`, which the API no longer reads. (#579)
- The build timeline no longer shows a step twice when the API runs more than one replica or restarts during a build. Each replica watches the build cluster, and a step event is now written only if the build's stream does not hold it yet for that attempt of the step. (#580)
- Tempo has room for the compaction of its blocks, which reached 450 of its 512 MiB on staging. Its memory limit is 1 GiB, with Go's own limit at 850 MiB, and it reserves 512 MiB instead of 256. (#594)
- Tempo no longer runs out of memory each time it completes a block of traces: blocks last 10 minutes instead of 30, and the chart's 1 GiB memory ballast is off. (#594)
- Nine warning alerts that could never fire now can: five read a metric under a name nothing exports or a gauge nobody sets (`LoopRuntimeOTelExportFailureRate`, `LoopRuntimePolicyControllerVerificationFailureRateHigh`, `LoopRuntimeSBOMGenerationStalled`, `LoopRuntimeArgoCDSyncSlow`, `LoopRuntimeDomainProvisioningStuck`), two ignored the Argo Rollouts that run tenant apps (`LoopRuntimeAppReplicaMismatch`, `LoopRuntimeAppDeployStuck`), and `LoopRuntimeDomainCNAMELost` and `LoopRuntimeDomainHealthCheckerDown` missed the first failures. The failure counters behind the release, secret and service signature warnings are exported at zero, so the first failure counts. (#556)
- `LoopRuntimeCertificateExpiryUrgent` no longer calls the phone for a certificate that was never issued, which cert-manager reports as expiring in 1970. `LoopRuntimeCertificateIssuanceFailed`, a warning, covers it. (#608)
- A release built without attestation no longer counts as one missing its Rekor URL. With attestation off, ten minutes of steady deploys could raise the critical `LoopRuntimeReleaseAttestationRekorURLNullRate`. (#540)
- The `Watchdog` alert pings the dead man's switch every minute. Its repeat interval equalled the group interval, so Alertmanager skipped every other ping. (#525)
- Critical alerts that read series nothing exported can fire. (#552)
  - `LoopRuntimeBuildClusterUnreachable`, `LoopRuntimeGiteaDown`, `LoopRuntimeTempoDown` and `LoopRuntimeOTelCollectorDown` read the component's available pods, and fire too when the component is gone.
  - `LoopRuntimeAPIProbeFailure`, `LoopRuntimePolicyControllerWebhookLatencyCritical` and the `LoopRuntimeApp*` workload alerts read the names and labels that are exported. The workload alerts also match on cluster, so a namespace on two cells no longer breaks them.
  - `ClusterCredentialDisconnected` and `CellCapacityCritical` read gauges nothing set. The API now reports each cell's connection, and the capacity is a count of the cell's tenant pods.
  - `LoopRuntimePGCircuitBreakerOpen` replaces `PGCircuitBreakerOpen_OutsideChaos`, whose metric did not exist, and fires when the API refuses writes.
  - `VaultAuditLogStalled` compares OpenBao's own count of audited requests with the last entry Promtail read, and fires too when Promtail is gone. It took a rate over one scrape. It needs the audit log of #553.
  - The counters of rejected service signatures, Cosign signatures, refused writes, misplaced tenants and domain provisioning start at zero, so the first failure counts.
- `LoopRuntimeCosignSignErrorRate` counts a build that fails at its sign step. Only builds that succeeded were counted. (#552)
- Traces reach Tempo and open in Grafana. The collector exported to a Service that does not exist, and Grafana read a port Tempo does not serve. (#554)
- The Velero backup alerts match the schedules, and a backup is stale after two of its own intervals, or 8 days for the weekly one, instead of 12 hours for all. (#555)
- `LoopRuntimeReleaseAttestationRekorURLNullRate` can fire. It compared vectors whose labels never matched, so its result was always empty. (#540)
- loopdatabases no longer restarts after a rebuild because its database on a tenant cluster does not exist yet. The `data-plane-service` chart takes `postgres.waitForURIs`, the variables that hold the URI of another database the service opens on boot, and an init container waits until each one opens (#418)
- OpenBao's recovery keys can produce a new root token. Its server refused `generate-root`, so on an environment whose root token was revoked after the init ceremony nobody could get another. The server now allows it on a listener of the pod's own loopback, `infra/scripts/openbao/root-token-from-recovery-keys.sh` runs it, and every staging deploy proves it (#573)
- `VaultAuditLogStalled` and `LoopRuntimeReleaseAttestationRekorURLNullRate` can fire. Both compared vectors whose labels never matched, so their result was always empty. (#540)
- `BuildFailureRateHigh` and `LoopRuntimeBuildPipelineBudgetBurn` fire when builds fail. They matched `status="FAILED"`, and the API writes `failed`. (#547)
- Seven alerts no longer fire on a healthy platform, and fire on the outage they name. (#534)
  - `LoopRuntimeTraefikDown` and `LoopRuntimePolicyControllerDown` read each cluster's available pods, so a cell that loses its Traefik is reported while core still has one.
  - `VaultSealedOrDown` reads a probe of OpenBao's health endpoint that core makes at the address the API uses (`openbaoHealth`). Nothing scraped the metric it read before.
  - `LoopRuntimeCFTunnelDisconnected` ignores an environment that runs no tunnel.
  - `LoopRuntimeCertificateIssuanceFailed` reads the `Ready=True` condition only. It matched the two other conditions of every healthy certificate.
  - The drift and release divergence gauges drop a release that is no longer active. A project deleted while unhealthy kept `LoopRuntimeDriftDetected` firing until the API restarted, and a healthy project could hide an unhealthy one of the same environment.
  - The build reconcile loop records a tick that finds no build, so `LoopRuntimeReconcileLoopStale` stays quiet on an idle platform.
- `loop_runtime_deploys_total` counts each deploy once, when it ends, as `success`, `failed` or `app_unhealthy`. The API only ever wrote `submitted`, which the deploy success SLO read as an error, so its critical alert fired on every deploy. An app that crashes or fails its own health check does not count against the SLO. (#544)
- `loop_runtime_rollbacks_total` counts rollbacks, as `success` or `failed`. Nothing incremented it, so the rollback SLO had no data. (#548)
- The blackbox exporter loads its configured modules. They sat outside `config`, where the chart does not read them, so only the chart's default `http_2xx` existed. (#534)
- The critical Sigstore alerts (`LoopRuntimeCosignSignErrorRate`, `LoopRuntimeReleaseAttestationRekorURLNullRate`) load. Each carried the label `runtime.getloopscale.com/plan`, which is not a valid Prometheus label name, so Prometheus refused the whole rule group. (#525)
- The OpenBao bootstrap no longer writes the root token and the unseal shares to the deploy log. (#564)
- The API's rate limits hold across replicas. The per-identity read and write budgets, the pre-auth address limit and the domain re-verification limit count in the platform's Valkey when `rateLimitStore` names it, so two replicas admit the configured budget in total instead of once each. Staging sets it from the platform Valkey, with the `loop-runtime-api-store` token and the emulator's CA. When the store fails or takes over 100 ms, the request is counted in the replica's own memory, as before, and `loop_runtime_api_rate_limit_store_errors_total` grows; the `LoopRuntimeRateLimitStoreFailing` alert fires after 10 minutes of it. (#430)

- The three critical Sigstore alerts (`LoopRuntimeCosignSignSlow`, `LoopRuntimeCosignSignErrorRate`, `LoopRuntimeReleaseAttestationRekorURLNullRate`) load. Each carried the label `runtime.getloopscale.com/plan`, which is not a valid Prometheus label name, so Prometheus refused the whole rule group. (#525)
- The API, Gitea, ArgoCD and Argo Workflows tiles of the System Home dashboard show data on staging. They selected scrape jobs that only the local k3d stack had and looked for the Argo CD controller outside the `argocd` namespace. Gitea and Argo Workflows now read their Deployment's available replicas. (#519)
- Grafana latency panels no longer print NaN or a made-up 0 when nothing happened in their window. Every `histogram_quantile` query in the dashboards drops NaN with `>= 0` instead of falling back to `vector(0)`, and its panel says what was missing, such as "No builds in window" on System Home's Deploy Duration p95. (#521)
- The Argo Workflows dashboard shows data. The workflow controller's metrics Service carries the `prometheus.io/*` annotations, so the cluster Prometheus scrapes it, and the dashboard reads the series Argo Workflows v4.0.3 exports in the build cluster. It no longer asks for `argo_workflows_pod_pending_count`, which does not exist, reads workflow conditions with `status="True"`, shows uptime in milliseconds, and counts workflows and pods that finished in the time range instead of summing every phase they passed through. (#522)

### Security

- The cell operator no longer lists every namespaced resource, Secrets included, across the cluster. It lists an environment's namespace through a RoleBinding it creates there with its finalizer, and releases that hold only after the environment is drained and the listing finds nothing left; a namespace gone without that release no longer proves the environment empty. (#1180)

- A build's unfiltered logs, every container line including the raw main-container output, moved from `GET /api/v1/builds/{id}/logs?mode=debug` to the admin route `GET /api/v1/admin/tenants/{tenant}/builds/{id}/logs`. It needs the admin service secret and `LOOP_RUNTIME_ADMIN_API`, and the public edge refuses it. The user route now refuses `mode=debug` with 403 for every caller; before, it answered on the public API host to anyone holding the admin secret (#1014).
- No public route carries loop-runtime-api's admin routes. The IngressRoutes of `loop-runtime-api` and `loop-console` (`ingressRoute.deniedPathPrefixes`, new in `loop-runtime-common`) and the console host of `public-routes` (`deniedPathPrefixes`) leave out `/api/v1/admin` and `/engine/api/v1/admin` by default, so Traefik answers them 404 on the API, artifacts, cloud and app hosts. Operators reach the admin routes through a port-forward to the API's Service, as the validation's every-cell journey does. Before, they answered on the public API host and loop-console's `/engine` proxy forwarded them, guarded only by the operator secret (#1002).
- The staging host checks every binary it downloads against a SHA-256 pinned in `taskfiles/staging.yml` before it installs it. kind had no check at all, and caddy, lego, terraform, terragrunt and kubectl were checked only against a checksum file fetched from the same release at install time, which a replaced release replaces too. `KIND_SHA256`, `CADDY_SHA256`, `LEGO_SHA256`, `TERRAFORM_SHA256`, `TERRAGRUNT_SHA256` and `KUBECTL_SHA256` were each checked against the project's published checksums. A unit test reads every taskfile and fails when a `curl` or `wget` that writes a file is not followed by a `sha256sum` check against a pinned var, or when a download is piped into a shell (#958).
- The service logs a failed validation round keeps are redacted on staging too, before the round ends, and preprod's evidence goes through the same code (`infra/validate/redact.py`). It takes out the values of the environment's secret files and of every session and token the run made, and anything shaped like a credential: JWTs, bearer and basic authorization values, Kratos sessions, GitHub, Stripe, OpenAI and LoopScale keys, and the password of a connection URI. Logs that cannot be redacted are deleted rather than kept (#926).
- Every publish rebuilds the Alpine OS patch layer of the API and infra images, so an image carries the Alpine fixes of its build day: the build cache had frozen busybox at 1.37.0-r33 (CVE-2026-124747) in six images while 1.37.0-r34 was published. The cosign signer also raises `github.com/go-chi/chi/v5` to v5.3.0 (GHSA-rjr7-jggh-pgcp). (#748)
- Tenant and preview namespaces keep the NetworkPolicies the platform writes there exactly as it wrote them; the operator labels them with their owning controller, and the cells admission policy guards them.
- The API refuses to start outside local mode without an Argo callback secret of its own, and `LOOP_RUNTIME_ENV` must be set: a process that names no mode no longer runs as development. (#668)
- Outside local profiles, Helm releases read secrets from Kubernetes Secrets only, never from the sync's environment or the development values, and Argo CD's notifier reads its callback secret from `argocd-notifications-secret`, which External Secrets writes where Secrets Manager is on. Every environment declares `profile.localSecrets`. (#668)
- Every helmfile keeps five revisions of each release (`helmDefaults.historyMax`) instead of Helm's default of ten. (#668)
- Bump PgBouncer to 1.26.2 for CVE-2026-145683 (#661).
- The images are built with Go 1.26.12, and the API and the operators use OpenTelemetry 1.47.0, `golang.org/x/net` 0.64.0 and, in the API, chi 5.5.0, for the security fixes in those releases. (#632)
- The API counts its per-address limit, and its record of refused logins, by the last `X-Forwarded-For` address that is not a trusted proxy. An environment has to list every proxy in front of the API in `config.loopRuntimeTrustedProxyCidrs`. The `loop-console` chart takes the same list as `config.trustedProxyCidrs`; staging and preprod fill both with the proxies Traefik trusts
- A signed service request accepted by one API replica is refused by the others. The replicas share the used nonces in the platform's Valkey through the chart's new `serviceAuthNonceStore`; before, each one kept its own. While the store does not answer, signed requests get 503 `AUTH_SERVICE_UNAVAILABLE`. (#579)
- Promtail no longer runs as root. It runs as uid and gid 10001 with `runAsNonRoot`, and reads the node's pod logs, which the kubelet writes as `root:root` with mode 0640, through group 0 as a supplementary group, holding no capability. A `positions-owner` init container gives `/run/promtail` to that uid with only `CHOWN` and exits, so the positions file kept from earlier runs is still read and logs are not shipped twice. (#531)

### Fixed

- Every cluster runs cert-manager v1.21.4. Core and the cells ran v1.14.5 and the secrets cluster v1.15.3, which could not clean up a Cloudflare DNS-01 challenge after Cloudflare stopped returning `zone_id`, so a certificate for an apex and its wildcard never issued: the `loopdatabases-proxy` certificate stalled the preprod install. The chart installs its CRDs through `crds.enabled` and keeps them on uninstall. (#765)

## [0.5.0] - 2026-12-14

### Added

- `loop-runtime-ops seed loopprompt-span-export` gives loopprompt looptrace's OTLP address and an `observability:mint-write` key, in `loop-runtime-data-plane/loopprompt-span-export`, and rolls loopprompt onto them. loopprompt mints a short-lived write key per workspace with it, so each tenant's prompt spans land in the tenant's own looptrace workspace (getloopscale/loop-prompt#67). The key is minted with looptrace's bootstrap token and kept while looptrace lists it as active; otherwise the stored id is revoked and a new key is minted. Staging runs the seed in the `data-plane-keys` phase, after `data-plane-admin-keys`. (#506)
- The data-plane-service chart reads a `secretEnv` entry from another Secret with `secret`, and `optional: true` leaves the variable unset while that Secret or key does not exist. (#506)

### Changed

- The `artifacts` workflow publishes each chart at a version that belongs to the build. A `vX.Y.Z` tag publishes every chart as `X.Y.Z`, and a develop push publishes `0.0.0-develop.<run>.g<sha7>`. Each push used to overwrite the version in `Chart.yaml`, so a pinned chart version could change content after the fact (#495).
- Staging runs loop-trace develop 9f9cc5e, which adds the `observability:mint-write` scope, and loop-prompt develop fde512e, which keeps bafcc9d's export of each workspace's spans under a key of that workspace. loopprompt reads `LOOPPROMPT_OTLP_ENDPOINT` and `LOOPPROMPT_LOOPTRACE_MINT_KEY` from `loopprompt-span-export` (getloopscale/loop-prompt#67). (#506, #507)
- Staging's platform hosts (api, auth, app, cloud, mcp and artifacts) answer `/robots.txt` with `Disallow: /` and send `X-Robots-Tag: noindex, nofollow` on every response, so search engines stop indexing them under the company's domain. (#497)

### Fixed

- Every Prometheus the helmfiles install (core, and the federation Prometheus of the build cluster and each cell) drops the API server's histogram buckets at the scrape, `apiserver_*`, `etcd_*` and the rest of the `kubernetes-apiservers` job's `_bucket` series. They were about 180k of the 376k head series of the staging core Prometheus, which was OOMKilled at its 2Gi limit, and nothing reads them. The counters and the `_sum` and `_count` series stay. The other scrape jobs are the chart's defaults, now listed in `infra/helm/monitoring/values-prometheus-scrape-jobs.yaml`. (#465)
- A data-plane service on an external database (staging's platform PostgreSQL) starts only once its user can open its database. `wait-for-postgres` ran `pg_isready`, which passes as soon as the server answers, about a minute before the operator creates the databases, so after every staging rebuild loopdatabases, loopguardrails, loopprompt, loopskills and loopstore failed with `database "<name>" does not exist` and restarted two or three times. (#418)

## [0.4.0] - 2026-12-12

### Added

- `GET /api/v1/builds/{id}` and `GET /api/v1/projects/{name}/builds` mark each app whose image the build reused with `image_reused: true`. A build of a commit that an earlier build of the project already built delivers that signed image and runs no install or image step, so its log shows the clone phase only; the field says why. The j17 journey of the staging validate reads the phase markers of a build that built its image, not of whichever build the live release came from. (#474)
- `GET /api/v1/builds/{id}`, and with it the MCP `get_build`, carries `deploy_error` when `deploy_status` is `failed`: the reason of the build's latest `deploy.sync_failed` event, which now names the probe that failed and what it got. The `probe-failure` journey of the staging validate deploys an app whose healthcheck path answers 404 and checks that reason. (#428)
- `infra/helm/loopdatabases-proxy` takes `maxConnectionsPerDatabase` and a `store` (Valkey host, port, TLS, the Secret with the AUTH token and the ConfigMap with its authority), and the core helmfile points the proxy at the platform Valkey when `LOOP_RUNTIME_CACHE_HOST` is set, so the replicas share one count of sessions per customer database. The `aws-secrets-manager` release writes the token as `loopdatabases-proxy-store` in `loop-runtime-tenant-databases`, and `task staging:platform` writes the emulator's authority there. (#354)
- Every signed-in API response carries its quota as the `RateLimit-Policy` and `RateLimit` fields of the IETF draft (`"read";q=1000;w=60` and `"read";a=<left>;w=<seconds>`, or `"write"` for a mutation), so a client can slow down before it gets a 429. (#416)
- `build-publish.yml` reads the private Go modules with a short-lived GitHub App token. A caller passes the app's client id as `modules_app_client_id`, optionally the repositories as `modules_app_repositories`, and the private key as the `CI_MODULES_APP_PRIVATE_KEY` secret; the job mints a read-only installation token and gives it to the build as the `gomod_token` secret. Callers that pass `GOMOD_TOKEN` or `GOMOD_SSH_KEY` work as before. (getloopscale/loop-console#809)
- Staging validation opens every console screen in a browser after the journeys and reports the result as its own commit status, `staging/screens`; a test fails when a console pillar has no journey in the validate (#414).
- The platform MCP server publishes artifacts: `publish_artifact` sends a static page with its assets (up to 500 files and 2 MiB, text or base64) as a new artifact, or as a new version when given `artifact_id` (#390).
- The platform MCP server runs code in sandboxes for the signed-in team: `list_sandboxes`, `get_sandbox`, `create_sandbox`, `run_command` (exit code, stdout and stderr, at most 50 seconds and 256 KiB of each stream), `read_file` and `write_file` (up to 1 MiB, text or base64) and `delete_sandbox`. It calls LoopSandbox the way loop-console's sandbox gateway does, with the user and team signed and without the loop-runtime-api service secret; the chart takes the address as `sandboxUrl`, and staging sets it from `LOOP_RUNTIME_SANDBOX_API_URL` (#390).
- The `mcp-platform` journey of `infra/staging/validate.sh` operates staging as an MCP client: it signs in through discovery, dynamic client registration, PKCE and the console's consent screen, deploys the env-probe app with `deploy_from_source`, reads its logs, scales it, sets a secret, finds its changes in the audit trail under `mcp/<client id>`, checks that another team's token, a read-only token and a token of another resource are refused, and deletes the project (14 specs). (#390)
- The platform MCP server deploys code an agent holds in the conversation and reads runtime logs. `deploy_from_source` takes a project, an environment, the `services.json` manifest and the files (text, or base64 for binary, at most 500 files and 2 MiB), uploads them as one bundle, builds the services the manifest declares and returns the build id. `get_runtime_logs` reads the live log stream of an environment for up to 30 seconds and returns at most 1,000 lines, optionally only those that contain a text. (#390)
- The audit trail names the client a change came through: a request on the signed service path that carries `X-Loop-Runtime-Client` (such as `mcp/<client id>` from the platform MCP server) records it as `metadata.client`. The header is ignored on any other request. (#390)
- `charts/platform-postgres`: a role in `databases[].roles[]` takes `inRoles`, the roles it is made a member of. (loop-trace#18)
- The `memory-edge` journey of `infra/staging/validate.sh` writes two facts through loop-console's `/v1/memory` with an API key minted on the console, recalls one, consolidates them with one reflect, lists them and forgets them. (#387)
- Hydra accepts dynamic client registration (RFC 7591) at `<publicAuthUrl>/oauth2/register`, advertises it as `registration_endpoint` in both discovery documents, and lists the `platform.read`, `platform.write` and `platform.delete` scopes, so an MCP client can register itself before the user signs in. (#391)
- `infra/helm/mcp-gateway`: a server may take its own `publicOrigin` and the bare path `/mcp`, so it is served at a host of its own; its resource URI and token audience become that origin plus its path, and its route answers only on that host. (#392)
- `infra/helm/public-routes` routes a `mcp` host to the agentgateway Service without the buffering body limit, and staging serves `mcp.staging.getloopscale.com` at the edge for the platform MCP server. (#392)
- The platform MCP server, `loop-runtime-mcp`: a second binary of the `loopruntime-api` image and the chart `charts/loop-runtime-mcp`. It serves MCP over Streamable HTTP at `<publicMcpUrl>/mcp`, accepts only Hydra tokens issued for that resource, and calls the API through the signed service path with the token's user and team, never forwarding the token. Its tools cover projects, builds, logs, metrics, scaling, rollbacks, promotion, environments, secret names and values (write only), domains, repositories, previews, team members, the audit log and artifacts; tools that delete or replace live resources are annotated destructive and need the `platform.delete` scope or, for rollback, promotion and build cancellation, `platform.write`. Staging runs it behind agentgateway at `https://mcp.staging.getloopscale.com/mcp`. (#390)
- `charts/loop-console` takes `config.consentAllowedResources`, rendered as `CONSENT_ALLOWED_RESOURCES`, and staging lists the platform MCP server's URL so consent can bind an MCP client's token to it. (#390)
- Staging's core Prometheus probes loopmem's readiness (`/v1/health/ready`) through the blackbox exporter as the `data-plane-health` job, `LoopRuntimeLoopmemNotReady` fires after 5 minutes without it, and the home dashboard shows loopmem among the components. (#387)

### Changed

- The staging host calls GitHub with installation tokens of its own GitHub App, so its commit statuses and alarms no longer stop when one person's API quota runs out. `infra/staging/github-token.sh` mints the token from `/etc/loop-runtime-staging/github-deploy-app.json` and reuses it until five minutes before it expires; the token in `github-status-token` stays as the fallback. (#449)
- `infra/helm/data-plane-service` names the registry login Secrets its pods pull with in `imagePullSecrets` and no longer writes one: `externalSecret.imagePull` is gone, because several releases share the namespace and only one can own the Secret. On staging the `aws-secrets-manager` release writes `ghcr-pull` into `loop-runtime-data-plane` too, takes over the copy looprag used to write, and every data-plane release pulls with it. (getloopscale/loop-prompt#148)
- Staging runs the console at `develop-a5c37d6`, which lets claude.ai register as an MCP client (loop-console #810).
- Staging runs loop-console `develop-15e6554` and its dashboard: OAuth client registration keeps only the public client members, registered clients get access tokens of 15 minutes, and Settings lists the connected apps a user can revoke (getloopscale/loop-console#806, getloopscale/loop-console#807). (#390)
- Staging runs loop-console `develop-69e845c`, whose consent screen lets a user approve a third-party OAuth client, such as an MCP client, for one of their teams (getloopscale/loop-console#802). (#390)
- Staging runs the sandbox service of loop-sandbox 0.2.0 as `loopsandbox`, the product name, instead of `loop-sandbox` `sha-1f26727`. `infra/staging/sandbox.sh` reads the `loopsandbox` pin and carries the `loopsandbox:template-*` images to the rootless daemon. (#388)
- Staging runs loopmem 0.61.0, the release image the company forge published, instead of `develop-5a7bd5c`. (#387)
- The platform images take the product name: `loopruntime-api`, `loopruntime-app-operator`, `loopruntime-platform-operator`, `loopruntime-tenant-operator`, `loopruntime-preview-operator`, `loopruntime-registry-token-minter`, `loopruntime-minio`, `loopruntime-clone-runner`, `loopruntime-syft-scanner`, `loopruntime-cosign-signer`, `loopruntime-ops` and `loopedge`, published by `release-artifacts.yml` and named by the chart defaults and the helmfiles. The console images staging pins become `loopconsole` and `loopconsole-dashboard`. Chart, release and service names keep the hyphen. (#388)

### Fixed

- A credential header no longer lifts the per-address limit on routes that take no credential. Since #416 any `Authorization` or `X-Service-Auth` value kept a request out of the address count unless the answer was 401 or 403, so a client could send `Authorization: Bearer x` to the public routes without limit. Now a request is counted against its address unless auth accepted its credential. (#490)
- The shared Traefik `rate-limit` middleware counts per client on staging instead of per load balancer node. `infra/helm/traefik/render-middlewares.sh` gives it `sourceCriterion.ipStrategy.excludedIPs` from the environment's `traefik.forwardedHeadersTrustedIPs`, so it keys on the rightmost `X-Forwarded-For` address that is not a trusted peer, the one the edge wrote; an address a client sends is never the key. The install tasks apply its output in place of `middlewares.yaml`, and environments that trust no peer keep keying on the remote address. (#393)
- A deploy whose pods never pass their probes says why. The sync timeout reason, which `deploy.sync_failed`, `rollout.aborted`, the CLI, the console timeline and the MCP `get_build` show, now names for each server app the probe that failed, the path and port it requested and what it got, read from the pods' events, for example `web: readiness probe GET :3000/ready answered 404 (container web, 12 failures); set services.json healthcheck to a path your server answers with 200`. A refused connection, a probe that gets no answer and a container that keeps restarting each get their own text, and when no event can be read the reason still names the path and port each app is probed on. (#428)
- Deleting a project disconnects its GitHub repository, so another project can connect it. The link used to outlive the project, and every other project got 409 `REPO_ALREADY_LINKED` for that repository. If the repository cannot be disconnected, the delete fails and keeps the project, so it can be retried. (#456)
- A build no longer holds its environment for good when Argo loses the result of a step and keeps reporting the workflow Running. The build reaper still spares a running workflow past the RUNNING budget, but after twice that budget (60 minutes by default) it fails the build, which frees the environment for the next deploy instead of answering 409 `DEPLOY_IN_PROGRESS`, and stops the workflow. (#464)
- Two projects of one team deployed at the same time both go live. Every project of a team deploys from the same GitOps repository, so a deploy of one project moved the revision the other's release was waiting for, and that release failed with a sync timeout although its version was running. A release now also counts as deployed when the synced revision holds its own manifests at its project's path; a newer deploy of the same environment still blocks it. (#447)
- On staging the database proxy pulls the private loopdatabases image: the `aws-secrets-manager` release also writes `ghcr-pull` into `loop-runtime-tenant-databases`, and the `loopdatabases-proxy` release names it. (#354)
- `POST /api/v1/environments` refuses with 400 `INVALID_NAME` an environment name that makes the namespace `loop-runtime-<tenant>-<project>-<environment>` longer than 63 characters, and the message says how many characters the name may have in that project. It used to answer 500 `INTERNAL_ERROR` after preparing the GitOps path. (#434)
- A build no longer fails on a passing server error from the transparency log. The image signing and attestation steps retry up to three times, with a growing pause, and the release still records the signature and digest of the attempt that succeeded. (#440)
- A build that fails at a step without a retry now reports that step's own message, such as `main: Error (exit code 1)`, instead of `omitted: depends condition not met` from the task after it. (#441)
- The staging rollout check no longer fails a rebuild whose operators became ready after their progress deadline. On a cluster built from nothing they wait more than ten minutes for the cluster kubeconfig Secret, and `kubectl rollout status` gave up on the ProgressDeadlineExceeded mark although the pods were ready a minute later; the check now waits for the replicas themselves. (#435)
- The staging rebuild no longer fails with `namespaces "loop-runtime-data-plane" not found`. The aws-secrets-manager release writes the `ghcr-pull` ExternalSecret there before the data-plane releases create the namespace, so it now creates the namespaces it writes into and keeps them on uninstall. (#435)
- The staging deploy fails when a Deployment a Helm release owns on core, build, cell-0 or cell-1 has not finished its rollout within five minutes of the last step of `task staging:platform`. The `staging/deploy` status names the Deployment and the reason its pods give, such as `ImagePullBackOff`. A loopprompt pod that never pulled its image used to leave the deploy green. (#431)
- Signed-in callers no longer share the 120 requests a minute of the address they come from. That limit now counts only requests with no credential or a refused one; each signed-in identity (tenant, user and the client acting for it, such as an MCP client) gets its own 1,000 reads and 120 mutations a minute. Reads used to have no per-identity limit, and mutations had 60. (#416)
- The startup, readiness and liveness probes of a server request the `healthcheck` its `services.json` declares, with `/health` when none is declared. `POST /api/v1/builds` takes it per app as `healthcheck`, the build stores it so a scale, custom domain or redeploy probes the same path, a repository deploy reads it from the descriptor's app, `deploy_from_source` sends it, and a value that is not an HTTP path is refused with 400 `INVALID_HEALTHCHECK`. Before, every server was probed on `/health`, so an app that answered only its declared path never became ready. (#404)
- Staging's per-source limits on the public database entry apply to the public address only. They matched any destination on port 5432, the emulated RDS included, so a cluster node's platform connections shared one budget and Hydra's database dials were reset, which made `GET /v1/connected-apps` answer 503. (#425)
- The staging screen pass creates the validation project when it is missing before it opens the first screen. `app-lifecycle` deletes the project, and the Project overview screen got 404s whenever no later journey recreated it. (#426)
- The runtime and build log streams give each line its own event id, the nanosecond timestamp Loki stored, instead of the second it was logged in. `loopscale logs --runtime` no longer drops every line after the first of each second, and the stream no longer sends the last second's lines again on each poll (#423).
- Staging keeps the client address on its way to the API: the edge sends it in `X-Real-IP`, Traefik trusts the forwarded headers from the VPC and the pod range, and the API trusts the core pods as proxies, so its per-address limit no longer puts every console user in one bucket (#416, #393).
- Signing in to connect an MCP client in a browser reaches the consent page: the dashboard's Content-Security-Policy allows the cloud host in `form-action`, which browsers apply to the redirects after the login form (#413).
- The MCP sandbox tools tell the agent that files and working directories live under `/workspace`, the only place LoopSandbox accepts, instead of suggesting `/home/user` (#390).
- The MCP tool `get_runtime_logs` reads production when no environment is given, as its schema says, instead of failing with "env query required"; `deploy_from_source` now tells the agent the manifest fields the API requires and that a server must answer `GET /health` (#390, #404).
- `build-publish.yml` leaves `org.opencontainers.image.title`, `.description` and `.licenses` to the Dockerfile of the image it builds; the labels metadata-action derived from the repository overrode them, and the forge left the license empty. (#385)
- MCP clients that validate the OAuth registration response, such as Claude Code, can sign in to the platform MCP server. On the auth host, `public-routes` sends a `POST` to exactly `/oauth2/register` to loop-console, which drops the members Hydra returns empty. Staging runs loop-console `develop-d335cc4`, which answers that registration (getloopscale/loop-console#804). (#390)
- MCP clients that pick their scopes from the server's metadata, such as Claude Code, ask for the scopes the platform MCP server checks. A server in `infra/helm/mcp-gateway` takes `scopes`, published as `scopes_supported` in its protected-resource metadata (RFC 9728), and staging lists `platform.read`, `platform.write` and `platform.delete` for the platform server. Without it Claude Code asked for no scope, and every tool refused the token. (#390)

- Staging pins looptrace to `develop-19a43de`, which prunes as the worker and keeps span links (getloopscale/loop-trace#8, getloopscale/loop-trace#18, getloopscale/loop-trace#2); looprag to `develop-5bf198d`, whose local reranker scores each chunk and whose image passes the Trivy gate (getloopscale/loop-rag#283, getloopscale/loop-rag#281); and loopguardrails to `develop-3517b40`, whose observation plane records the credentials the guard blocks (getloopscale/loop-guardrails#37).
- Staging prunes looptrace traces older than 30 days. The sweep runs as `looptrace_worker`, a role the platform's PostgreSQL creates as a member of the `looptrace` owner, because row level security confines the owner to one workspace. The release sets `LOOPTRACE_WORKER_PG_URI`, and `seed-aws-platform-secret.sh` adds `looptrace-worker-db-password`. (loop-trace#18)

### Security

- The `loopruntime-minio` and `loopruntime-cosign-signer` images carry `github.com/go-openapi/swag` 0.27.1, which fixes CVE-2026-85280 (uncontrolled resource consumption through crafted YAML in `swag/yamlutils`). The Trivy gate had refused both images, and staging stopped deploying new commits. (#487)
- On the auth host, `public-routes` sends every method on `/oauth2/register` and every path under `/oauth2/register/` to loop-console, instead of only a `POST` to `/oauth2/register`. Hydra answered `PUT /oauth2/register/<id>` (RFC 7592) itself, so a client holding its registration access token could give itself the `client_credentials` grant, `private_key_jwt` with its own `jwks_uri`, an `audience` and 720 hour tokens. loop-console refuses that update with 405 and passes `GET` and `DELETE` through to Hydra. Staging runs loop-console `develop-8f7aa4c`, which answers that path, and spec 17 of the `mcp-platform` journey checks that the update is refused and the client is unchanged (getloopscale/loop-console#839).
- The published images carry `github.com/klauspost/compress` 1.20.2, which fixes CVE-2026-116591 (denial of service through crafted zstd input), in loop-runtime-api and in the mc, minio, cosign and Caddy builds. The Trivy gate had refused five images, and staging stopped deploying new commits. (#451)
- Staging runs loopprompt `develop-b95139a`, whose base image clears the libc6 CVE, instead of `develop-a1134c1`. The build is private on GHCR and absent from the forge, so the nodes pull it with the `ghcr-pull` Secret. (getloopscale/loop-prompt#148)
- The API verifies service-auth signature v2 (`X-Loop-Runtime-Signature-Version: 2`), which also covers the raw query, the `X-Loop-Runtime-Client` header and the body: its SHA-256 up to 10 MiB, and above that `UNSIGNED-PAYLOAD` with the exact `Content-Length`, which a smaller request cannot claim. v1 is still accepted; `LOOP_RUNTIME_SERVICE_AUTH_REQUIRE_SIGNATURE_V2=true` (chart `config.loopRuntimeServiceAuthRequireSignatureV2`, default `"false"`) refuses v1 and unsigned calls, and `loop_runtime_service_auth_signature_version_total{version,signer}` measures the cutover. `metadata.client` in the audit trail now comes only from a v2 request, since v1 never signed the header (#400).
- Each signing service has its own Ed25519 key. A v2 request names its service in `X-Loop-Runtime-Signer` and verifies only against that service's keys; the audit trail records it as `metadata.signer`. loop-console keeps `LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_*`, and its key alone verifies v1. The platform MCP server signs v2 as `loop-runtime-mcp` with a key of its own (`LOOP_RUNTIME_SERVICE_AUTH_MCP_ED25519_PUBLIC_*` on the API, chart `config.loopRuntimeServiceAuthMcpEd25519PublicCurrent`/`Previous`; Secret `loop-runtime-service-auth-mcp-ed25519` on the MCP chart). On staging the seed of the platform secret makes that key pair, and LoopSandbox trusts its public half next to the console's (#399).
- `get_runtime_logs` on the platform MCP server keeps at most 8 KiB of each log line and 512 KiB per call, and says `truncated: true` when it stopped there; before, an app writing long lines could make one call hold close to a gigabyte and take down the server's pods. The server's API client also stops following redirects, which would have carried the service credentials to the redirect target (#390).

## [0.3.0] - 2026-12-07

### Added
- The `loopdatabases-proxy` chart runs the database proxy in front of the tenant poolers (getloopscale/loop-databases#5). It reads the client's address from a PROXY protocol v2 header, believes that header only from `trustedPeers`, and refuses with SQLSTATE 28000 a client outside the database's allowed sources, a database whose public connections are blocked and a host that names another database. The Service keeps `externalTrafficPolicy: Local`, so the pod sees the balancer's own address. The core helmfile installs it when `tenantPostgres.proxy.enabled` is set, with an upstream for each tenant cluster's pooler, and the seed writes its key (`loopdatabases-proxy-key`) to the platform secret.

### Changed
- Staging's public PostgreSQL entry is an HAProxy on the host that sends each connection with a PROXY v2 header to the proxy's node port, checking `/readyz` on each node, instead of `systemd-socket-proxyd` forwarding to Traefik. `deploy.sh` applies `infra/staging/edge/db-entry.sh` when it changes, so the entry no longer waits for the 06:00 rebuild. The `db-entry` journey now also checks the allowed sources, the public block and the host check (getloopscale/loop-databases#5).

### Fixed
- `GET /api/v1/auth/whoami` gives each entry of `teams` the team's `display_name`, so the console's team switcher can name a team instead of printing its tenant id. `name` is still the tenant id the switch takes, and a team with no display name has no `display_name` (#372).

## [0.2.1] - 2026-12-06

### Security
- The `loop-runtime-clone-runner`, `-cosign-signer`, `-minio`, `-syft-scanner` and `loop-edge` images upgrade their Alpine packages at build time, as the API image does, so they get busybox 1.37.0-r31 and OpenSSL 3.5.10-r0 (CVE-2026-140044, CVE-2026-107494, CVE-2026-124709) and pass the release scan (#368).

### Changed
- Migration 000077 lifts the `tenants` cap for Enterprise: an Enterprise Account creates as many teams as it needs, as with its other limits. 000076 left Enterprise without a row, which denied every new team (getloopscale/loop-console#487).

## [0.2.0] - 2026-12-06

### Added
- Migration 000076 adds `account_members`, the owner, admin and member roles on an Account, with one owner per Account and one owned Account per user. Every existing Account's owner becomes its owner member, and a trigger adds the owner of each new Account. `plan_limits` gains the `tenants` metric per Account: Starter 1, Pro 3, Team 10. loop-console reads both to let the owner or an admin of an Account create another team (getloopscale/loop-console#487).
- Each cell keeps a registry token in every tenant namespace, readable only for that tenant's repositories, and the tenant image policy reads signatures with it. The new `loop-runtime-registry-token-minter` image runs as a Deployment of the admission-policies chart in `cosign-system`: it assumes the cell's registry-token role (infra-live `identity/<cell>-registry-token`) with a session policy limited to `<repositoryPrefix>/<tenant>/*`, writes the token as the `tenant-registry-token` docker config Secret of each namespace labeled `policy.sigstore.dev/include`, and renews it every 6 hours or at half the token's lifetime. A ValidatingAdmissionPolicy holds the minter to that Secret name in opted-in tenant namespaces. External Secrets used to keep a single token in `cosign-system`, where the policy-controller never looks, so the read was anonymous and the registry answered `UNAUTHORIZED`. A Helmfile environment turns the minter on by pinning `platformImages.tags.loop-runtime-registry-token-minter` (#56).
- The admission-policies chart takes a `tenantImagePolicy`: a ClusterImagePolicy that matches the tenant registry and verifies each image's cosign signature against the build's public key, in `warn` or `enforce`. Staging renders it in `enforce`, and `task staging:platform` copies only the public half of the build's key into each cell (`infra/staging/tenant-signing-pubkey.sh`). The environment and preview controllers label every tenant namespace `policy.sigstore.dev/include: "true"`, so the policy-controller evaluates each tenant pod; in `warn` an unsigned image is logged and still admitted (#56).
- `loop-runtime-ops restore database` puts one customer database back as it was at a past time: it recovers a temporary cluster from the backups at that time and copies the database, pod to pod, into a new database closed to everyone else, which then takes the running database's owner, grants, connection limit and settings and swaps names with it. The customer loses connections only during the swap, a restore that fails before it leaves the database as it was, and the other databases of the cluster and the customer's role are untouched. Before recovering, it commits once on the cluster and waits until that WAL is archived, so a restore to a recent time, or of a database nobody wrote to since, reaches its target. It talks to the Kubernetes API itself, exec included, and needs no kubectl; `--context` picks a kubeconfig context, and in a pod it uses the pod's service account. Runbook: "Customer database restore". (#271)
- Customers restore their own database. loopdatabases creates a `DatabaseRestore` (new CRD, `runtime.getloopscale.com/v1`) in the namespace of the customer database clusters, and the platform operator runs it as a Job of the new `loop-runtime-ops` image (the Go binary alone on distroless, no kubectl), under the cluster's `<cluster>-database-restore` service account, one restore per cluster at a time, and writes the outcome and its reason into the object's status. loopdatabases may only create those objects and read the backups; exec into the database pods belongs to the restore account alone. Chart values: `databaseRestore` on `loop-runtime-platform-operator` and on `infra/helm/platform-postgres`, and `serviceAccount.kubernetesAPI` on `infra/helm/data-plane-service`. (#271)
- `loop-runtime-ops drill tenant-database-restore` proves that restore on a cluster of customer databases, and staging runs it after the platform's restore drill every night, under the same `staging/restore-drill` status and alarm. (#271)
- The staging clusters of customer databases archive their WAL and take a nightly base backup, kept for 7 days, to a bucket and as a role of their own (infra-live `tenant-postgres-backups` and `core-tenant-postgres`), never the platform's. Before, losing the volume of `tenant-postgres-1` lost every customer database on it. (#271)
- Staging runs loopdatabases, which gives each workspace a PostgreSQL database of its own for its application. Its directory is a database on the platform's PostgreSQL; the customer databases are created on `tenant-postgres-1` from the `tenant_template` database by `loopdatabases_provisioner`, a role with CREATEDB and CREATEROLE only, over TLS checked against the tenant cluster's CA, whose certificate alone is copied into the data plane. Customers keep connecting through the pooler. (#271)
- `infra/helm/platform-postgres`: `databases[].isTemplate`, `ownerCreatedb` and `ownerCreaterole`, `postInitSQL` for the bootstrap, `roleSecrets` to write a role's password Secret from the platform secret, `network.directClients` to admit named pods on 5432 besides the pooler, and `caReader`, a ClusterSecretStore through which another namespace can copy the cluster's CA certificate and nothing else. (#271)
- `infra/helm/data-plane-service`: `postgres.extraCAs` mounts the CA of a further PostgreSQL cluster; with `store` and `remoteSecret` the release copies that CA's `ca.crt` itself, through an ExternalSecret. (#271)
- `loop-runtime-ops seed data-plane-admin-keys` gives loop-console the platform key loopdatabases runs with, in `loopdatabases-platform-admin` beside `DATABASES_BASE_URL`. (#271)
- Customers reach their staging databases from outside the platform at `db.staging.getloopscale.app:5432`, TLS only. Traefik answers the PostgreSQL STARTTLS request on a new `postgres` entry point and passes the TLS session through to PgBouncer, which presents a Let's Encrypt certificate for that name, so `sslmode=verify-full` works with the system's trust store. A client without TLS is refused. The `db-entry` journey of `infra/staging/validate.sh` connects as a customer would. (#271)
- `infra/helm/platform-postgres`: `pooler.clientTLSSecret` sets the certificate PgBouncer presents, and `pooler.publicEntry.host` publishes the pooler through a Traefik IngressRouteTCP that routes on SNI and passes TLS through. (#271)
- The staging database entry limits each source address to 32 concurrent connections and 10 new connections per second (burst 20) in the host's nftables, and PgBouncer drops a client that has not finished TLS and login after 10 seconds. (#271)
- The certificate of the staging database entry also covers `*.db.staging.getloopscale.app`, and PgBouncer reloads it after every renewal: `db-certificate.sh` stamps the Secret's version on the Pooler, because CloudNativePG did not notice the renewed Secret and PgBouncer kept the old certificate. (#271)
- Staging gives looptrace a model provider, so the Observability copilot (Ask), experiment runs and LLM-judge evaluators answer instead of 503 `COPILOT_DISABLED` and `RUN_DISABLED`. It calls OpenAI with `gpt-4o-mini`, using the key loopmem already reads from the platform secret, so no secret is added. The `lens-judge` journey of `infra/staging/validate.sh` proves it on every deploy with two model calls: one Ask and one experiment run over a one-trace dataset. (#312)
- Staging serves the workspace files bucket at `s3.staging.getloopscale.app`, where the browser sends and reads files through URLs loopstore presigns. The edge passes only a presigned GET, PUT or HEAD of an object in that bucket to the emulator, answers the CORS preflight of the console's origin itself, and answers anything else 404, because the emulator serves every AWS API on the same port. What it serves is sandboxed (`Content-Security-Policy: sandbox`, `nosniff`), an upload body is bounded (`EDGE_S3_MAX_BODY`, 500 MiB), and every request is logged without the URL's signature. The `s3-edge` journey of `infra/staging/validate.sh` proves those refusals on every deploy. (getloopscale/loop-store#27)
- Staging runs loopskills on a database of its own on the platform's PostgreSQL, with pgvector and one replica, and with authentication required. It embeds without a provider key, so it spends nothing. loop-console reads `loopskills-platform-admin`, which the data-plane-admin-keys seed writes from the key loopskills runs with. `seed-aws-platform-secret.sh` adds `loopskills-db-password` and `loopskills-platform-admin-key`. (#282)
- `infra/helm/public-routes`: `dataPlane` routes `/v1/<prefix>/*` on the app host to a data-plane service, each behind a Traefik ForwardAuth to loop-console's `/internal/authz/<authorize>`, which swaps the console API key for the tenant's key on the service. Staging serves `/v1/trust`, `/v1/rag` and `/v1/lens` for the services it runs, so an agent can send loopguardrails the conversations and guard calls the Trust screens show. (#299)
- Staging serves `/v1/skills` on the app host too, behind loop-console's `/internal/authz/forward-skills`, so an agent can publish skills and register webhook endpoints with a console API key. (#299)
- Staging runs loopstore, the files of a workspace, on a database of its own on the platform's PostgreSQL and with one replica. It reaches its bucket `<namePrefix>-workspace-files-<accountId>` with the role `<namePrefix>-core-loopstore` of its own service account, runs in header mode and admits loop-console alone. `charts/loop-console`: `config.storageUpstreamUrl` sets `STORAGE_UPSTREAM_URL`, and staging points it at loopstore. `seed-aws-platform-secret.sh` adds `loopstore-db-password` and `loopstore-share-secret`. (#282)
- `charts/loop-console-dashboard`: `config.cspFrameOrigins` writes `csp-frame-origins.conf`, the `frame-src` origins of the dashboard's CSP, and staging lets the dashboard frame `artifacts.staging.getloopscale.app`. `charts/loop-runtime-api`: `config.loopRuntimeArtifactsFrameAncestors` sets `LOOP_RUNTIME_ARTIFACTS_FRAME_ANCESTORS`, and staging lets both console hosts frame an artifact. (#286)
- `loop-runtime-ops seed data-plane-admin-keys` gives loop-console the platform key loopskills runs with, copied from loopskills' own Secret into `loopskills-platform-admin` beside `SKILLS_BASE_URL`. loopskills takes a static key instead of minting one, so the seed writes nothing when that key is empty, and its verify fails when the two differ. (#282)
- `infra/helm/data-plane-service`: `serviceAccount.create` gives the service an account of its own, annotated with an IAM role (IRSA), and `networkPolicy.allowFrom` admits only the named callers on the app port. Both are off by default. (#282)
- `charts/loop-console-dashboard`: `config.cspFrameOrigins` writes `csp-frame-origins.conf`, the `frame-src` origins of the dashboard's CSP, and staging lets the dashboard frame `reports.staging.getloopscale.app`. `charts/loop-runtime-api`: `config.loopRuntimeReportsFrameAncestors` sets `LOOP_RUNTIME_REPORTS_FRAME_ANCESTORS`, and staging lets both console hosts frame a report. (#286)
- loop-console reaches loopguardrails and loopprompt. `loop-runtime-ops seed data-plane-admin-keys` mints loop-console's platform-admin key on each with the service's bootstrap token, keeps it while it still authenticates, and stores it in the Secret `<service>-platform-admin` beside the service's address; loop-console reads both from there or neither. Staging runs the seed after every deploy (`bootstrap-aws-clusters.sh data-plane-keys`). (#282)
- Shared artifacts: `POST /api/v1/artifacts` publishes an HTML page with its files (up to 16 MiB and 500 files), and its author shares it as private, with invited addresses or public. A signed content URL serves the files from `LOOP_RUNTIME_ARTIFACTS_HOST` under `Content-Security-Policy: sandbox allow-scripts`; `/api/v1/public/artifacts/{id}/view` opens a public artifact without a session. The plan quota `artifacts` allows 10 on starter and 1,000 on paid plans. Staging serves them on `artifacts.staging.getloopscale.app`, and the `artifacts` journey of `infra/staging/validate.sh` publishes, opens, shares, replaces and deletes one. (#286)
- loop-console reaches loopmem, looprag and looptrace on staging the same way, through the Secrets `loopmem-platform-admin`, `looprag-platform-admin` and `looptrace-platform-admin`. The loopmem key is stored under both `LOOPMEM_PLATFORM_ADMIN_KEY` and `LOOPMEM_API_KEY`, because loop-console in production mode refuses to start with `LOOPMEM_BASE_URL` and no `LOOPMEM_API_KEY`. (#282)
- Shared reports: `POST /api/v1/reports` publishes an HTML page with its files (up to 16 MiB and 500 files), and its author shares it as private, with invited addresses or public. A signed content URL serves the files from `LOOP_RUNTIME_REPORTS_HOST` under `Content-Security-Policy: sandbox allow-scripts`; `/api/v1/public/reports/{id}/view` opens a public report without a session. The plan quota `reports` allows 10 on starter and 1,000 on paid plans. Staging serves them on `reports.staging.getloopscale.app`, and the `reports` journey of `infra/staging/validate.sh` publishes, opens, shares, replaces and deletes one. (#286)
- `charts/loop-runtime-common`: `ingressRoute.extraHosts` routes further hosts to the same service and adds them to its certificate. (#286)
- Staging runs loopguardrails and loopprompt, each on a database of its own on the platform's PostgreSQL and with one replica, because both apply their migrations at start with no lock. `seed-aws-platform-secret.sh` adds the four keys they read; the staging deploy runs it before the releases. (#280)
- `platform-postgres` can put PgBouncer in front of its primary (`pooler`): clients name the peers allowed to reach it, a plaintext client is refused, and the cluster admits the pooler on 5432 (#271).
- Staging runs `tenant-postgres-1`, a PostgreSQL cluster apart from the platform's for the databases customers create for their own applications. It declares no database and is reached only through its pooler, in transaction mode with 10 server connections per database (#271).
- Staging runs loopmem and looprag beside looptrace, each on a database of its own on the platform's PostgreSQL. `platformImages.tags` pins `loopmem`, `looprag` and `looptrace` under the names their repositories publish them with, and `seed-aws-platform-secret.sh` generates their role passwords and bootstrap tokens. The OpenAI key both embed with is seeded as a placeholder: an operator puts the real one under `data-plane-openai-api-key`.
- `infra/helm/platform-postgres`: a `databases[]` entry takes `extensions`, which the operator creates in the database, and `roles`, further login roles with a password Secret each. A database owner can create neither an untrusted extension nor a role.
- `infra/helm/data-plane-service`: a `postgres.roles` entry takes `roleSecret`, the basic-auth Secret written for the operator of an external database. With `postgres.external.host` the pod no longer runs the init container that created the roles, which fails for an owner who is not a superuser.
- `infra/helm/data-plane-service`: `autoscaling` scales the process that serves requests on CPU, between `minReplicas` and `maxReplicas`. It is off by default; `replicaCount` then counts only the workers. The chart refuses a maximum below the minimum and a missing CPU request. (#270)
- Staging autoscales looptrace, loopmem and looprag between one and two replicas, on 70% of their CPU request. (#270)
- Staging runs the sandbox service (getloopscale/loop-sandbox), and a customer reaches it at `app.staging.getloopscale.com/v1/sandboxes` with the LoopScale credential they already hold. `task staging:platform` starts it on the host's Docker (`infra/staging/sandbox.sh`), because its container driver needs a Docker daemon and the emulator's EKS nodes run containerd, and `task staging:down` removes it with its sandboxes. loop-console signs what it forwards with an Ed25519 key that the platform secret now holds (`service-auth-ed25519-private-key`), and the sandbox service trusts the public half. The `sandbox` journey of `infra/staging/validate.sh` creates a sandbox, runs `pip install pandas` in it, checks that it reaches no address inside the platform and that a sandbox restricted to pypi.org is refused example.com. (#230)
- `charts/loop-console`: `config.sandboxApiUrl` sets `SANDBOX_API_URL`, and `networkPolicy.sandboxApi` allows the egress to it. (#230)
- `GET /api/v1/environments` answers `replicas_ready` and `replicas_ready_at` for each environment the readiness poller has observed: the ready replicas and when they were read. The dashboard's Environments table had a cell for them and nothing to show. (getloopscale/loop-console#637)

### Changed
- Customer databases answer at a host of their own, `<id>.db.staging.getloopscale.app`, besides the shared `db.staging.getloopscale.app`: the pooler's public route also matches the database names by SNI, and the db-entry journey checks that loop-databases hands out the database's own host (#352).
- Every External Secrets object the charts, manifests, Pulumi components and the API create asks for `external-secrets.io/v1`; External Secrets 0.17 stops serving `v1beta1` (#347).
- Every cluster runs External Secrets 0.18.2 instead of 0.14.3. Every manifest asks for `external-secrets.io/v1`, since 0.18 no longer serves `v1beta1` (#347).
- The policy-controller webhook of each cell runs two replicas, with a disruption budget that keeps one, so image admission stays up while one pod restarts or its node drains (#56).
- Exceeding the plan's project or replica cap answers 402, like every other plan limit, instead of 422. The body is unchanged: the cap, the current count and where to upgrade. The CLI and the dashboard show their upgrade offer on 402 (#253).
- Staging serves tenant apps under `*.apps.staging.getloopscale.app`, a registrable domain apart from the console's `getloopscale.com`, so an app is no longer same-site with the console and cannot read or set its cookies. The wildcard certificate, the API's public domain and the edge move with it (#283).
- Staging runs loopmem `develop-60eb243`, which sets the workspace of a request per transaction, so the tenant scope holds behind a pooler in transaction mode (getloopscale/loop-mem#329).
- Staging runs looptrace `develop-10d37b3`, which sets the workspace of a request per transaction, so the tenant scope holds behind a pooler in transaction mode (getloopscale/loop-trace#20).
- Staging runs a looptrace that partitions `spans` by ingestion time (getloopscale/loop-trace#17). Its migration changes the primary key of `spans`: a pod of the earlier build cannot ingest against the migrated database, and going back to that build is not possible afterwards.
- Staging runs looprag `develop-4ba5355`, which sets the workspace of a request per transaction, so the tenant scope holds behind a pooler in transaction mode (getloopscale/loop-rag#269). The build also ranks a collection or workspace of up to 10,000 chunks exactly (getloopscale/loop-rag#267).

### Removed
- `GET /api/v1/projects/{name}/signals/stream`, a live stream of a project's status signals that no client read: its one consumer, in the console, filtered on a field the events never carried. The status endpoint is unchanged. Releases no longer write `signal.changed` rows to `sse_events` (getloopscale/loop-console#473).
- The `dev-public` Helmfile environment, with its values overlays, its operator scripts and tasks, the tests and contract suites that rendered or probed it, and the quality gates that guarded its files (`dev-public-env`, `dev-public-loop-runtime-external-secrets-overlay`, `dev-public-billing-portal-syntax`, `dev-public-oidc-redirect-syntax`, `caddy-host-parity`). The environment is no longer running, and its memory and RAG overlays set variables that loopmem and looprag do not read. `task infra:install:core-dashboard-only` now requires `ENV`, since its default was `dev-public` (#260).

### Security
- The staging sandbox service runs on a rootless Docker daemon of its own user (`infra/staging/sandbox-docker.sh`) instead of the host's root daemon. The sandbox API drives Docker for customer code, and the root daemon's socket gave it root on the host. `sandbox.sh up` copies the template images the host holds to that daemon and removes the service's leftovers from the root daemon (#293).
- The API image upgrades the Alpine packages its pinned base installed, so it ships OpenSSL 3.5.10-r0, which fixes CVE-2026-107494 and CVE-2026-124709 (#300).
- The API, Caddy's on-demand TLS and the loop-edge fleet refuse a custom domain under the zone tenant apps are served from, and under the zone above it (#283).
- The delete guard (`loop-runtime-protect-platform-deletes`) now covers the CloudNativePG resources that hold data (`clusters`, `databases`, `poolers`, `backups`, `scheduledbackups`, `objectstores`) and the CRDs that define them. The operator and its backup plugin stay free to delete objects of their own API groups. The binding still only warns (#274).

### Fixed
- Every tenant of a paid Account is held to the Account's plan. Cost enforcement, the plan limits, the plan on the Tenant CR and compute metering read the subscription of the tenant's Account; they read it by `tenant_id` before, so a second tenant of a Pro Account counted as Starter (getloopscale/loop-console#487).
- A build that reuses the signed image of an earlier build of the same commit first asks the tenant registry whether the image still exists, when `config.tenantRegistryEcr` (`LOOP_RUNTIME_TENANT_REGISTRY_ECR`) is on. An image the lifecycle policy expired is built again instead of leaving the release on a digest the pods cannot pull. The API's role needs `ecr:DescribeImages` on the tenant repositories (#73).
- Staging reads the third-party charts of its helmfiles from an OCI mirror on the company forge, `git.getloopscale.com/getloopscale/charts`, set by `chartMirror` in the staging environment. A GitHub Pages address that did not answer from the host had failed whole rebuilds. `infra/staging/chart-mirror.sh push` copies the pinned chart versions there from the `chart-mirror` workflow, and the platform task logs helm in with the host's registry mirror credential before any sync. The other environments keep the upstream repositories (#302).
- A client without TLS on a public database host is refused at once with PgBouncer's `FATAL: SSL required`. Before, it matched no route, waited Traefik's 60-second read timeout and read `expected authentication request from server, but received H`. The `platform-postgres` chart adds a `HostSNI(*)` route without TLS to the pooler next to the passthrough one, and the `db-entry` journey expects a PostgreSQL error from the server (#332).
- Customers reach loopprompt on the app host at `/v1/promptly/*`, behind loop-console's forward-auth like the other data-plane APIs. It ran on staging while that path answered 404. Its route drops the whole prefix, since loopprompt serves its API without `/v1`; the `public-routes` chart takes a per-route `replacement` for that. The `promptly-edge` journey of `infra/staging/validate.sh` lists prompts with a console API key and sees a call without one refused (getloopscale/loop-console#314).
- loopdatabases connects to `loopdatabases_admin`, a database its provisioner owns and the operator reconciles, instead of `postgres`. Its CONNECT grant lived in `postInitSQL`, which runs only when a tenant cluster is created, so a cluster that existed before it left loopdatabases crash-looping on `permission denied for database "postgres"`. The `platform-postgres` chart takes a `permissions` block per database and manages an owner shared by two databases once (#328).
- The plan's environment limit applies to each project and leaves out production and previews. It was compared with every environment of the tenant, production included, so a Starter tenant could not create its first environment and the refusal read "current: 2" against a limit of 1. The refusal now reads "allows 1 environment per project besides production" (#257).
- `GET /api/v1/environments/{name}` answers 404 for a tenant that has no project yet, instead of 500. The list route already answered such a tenant with an empty list (#223).
- The production overlay of the console sets `config.loopRuntimeEnv: prod` and `billing.required: true`. Without them a production console would have run with the chart's `dev` default, skipping its checks of Stripe, database and service auth, and would have started without the Stripe Secrets (getloopscale/loop-console#505).
- `POST /api/v1/teams/members` accepts `email` in place of `username` and adds the user with that address, ignoring case. The console's Invite dialog sends an address, and the engine refused it with 400 "username is required", so nobody could add a colleague from the console (getloopscale/loop-console#724).
- The staging rebuild and deploy units keep the sbin directories in their PATH; without them the nightly rebuild stopped at its last step, where `db-entry.sh` runs `nft`. (#338)
- The staging deploy follows the git pins of `loopdatabases` and `loop-sandbox`, which other repositories build; it kept the previous deploy's tag for them, so a new pin never reached staging. (#336)
- API messages call the free plan Hobby, as the site and the console do; the plan id stays `starter` (getloopscale/loop-console#745).
- Staging runs loop-console-dashboard `develop-5d57819`: the bundle token revoke button reads "Revoke", and the Workspace share link is a full URL (getloopscale/loop-console#740, #741).
- The staging deploy applies the commit's edge Caddyfile when it differs from the installed one, validating it first and keeping the running edge when it does not validate; an edge fix had been merged and validated against the previous Caddyfile (#317).
- Staging runs loop-console `develop-59c821f`: Memory > Exports keeps its list across a reload, Ask and Experiments say when the model provider is not configured instead of showing a 502, and Ask can request the answer check (getloopscale/loop-console#734, #736, #738).
- Staging pins loopskills to `develop-c9902af`, whose routes and job worker set the workspace that row-level security checks; under the build it replaces, the console could neither create a skill or a bundle (502) nor list any (getloopscale/loop-skills#168). It also carries migration 0017 (getloopscale/loop-skills#170).
- Workspace uploads and downloads from the staging console reach the bucket: the S3 edge drops the `Origin`, `Referer` and `Sec-Fetch-*` headers before the emulator, which refused every cross-site browser request with 403 AccessDenied. The upload journey of the deploy gate now sends those headers, as a browser does. (#314)
- The staging bundle page reads its adoption instead of showing a 502, and bundle tokens have a distribution route to use: loopskills now runs with a distribution quota, without which it mounts neither route. (#315)
- The staging console can upload Workspace files: its Content-Security-Policy now lets the browser connect to the S3 edge host, which it blocked, so every upload failed after a successful presign. A single `storagePublicEndpoint` value feeds both that policy and loopstore's presigned URLs. (#311)
- Staging runs loop-console `develop-86255b6`, with the Observability, Trust and Knowledge Base fixes (getloopscale/loop-console#720 to #723, #727, #729, #731, #732), and looprag `develop-6a49788`, which no longer turns a Wiki folder's `.keep` marker into a graph node (getloopscale/loop-rag#273).
- The custom domain step of the staging validation writes its verification record through the Cloudflare API, where `getloopscale.com` now resolves. Written at Hostinger, the record was answered by no resolver and the step failed on every deploy (#309).
- The staging deploy runs the commit's own `infra/staging/deploy.sh`. The timer ran a copy installed once and never updated, so the pins of loopskills and loopstore stayed on an earlier deploy's tags (#306).
- Staging pins loopskills to `develop-658b5c2`, whose API keys authenticate; the build it replaces answered every keyed request with 503, which loop-console showed as 502 on its Skills pages. (#282)
- Staging pins looptrace to `develop-d2fcdf8`. Trace search now also matches span names, and the latency chart counts GenAI spans named by the OpenTelemetry convention; the build it replaces left that chart empty. (#282)
- Staging pins loopmem to `develop-5a7bd5c`, which stays up and not ready when the embedding provider refuses its warm-up, and retries. The build it replaces exited, and its pod crash-looped while the OpenAI key had no credit. (#282)
- Staging pins loopstore to `develop-11c4886`, which serves the presigned upload and download routes the Workspace screen calls; the build it replaces answered them with 404. It signs presigned URLs for `https://s3.staging.getloopscale.app`, the edge host that passes only presigned requests for the workspace bucket, since browsers cannot reach the in-cluster emulator. (#282)
- loop-console's status page lists loopstore with its version: the chart also sets `STORAGE_BASE_URL`, which the page probes, from `config.storageUpstreamUrl`. Staging pins loopmem, looprag and looptrace to the first builds that report the commit they came from. (#282)
- The staging deploy pins each engine image to the newest build published since the one staging runs, searching develop back from its head. Images built by a commit whose deploy failed, or that the timer skipped, used to never reach staging. (#292)
- The staging edge gives Hostinger's DNS ten minutes to show the DNS-01 record of the apps wildcard certificate, instead of lego's default minute, which a rebuild ran out of. (#283)
- `build-publish.yml` runs the Trivy gate on the company forge. The forge delivers every boolean input of a reusable workflow as false, so `trivy: true` skipped both Trivy steps and every image went out unscanned; `sign` and `verify` were dropped the same way. The three switches are now string inputs (`"true"` or `"false"`), and a step before the push fails the job whenever the gate was asked for and the scan did not pass. A caller that passes `trivy: true` unquoted keeps working. (#289)
- A staging rebuild or deploy runs each `helmfile sync` again, up to three times 30 seconds apart, when it fails (`infra/staging/retry.sh`). A sync adds every chart repository it names, and one repository that did not answer once failed four rebuilds on 2026-12-01. (#288)
- `infra/staging/alarm.sh` raises alarms on the company forge, where every write answered 422 and a failed rebuild opened no issue. It sends its JSON bodies as `application/json`, which Gitea needs to read them, and creates the issue without labels before adding `staging-alarm`, because Gitea's create takes label ids. (#285)
- The staging sandbox service takes an image the host does not have from the registry mirror of `/etc/loop-runtime-staging/registry-mirror.json`, so a loop-sandbox pin built on the company runner can be deployed. (#266)
- The keys an operator supplies for the platform secret on staging, such as the OpenAI key loopmem and looprag embed with, come back after a rebuild. The host keeps them in `/etc/loop-runtime-staging/platform-issued-keys.json` and `infra/staging/platform-issued-keys.sh` writes them after the seed. (#264)
- The roles loopmem and looprag serve requests as can connect to their databases on staging. The platform's PostgreSQL creates a database that only its owner may connect to, so those roles were refused with `permission denied for database`. `infra/helm/data-plane-service` now has the owner grant them `CONNECT` in an init container (#262).
- A project delete that fails halfway says so. `DELETE /api/v1/projects/{name}` and `DELETE /api/v1/projects/{name}/environments/{env}` answered the generic "Something went wrong"; the message now says that part of the project may still be running and that running the delete again finishes it (#258).
- `POST /api/v1/domains/{domain}/verify` finds a TXT record published after an earlier attempt. The lookup went through the recursive resolver alone, which keeps "no such name" for as long as the zone's SOA says, so a customer who clicked Verify before creating the record waited up to thirty minutes with the record in place. The name servers of the zone are now asked when the resolver does not have the token (#258).
- `DELETE /api/v1/projects/{name}` succeeds for a project whose deploy failed and left no Argo CD Application. The prune sync of an Application that is gone was refused three times and the delete answered 500. An environment the tenant no longer lists is deleted without a sync (#258).
- The `deploy.completed` event of `GET /api/v1/builds/{id}/stream` carries `build_duration_seconds` for each app. It carried the duration of the deploy phase alone (#258).
- A project deleted and created again under the same name deploys. While the old namespace was still terminating, the deletion of the old environment took the new deploy's entry off the tenant, so its Argo CD Application was removed and the deploy ended in a sync timeout. The entry now leaves the tenant once, when the deletion starts (#258).
- `GET /api/v1/projects/{name}/metrics?signal=uptime_24h` answers a value. It read a series named `up` with the labels of the tenant app, which nothing records, so the Health page showed "Collecting…" for as long as the app ran. Uptime is now the share of the last 24 hours in which the environment had a ready replica. (#258)
- Deleting a project stops its app. The delete used to answer 200 and leave the workload serving: the project's environments stayed on the tenant, so its Argo CD Application lived on without a GitOps path and could not prune anything. `DELETE /api/v1/projects/{name}` and `DELETE /api/v1/projects/{name}/environments/{env}` now take the environments off the tenant, all of them or the one named, and fail when that removal fails; a full delete then keeps the project so it can be retried (#258).
- The Logs tab of a build that reuses its image is no longer empty. Such a build runs `clone-repo` alone, and that step wrote none of the lines the tab shows; it now reports that the source was fetched, or that it could not be downloaded. (#258)

## [0.1.0] - 2026-11-27

The first tagged release. It holds every change recorded since 2026-09-11.

### Added
- `loop-edge`: a chart and an image for the Caddy fleet that serves tenants' custom domains in production. The fleet obtains certificates on demand after asking the API about the host, shares them through a Redis or Valkey, and proxies each host to its cell. (getloopscale/infra-live#39)
- `GET /projects/{name}/metrics` answers five more signals for an environment of a project: `cpu_usage` and `cpu_limit` in cores, `memory_usage` and `memory_limit` in bytes, and `restarts_1h`. Each is summed over the pods of the app. The cells record the series from cAdvisor and kube-state-metrics.

- `loopzero-ops drill postgres-restore` proves that the platform's PostgreSQL recovers from its backups: it writes a marker, recovers a temporary cluster from the bucket, compares and deletes it. Staging runs it after every nightly rebuild and reports the commit status `staging/restore-drill` and the alarm `restore-drill` (#186).
- The core Prometheus scrapes the platform's PostgreSQL and staging loads ten alerts for it (instance down, WAL archive, base backups, volume, replication, transaction ID age, connections), each with a runbook entry. Promtail ships the logs of `loopzero-data-plane` and `cnpg-system` to Loki (#182).
- The platform's PostgreSQL archives its WAL and takes scheduled base backups to S3 through the Barman Cloud plugin, as an IAM role and with no stored key (`platformPostgres.backup`). The `platform-postgres` chart can build a cluster from those backups, up to a given moment (`recovery`). Staging keeps a week of them (#180).
- Staging runs the platform's own PostgreSQL for data-plane services on CloudNativePG: the `cloudnative-pg` operator and one `Cluster` in `loopzero-data-plane`, turned on by `platformPostgres` in an environment. Each entry of `platformPostgres.databases` becomes a database owned by a login role of its own. RDS stays the control plane's database (#161).
- Staging runs looptrace, the trace store behind the console's observability screens, as a data-plane service reachable only inside the cluster. Its data lives in the `looptrace` database of the platform's PostgreSQL, and its Secrets come from the platform secret in Secrets Manager (#168).
- The `data-plane-service` chart can use a database it does not run: with `postgres.external.host` it renders no PostgreSQL and connects the service there. With `externalSecret.store` it has External Secrets write the service's Secret, the `kubernetes.io/basic-auth` Secret of its database role and a registry login for a private image (#161).
- `GET /api/v1/builds/{id}` and `GET /api/v1/projects/{name}/builds` report how the deploy of each build did as `deploy_status`: `in_progress`, `succeeded`, `failed`, `superseded`, `rolling_back`, `rolled_back`, `rollback_failed`, `cancelled` or `archived`. It comes from the latest release the build has in its own environment and is absent for a build with none. `status` still says how the build ended, so a build whose image was built and whose rollout failed reads `SUCCEEDED` with `deploy_status: failed` (#135).
- `GET /api/v1/projects/{name}/status` reports the utilization targets of an autoscaled app as `scaling.target_cpu` and `scaling.target_memory`, in percent. Both are omitted for a fixed scale (#139).
- Each rollback is recorded as an operation of its own: who asked, the release and build it left and aimed at, and how it ended. `GET /api/v1/projects/{name}/rollbacks` lists them, newest first, with the status `in_progress`, `succeeded`, `failed` (with `failure_reason`) or `interrupted`. The 202 of `POST /api/v1/projects/{name}/rollback` carries the record's id as `rollback_id`. Migration `000070_rollbacks` adds the table (#128).
- The `loopzero-cloud` chart takes `config.githubAppClientId`, the OAuth client id of the GitHub App, and passes it to the console as `GITHUB_APP_CLIENT_ID`. Each environment reads it from `LOOPZERO_GITHUB_APP_CLIENT_ID` of the helmfile run; empty leaves the console's repository connect flow off (#117).
- `GET /api/v1/integrations/github/installations` lists the GitHub App installations bound to the caller's team, each with `id`, `account_login` and `account_type`
- Staging encrypts tenant secrets with OpenBao transit, on a dedicated `secrets` EKS cluster unsealed by the `awskms` seal; `infra/staging/openbao.sh` installs it and wires loopzero-api after every rebuild (#103).
- `vault-bootstrap-dev.sh` takes `AUTO_UNSEAL_MODE=awskms`, which initialises the vault with recovery keys and skips the Shamir unseal (#103).
- `aws-secrets-manager` takes `githubAppSecret`, a Secrets Manager secret with the GitHub App's `app-id`, `private-key` and `webhook-secret`, and writes it into `loopzero-system` as `loopzero-api-github`. Staging reads `loopzero/staging/github-app`, seeded from the host, and sends the console's install button to the `loopscale-staging` App (#68)
- An app's public URL is served by a CloudFront distribution whose viewer-request function reads the host's cell from a CloudFront KeyValueStore. The API writes the routes there when `LOOPZERO_EDGE_KVS_ARN` is set (#68)
- loopzero-memory's MCP server is reachable at `<public origin>/mcp/memory` behind the MCP gateway, with a Hydra token issued for that URL and carrying the caller's team. A data-plane service can now run a second serving process (its own port, probe, settings and in-cluster address) beside its API (#470)
- The core cluster runs one MCP gateway for every MCP server: a server joins it through `mcp.servers` and is reached at `<public origin>/mcp/<name>` only with a Hydra-issued token whose audience is that URL. A client without one gets a 401 that points it at the discovery documents (RFC 9728), and the token reaches the server so it can validate it too (#470)
- `loopzero-ops seed data-plane-admin-keys` gives loopzero-cloud a working platform-admin key for each data-plane service on the core cluster — keeping one that still authenticates, minting one from the service's bootstrap token otherwise, failing with a clear reason when the bootstrap is refused, and rolling loopzero-cloud onto the keys; `loopzero-ops seed data-plane-edge` checks that the public edge refuses an anonymous data-plane call through loopzero-cloud's own authoriser. Both run in the post-cleanroom seed chain (#470)

- dev-public runs its data plane — memory, RAG and lens — from Helmfile on the core cluster, one service at a time as each repository publishes to Amazon ECR, each with its own Postgres and pinned by commit. Lens moves first. They ran as compose containers started from directories that no longer exist, so nothing versioned could recreate them, and two answered where nothing looked: memory on 8080 while the seed chain probed 18081, and loopzero-cloud reached RAG at :8787, a port the host never published — it now reaches a moved service by Service name and one not moved yet where it actually listens (#446).
- The production edge routes a dynamic app to the cell its tenant was placed on. The engine publishes each host's cell to the edge's KV store (`route:<host>`), writing only changes and never removing a route on a refresh that could not read every tenant; the Worker maps the cell to its ingress (`ingress:<cell>`) and answers 503 when that ingress is unknown. The old path parsed a tenant out of the host, which the platform's hostnames do not allow, and could not reach any cell (#448).

- A public app URL now reaches the cell its tenant was placed on. The edge asks the engine which cell serves a host (`GET /internal/edge/route`, authenticated by `LOOPZERO_EDGE_ROUTE_TOKEN`) and forwards there; before, the dev-public edge sent every app host to the first cell, so an app placed on the second one answered 404 at its URL while it ran. An unknown host answers 404, and the edge answers 503 rather than 404 while the lookup is not yet loaded (#447). A client-sent `X-LoopZero-Cell` never chooses the cell: the edge strips it before the lookup, in a `route` block, because Caddy's default order ran the lookup first and the strip then erased its answer.
- `task ecr:credential-provider` installs the kubelet image credential provider for Amazon ECR on the core and build k3d nodes — how EKS nodes pull, with no pull secret and no token-refresh job. It runs in `task setup` before the clusters are created, only for an environment that declares `platformImages`, and needs the read-only pull identity's key in `~/.loopzero/credentialprovider/aws-credentials` (#435).
- Platform images are published to Amazon ECR, the registry production pulls from, alongside GHCR. Every engine image — the API, the four operators, and the MinIO, clone-runner, syft and cosign images, which no pipeline published before — is tagged in ECR by its full commit SHA and, on a release, by its version. ECR tags are immutable, so an environment that pins one runs exactly one commit. The push role is assumed through GitHub OIDC; set the repository variables `ECR_REGISTRY` and `AWS_IMAGE_PUBLISH_ROLE_ARN` to enable it (#435).
- `loopzero-ops kubeconform-schemas --chart DIR` generates strict kubeconform schemas from the CRDs a chart's pinned dependency ships; the Velero schemas are committed and refreshed by `task helm:sync-kubeconform-schemas` (#391)

- `loopzero-ops validate-chart` renders one Helm chart and schema-validates the render, with no path on which a broken render reads as valid (#392)

- Quality gate `kubeconform-schemas-sync`, wired into `task quality:gates`, fails when a loopzero.io kubeconform schema is missing, stale or orphaned against its CRD (#389)

- `loopzero-ops kubeconform-schemas` (and `task helm:sync-kubeconform-schemas`) regenerates the loopzero.io kubeconform schemas from the CRDs, with a `--check` mode (#389)

- The `english-only` quality gate now also refuses Portuguese Go identifiers and Portuguese file or directory names in tracked paths; a Go identifier can keep its name only with the same inline exemption and reason (#380)

- `POST /internal/bootstrap` accepts `admin_user_id`, `admin_email` and `admin_display_name`, so a tenant can be provisioned for a login identity and not only a GitHub one (principle_violations#58, #383)

- `loopzero-ops quality english-only` gate, wired into `task quality:gates`: every git-tracked text file must be English, and a line keeps Portuguese only with an inline `english-only` exemption stating a reason of at least five words (#380)

- `loopzero-ops seed cluster-kubeconfigs` mints loopzero-api's build and cell-0 kubeconfigs with the scoped build identity, a 30-day token and each cluster's live CA (principle_violations#236)

- `loopzero-ops sql bootstrap-user` renders the seed that leaves the bootstrap user in exactly one tenant, shared by the local, drill and E2E seeds (principle_violations#236)

- `loopzero-ops dsn <field>` prints one part of a Postgres DSN read on stdin (user, password, host, port, database), accepting postgres:// and postgresql:// and failing instead of echoing an unparseable value (principle_violations#236)

- Operator charts accept `rbac.legacyClusterWideSecrets` (default `false`), a cutover escape hatch that restores cluster-wide Secret read for an operator image built before the scoped Secret cache (principle_violations#149, principle_violations#150)

- loopzero-ops quality contract-consumers reads infra/quality/contract-drops.txt: a JSON field removed on purpose is recorded per tag and file with its reason, stays listed on every run, and a recorded removal that no longer matches the diff fails the gate

- Environment status records `cellID`, the cell its namespace was provisioned in, so deletion targets that cell even after the tenant is re-pinned (principle_violations#59)

- Release inspection reports whether its audit trail was complete, unavailable or truncated, instead of showing an unreadable trail as empty (principle_violations#23)

- Quality gate `values-duplicate-keys` fails any Helm values file under charts/ or infra/helm/ that declares the same key twice.

- task dogfood:v2:journey JOURNEY=<label> runs one live dogfood journey (e.g. JOURNEY=j04).

- **api:** backlog B-119 — the build cache is keyed by name, so two tenants on the same
  stack share nothing
- **api:** backlog B-120 — a build with no lockfile warns and proceeds, so the platform
  ships non-deterministic images
- **api:** backlog B-121 — SLSA L3 attestation is off by default, and the code says what
  that costs

- Build provenance is attested to GitHub's native attestation registry, so `gh attestation
  verify` checks an image without anything installed. This is separate from the provenance
  buildx already embeds in the OCI manifest: that one is readable by whoever has the tooling,
  this one by whoever consumes the repository. Measured across 501 workflows in 18 large
  open-source projects, 3 of 18 attest provenance — a leading practice rather than a floor,
  taken because it is free on a public repository and this workflow already signs with cosign.

- `MAINTAINERS.md` and `RELEASES.md`, both declared by `.github/CODEOWNERS` and both absent.
- `docs/operations.md` gains a Troubleshooting section, written from failures this repository
  has actually produced: a root-level `go build` that covers almost nothing, the absent
  sibling module, an e2e suite that reports success having skipped all 132 specs, Ginkgo's
  own timeout, and the seed's legacy database URL.

- Continuous integration now runs on pull requests, not only after a merge. A contribution
  is checked before it reaches `develop` — previously the suite ran only on push to
  `develop`/`main`, so the first automated check on any change happened after it landed.
- A `public-checks` job that needs no repository secrets, so a pull request opened from a
  fork is gated like any other: it builds, vets and tests the six modules that do not
  depend on the private `loopzero-contracts` sibling, and runs the diff-scoped quality gates.
- An aggregated `CI gate` check. Branch protection can require one check instead of five,
  and it fails when an upstream job fails OR is skipped — a skipped required check
  otherwise reports as passing.

- `BACKLOG.md` — the repository's maintenance registry, created at the root of the governed
  scope (`single-repo`). Opened with 33 items, each carrying a measured evidence pointer from
  the 2026-09-11 system-cartography run (finding id in `cartography-output/cartography.db`
  plus the `file:line` it cites); since grown by DISCOVER sweeps, which register their own
  findings directly. Items are grouped by the quality pillar their
  Definition of Done moves — nomenclature, clarity, organisation, cohesion, domain
  separation — and six of them are blocked on the gate that must fail before they can be
  verified.
- `.squad/domain-routing.txt` — the project's domain routing table, derived from disk:
  7 domains (`loopzero`, `api`, `cmd`, `infra`, `operators`, `pkg`, `tools`), all resolving.

### Changed
- The TXT record that verifies a custom domain is named `_loopscale-verify.<domain>` and its value starts with `loopscale-verify=`. It was `_loop-runtime-verify`, the name of an internal component in the customer's DNS. A domain added before this change keeps its value and is looked up under the new name, so its TXT record has to be created again. (getloopscale/loop-console#633)
- The commit status a deploy posts on the customer's repository has the context `loopscale/deploy`. It was `loop-runtime/deploy`. A branch protection that requires the old context must name the new one.
- The engine is named loop-runtime everywhere, because LoopZero is the name of the agent framework. Platform components follow one pattern, `loop-{name}`, written with a hyphen wherever the syntax allows one. What an operator has to change:
  - Images, charts and the ops binary: `loopzero-api` is `loop-runtime-api`, and so on for every `loopzero-*` name.
  - The console's images and charts: `loopzero-cloud` is `loop-console` and `loopzero-dashboard` is `loop-console-dashboard`.
  - Namespaces and resource names: `loopzero-system` is `loop-runtime-system`, tenant namespaces start with `loop-runtime-`.
  - Environment variables: every `LOOPZERO_*` variable is `LOOP_RUNTIME_*`.
  - The API group of the CRDs, labels, annotations and finalizers: `loopzero.io` is `runtime.getloopscale.com`. The kind `LoopZeroApplication` is `LoopRuntimeApplication`. Resources of the old group are not migrated; a cluster has to be rebuilt.
  - HTTP headers: `X-LoopZero-*` is `X-Loop-Runtime-*`.
  - Metrics: the `loopzero_` prefix is `loop_runtime_`, and labels derived from the group read `label_runtime_getloopscale_com_*`.
  - PostgreSQL: databases, roles and settings named `loopzero*` are `loop_runtime*`, and the console's database is `loop_console`.
  - Helm values written in camelCase follow: `loopzeroOpsImage` is `loopRuntimeOpsImage`.
  The deploy descriptor a repository may carry is `loopscale.yaml`, then `loopzero.yaml`.
- The dashboard chart writes its runtime configuration to `window.__LOOPSCALE_CONFIG__`. A dashboard image older than this one reads the previous global and finds nothing.
- The repository is `getloopscale/loop-runtime`, and the Go modules are `github.com/getloopscale/loop-runtime/...`. The name LoopZero belongs to the agent framework. The staging scripts, the reusable `build-publish.yml` workflow and every link point at the new address. Image names, namespaces, the `LOOPZERO_` variables and the `loopzero.io` API group are unchanged in this step.

- The platform's PostgreSQL on staging runs PostgreSQL 19.0 (`ghcr.io/cloudnative-pg/postgresql:19.0-minimal-trixie`), up from 16.14 (#177).
- Staging runs the CloudNativePG operator 1.31.0-rc1, installed from the manifest of its release (`infra/helm/cloudnative-pg`) instead of the upstream chart. `platform-postgres` resizes a running instance in place when its CPU or memory change, and with standbys takes the synchronous one from another zone (#177).
- The platform's PostgreSQL (`platform-postgres`) refuses connections without TLS, checksums its pages, runs with requests equal to limits, and admits only the operator, the data-plane services and the metrics scraper through a NetworkPolicy. `platformPostgres.walStorage`, `cpu`, `memory` and `parameters` size it per environment. With more than one instance it spreads them over zones, makes commits wait for one standby and protects them with a PodDisruptionBudget (#175).
- The `data-plane-service` chart takes `postgres.external.caSecret` and then connects with `sslmode=verify-full` against that CA. Its pods no longer take service links, and the database role's Secret carries `cnpg.io/reload` so a rotated password is applied at once (#175).
- The 402 that `POST /api/v1/secrets/bulk` answers when a plan allows no more secrets says what to do about it and carries `upgrade_url`, like the 402 of the other routes: `Plan limit reached: Starter allows 50 secrets per environment, and this change would bring production to 51. Upgrade your plan to continue.` It read `plan "starter" allows 50 secrets per environment; "production" would reach 51`.
- `GET /api/v1/builds/{id}/sbom` gives each app a `download_path`, a path of this API, where it gave `download_url`, a presigned URL to the object store. The new `GET /api/v1/builds/{id}/sbom/{app}/download` streams the CycloneDX file as an attachment. A presigned URL carries the storage endpoint, which on staging no browser reaches (#104).
- The deploy descriptor of a repository is `loopscale.yaml`. A push deploy and the repository connect read `loopscale.yaml`, then `loopzero.yaml`, then the descriptor name from before the rename, and use the first one the repository root has, so a repository set up by an earlier CLI keeps deploying. A refusal names the file that was read. The connect answers `MISSING_DEPLOY_DESCRIPTOR` and `INVALID_DEPLOY_DESCRIPTOR` where it answered `MISSING_LOOPZERO_YAML` and `INVALID_LOOPZERO_YAML` (#89).
- The API reads the GitHub App's OAuth client from `GITHUB_APP_CLIENT_ID` and `GITHUB_APP_CLIENT_SECRET`, and the GitHub web root from `GITHUB_WEB_BASE_URL` (default `https://github.com`). Without the client id and secret the claim endpoint answers 503 `GITHUB_OAUTH_NOT_CONFIGURED` and no repository can be connected. On the AWS profile the `loopzero-api-github` ExternalSecret maps them from the `client-id` and `client-secret` keys of `aws.githubAppSecret`, so that secret needs both keys before the upgrade
- A deploy of a commit that already has a signed image reuses that image instead of building it again (#71)
- On dev-public, `/v1/memory/*`, `/v1/rag/*` and `/v1/lens/*` at app-dev.loopzero.example are authorised by the core cluster's loopzero-cloud — the same accounts the dashboard and `loopzero login` use — and served by the core cluster's data plane, instead of passing through an unversioned compose stack with its own user database; the edge also refuses `/internal/*` outright (#470)

- Hydra access tokens carry `tenant_id`, `account_id`, `email` and `name` as top-level claims, still mirrored under `ext`, so a resource server reads the tenant from the token itself — measured on dev-public with a real device-grant token (#477).
- loopzero-rag on dev-public migrates its schema with its tracked migrator (`loopzero-rag 532e55a`) as the owner before it serves, and connects its server as `rag_app` and its worker as `rag_worker` — a database role can now serve only the processes it names (`postgres.roles[].processes`), each with its own generated password. Its database had never been migrated, so every credential lookup failed and the data-plane edge answered 503 for RAG (#474).
- A data-plane service can declare its migrations command (`migrations.command`); the app runs it with the service's own image and environment as its last init container, after its database roles exist and before it serves, and its workers never do. loopzero-rag's schema was never applied on dev-public because nothing ran its migrations (#474).
- The core cluster runs agentgateway (v1.5.0) on the Kubernetes Gateway API (v1.6.0, vendored and pinned by sha256), in every environment. It is the MCP gateway the platform moves to: every MCP server becomes an OAuth 2.1 resource server behind it, per the 2026-07-28 MCP authorization spec (#470).
- A data-plane service can declare the database roles it serves requests as (`postgres.roles`); each is created without superuser or BYPASSRLS before the service migrates, with its own generated password. loopzero-memory serves as `themory_app` and migrates as the owner: it refuses to start as a superuser, whom row level security does not bind, and crash-looped on its first install for exactly that reason (#446).
- Memory completes dev-public's data plane on the core cluster (`loopzero-memory e0189ee`, which boots, mints keys and serves as its non-superuser request role — getloopscale/loopzero-memory#225, #227), published on host port 18081 where the seed chain probes it. The compose deployment it replaces answered on 8080 and held no memories (#446).
- RAG joins lens on dev-public's core cluster (`loopzero-rag 76fe189`, its database on `loopzero-db 0.167.0` — the image the compose deployment ran is no longer published), and loopzero-cloud reaches it by Service name. The compose database it replaces held no data (#446).
- dev-public runs the engine and the infrastructure images built from `32e5643`: the API and the four operators, and MinIO, the clone runner, the SBOM scanner and the image signer, which pass the vulnerability gate for the first time since they moved to ECR (#441).
- dev-public runs loopzero-api and loopzero-app-operator from `b9ace523` (ECR): the cell-aware edge lookup, the public-URL route probe, routes that report ready, and releases that activate on every cell (#447).
- dev-public runs the platform images that passed the vulnerability gate (API and operators at `1596e81f`) and the first control-plane image published since that repository's CI was restored (`03ff7b19`). The infrastructure images stay at their first ECR build until they pass the gate (#441).
- dev-public pulls every platform image from Amazon ECR, pinned by the commit it was built from, instead of `:develop` from GHCR with `pullPolicy: Always`. `platformImages` in `environments/dev-public.yaml` says which commit each service runs, and promoting one is a commit that changes its line. MinIO, the clone runner and the sign and scan steps follow the same rule (#435).
- The canonical fixture project the dev environment seeds, its preview hostnames and the live journeys that exercise it are named `sample` instead of the Portuguese `teste`; an environment seeded before this keeps the old project until it is re-seeded (#379)

- The integration-test role fixture creates only the roles the platform uses; TestRolesExist asserts loopzero_api, loopzero_worker and loopzero_cloud exist and cannot bypass Row Level Security (#387)

- The tenant-isolation CI job builds its database from the whole migration chain with golang-migrate v4.19.1, the tool production runs, instead of a schema dump plus five hand-named migrations (#387)

- CI installs the pinned go-task and trufflehog the cmd/loopzero-ops suite requires, and build-and-test checks out full history (#370)

- `task quality:gates` skips the backlog-structure check and says why when `BACKLOG.md` or the installed kit is absent — both are gitignored, so a fresh clone has neither — instead of failing every clone; it runs in full where both exist (docs/decisions.md, 2026-09-26: a gate over the gitignored kit skips when the kit is absent)

- On a clone without the gitignored development kit (`.claude/`, `.squad/`), the four quality gates that check that kit (`skill-suites`, `skill-script-paths`, `records-tree-split`, `ecosystem-validators`) now skip and print why, instead of three of them exiting 5, so `task quality:gates` can pass on a fresh clone; with the kit installed they run in full (docs/decisions.md, 2026-09-26: a gate over the gitignored kit skips when the kit is absent)

- `coverage-merge` without `--output` and `helm-diff-structural` without `--base`/`--pr` report the missing flag as an invalid invocation (`invalid invocation: ...`); the exit status is unchanged (1) (principle_violations#256)

- The drill bootstrap no longer writes ClusterCredential status; the ClusterCredential controller is its only writer (principle_violations#234)

- The `PulumiOrphanStackDetected` alert's summary and description now say "parallel project" instead of the Portuguese "paralelas"; the alert name, labels and expression are unchanged (#380)

- The Taskfile task `contraprova:v2:hermetic` is now `counterproof:v2:hermetic`, and the counter-proof live-test package moved to `infra/tests/livetest/counterproof`; its verdicts read APPROVED / REJECTED / PARTIALLY_APPROVED (#380)

- The data-plane readiness poller behind the dashboard's project badge now runs in loopzero-api instead of loopzero-app-operator: configure it with `dataPlanePoller.{enabled,prometheusUrl,interval}` on the loopzero-api chart; the app-operator chart no longer accepts `dataPlanePoller` and no longer takes a database connection string (principle_violations#68)

- The `admin-loopzero-dev` dev seed provisions the admin tenant through the engine (`LOOPZERO_API_URL`, `LOOPZERO_BOOTSTRAP_SECRET`) instead of writing tables directly, and derives each seeded identity's username and tenant slug from its email (principle_violations#58)

- Comments, log and error messages, test names and chart descriptions across the engine, charts, Helmfile, Taskfiles and scripts are now English (#380)

- The database trigger that refuses a build, release or preview whose cell cannot be resolved now reports the error in English, and the descriptions of cells cell-0 and cell-1 are English; migration 000067 rewrites both on existing databases and leaves notes an operator has edited untouched (#380)

- `provision-api-tokens.sh` and the drill bootstrap provision the Gitea and ArgoCD tokens with `loopzero-ops seed gitea-token`, `argocd-token` and `argocd-gitea-creds`, and stop when a token cannot be minted instead of storing an empty one (principle_violations#236)

- The Sigstore volume alerts and the zero-ready operator alert no longer tell on-call to run scripts that do not exist; the Sigstore alerts point at a new `docs/runbooks.md` § Sigstore storage section on expanding the volume (principle_violations#240)

- `task dev-public:patch-kratos` is replaced by `task dev-public:sync-kratos`, which re-syncs the ory-kratos release and refuses to run without the OAuth and Resend credentials (principle_violations#67)

- `loopzero-ops seed broker` writes only the broker token; the broker store is installed by the cell helmfile on dev-public, addressing loopzero-api at a stable `host.k3d.internal` port instead of a container IP (principle_violations#67)

- `loopzero-ops seed vault-role-id-sync` writes the OpenBao role id into Secret `loopzero-openbao-approle` instead of the loopzero-api Deployment, and the stale role ids committed in the dev-public and Tilt values are gone (principle_violations#67)

- `helmfile sync` now renders every value the post-Cleanroom seeds used to patch into live objects: loopzero-api's LOKI_URL, the build cluster's Loki cross-cluster NodePort Service, the build Promtail push URL, and the cell secret-fetch broker (release `loopzero-broker`); the `patch-kratos`, `hydra-urls`, `loki-cross-cluster` and `vault-cross-cluster-addr` seeds are removed (principle_violations#67)

- `chart-default-tags` also checks the bootstrap values of charts Helmfile installs from `charts/`, and `helm-topology-index` now lists those releases, so both still cover what Helmfile installs after the pairs became one chart (design_pattern_findings#29)

- Helmfile now installs `charts/loopzero-api` with bootstrap values in place of the duplicate `infra/helm/loopzero-api`; the API keeps the same environment, and on an existing cluster the `loopzero-api` Deployment is recreated once because its selector changes (design_pattern_findings#29)

- Helmfile now installs `charts/loopzero-cloud` with bootstrap values in place of the duplicate `infra/helm/loopzero-cloud`; the dashboard keeps the same environment, and on an existing cluster the `loopzero-cloud` Deployment is recreated once because its selector changes (design_pattern_findings#29)

- Helmfile now installs the admission policies from the published `charts/loopzero-admission-policies` chart on the core cluster and on every cell; the duplicate bootstrap chart `infra/helm/admission-policies` is removed, and rendered policies are unchanged in every environment (design_pattern_findings#29)

- The platform operator chart refuses an empty `config.argocdNamespace` at render time (principle_violations#149, principle_violations#150)

- A ClusterCredential whose kubeconfig Secret lives outside `loopzero-system` is now refused by name when a tenant, app or preview operator resolves its cell, instead of being read on the operator's behalf (principle_violations#149, principle_violations#150)

- The per-tenant concurrent build limit is one setting, MAX_CONCURRENT_BUILDS_PER_TENANT (default 3): it drives build backpressure, the admission cap and the team's recorded limit; MAX_BUILDS_PER_TENANT is still accepted when it matches and refused at startup when it does not (principle_violations#49)

- loopzero-ops quality helmfile-context-parity reports a missing environment variable in English (principle_violations#159)

- `loopzero-ops quality spotcheck-dimension` rejects a non-integer `SPOTCHECK_SEED` as a usage error instead of silently picking a random sample (principle_violations#75)

- `loopzero-ops` quality gates and seeds now print their messages in English; Kubernetes errors from seeds name the cluster as `(context <name>)` (principle_violations#77)

- Every `loopzero-ops` subcommand uses one exit table: 0 success, 1 usage error or a failed check/seed, 5 the check could not reach a verdict; quality gates, seeds and chaos SLO checks no longer exit 2 (principle_violations#75)

- `loopzero-ops quality helm-drift --format json` adds a `render_errors` field, and an unknown `--format` is rejected as a usage error (principle_violations#51)

- The tenant and app operators refuse to start on a malformed LOOPZERO_TENANT_MAX_CONCURRENT or LOOPZERO_DATA_PLANE_POLLER_INTERVAL instead of silently using the default (principle_violations#91)

- The tenant operator connects to the MinIO admin API over TLS when MINIO_ENDPOINT starts with https:// (principle_violations#109)

- The API now refuses to start when a numeric or duration setting cannot be parsed (for example a timeout without a unit), naming the setting, instead of silently using the default (principle_violations#292)

- The build error for a loopzero.yaml that does not declare a runtime is now in English, like every other build message (principle_violations#11)

- Automatic placement of new accounts now respects the per-cell capacity an operator sets, not only the platform-wide limit (principle_violations#4)

- Build timeouts reported by the stuck-build reaper now name the phase budget that was exceeded, from the same values the build lifecycle uses (dp#9)

- Routes restricted to team owners or admins (repository connect/disconnect, domain create/delete, audit log, team membership) now all refuse other roles the same way: 403 with code INSUFFICIENT_ROLE

- Environment names are validated the same way when deploying and when creating an environment: lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen

- Every live stream (build, project, signals, logs, deploy timeline) now sends heartbeats, caps concurrent connections, and ends with an error event after repeated upstream failures instead of hanging silent

- POST and DELETE /api/v1/projects/{name}/connect are now rate limited like every other mutation

- `webhook-canonical-path` now fails when none of its scan directories exists, instead of passing over nothing (principle_violations#257)

- `loopzero-api-openbao-approle-envfrom` and `option-b-eso-deploy-doc` no longer require citations of private assistant memory in the chart and the runbook (principle_violations#270)

- `skill-paths`, `skill-script-paths`, `skill-suites` and `records-tree-split` now exit 5 (NOT VERIFIED) on a machine without the gitignored kit or records tree, instead of failing with a misleading count or passing over nothing (principle_violations#270)

- helm-drift reads its recorded chart-pair divergences from infra/quality/helm-drift-registry.yaml, and each entry names the docs/decisions.md row it rests on instead of an internal ticket id; the --json `adr` field now carries that decision

- The adapter-ports, alert-runbooks, billing-secrets, caddy-host-parity, chart-pairs, contract-consumers, dashboard-root-parity, dev-public-env, docs-contract-refs, ecosystem-validators, error-vocabulary, helm-topology-index, ldflag-symbols and lint-coverage quality gates now print their messages and descriptions in English

- loopzero-external-secrets-chart-sanity and loopzero-external-secrets-creation-policy now fail (exit 5) when helm is not installed instead of passing as advisory

- dangling-script-refs only treats versioned files as callers; skills in the gitignored .claude kit no longer affect its verdict

- The published charts now reject values that have no effect (for example `ingress`, `autoscaling`, `podSecurityContext`, unknown `config` keys on loopzero-cloud) instead of accepting and ignoring them; loopzero-cloud's example values no longer set inert keys.

- The published loopzero-api, loopzero-cloud, loopzero-dashboard and operator charts now merge a chart-local `imagePullSecrets` with `global.imagePullSecrets`.

- The published monitoring chart (0.3.0) now ships exactly the dashboards and alert rules the platform installs: six more dashboards, runbook links on its alerts, a corrected operator-error alert, and sixteen alerts on metrics nothing emits removed.

- Admission policies that guard deletes and updates now exempt every kube-system controller account and the same list of platform service accounts (configurable as `systemActorExemptions.platformServiceAccounts`); rendering fails if fewer than two are listed.

- The per-cell bootstrap tasks k3d:bootstrap-cell-0 and k3d:bootstrap-cell-1 are replaced by one task, k3d:bootstrap-cell CELL_CTX=<context>; cells and their bootstrap releases are declared once (CELL_CONTEXTS, CELL_BOOTSTRAP_RELEASES).

- **api:** the `surfaces` registry moved from `api/internal/server/surfaces` to `api/internal/surfaces`, and `deploycontracts` from `api/internal/services/deploycontracts` to `api/internal/deploycontracts`. Twelve `api/internal` subtrees depended on each other in one cycle through `metrics → server` and `buildplane → services`; both packages are leaves or contracts, so moving them out dissolves the cycle. A new architecture test, `api/internal/archtest`, fails the build if any two `api/internal` subtrees import each other again — the check the Go compiler cannot make.

- The five GitHub workflows are written in English. They carried 104 lines of Portuguese —
  comments, step names and error messages — in a repository about to be public, where the
  people who read a workflow to understand a failing check are exactly the people who do
  not speak it. Nothing about what they do changed; `actionlint` is clean and `zizmor`
  reports 0 high and 0 medium on the translated files.

- Every workflow declares `concurrency`, and the two semantics are deliberate. Checks group by
  ref and cancel superseded runs, because a push to an open pull request otherwise pays for a
  full run nobody will read. The publish workflow groups by IMAGE and does NOT cancel: it
  builds, signs and pushes, and interrupting that leaves a published tag with no signature or
  a signature with no image.

- Twenty-six tests over `.claude/hooks/delivery-gate.sh` are retired. `hooks.json` declares
  nine hooks and none of them is it — the mechanism was removed from the kit, and its
  replacement (`.git/hooks/pre-push`) has an interface nothing like it. What they asserted,
  and what their retirement costs, is recorded in `cmd/loopzero-ops/delivery_gate_history.go`.
- Two RED suites for registered-but-unimplemented items (B-001, B-048) skip by default and
  name the item and the measurement in the skip message. `LOOPZERO_RUN_B001_RED=1` and
  `LOOPZERO_RUN_B048_RED=1` arm them; both still fail when armed, so the skip hides nothing.

- The delivery-gate premise check asks which regime the repository is in before it
  asserts anything. Its three premises defend a specific trade — CI may run post-merge
  because a local hook blocks a bad push first — and that trade cannot hold for a public
  repository, where a contributor has no such hook and a fork's workflow receives no
  secrets. With `ci.yml` now triggering on `pull_request`, the guard is CI itself, which
  is verifiable by GitHub as a required check and covers every contributor. The local-hook
  premises remain in the file for a repository that still makes the post-merge trade.

- Every job runs on GitHub-hosted runners (`ubuntu-latest`). The third-party runner fleet
  is no longer the default anywhere, including in the reusable publish workflow, whose
  `runner` input still accepts a custom label for anyone who has a fleet of their own.
- Jobs that need the private `loopzero-contracts` module are skipped on pull requests from
  forks instead of failing there. A fork receives no secrets, so those jobs could never
  have succeeded; they now report as skipped and the aggregated gate accepts that by name.

- The four operator charts now pin their ServiceAccount name instead of deriving it from
  the Helm release name, so the identity the platform's delete-guard and OpenBao
  allowlists name is a property of the chart rather than of how it was installed.
  Installing under a release name other than the chart name previously produced an
  identity outside both lists, which surfaced as a permission failure during
  reconciliation rather than as a failed install. Rendered output is unchanged on every
  path this repository deploys (#B-047)
- The `helm-drift` gate now compares what each side of a declared chart pair **grants**, not
  only which resource types it installs: every `(apiGroup, resource, verb)` RBAC cell of both
  rendered ClusterRoles, with each differing cell named in the report. Measured on the
  `loopzero-api` pair, the two sides diverge on **174 cells of a 200-cell union** — a divergence
  no gate could see before, because both sides install exactly one `ClusterRole` and the
  comparison stopped at the resource type (B-001).
- Each of those 174 cells is declared individually in the gate's own registry, so the gate is
  green because the divergence is recorded rather than because nobody looked; withdrawing one
  declaration turns it red naming exactly that cell. Two of the declarations are recorded as
  **undecided**, not approved — the bootstrap chart's cluster-wide `secrets` `delete` and
  `pods/exec` `create` — and are printed by name on every run. The decision on them belongs to
  B-048; the reasoning is in `.squad/wiki/decisions/B-001-bootstrap-grant-disposition.md` (B-001).

### Changed

- `helm-drift`'s one-line summary in `loopzero-ops quality --list` now says what the gate actually
  compares. It read "drift between rendered Helm charts and the deployed state", which named a
  comparison the gate has never made — it compares `charts/` against `infra/helm/`, and since
  B-001 also compares their RBAC grants (B-001).
- `docs/` consolidated from 1,374 versioned markdown files across 17 subtrees into **six living
  documents** — `architecture.md`, `loopzerokit-loopzerocloud-seam.md`, `api-contracts.md`,
  `operations.md`, `runbooks.md`, `decisions.md` — plus `README.md` as the single index.
  Everything removed stays in git at `4f728eb7a`.
- `CLAUDE.md` repointed at the consolidated paths: the locked LoopZeroKit ↔ LoopZeroCloud rule now
  cites `docs/loopzerokit-loopzerocloud-seam.md`, and the paragraph describing `docs/` as a mix of
  living reference and audit trail now describes the six-document tree.
- Code-quality auditing is enabled for the `api` module — 97 of the workspace's 321 packages.
  It audited nothing at all before this: no language was enabled, so every plan scored in this
  repository was capped `INVALID` regardless of its own quality, and `/implement` was unreachable.
  Pre-existing dead-code findings are recorded as a baseline (14 rows) so they stay countable
  without failing changes that did not cause them, and Go mutation testing — which the toolchain
  defers unconditionally for every Go project, so the finding says nothing about this codebase —
  is exempted **until 2026-12-12**. On that date the exemption lapses, the finding returns at full
  severity and every plan drops back below the band `/implement` requires; renew the row in
  `.claude/rules/code-quality-allowlist.txt` or adopt a Go mutation runner (#B-034, #B-088)
- The four documents that declare when the Pulumi layer stops being authoritative now name the
  cutover milestone the ratified CTO mandate names, and cite the decision that defines it
  (`../loopzero-workspace/docs/decisions/2026-06-17-infra-state-decomposition-aws.md`) — `README.md`,
  `CLAUDE.md`, `docs/architecture.md` and `infra/pulumi/README.md`. In each of them the rule
  against adding to the Pulumi layer now stands on its own line, carrying no date, because it is
  unconditional and has been since the mandate; a rule sharing a line with a schedule reads as a
  rule that expires. `infra/pulumi/README.md` also stops presenting a Pulumi provider swap as the
  AWS path, and `CLAUDE.md` stops offering `CHANGELOG.md` as a place the milestone names survive
  — this file carries none of them. One further reference to the old milestone remains, in
  `operators/internal/argocd/real_provisioner.go`, where it freezes a cluster name rather than
  declaring a schedule; it is a separate defect in another domain and is filed as its own item
  (#B-018)
- A chart name that exists in **both** chart trees — `loopzero-api` and `loopzero-cloud` — no longer
  resolves silently to the bootstrap chart in render-time tests. `chartrender.ChartPath` now
  fails, naming both paths and the two resolvers that disambiguate. Previously the bootstrap
  chart won because it happened to sit first in the candidate list, so the published charts were
  unreachable through that function and a test could render the wrong chart while looking
  correct. Names present in exactly one tree are unaffected (#B-002)

### Removed
- A repository's deploy descriptor is no longer read from the file name used before the rename. Rename the file to `loopscale.yaml`.

- `render` in `loopzero.yaml` is refused unless it is `server`, and static delivery is gone: every app is served by its container (#78)
- `task images:push:platform:dev-public` and its pull-secret task: they pushed to and authenticated against a DigitalOcean registry that no longer exists (#435).
- `task k3d:heal` no longer re-applies the build registry config, loopzero-api image variables or the clone-template release, which the install already renders (principle_violations#243)

- The legacy Pulumi stack drops the Harbor-only resources and outputs — the container-images bucket, the `harbor_db` database, the Harbor managed Valkey cluster and the `harborRedis*` outputs; the next `pulumi up` plans their deletion and prod needs the cluster unprotected first (design_pattern_findings#30)

- The Harbor alert rules, the "Registry (Harbor)" dashboard and the Harbor panels of the home and alerts-overview dashboards are removed, as is the Harbor mirror PrometheusRule of loopzero-admission-policies (design_pattern_findings#30)

- The tenant-operator no longer provisions Harbor projects or robot accounts; the `harborUrl`, `harborAdminUsername`, `harborRegistryHost` and `harborAdminPassword` settings are removed from its chart and refused at install, and the per-plan registry storage quota that only Harbor enforced goes with them (design_pattern_findings#30)
- The tenant-operator chart no longer carries a `HARBOR_ADMIN_PASSWORD` entry in its Secret template; the value was already refused at install, and the dead branch would have come back live the day the schema loosened (design_pattern_findings#30)

- The build pipeline's Harbor dual-push mirror and the `harborRegistryUrl` setting of the loopzero-api chart are removed; images are pushed to `REGISTRY_URL` only, and a values file still setting the key is refused at install (design_pattern_findings#30)

- Harbor is no longer installed: the `harbor` and `harbor-redis` Helmfile releases, the `infra/helm/harbor` chart and the `harbor-init` image are gone, and every environment drops `profile.harbor`, `replicas.harbor`, `registries.harborPrefix` and the `harbor.loopzero.local` prefixes. Existing clusters must uninstall the releases by hand (docs/decisions.md, "Retire Harbor") (design_pattern_findings#30)

- The `AUDIT_ENFORCE_DOMAIN_ENUM` setting: it was never read on the audit-log write path, so setting it never rejected anything (principle_violations#300)

- `infra/scripts/local/regen_build_runtime_kubeconfigs.py`, replaced by `loopzero-ops seed cluster-kubeconfigs` (principle_violations#236)

- `infra/scripts/production/operator-cutover-execute.sh`, `infra/scripts/production/bootstrap-platform.sh` and `infra/scripts/security/rekor-archive-old-entries.sh`: none could complete — the cutover's pre-flight and rollback scripts were gone, the bootstrap script had no caller and restarted deployments that no longer exist, and the Rekor archiver exited 1 on every run (principle_violations#240)

- `task check` and `infra/scripts/local/check-sprint.sh`: every category it dispatched to had been deleted, so it reported WARN for all eight and exited 0 without checking anything; use `task doctor` (principle_violations#240)

- The secret-fetch broker is no longer installed on standalone-multi cells: its chart forbids a plaintext bearer outside dev-public, a guard the seed bypassed by always passing `envName=dev-public` (principle_violations#67)

- The `task helm:test:env` target is removed: after the per-environment loopzero-api stubs went with the bootstrap chart it selected no test (design_pattern_findings#29)

- The `helm-drift` and `helm-overlap-parity` quality gates and their registries are retired, since no chart exists in two trees any more; `chart-pairs` now refuses any chart present in both, including a template-identical copy under another name (design_pattern_findings#29)

- The loopzero-api chart no longer accepts config.maxBuildsPerTenant; set config.maxConcurrentBuildsPerTenant (principle_violations#49)

- The loopzero-preview-operator chart no longer accepts config.baseDomain and the loopzero-app-operator chart no longer accepts config.loopzeroReaperGracePeriodSeconds: nothing read them since the preview URL comes from the API and the unused reaper was deleted; remove them from your values, which now fail schema validation (principle_violations#74)

- PlatformBootstrap spec.timeouts and spec.argocd.tokenTTLSeconds, which the platform operator never applied (principle_violations#83)

- Operator metrics that were registered but never recorded: loopzero_operator_provisioner_duration_seconds, loopzero_operator_crd_count, loopzero_finalizer_blocked_seconds, loopzero_reconcile_queue_depth, loopzero_self_heal_total, loopzero_orphan_cr_total (principle_violations#72)

- POST /api/v1/tenants/bulk-delete, which could never succeed (it always answered 400)

- The unused secret-store client, cache and database/Kubernetes credential engines were removed from the shared library.

- The unused ArgoCD app-of-apps manifests under infra/argocd-bootstrap and task validate:argocd-sync-waves; the platform is installed and managed by Helmfile.

- Tasks that could only fail because their script was deleted: audit:action-pinning, dev-public:live-proof, validate:matrix:quick, parity:preflight, parity:k3d-virgin, parity:droplet, parity:doks, test:pre-release-rigor:scenario-3 and scenario-4, ops:build, and the 16 test:dogfood:* wrappers.

- landscape.yml, a vendored copy of the CNCF landscape data that no part of the repository read, is no longer shipped.

- `api/internal/cellmgr`, an unused per-cell Kubernetes client manager. It had no callers,
  and could not have worked if wired: it resolved clients from kubeconfig path settings that
  only the test-only router populates, while production uses the credential-based one. The
  mechanism that actually resolves per-cell clients is unchanged and unaffected. Also corrects
  the eleven comments and two inventory entries that pointed at it, nine of which described it
  as the live resolver (B-023).

- The dated audit trail under `docs/` — completed plans, baselines, meeting records,
  roadmap runs, per-iteration implementation logs and review reports. Two thirds of the
  tree. Still readable as history via `git show 4f728eb7a:docs/<path>`.
- The two competing indexes (`docs/README.md` curated in English and `index`
  generated in Portuguese, the latter also breaking the English-only rule for versioned
  artifacts), replaced by one index.
- The duplicate audit trails `docs/wiki/` (934 files) and `docs/knowledge-base/` (126),
  which overlapped in period with zero byte-identical files between them.
- `docs/operations/loopzero-capsim-mcp/` — a 26 MB Node checkout with its own `node_modules`
  living inside the documentation tree, and its now-dangling `.gitignore` entry.
- `docs/api-contracts.md`, which documented `memory:*` scopes belonging to `../loopzero-memory`
  rather than to this engine.
- `api/internal/health` — the outbound HTTP prober, unreachable since its caller, its port
  and its composition-root wiring were removed in March 2026 (`ad6de675f`). Nothing in the
  running API reached it. The `api/internal/adapters` doc comment that still required it is
  corrected, and a test now fails if that list ever again names a port declared nowhere or
  cites a file that is not on disk. Rationale:
  `.squad/wiki/decisions/B-022-health-prober-disposition.md` (B-022)

### Fixed
- Custom domains: adding or removing a domain no longer undoes a deploy in delivery. The provisioner rendered the active release and pushed it over the manifest of a release that was not active yet, so the deploy waited for a revision Argo CD never reached and timed out. It now waits for that release and pushes while it holds the environment lock. (#218)
- Custom domains: a domain whose sync Argo CD refused, because another sync was running, is provisioned again on the next cycle. It stayed in `provisioning` for an hour and then failed. (#219)
- A custom domain reports its certificate. `tls_status` stayed `pending` for good, because the edge obtains the certificate and nothing told the API. The API now asks the edge for the certificate of each routed domain and records `issued` with the expiry; on an edge that obtains certificates on demand, that also gets the certificate before the first visitor. (#211)
- `GET /api/v1/domains` answers `cname_target` for every domain and `verification` for one that waits for DNS, as the single read does. The dashboard reads both from the list, so it showed no DNS record to create. (#210)
- `GET /api/v1/projects/{name}/metrics` reads one environment for `replicas_ready`, `rps`, `p95_latency` and `error_rate`: the one named by the `env` query parameter, or production when none is named. It summed every environment of the project, so 2 replicas in production and 2 in preview read as 4. A value of `env` that is not an environment name is refused with 400 (#196)
- Custom domains: a domain whose app is no longer part of the environment's running release moves to `failed`, with a reason that names the app and says to add the domain to an app that is deployed. It stayed `active` and answered 404 after a deploy replaced the app, and the provisioner marked a domain `active` for an app the release did not have (#184).
- Secrets: a secret named `PORT` is refused with `SECRET_NAME_RESERVED`, by `POST /api/v1/secrets` and per entry by the bulk upload. The platform sets `PORT` on the app's container from the port the app declares, so the secret was saved and never reached the app (#185).
- `POST /api/v1/projects/{name}/connect` checks that the caller may use the installation before it looks at whether the repository is already connected. A caller without that right now gets 403 in both cases.
- A deploy timeline no longer stays open for good when the API restarts while the deploy is in flight. The leader looks every minute for builds whose events imply timeline states that nobody wrote, and finishes them. A timeline phase event is now written once per build, so the resumed aggregator and one that is still alive cannot write it twice (#171).

- The staging deploy follows the pin in git for looptrace, an image another repository builds. It kept the previous deploy's tag, so a moved pin never rolled out (#178) (#177).
- Staging runs the looptrace image that mints keys as a role subject to row-level security, where `POST /v1/admin/keys` answered `500` (getloopscale/looptrace#7) (#175).
- A plan limit refusal names where the plan is changed. The 402 of `POST /secrets/bulk` and of `POST /domains` answered `upgrade_url: /billing` whatever `BILLING_UPGRADE_URL` held, and no message carried the address. Both now answer the configured address, and every plan refusal ends with it when it is absolute: "Upgrade your plan at https://... to continue." (#176).
- The edge route index knows active custom domains. It was built from ExposedRoutes alone, one per application under the platform host, so the lookup answered 404 for a custom host and no `route:<host>` reached the edge store. The index now also reads the domain store, and `/internal/edge/route` takes the host from `?domain=`, the form an edge that issues certificates on demand asks with (#174).
- Adding or removing a custom domain reaches the cell at once. The provisioner pushed the manifests and stopped there, and an environment's Application has no automated sync: a domain read `active` with no route and no certificate until the next deploy, and a removed one kept both. The provisioner now starts the sync after each push, and a domain becomes `active` only after it started (#173).
- A custom domain that passed verification is provisioned again. The store handed the claim statement its two statuses in the wrong order, so the provisioner selected domains in `provisioning` and wrote `verified`: a verified domain stayed `verified` with no certificate and no route (#169).
- `POST /api/v1/domains` enforces the plan's `custom_domains_per_env`: a domain past the limit of its environment is refused with 402 `PLAN_LIMIT_EXCEEDED`, naming the limit, the usage and `upgrade_url`. A Starter tenant, whose plan includes none, could register one (#166).
- Staging installs Traefik after the AWS Load Balancer Controller on the core and on the cells. Installed side by side, Traefik's ALB Ingress could reach the controller's webhook before the pod served, and the sync stopped with `failed calling webhook "vingress.elbv2.k8s.aws"`.
- A push to a connected repository respects the plan's builds per month, as the deploy route does. Over the limit nothing is built, and the commit gets a `loopzero/deploy` failure status with the limit, the usage and the advice to upgrade (#159).
- Creating an environment writes its GitOps path before the environment itself. Written afterwards, the path arrived after the Argo CD Application had read a missing directory, and the Application stayed in `ComparisonError` for about three minutes (#134).
- Creating an environment writes its directory to the tenant's GitOps repository, so its Argo CD Application compares clean before the first release. The Application reported `ComparisonError`, "app path does not exist", until something was deployed (#134).
- The plan cap on environments counts every permanent environment a tenant has. It counted only the ones that had received a deploy, so `POST /api/v1/environments` never answered 402 for environments created and left empty (#153).
- A push to a connected repository whose `loopzero.yaml` is invalid or missing sets the commit's `loopzero/deploy` status to `failure`, with the reason the file was refused. The push was dropped with a line in the API log and nothing on GitHub (#151).
- A build whose step failed is recorded as failed at that step, for example `Build failed at step "install-deps": main: Error (exit code 1)`. Every such build used to report "missing image digest", because Argo ended the workflow Succeeded and the failure surfaced only when the manifests were rendered (#94).
- `replicas_ready` in the project status counts the apps of the active release. An app that a deploy or a rollback removed was still summed for about 6 minutes, so the Scale and Status screens showed more replicas than were running (#137).
- A pending release that a newer deploy of the same environment replaced is cancelled with the reason "Superseded by a newer deploy of this environment". It used to retrigger syncs, terminate the newer deploy's Argo CD operation and fail after the sync timeout as "service did not become healthy" (#148).
- A push deploy that fails after its build sets the commit status on GitHub to `failure` with the reason, and one a newer deploy replaced to `error`. The status used to stay `pending` (#148).
- `last_deploy_at` in the project status and `last_deploy` in the environments list are the time the active release became active. After a rollback they showed the creation time of the release rolled back to, hours before the change (#145).
- `GET /api/v1/environments` reports `last_deploy` and `last_deploy_sha` per project and environment. Two projects with an environment of the same name both showed the most recent deploy of either (#144).
- A build of an app with a saved autoscaling range is accepted. The scaling resolver produced a spec with both a replica count and a range, and the scaling gate refused every such build with `SCALING_AMBIGUOUS`, redeploys included (#142).
- Autoscaling scales again on staging: the environment installs the metrics server, which EKS does not ship, so an HPA reads CPU and memory where it used to report `cpu: <unknown>` and stay at its minimum (#138).
- The memory target of `POST /api/v1/projects/{name}/scale` reaches the cluster. It is saved in `app_scaling_config.target_memory_pct` and rendered as a second resource metric of the HPA, or a second trigger of the KEDA ScaledObject; it used to be dropped before the database (#139).
- The deploy timeline ends the Deploy phase as failed, with the reason, when the sync of the release fails. The phase stayed in progress next to a release in `SYNC_FAILED` (#128).
- A rollback by `build_id` takes the release of that build in the environment being rolled back. After a promote it took the release of the other environment and failed with `INVALID_TRANSITION`. A `to_release_id` of another project or environment is answered with `RELEASE_NOT_FOUND` (#130).
- The deploy timeline stream (`GET /api/v1/deploys/{id}/timeline`) reaches the console as it is written. It went through the buffering middleware, so the build page showed every phase of a finished deploy as pending (#127).
- A push that arrives while the environment is deploying is built when the environment is free. It was refused once with `DEPLOY_IN_PROGRESS` and never built. The push waits up to 20 minutes and is skipped when a newer commit reached the branch in the meantime (#125).
- A promote exposes the apps of the promoted release in the target environment, so the environment answers on its public host. The workload ran, and the host answered 404 (#124).
- A secret value larger than 64 KiB is refused with `SECRET_VALUE_TOO_LARGE` (413 on `POST /api/v1/secrets`, a per-key failure on the bulk route) before the secret store is called. It reached the store and came back as `SECRETS_BACKEND_UNAVAILABLE`. The per-key error of the bulk route carries the public message only; the wrapped cause goes to the log (#123).
- Staging cells create the issuer the environment names (`letsencrypt-prod`) as a self-signed issuer, so the Certificates of tenant apps are issued and their ArgoCD Applications reach `Healthy`. Set `certIssuer.selfSigned: true` in an environment that cannot complete an ACME challenge (#122).
- A rollback is confirmed by the Rollouts of the target release's apps, as a deploy is, and no longer by the health of the whole ArgoCD Application: a resource that never becomes ready, such as a Certificate, made every rollback report failure after five minutes while the cluster already ran the target. A rollback that is abandoned now delivers the manifests of the release kept active again, so the cluster and the API agree (#121).
- A deploy waits until the secrets stored for the environment are in the cluster before it delivers the Rollout, so the new pods no longer start with the previous value of a secret changed just before the deploy. A secret store that does not deliver within 60 seconds fails the deploy with a message naming the store, and no pod is replaced. Setting or deleting a secret now asks External Secrets for a sync at once instead of at the next refresh interval (#119).
- `POST /api/v1/projects/{name}/rollback` answers 202 with `status: in_progress` once the target's manifests are pushed and the sync is triggered, and finishes the release state afterwards, apart from the request. It waited for the cells inside the request, which a rollout through canary steps outlives: the API answered 500 after 60 seconds although the cluster rolled back, and left the environment with no active release. When the sync is not confirmed, the target becomes active if the cluster runs it; otherwise the release rolled back from stays active and carries the reason in `side_effects.rollback_failure` (#118)
- `GET /api/v1/projects/{name}/status` sends the health fields the console reads, for the requested environment: `replicas_ready` and `traffic_5xx_pct_1h` from the series the cells record per app, `replicas_desired` from the saved scale configuration (or what the build rendered when none is saved), and `deploy_status` and `last_deploy_at` from the active release. A field with no source, or whose read fails, is omitted and never sent as zero, and a Prometheus failure does not fail the status answer. `alerts_active` is not sent because nothing counts firing alerts per project yet. The `scaling` block follows the saved scale configuration too; it came from the last build and went stale after a scale (#116)
- A rollback, and adding or removing a custom domain, keep the scale set with `POST /api/v1/projects/{name}/scale`. Both wrote manifests with the replica count of the build to the GitOps repository, which undid a scale made since the deploy (#116)
- The `collecting_hint` of `GET /api/v1/projects/{name}/metrics` is in English, `Collecting data...`; it was Portuguese text in an English API (#116)
- `POST /api/v1/projects/{name}/scale` changes the running app. The handler stored the config and answered `applied`, and only the next deploy read it. The manifests of the running release are now rendered again with the stored config, pushed to the GitOps repository and synced, without restarting the pods. `status` is `applied` only after that delivery, `saved` when nothing runs in the environment yet, and the request fails with 503 (or 409 while a deploy is in progress) when the config was stored and could not be delivered; sending it again delivers it (#113).
- A deploy, redeploy or rollback restarts the app even when the image is the same, so a secret set, changed or deleted since the last deploy reaches the process. The pod template now carries the build id in `loopzero.io/build-id`; with an unchanged image digest the Rollout was left untouched, and Redeploy answered success without releasing anything (#112).
- An app receives every secret set for it, not only the first. Each secret was its own ExternalSecret and all of them targeted the same Secret, which External Secrets lets one object own, so the second one stayed at "target is owned by another ExternalSecret". There is now one ExternalSecret per target Secret (the app's, and the environment's for a secret set without an app) with one entry per secret; the per-secret objects are removed the next time one of their secrets is written or the project is deployed, and a deleted secret leaves the app's Secret (#111).
- Runtime logs and `loopscale logs` show a tenant app's lines. Promtail's `loopzero-pods` job kept a tenant pod by a label of its namespace, which pod service discovery does not provide, so every tenant pod was dropped; it now keeps a pod that carries `loopzero.io/tenant`. The `app`, `loopzero_tenant`, `loopzero_environment` and `loopzero_component` labels were never attached either, because their relabel rules captured nothing, so the per-app log filter matched no stream; they are attached now, with `loopzero_project`, and a tenant pod's `app` is its `loopzero.io/app-name` (#110).
- The project Status tab and the readiness badges have data for a tenant app. They queried `http_requests_total`, `http_request_duration_seconds_bucket`, `kube_deployment_status_replicas_ready` and `kube_replicaset_labels` by tenant, which no cluster exports for an app: an app is an Argo Rollout that LoopScale does not instrument. Each cell's kube-state-metrics now exports the `loopzero.io` labels of pods and Services, the cell's Prometheus records ready replicas, request rate, request rate by status class and the request duration histogram per app from pod readiness and the ingress (`loopzero_app:kube_pod_status_ready:sum`, `loopzero_app:traefik_service_requests:rate5m`, `loopzero_app_status_class:traefik_service_requests:rate5m`, `loopzero_app_le:traefik_service_request_duration_seconds_bucket:rate5m`, each with `tenant_id`, `project`, `app` and `environment`), and the core Prometheus federates them. The error rate of an app that answered no 5xx reads 0% in place of no data, and the request rate is a 5-minute rate (#107).
- An app's secret holds its value, not the value's base64 text. The secret-fetch broker answers `plaintext_b64` and External Secrets' webhook provider writes it as is, so each tenant ExternalSecret now sets `decodingStrategy: Base64` (#108).
- A secret set with `loopscale secret set` reaches the app's process even when the app's configuration declares no secrets. The container mounts the environment's and the app's user-secrets Secrets with `envFrom`, optionally unless the app declares secrets; before, it mounted them only for declared secrets, so the Secret that External Secrets wrote was never read (#108).
- Staging and production install the secret-fetch broker on the cells (`profile.secretFetchBroker`), so tenant secrets are delivered to apps. The cells call loopzero-api through an internal ALB on core that forwards `/internal/v1/secret-fetch` alone (`secretFetchLoadBalancer` in the loopzero-api chart). Production needs `LOOPZERO_CORE_API_INTERNAL_CERTIFICATE_ARN` for its HTTPS listener and `LOOPZERO_CORE_API_INTERNAL_URL` for the cells, and refuses to render without them. `task staging:platform` reads the ALB's address after the core sync and seeds one broker token per cell with `loopzero-ops seed broker`, which now reaches cells through contexts named by `LOOPZERO_CELL_CONTEXT_PREFIX` (#108).
- The Status page queries the Prometheus the API pod reaches (`LOOPZERO_DATA_PLANE_POLLER_PROMETHEUS_URL`) before `LOOPZERO_PROMETHEUS_ADDRESS`, which canary analyses on the cells use; staging names its core Prometheus (#102).
- `POST /projects/{name}/scale` answers 404 `APP_NOT_FOUND`, naming the apps the project has, for an app the active release of the environment does not declare. It used to answer 200 `changed: true` and write a scaling config no workload reads (#97)
- `GET /environments` reports the commit the user deployed as `last_deploy_sha`, the active release's build commit, instead of the commit of the GitOps repository (#101)
- A build step that fails before running prints its error message as written. The message sat in a double-quoted `echo`, so backticks and `$(...)` in it, including a `runtime` from `loopzero.yaml`, ran as shell commands (`/bin/sh: start: not found`) (#100)
- The SBOM component count of a build is the length of the CycloneDX `components` array. It counted every `{` after the field, so nested hashes, licenses and properties inflated it (75947 for an image with 20398 components) (#99)
- The SBOM download link of a build points into `STATIC_ASSETS_BUCKET`, where the build uploads the SBOM, instead of `SOURCE_BUCKET`, so the download no longer answers 404 (#98)
- A failed push deploy marks its commit `failure` on GitHub. Build failures stopped calling the build-failed callback when they moved to one finalization path, so the commit stayed `pending` (#91)
- The commit status of a push deploy links the app on `LOOPZERO_PUBLIC_DOMAIN`, where it answers, instead of `BASE_DOMAIN` (#92)
- Connecting a repository refuses a `loopzero.yaml` app without `runtime: node|python` or without `start`, naming the app and the field. Such a repository used to connect, and then every push failed in the build (#93)
- A push to a connected repository uploads its source to the bucket `SOURCE_BUCKET` names, as a CLI upload does. The auto-deployer used its default `loopzero-builds`, so every push deploy failed where that bucket does not exist (#87)
- The dashboard reads the runtime config the chart renders. `__config.js` wrote `window.__LOOPZERO_CONFIG__`, which the dashboard never read, and it now writes `window.__LOOPSCALE_CONFIG__` with `API_URL`, `AUTH_URL`, `ACCOUNTS_URL` and `OAUTH_URL`. `viteCloudUrl` and `baseDomain` are removed (#83)
- Server-Sent Events (`.../stream`, the CLI's deploy log) reach the client as they happen. The edge's body-limit middleware held each stream until it ended, so one longer than 60 s failed with 504 (#79)
- A seed that restarts a workload (loopzero-api, loopzero-cloud, CoreDNS) waits until the old pod is gone; it used to report the rollout settled while the old pod was still the one answering and the new one was not ready (#470)

- A dev-public install no longer needs a hand reload of the edge: `task setup` reloads it as its last step on dev-public, when the edge-route token and the core cluster exist, so app URLs route with the fresh token and the dashboard is served from its pinned image (#455).
- dev-public's edge serves the dashboard from the `loopzero-dashboard` image pinned beside the platform images, extracted once per tag, instead of a directory copied by hand with no record of the commit it came from. A fresh droplet now serves the dashboard with no manual step (#462).
- Apps on any cell can read their secrets: the secret-fetch broker authenticates each cell's External Secrets by a token of its own (`LOOPZERO_BROKER_TOKENS`) and serves the tenants placed on that cell. It treated every request as cell-0's, so a tenant on another cell was refused, and the dev seed issued the token to cell-0 only. loopzero-api refuses to start on a malformed `LOOPZERO_BROKER_TOKENS`, a cell listed twice, or two cells sharing a token, naming the problem without echoing a token (#456).
- Reloading the dev-public edge no longer takes the dashboard down: the install refuses to touch the live edge when `LOOPZERO_DASHBOARD_DIST` holds no dashboard build, instead of serving a directory that does not exist, and its verification fails on a 404 it used to report as a healthy upstream (#462).
- The shared image workflow verifies a signature it produced for another repository: it pinned the calling repository in the certificate identity, which a reusable workflow's certificate never carries, so `verify: true` failed after every cross-repository push. It now pins its own path in the certificate identity and the caller in the certificate's source-repository claim (#460).
- A build stuck on any cell other than the first is now timed out, and a custom domain on any cell is now auto-verified. Like the release loops fixed earlier, the build timeout and domain verification loops only looked at the first cell (#450).
- The dev-public edge is updated by the install itself. `task dev-public:caddy` reloads whichever Caddy serves the edge, found through its admin API, so a reinstall's new edge-route token reaches live traffic without a manual reload; it used to look for its own process only, start a second Caddy on the same ports, and fail. `task dev-public:dns` reads the Cloudflare token from the operator's credentials file and the droplet's address from its metadata service, so DNS verification no longer fails its precondition on every run (#455).
- A dev-public install from zero provisions its admin without a hand-supplied environment. The post-install seed chain opens the Kratos-admin and database port-forwards its seeds need and closes them on exit, hands the admin's tenant on to the seeds that need it, and installs the published CLI when none is present; a seed that skips is reported as skipped instead of passed; and the install now generates a random internal bootstrap secret instead of running the API on its built-in development default. On the 2026-09-29 cleanroom the admin seed had skipped behind a PASS, and the two steps after it failed with no pointer to the cause (#453).
- A deploy that finished while its status went unchecked is reported as live instead of failed. The status check ran the time limit before looking at the service, so a release checked late — after a restart or a failover — was failed with "did not become healthy" about a service that was healthy (#447).
- A deploy to a team placed on any cell other than the first now completes. The release activation and timeout loops only looked at the first cell, so a release elsewhere stayed pending forever: the app served traffic while the dashboard said no production deploy existed and reported the project degraded (#447).
- A deployed app's route reports ready once it answers through the edge. Its readiness waited on an ingress condition that nothing ever set, so since 2026-05 no route reached ready even while serving traffic; the condition is now observed from the reachability check, and an unreachable route leaves it unknown rather than failed (#447).
- The route-authentication gate lists `/internal/edge/route` among the internal routes, with the reason it is safe outside the session group: only the edge calls it, the handler refuses any caller without `LOOPZERO_EDGE_ROUTE_TOKEN`, and the route does not exist without a token (#447).
- The edge upstream gate accepts per-cell routing: the app wildcards may import a local snippet that maps every cell to a `127.0.0.1` host port, instead of proxying to cell-0's port alone. A cell mapped to any other address still fails, which keeps the Docker-address drift that once sent every app request to the secrets cluster from coming back behind a map (#447).
- The edge host-parity gate accepts an `import` of a snippet the Caddyfile defines itself; it refused every import as a partial view, which blocked any delivery once the app edge moved into a snippet. An import of anything else is still refused (#447).
- The edge-exposure gate now sees a proxy written inside a Caddyfile snippet, attributing it to every site that imports it, and treats `forward_auth` as a proxy, since its upstream's refusal reaches the client verbatim. Before, a proxy moved into a snippet reached the browser with nothing declaring what it lets through (#447).
- On dev-public a deployed app's reachability check asks for the URL users reach (`<label>.prod-dev.loopzero.example`) instead of the internal `*.loopzero.local` name the edge rewrites to, which resolves nowhere and kept every app from being marked live. The app-operator takes it from `config.routeProbePublicDomain`; the environment's `publicAppDomain` feeds both it and the URL loopzero-api announces (#447).
- dev-public installs Kratos with the operator's GitHub and Google sign-in and its mail key, instead of `REPLACE_VIA_*` placeholders. Those values live in `~/.loopzero/dev-credentials.json`, the file the seeds already read, and the Kratos render only looked at the environment; `loopzero-ops creds env` now fills what the environment leaves unset (#445).
- A cold dev-public install gets past `k3d:secrets:wire`. After writing the OpenBao role id, the seed waited for loopzero-api to be Ready, which it cannot be until its database roles are created later in setup; it now waits until the restart is applied — the new template observed and one pod running it — since every pod that starts from then reads the value, and the rolling update cannot replace loopzero-api's second replica until the first new one is healthy (#444).
- Image publishing no longer fails on a private repository: GitHub's native provenance attestation, which the organisation's plan only offers to public repositories, now runs only there. It used to fail the publish after the push and before the cosign signature (#436).
- The control plane connects to the database as `loopzero_cloud`, the non-owner role migration 000063 created for it, instead of as the owner — which it refuses at boot, so a current `loopzero-cloud` image did not start in any environment. `task db:roles` now sets that role's password and `loopzero-db-credentials` carries `cloud-uri` (#438).
- Images publish from `develop` again. The image job did not grant `attestations: write`, which the shared build workflow requires since provenance attestation was added, so GitHub refused every run at startup with no log (#436).
- The cleanroom's before/after comparison now recognises the same workloads after a rebuild instead of reporting every renamed pod, or a k3s load-balancer DaemonSet renamed by the rebuild, as missing, so the chain can pass end to end (#417)

- The cleanroom chain can reach its dev-loop phase again: it started Tilt with process attributes the kernel refuses, so that phase failed before Tilt ran (#416)

- A cold setup no longer rewrites tracked files with the host's container IPs: the committed cross-cluster addresses are container names, so a clean checkout stays clean (#264)

- Inspecting a release id that does not exist through the admin API now answers 404 instead of 500 (#415)

- The Tilt dev loop runs loopzero-api under the chart's permissions, as production does, instead of a drifted copy that could not move a tenant between cells (#414)

- The Tilt dev loop now carries an admin service-auth secret, so the admin routes it turns on answer instead of refusing everyone with 403 (#413)

- A tenant placed on a cell other than cell-0 is now provisioned on that cell: its first project creates the tenant's cluster resources on the cell the engine chose, instead of on cell-0 (#412)

- Creating a project now answers with the stored creation time and creator instead of a 0001-01-01 timestamp (#411)

- The admin seed now mints its session on standalone environments, resolving the path-only login action Kratos renders there instead of failing with an unsupported URL (#410)

- The chaos-mesh seed now waits for its install to roll out before verifying, instead of failing on every cold cluster with 0 of 6 pods counted (#409)

- Tenants on a freshly created cell now become Ready: the cell's scoped operator identity may write the plan PriorityClass the tenant reconcile creates, which it could only read before (#408)

- task doctor now checks the Ory auth services in loopzero-auth, where setup installs them, instead of warning that a healthy install is missing them (#407)

- The tenant-operator image builds again: every operator Dockerfile now compiles its command package instead of main.go alone, which broke once the tenant-operator config moved to its own file (#406)

- A cold setup now syncs the OpenBao AppRole role_id right after the vault bootstrap issues it, so loopzero-api boots with transit enabled instead of crash-looping until the post-cleanroom seeds run (#405)

- The Tilt dev loop now applies the loopzero-api runtime ConfigMap and Secret in loopzero-system, where the API reads them; they landed in default and loopzero-api never started (#404)

- The local dev loop starts the API again after a clean setup: it ran its own untracked copy of the database migrations with a client the host may not have, and it reloaded its own configuration forever; it now runs the same migration step as setup and settles (#403)

- The local dev loop can no longer deploy into the wrong cluster: it deployed into whichever cluster was current, which after a clean setup was the secrets cluster, and it now refuses to start anywhere but the core cluster (#402)

- A cold `task setup` installs the local login edge and mints the bootstrap token again: the identity service ports the local cluster reserves were never exposed, and the token step collided with one of them (#401)

- A cold `task setup` seeds the bootstrap user again: the seed wrote across tenants as the table owner, which row-level security now refuses, and it connects as the cross-tenant worker role instead (#396)

- A cold `task setup` connects the cells again: the cell credential bootstrap applied everything and then exited with an error on its closing log line, so the repair step reported both cells disconnected (#400)

- A cold `task setup` no longer stops after generating the build signing key: the build-secrets script lost track of its own directory once it had generated the key and could not reach its backup step (#399)

- A cold `task setup` no longer fails after provisioning API tokens: it created the MinIO buckets a third time by running the MinIO client inside the server, which the source-built server image does not carry; the chart already creates them (#394)

- A cold `task setup` completes with or without the optional secrets cluster: a missing one no longer fails the cross-cluster DNS step, and when it exists setup now initialises OpenBao and hands the API its credentials, which nothing did before (#398)

- The public CI job runs its diff-scoped quality gates again: it re-fetched the base branch without credentials and died before any gate ran, although its checkout already holds the full history (#370)

- A fresh install with the in-cluster database starts the API again: `task setup` creates the `loopzero_api` and `loopzero_worker` roles before the migrations and hands the API their connection URLs, instead of the table owner's, which the API refuses to serve requests over (#396)

- A cold `task setup` provisions the core cluster's database credentials again: two install steps still named the cluster by its pre-rename name, which the credentials script silently skipped, and it now refuses a cluster name it does not handle (#397)

- The rollback and concurrent-build integration tests run under the production role split (loopzero_worker fixtures, tenant-scoped loopzero_api request pool) and no longer fail or flake under fail-closed Row Level Security (#387)

- The module-selfcontained gate reports a module whose private dependency cannot be fetched without a credential as NOT VERIFIED and names it, instead of failing it; an unknown revision, a go.mod inconsistency or a compile error still fails (#370)

- The skill-suites quality gate reports a host with python3 but no pytest module as advisory, instead of failing on suites that never ran (#370)

- A cold start installs the object store again: MinIO withdrew every community binary and image, so the MinIO server and its `mc` client are now built from pinned upstream source commits (`loopzero-minio`, `loopzero-clone-runner`) and the chart, the build-cache steps and the lifecycle job use them instead of images that can no longer be pulled; the cache-save step no longer relies on bash-only syntax that fails in the new image. The upstream source is archived and unmaintained, so this is a bridge until the object store is replaced (#394)
- `task cleanroom:v2` now actually runs the cold-start chain: every spec used to skip unconditionally, so the task reported SUCCESS in milliseconds with no cluster destroyed or recreated; the destructive specs now run on explicit consent (`LOOPZERO_CLEANROOM_DESTROY=1`), which the task grants for the full-chain spec only (#393)
- `task validate:helmfile-templates` passes: Velero objects are validated against generated schemas instead of failing, the offline render no longer needs `LOOPZERO_DB_PASSWORD`, and the `dev` environment's missing loopzero-cloud values layer was added (#391)

- `task validate:manifests` now fails, naming the chart, when a chart fails to render or renders nothing; it used to pass over a broken render (Velero on every fresh clone), and it builds chart dependencies itself (#392)

- Offline manifest validation now checks loopzero.io objects against their current CRDs: six schemas (ClusterCredential, Environment, GitRepositoryBinding, PreviewEnvironment, Tenant, LoopZeroApplication) lacked fields and constraints added since (#389)

- `skill-script-paths` and `skill-suites` report a kit file they cannot read as "could not complete" (exit 5) instead of as a violation (exit 1) (principle_violations#256)

- `openbao-init-auth-mounts`, `loopzero-external-secrets-chart-sanity`, `loopzero-external-secrets-creation-policy` (chart missing), `render-schema-gen-sql --render` (pipeline could not run) and `route-auth-coverage` (no route enumerated) no longer print a `FAIL` line over a run that exits 5; the report now matches the exit status (principle_violations#256)

- A quality gate whose check crashes now exits 5 ("could not complete") and names the panic, instead of exiting 2, which is outside the `loopzero-ops` exit table (principle_violations#256)

- The API, the tenant operator, the loopzero-api chart and new PlatformBootstrap resources now default the in-cluster Gitea address to the loopzero-system namespace the platform installs Gitea into, instead of a `gitea` namespace that exists in no environment; existing PlatformBootstrap resources keep their stored address (#354)

- `task k3d:heal` re-bootstraps a missing or disconnected cell through `bootstrap-cell-cc.sh` instead of rewriting its kubeconfig by hand, which pointed cell-0 at the core cluster and gave cell-1 an identity that could not deploy (principle_violations#243)

- The drill environment renders its API, operator and build-template configuration from Helmfile values instead of patching the running objects after each sync, and its platform-operator overlay passes the chart schema again (principle_violations#234)

- The tenant and platform operators and the API are told where the platform installs Gitea (`loopzero-system`) in every environment, including prod, instead of a `gitea` namespace no environment uses (principle_violations#234)

- Connecting a GitHub repository now refuses a `loopzero.yaml` that declares no apps, the same rule every push deploy applies, so a repository can no longer be linked and then build nothing on each push; the missing-file message no longer points at the removed `loopzero init` command (principle_violations#141)

- The admin operations to evict tenants, pin a tenant to a cell and inspect a release now see every team's data again: eviction no longer matches nothing and deletes nothing in the database while tearing the cluster side down, the pin finds the tenant and counts the target cell correctly, and inspection finds releases of any team (#386)

- Background work that crosses tenants — creating an account through the platform bootstrap and recording deploy completion or failure events — no longer fails with a database permission error on installations whose database was built from the migrations (#385)

- The per-cell concurrent build limit counts every team's builds on the cell again (#386)

- Signing in no longer answers "No team associated with this account" for every user on the isolated database role, and members of several teams can pick one (#386)

- Push-to-deploy, pull-request previews and secrets delivered to running services work on the isolated database role (#384)

- Deploys finish, activate on sync and report their GitHub commit status, and every change is recorded in the audit log, when the platform runs on the isolated database role (#384)

- Every authenticated request now reads and writes its own team's data once the isolated database role is in use; before, lists came back empty and changes were refused without an error (#384)

- The helm-topology-index gate no longer lists a deleted chart as undeclared when only its downloaded dependencies (the gitignored charts/ folder) remain on disk, so the index is the same on a fresh clone and on a working machine (design_pattern_findings#30)

- Deploying to a team that was deleted and recreated under the same name no longer fails because its deployment repository was left archived (principle_violations#98)

- A deployed app's status URL and route health checks now use the same hostname the platform routes traffic to, instead of a shorter one no route matched; existing apps move to the routed hostname on their next reconcile (principle_violations#231)

- `POST /internal/bootstrap` provisions tenants again: it creates the owner's account and places the tenant in a cell, and refuses a tenant slug another identity owns with `409 TENANT_SLUG_TAKEN` instead of adding the caller to that tenant (principle_violations#58, #383)

- Plan limits, the per-account project cap, the cost cap and the plan shown by billing and scale now use the team's real subscription; they were reading every team as Starter (principle_violations#215, #382)

- `task k3d:heal` no longer rewrites loopzero-api's build credential with a 24-hour, cluster-admin token that expired and broke deploys; it uses `loopzero-ops seed cluster-kubeconfigs` and exits non-zero when that fails (principle_violations#236)

- Provisioning the Gitea or ArgoCD token no longer erases the other token, or the Cloudflare token, from the `loopzero-api-tokens` Secret; each writes only its own key (principle_violations#236)

- The drill JWT seed (`drill-mint-jwt.sh`) and the E2E database seed no longer fail with `null value in column "account_id"` on databases migrated past the account migrations (principle_violations#236)

- On the multi-cluster local topologies (dev-public, standalone-public, standalone-multi), cell log shippers now push to the build cluster's published Loki port, so workload logs from the cells reach Loki; they pushed to a Service the cells do not have or to a stale container IP (principle_violations#67)

- The published `loopzero-cloud` chart mounts a writable `/tmp`, so data exports no longer fail on its read-only root filesystem (design_pattern_findings#29)

- The platform operator's `loopzero-system` and ArgoCD Roles now bind the chart's ServiceAccount; under any release name other than the chart's they bound a ServiceAccount that does not exist (principle_violations#149, principle_violations#150)

- The app operator can now read ClusterCredentials, so a placed tenant's application reports Healthy and its TLS certificate is checked in the tenant's cell instead of the lookup being forbidden (principle_violations#149, principle_violations#150)

- loopzero-ops quality acyclic-graph no longer stops on files inside directories the Go toolchain never compiles (names starting with . or _), such as an installed editor kit

- loopzero-ops quality gates, the gate list and loopzero-ops leak exit 5 (could not complete) instead of 0 when their report could not be written, for example to a closed pipe; a failing command keeps its own status

- Rotating a secret the tenant operator reads through another component's path (the Gitea token, the MinIO keys) refreshes the operator's copy and restarts the operator again, instead of restarting only the API and leaving the operator on the old value (principle_violations#237)

- loopzero-ops quality billing-layers and routes-acyclic recognise the cost gate's new location and the shared plan-tier policy package instead of failing on them

- loopzero-ops quality error-vocabulary checks every user-facing error message again, including messages built with an error constructor before being written; 37 messages had left its scan, and error codes are no longer counted as messages

- Seeds that restart the Promtail DaemonSet, convert the Loki Service to NodePort or create their namespace no longer skip those steps silently when given a non-default Kubernetes client (principle_violations#60, principle_violations#88)

- `loopzero-ops seed` no longer looks for `dev-credentials.json` under a relative path when the home directory cannot be resolved; it asks for `LOOPZERO_DEV_CREDENTIALS` instead (principle_violations#62)

- A quality gate that cannot read its input now reports that it could not complete (exit 5) instead of reporting a violation (principle_violations#75)

- `loopzero-ops leak ports --json` adds English field names beside the existing ones, which are kept for compatibility (principle_violations#50)

- Seeds no longer report PASS after a rollout that did not settle, a namespace that could not be created, or a token or secret they failed to read; the Stripe API client now times out after 30s (principle_violations#65)

- The `tenant-fixture` seed refuses an unknown `LOOPZERO_PLAN_TIER` instead of silently seeding the starter plan (principle_violations#56)

- `loopzero-ops pulumi archive` fails closed: a stack whose resources could not be counted, or a directory it could not list, holds the archive instead of being reported as empty, and plaintext secret hits need an explicit `--accept-plaintext-hits` (principle_violations#52)

- The Stripe seeds and the webhook-endpoint seed refuse a placeholder or wrongly prefixed Stripe key instead of writing it into the cluster (principle_violations#54, principle_violations#55)

- Cancelled or timed-out reconciles no longer trip the ArgoCD circuit breaker and pause tenant deploy setup (principle_violations#106)

- A transient MinIO error no longer rotates a tenant's build storage credentials while builds are running (principle_violations#109)

- Connecting a project for a Pro or Team account no longer fails with a platform-degraded error: tenant provisioning now accepts the pro and team plans (principle_violations#85)

- A ClusterCredential no longer reports its ArgoCD cluster Secret out of sync after losing a routine write conflict (principle_violations#83 follow-up)

- The app operator now reports failed data-plane readiness writes and readiness samples whose environment has no stored target, instead of logging and continuing silently (principle_violations#68)

- The MisplacedTenantDetected alert can fire: the tenant operator now scans for Tenants outside loopzero-system and publishes loopzero_misplaced_tenant_total, and loopzero_tenant_cb_state reflects each circuit breaker's state (principle_violations#72)

- A PreviewEnvironment's status.url now shows the same public URL the dashboard and API report, instead of an operator-built host that did not route; PreviewEnvironment gains the optional spec.publicURL the API fills in (principle_violations#74)

- A ClusterCredential whose ArgoCD cluster Secret cannot be written now reports ArgoCDSecretSynced=False and is not Ready, instead of looking healthy while deployments to that cell cannot sync (principle_violations#100)

- Deleting a PlatformBootstrap now removes the loopzero-platform-tokens Secret it created, and a failed bootstrap records the failure reason in its BootstrapComplete condition (principle_violations#80, principle_violations#81)

- Ready/Reconciling/Stalled conditions are written in the same status update as the conditions they summarise, so they are no longer stale for a whole requeue interval after a conflict (principle_violations#61)

- LoopZeroApplication and ExposedRoute phases only move along their declared lifecycle transitions; a route that stops answering now reports Degraded instead of dropping back to Serving (principle_violations#64, principle_violations#66)

- Preview environments are provisioned in the tenant's cell (namespace and every isolation object together), matching where their deployment is synced; the preview-operator chart grants the reads this needs (principle_violations#76)

- Tenant PriorityClasses and Harbor pull secrets are written to the tenant's cell instead of always to cell-0, ending the endless pull-robot re-creation for tenants on other cells (principle_violations#78)

- Environment namespaces, RBAC, NetworkPolicies and quotas are created only in the tenant's own cell; an unresolvable cell now reports RuntimeClusterUnresolved and retries instead of silently writing to cell-0, and deletion no longer releases the finalizer when the namespace lookup fails (principle_violations#59)

- Operators pick up a rotated cell kubeconfig or ServiceAccount token without a restart (principle_violations#107)

- The tenant operator no longer deletes every live preview Application of a tenant when listing its PreviewEnvironments fails transiently; the step fails and retries instead (principle_violations#57)

- Source upload failures are no longer mislabelled as network or permission problems when an unrelated number or word in the error happened to match (principle_violations#301)

- Custom domain setup no longer risks duplicate DNS records after a slow Cloudflare response, and conflict detection now sees every record in large zones (principle_violations#293)

- Build and runtime log lines written within the same second are now shown in the order they were produced (principle_violations#295)

- Usage metering recovers on its own after a region credential is rotated, instead of failing until the controller restarts (principle_violations#291)

- The deploy timeline now reports a temporary server problem as an error instead of "deploy not found" (principle_violations#288)

- The deploy timeline now shows a release whose sync, mirror or rollback failed as failed or degraded instead of "in progress" forever (principle_violations#286)

- Image-signing latency metrics no longer report fabricated zero-second samples, so the signing latency alert reflects real measurements only (principle_violations#285)

- Pull request previews and GitHub app installations no longer fail silently when the account lookup or save fails; in-flight webhook processing stops cleanly on shutdown (principle_violations#280)

- Setting or deleting a secret for an account hosted on a region this API cannot reach now reports the sync as failed instead of silently writing it to the wrong cluster (principle_violations#46)

- A deploy with an app or account name that cannot form valid resource names now fails with an error instead of crashing the request (principle_violations#44)

- GitHub commit statuses and deployment-sync logins no longer fail when a description or password contains control characters (principle_violations#282)

- The commit status on GitHub now links the deployed app's real URL instead of a guessed "api" host (principle_violations#279)

- Deploying the same commit twice at once (for example a push and a pull request preview) no longer risks one deploy uploading or deleting the other's source (principle_violations#278)

- The metering freshness signal now keeps growing when usage could not be measured (database unreachable, every tenant failed), so billing gaps can be alerted on (principle_violations#290)

- Database connection pool metrics (acquire totals, saturation count, acquire wait) now report real values; they previously grew as a running sum of totals, making the related alerts meaningless (principle_violations#284)

- An expired credential for the deployment sync service is now refreshed whichever status check first sees it, instead of only after a sync attempt (principle_violations#276)

- The build timeline and build logs now group every build step into its real phase (clone, install, build, sign, deliver) instead of showing most steps as "other" (principle_violations#289)

- In projects with several services, each service's release now records that service's own image digest instead of possibly another service's (principle_violations#302)

- Source uploads and signed download links now work for object names containing spaces or non-ASCII characters (principle_violations#8)

- Services deployed without progressive delivery now get the same graceful-shutdown drain as canary deploys, so in-flight connections are no longer cut during a rollout (principle_violations#41)

- Deleting a project now fails when the platform cannot reach the deployment repository, instead of reporting success while the service keeps running (principle_violations#2)

- Evicting a tenant no longer deletes resources of other tenants whose ID starts with the same characters, and an eviction that could not delete every resource now fails instead of reporting success (principle_violations#45)

- Only one API replica runs the background loops at a time, and a replica that loses the lease stops them (principle_violations#202)

- A scaling configuration is refused for an environment name that can never become a valid environment (leading or trailing hyphen) (principle_violations#201)

- A duplicate-name conflict is reported the same way on every deploy path (principle_violations#193)

- Evicting a team either completes or changes nothing; a failure part-way no longer leaves a half-deleted team (principle_violations#196)

- Moving a team to another cell cannot race a concurrent move or a new-team placement past the cell's capacity (principle_violations#195)

- Build cleanup keeps each team's own recent builds; two teams with the same project and environment names no longer evict each other's history (principle_violations#194)

- The API refuses to start when replay protection, quota enforcement or team controls are configured but unreachable, instead of running with them silently off (principle_violations#199)

- A failed GitHub push or installation event is reported as a failed delivery instead of being silently acknowledged (principle_violations#197, principle_violations#198)

- Build status and build listings report a database failure instead of showing a build with no apps (principle_violations#208)

- Preview environments rebuilt from an earlier build keep the app's runtime, path, build and start commands, instead of failing to sync (principle_violations#183)

- Compute usage is metered for every environment of a team again; namespaces were being skipped, under-counting usage (principle_violations#181)

- A secret stored encrypted is never returned or synced as its ciphertext when the encryption backend is unavailable; the request fails with a backend-unavailable error instead (principle_violations#180)

- The per-Account project limit is now enforced across all of an account's teams when a deploy creates a new project; previously each team could create up to the limit (principle_violations#179)

- The per-environment last-deploy summary no longer fails for an environment whose active release has no recorded commit (principle_violations#187)

- Creating a preview on an installation without a build orchestrator returns "preview service not available" instead of failing with an internal error (principle_violations#185)

- Deleting a project no longer cancels archived releases, and now also cancels rolled-back ones, matching the release lifecycle (principle_violations#190)

- Deploy webhooks (deploy.failed, deploy.succeeded) now fire whichever process runs the background loops, and the controller runs the same audit-log retention, build cleanup and custom-domain loops as the API (principle_violations#182)

- Pinning a team to a cell that is full now answers 409 "cell at capacity" instead of an internal error (principle_violations#26)

- Opening or re-pushing a pull request now records its preview under the same lock as the preview build, so concurrent webhooks for one pull request can no longer race (principle_violations#33)

- Environment provisioning and secret re-sync no longer treat unrelated errors as "already exists" or "namespace terminating" based on their wording; closing a pull request no longer hides a preview lookup failure (principle_violations#35)

- A failed deploy sync caused by a network error (such as a DNS lookup failure) now fails the release immediately instead of leaving it pending until it times out (principle_violations#35)

- A misconfigured environment provisioner, secret re-sync or scaling resolver now fails loudly at startup or on use instead of silently doing nothing (principle_violations#36)

- Every build success and failure path now records its outcome the same way, so no path can skip the failure event or leave a build half-finalized (dp#11)

- Custom domain status changes all follow the domain lifecycle rules, and concurrent health checks can no longer overwrite each other's status (principle_violations#18)

- Deploy activation identifies a synced application by its labels only, so an application whose name cannot be parsed is reported instead of attributed to the wrong team (principle_violations#15)

- Refused cell pins (unknown cell, cell at capacity) now return a client error instead of an internal error (principle_violations#26)

- Pinning a team to a cell is now all-or-nothing: a failure applying the pin reverts it and reports an actionable error instead of claiming success (principle_violations#25)

- Every user-facing app URL (deploy result and rollback) is now composed the same way, including the public domain (principle_violations#19)

- Rolling back to a release that was removed mid-rollback now fails with a clear "release not found" error instead of crashing (principle_violations#22)

- Deleting a project now prunes and syncs the project's own deploy application instead of a mis-named one (principle_violations#14)

- Bulk secret uploads and scale requests are refused with 503 when the account's plan cannot be read, instead of being checked against an unknown limit.

- The API no longer rejects every write with 503 MAINTENANCE_MODE when installed with the chart's default LOOPZERO_MAINTENANCE_MODE="false"; "false", "0", "off" and "no" now mean maintenance is off

- GET /api/v1/billing shows the plan that limits are actually enforced against (a canceled subscription no longer shows as its old plan), and answers 503 PLATFORM_DEGRADED instead of 500 when the plan cannot be read

- POST /api/v1/environments answers 409 ENV_ALREADY_EXISTS when the environment already exists in the project (it answered 201), and no longer reports unrelated failures as conflicts

- POST /api/v1/admin/tenants/evict returns the job id the eviction actually ran under, and no longer echoes internal errors when tenant matching fails

- GET /api/v1/builds/{id}/logs answers 503 LOGS_UNAVAILABLE when logs cannot be read right now, instead of an empty list that looked like the logs were gone

- `loopzero domain dns` works: GET /api/v1/domains/{domain}/dns-records is now served (it answered 404), and a server-side failure answers 500 instead of "domain not found"

- API request logs now include the trace_id and span_id of the request, so a log line can be joined to its trace

- Rate-limited responses (429) now carry Retry-After as whole seconds computed from the actual limit window, instead of values like "45.3s" or a fixed 60

- Requests sent with an Idempotency-Key are refused with 413 when too large instead of being processed truncated, a failed (5xx) attempt is no longer replayed to retries, and a key reused on a different endpoint is rejected

- POST /api/v1/builds answers 400 (not 500) for an invalid app name or path, and environment lookups that match several projects answer 400

- POST /api/v1/builds validates app names and paths before creating a new environment, so a rejected deploy no longer provisions one

- Scaling a project (POST /api/v1/projects/{name}/scale) is now recorded in the audit log as project.scaled instead of project.created

- GET /api/v1/projects/{name}/signals/stream now delivers status signals, and only those of the environment requested with ?env=

- Cross-origin PATCH requests (changing a team member's role) now pass the CORS preflight

- POST /api/v1/domains and POST /api/v1/projects/{project}/previews no longer count each request twice against the rate limit

- POST /api/v1/secrets/bulk now enforces the plan's per-environment secret limit and answers 402 PLAN_LIMIT_EXCEEDED when an upload would exceed it

- Creating, updating and deleting secrets now records SECRET_CREATED / SECRET_UPDATED / SECRET_DELETED entries in the team audit log

- POST /api/v1/secrets/bulk now serializes with deploys per environment, so a deploy never captures a half-applied bulk upload; a busy environment fails only its own rows

- POST /api/v1/source/upload now actually rejects a multipart body whose first field is not services_json (400 MULTIPART_FIELD_ORDER), validating services.json before reading the bundle

- `no-migrate-force` now fails on a file it cannot read or a line too long to scan, instead of skipping it (principle_violations#257)

- `silent-surface` no longer counts calls on repositories or responses as route registrations (principle_violations#273)

- `transit-coverage` now parses the whole secret-store package, so a raw encrypt/decrypt call hidden after a brace in a string, or moved into another store file, is caught (principle_violations#272)

- The openbao-init chart no longer declares the `k8s-cell-0` auth mount twice, and `openbao-init-auth-mounts` reads the mounts from the chart and refuses duplicates (principle_violations#268)

- `sqlc-tx-prop` now checks the database stores, where a pool-bound query inside a transaction can actually occur; it previously scanned code that can never import the generated queries and passed vacuously (principle_violations#267)

- `worker-csp` now fails when the worker sets no Content-Security-Policy or no script policy at all (principle_violations#266)

- `scheduled-image` now reports an image expression it cannot resolve instead of treating it as a third-party image (principle_violations#265)

- `publish-hygiene` no longer drops the findings of a file that contains a very long line (principle_violations#264)

- Ten quality gates (including `orphan-alerts`, `mock-budget`, `no-shell-wrap`, `security-context`, `prod-image-digests`, `sqlc-sync`) now fail when they cannot read a file or scanned nothing, instead of passing (principle_violations#263)

- `ory-kratos-public-urls` now fails when an environment does not render, instead of reporting SKIP (principle_violations#262)

- `test-deletion`, `no-new-bash` and `quarantine-protect` now fail when the base ref or diff range cannot be read, instead of passing over a comparison they never made (principle_violations#261)

- Four quality-gate tests that checked the real repository had been skipping on every run; they now run and fail when the repository root cannot be found (principle_violations#249)

- The `no-legacy-sa-token-secret`, `no-pulumi-inline-secrets` and `no-aes-remaining` gates now fail on a file they cannot read instead of passing with a warning (principle_violations#248)

- The `trivy-scan` quality gate now fails when Trivy is missing or cannot complete a scan, instead of reporting SKIP and exiting 0 over an unscanned tree (principle_violations#247)

- Resource-name composers (namespaces, repositories, application and secret names) name the missing field when an input is empty, e.g. "namespace: tenant slug must not be empty", instead of a generic "argument must not be empty".

- advisory-lock-scope, correlation-header and crd-semantic-diff now fail when they find nothing to scan (a missing source tree, or a --crd filter that matches no CRD) instead of reporting PASS, and print how many files they scanned

- dev-public-oidc-redirect-syntax now reports the 10 assertions it evaluates; it advertised 9

- coverage-baseline no longer drops coverage for files whose profile path contains a drive letter

- ldflag-symbols now fails when a -X target has the right name but is not a string variable, and cli-exit-codes no longer skips a CLI checkout located under a __tests__ directory

- helm-overlap-parity orders pre-release chart versions per semver (rc.10 after rc.2)

- The cosign and service-auth deadline ratchets no longer count a marker date as a day older in the evening in negative UTC offsets

- k6-load-rigor validates the L5 manifest YAML in-process and no longer passes when python3 is missing or fails when PyYAML is missing

- helm-overlap-parity no longer passes on a truncated render when helm prints warnings or a rendered document fails to parse

- lint-coverage no longer records a golangci-lint run that crashed as a module with zero findings

- Six quality gates (acyclic-graph, alert-runbooks, billing-layers, chart-pairs, drill-outputs-consumers, cost-series-producers) now fail when a file in scope cannot be read or parsed instead of silently skipping it

- ecosystem-validators, clusterimagepolicy-mode and docs-contract-refs no longer change their verdict depending on whether the gitignored .claude kit is installed on the machine

- divergence-matrix reads the local-vs-prod matrix from docs/operations.md and runs in quality:gates instead of failing on every clone

- billing-layers no longer fails on every fresh clone: open debts are read from the versioned registry instead of the unversioned BACKLOG.md

- contract-consumers now scans the dashboard and CLI sibling checkouts for readers of a dropped JSON field, reports PARTIAL when one is absent, and fails when git grep errors instead of passing

- decisions-deletion now guards docs/decisions.md and docs/runbooks.md and fails when git cannot resolve the base or head ref instead of reporting a clean result

- coverage-diff now fails when the touched-lines file is missing or unreadable instead of reporting an empty-diff PASS

- helm-diff-structural now fails when it cannot compute the diff instead of silently skipping the security-context downgrade checks

- Secret backups written by the build-cluster and runtime-cluster secret generators can now be restored with `kubectl apply`; they used to keep server fields that made the apply fail once the Secret had changed.

- Drill cells' credentials now carry the `loopzero.io/cell` label the multi-cell runbook selects on.

- `LOOPZERO_HELMFILE_ENV=dev-public task setup` (and standalone-public) now installs the build and cell clusters; those environments were unknown to the build and cell helmfiles, which stopped the setup with exit 3.

- A fresh local setup now installs the cell's image admission policy in the environment's configured mode (warn locally) instead of silently switching it to enforce.

- The published loopzero-cloud chart's ServiceMonitor now targets the port the Service actually exposes (`http`) when enabled.

- Setting `serviceAccount.automountServiceAccountToken: false` on the published operator and API charts now takes effect; it was silently forced to true.

- The published admission-policies chart no longer lets the tenant-namespace policy block the platform's own controllers, which could leave a Tenant impossible to delete; it also gains the image-digest warn-rate alert the bootstrap chart already had.

- KEDA and the KEDA HTTP add-on on workload cells now run with their configured resource limits, non-root user and interceptor replica bounds; dev and prod cells get two KEDA replicas with disruption budgets. The values had been nested under a key the installed charts never read.

- Gitea HA (dev/prod) now actually applies its Redis global lock, LFS server and console logging, and Tempo now keeps traces for 7 days with its resource limits and hardened container security context — both values files declared their main key twice and Helm silently dropped the first block.

- Secret rotation now refreshes exactly the ExternalSecrets that read the rotated path, including a key another binary reads through an override: rotating the Gitea token refreshes and restarts both the API and the tenant operator, which read the same path.

- The drill cost watchdog and teardown validator now fail when DigitalOcean cannot be queried, instead of reporting that no drill resources are left, and the watchdog runs the validator again.

- The drill bootstrap creates both cells again and, when clearing a stale leader lock, no longer terminates database sessions holding deploy locks.

- The local cluster heal now repairs cell-0 and cell-1 under their current ids (it previously targeted the wrong cell and an id the bootstrap refuses), and the infrastructure check reports each cell once.

- The e2e seed no longer strips environments added by earlier journeys when their list cannot be read, keeps each environment's project, and waits for the namespaces the platform actually creates.

- The Harbor post-install job no longer treats a truncated or non-200 health response as a health report.

- The registry mirror tool now fails when it cannot list a repository's tags, instead of reporting success for a partial mirror.

- Secret-store responses that fail to read are reported as errors instead of being parsed as empty.

- The circuit breaker lets a single trial request through while recovering, instead of letting every waiting request hit a dependency that may still be down.

- Build submission failures now return 500 with their own error code instead of an unmapped status.

- Validation errors for an invalid app name or path, an environment name shared by several projects, and scale-to-zero where it is unavailable now return 400, and an environment that does not become ready in time returns 504, instead of 500.

- A project's status now reflects every release state (including rolling back, rolled back and superseded) instead of falling back to a generic state.

- Legacy "growth" subscriptions get Pro limits instead of being denied everything, and an unrecognised plan is reported rather than downgraded to Starter.

- Plan limits (projects, builds per month, permanent environments, seats) now refuse the operation when usage or the plan cannot be read, instead of silently allowing it or treating the account as Starter.

- The production migration fallback no longer records a failed or partial migration as applied: it stops at the first failing file, leaves the schema marked dirty, and refuses to run over a dirty schema.

- The services-acyclic quality gate governs the shared deploycontracts package at its new home, api/internal/deploycontracts, and refuses to run when its own allow-list permits an import cycle or names an undeclared context, instead of passing the cycle it exists to forbid.

- The DR drill declares each cell once (cell-0, cell-1); it declared cell-0 twice after the cell renumbering.

- .github/branch-protection-config.yml requires the CI gate check that ci.yml actually reports instead of 13 checks from deleted workflows.

- task pprof:operators takes OPERATOR=tenant|app|preview|platform and api:hotfix no longer restarts a deployment that no longer exists.

- task audit:security-context, task dev-public:patch-kratos and task validate:matrix run their current implementations instead of deleted scripts.

- task validate:helmfile-templates renders the current core, build and cell helmfiles instead of helmfiles that no longer exist, and shows render errors.

- task infra:install:monitoring-crds and task test:smoke now cover every cell cluster; cell-1 was skipped.

- task drill no longer aborts at Phase 5 (cell bootstrap) and leaves the paid drill stack running; it bootstraps cells 0 and 1.

- Three more tests that had stopped matching the repository. Two read documents the
  consolidation moved, and now read history through a shared helper that tries disk first
  and fails loudly when neither answers. The third asserted two operator alerts that were
  retired on purpose in September; it asserts their absence now, so a closed-window watcher
  cannot drift back without someone re-opening the reasoning that retired it.

- A second chart test read a rule file deleted from the worktree. Like the guard beside it,
  it reads git history when the document is not on disk — the assertion is about what the
  rule SAID, and history holds that exactly.

- Seven citations in versioned files that pointed at documents which no longer exist. Four
  were in production operator comments and three in the test that exists to prove such
  citations resolve — it checked the working tree, and the 2026-09-11 consolidation had
  taken two of its three subjects. It reads git history now, which is where a consolidated
  document actually goes. The guard that caught the operator comments ships instead of
  staying untracked.

- `cluster-rename-guard` reports on the rename again, in a second instead of six minutes.
  Its baseline was deleted with 1,380 other files and is restored to `infra/quality/`,
  where it is versioned; its pinned commit is translated rather than re-captured, because
  re-capturing would compare the new state with itself; the gate now tells a `git grep`
  that answers "not found" from a `git grep` that could not run, which is what made it
  read 554 MB of `.git` per absent occurrence; and it honours the `amendments` field the
  baseline has carried since August, which no code had ever read.

- The allowlist sunset contract is enforced again. `check-allowlist-sunsets` was a
  contract test for a Python script that exists in no clone and no installed kit, so it
  reported a missing program instead of a lapsed deadline — and two code-review exemptions
  passed their 2026-09-09 sunset unnoticed. The check runs in Go now, reads the allowlist
  directly, and warns on the last day instead of blocking it. The two expired entries are
  removed, and the work they deferred is tracked at #368.

- The `clusterimagepolicy-mode` gate can be satisfied again. It demanded a recorded
  sign-off before admission control may reject unsigned images, and searched three
  directories that do not exist — so no action could pass it, while the remedy it printed
  named the first of the three. It reads `docs/decisions.md` first now, and the deny-flip
  decision is recorded there with its scope: enforce in clusters we own, warn in the
  chart a self-hoster installs.

- `helm-topology-index --write` no longer replaces `docs/architecture.md`. It built the
  whole document — header, table, footer — and wrote it over whatever was there, which
  suited the dedicated file it used to own and destroyed the living document the
  2026-09-11 consolidation made its default. It splices between its markers now, and
  refuses an existing document that has none rather than overwriting it.

- The Helm topology index is back in `docs/architecture.md`, alongside the package usage
  matrix — the same consolidation deleted both sets of markers, and both gates had been
  failing against a section that no longer existed. Its generated block is in English now
  too. It indexes 43 charts and lists three under `infra/helm/` that no helmfile
  mentions: `k6-operator`, `sigstore-extras` and `loopzero-external-secrets`.

- The CLI exit-code contract is checked against the CLI again. Both subjects were declared
  absent — one because the tree moved to a sibling repository at M2, the other because
  that sibling was not checked out — and the sibling has since been cloned, so the gate
  now scans its 81 source files instead of recording why it could not.

- Three places where the secret-redaction pass replaced something that was not a secret.
  `tools/gen-service-auth-ed25519` stopped compiling because the replacement landed on a
  struct field access inside the test that proves keypair generation is random, and two
  `task` targets lost a Grafana credential without gaining a way to obtain one. The
  remaining nine occurrences are in comments and are tracked in #367.

- The package usage matrix is back in `docs/architecture.md`. The 2026-09-11
  consolidation deleted the document that carried its markers, so the gate had been
  failing against a section that no longer existed anywhere. The generated block is also
  in English now — it had been writing Portuguese prose into a versioned document on
  every run (#366 tracks two columns of it that count directories removed at M2/M4).

- Five test skips that reported an inability to measure as a pass. Four guards over
  tracked files now fail instead of skipping — an absent CLAUDE.md, an absent tracked
  manifest, and a ClusterRole finder returning zero all mean the harness is broken, not
  that there is nothing to check. The SHA-pin verification behind every pinned action
  now fails under CI on a shallow clone, where a silent skip reported an unverified
  supply chain as a clean one.
- Four known-debt skips named backlog ids that do not travel with a clone. They now cite
  GitHub issues (#361, #362, #363, #364), and their identifiers describe what they arm
  rather than which ticket filed them.

- The pre-push quality gates ask the convention check about what the push introduces,
  not about the last forty commits. Grading commits already on the remote made every
  push fail on violations no amend could reach, and the only remedy the arithmetic
  allowed — more commits — was the thing being refused. The standalone audit keeps the
  forty-commit window, where grading history is the question being asked.

- The records-tree gate named the root that `rules/records-location.md` retired on
  2026-09-09, so it began failing the moment the last file left the old path — reporting
  that it could not find the tree it governs, which is exactly what it should do when
  pointed at the right one.
- Two more citations survived the six-document consolidation only as names: the OpenBao
  transit cutover procedure, which the `loopzero-api` chart had stopped citing entirely, and
  the runbook needle that checked for it.

- The local development edge no longer hardcodes one machine's home directory. The dashboard
  root in `infra/local/Caddyfile` reads `{$LOOPZERO_DASHBOARD_DIST:../loopzero-cloud/dashboard/dist}`,
  so the file works from any checkout instead of exactly one, and the runbook naming that path
  was corrected in the same change.
- Four tests named documentation paths that the six-document consolidation retired. Three were
  repointed at where the content actually lives; the fourth is retired, because its subject left
  with the dated audit trail and there is nothing to repoint at.
- Thirteen test helpers located the repository root by looking for a file this repository
  deleted, and reported the search rather than the cause.
- The Tiltfile named the pre-rename organisation and a four-minor-versions-old release of the
  contracts module that `api/go.mod` and `pkg/go.mod` already require.

- The shell-script allowlist is versioned again, at `infra/quality/shell-scripts-allowlist.md`.
  It lived under `.claude/`, which is an installed dependency and is not tracked, so six
  quality gates read a file that existed on one machine and in no clone — four of them
  failed for every contributor and every CI run. The 768-line record was recovered from the
  commit before the one that untracked the tooling tree; the content is unchanged.
- A missing allowlist now means *no exemptions declared* rather than a fatal read error, in
  the two gates whose question is "may this be exempt?". A gate whose default exempts
  nothing cannot be weakened by losing its file; a file that is present and unreadable is a
  different claim and stays fatal.
- Thirteen test helpers located the repository root by looking for `ROADMAP.md`, a file this
  repository deleted. They use `go.work` — which defines the nine-module workspace and
  exists by construction.
- Seven documentation citations pointed at `pkg/quality/`, relocated at M9. Four were in
  sqlc-generated files and were fixed in the `.sql` sources so regeneration preserves them.
- A guard against stale `pkg/quality/` citations reported itself, because a guard for a token
  must spell the token. Its sibling exempted itself by hardcoded filename and that exemption
  did not grow when the second guard was written; both now key on the class.

- Domain routing was FATAL for every repository in this project. `rules/domain-routing.txt`
  carried no domain rows at all — only comments plus a stray `grep` command that had landed
  in the file — so `route_domain.py` exited `UNROUTED` for all 7 repos and no backlog item
  could have been assigned to anyone. The table is now derived and verified.

- A deploy stuck in release activation no longer creates a duplicate release each time the
  platform fails to read the release it already has. The read failure was being mistaken for
  "this build has no release yet", which is the one condition that legitimately creates one;
  a database blip during activation could therefore leave up to ten releases behind for a
  single deploy, with nothing recorded to explain them. The failure is now reported and the
  attempt retried on the next pass, and a deploy whose read keeps failing still ends as a
  clear failure on the same schedule as before (#B-069)
- A failed Cloudflare activation check on a custom domain is now reported instead of being
  discarded silently. Domain activation was unaffected either way — the check only speeds up
  detection, and the next pass re-reads the zone regardless — but a rate-limited or failing
  Cloudflare account produced no trace at any log level, leaving slow activations with no
  explanation (#B-069)

### Security

- A GitHub App installation is bound to a team only after GitHub confirms that the signed-in user can access it. `POST /api/v1/integrations/github/installations/claim` takes the code of the App's user authorization, asks GitHub which installations of the App that user can access, and binds those to the caller's team; it needs the admin role and writes an audit row. `GET /api/v1/integrations/github/installations/{id}/repositories` and `POST /api/v1/projects/{name}/connect` answer 403 for an installation that was not bound this way. A team that connected a repository before this release authorizes on GitHub once before it lists or connects another one; repositories already connected keep deploying on push
- All nine published images pass the Trivy gate again: they are built on Go 1.26.11 with a refreshed Alpine 3.23 base (`musl`, `zlib`), and carry `golang.org/x/net` 0.62.0, `github.com/go-jose/go-jose/v4` 4.1.6 and `github.com/klauspost/compress` 1.18.7. The SBOM scanner moves to Syft 1.57.2, which brings `containerd` 2.4.2.
- The Pulumi programs resolve `brace-expansion` 5.0.12 and `undici` 6.29.0, past two stack-exhaustion flaws in the first (CVE-2026-102276, CVE-2026-102278) and a denial of service through an unrequested WebSocket subprotocol in the second (CVE-2026-19534), published after the lockfiles were last resolved (#467).
- Images published to Amazon ECR — the registry production pulls from — are signed and verified there too. Only the GitHub Container Registry copy was signed, so nothing could prove where an ECR image came from. The signature is an OCI referrer, which the repositories' immutable tags and lifecycle rules leave alone (#461).
- The four infrastructure images — MinIO, the clone runner, the SBOM scanner and the image signer — are built from pinned upstream source commits on Go 1.26.6 and Alpine 3.23, with each vulnerable module raised to the first release that fixes it. Each now has zero fixable HIGH or CRITICAL findings (it carried up to 38), so all four pass the vulnerability gate and can be published (#441).
- The API and operator images are built on Go 1.26.6 and the API's runtime on Alpine 3.23, closing every fixable HIGH finding they carried — 53 in `loopzero-api` (Go standard library and OpenSSL) and 17 in each operator — and every image now passes the CRITICAL+HIGH vulnerability gate before it is published. The four infrastructure images do not pass it yet and stay at their last build (#441).
- A team can no longer list the repositories of a GitHub installation that belongs to another team (#386)

- The admission policies no longer admit images from a Harbor host: `registries.harborPrefix` and the Harbor image globs are removed, and the registries block now refuses unknown keys (design_pattern_findings#30)

- Harbor ran in every environment, prod included, with the vendor's default admin password, an in-cluster database and Redis, and an Ingress, because its values were nested under the wrong key; it is removed, and the admin credential must be treated as exposed wherever Harbor was reachable (design_pattern_findings#30, #381)

- The bootstrap `loopzero-api` no longer holds cluster-wide `secrets` delete or `pods/exec`: deleting Secrets is granted only in its own namespace, and patching or deleting ArgoCD Applications sits behind a value that is off for ArgoCD installs (design_pattern_findings#29)

- The platform operator no longer holds cluster-wide Secret access: it reads and updates Secrets only in `loopzero-system` and writes ArgoCD's Secrets only in `config.argocdNamespace`, each through a namespaced Role, and caches Secrets in those two namespaces alone (principle_violations#149, principle_violations#150)

- The preview operator no longer holds cluster-wide Secret read: it reads cell kubeconfig Secrets only in `loopzero-system`, through a namespaced Role, and caches Secrets in that namespace alone (principle_violations#149, principle_violations#150)

- The app operator no longer holds cluster-wide Secret read: it reads cell kubeconfig Secrets only in `loopzero-system`, through a namespaced Role, and caches Secrets in that namespace alone (principle_violations#149, principle_violations#150)

- The tenant operator no longer holds cluster-wide read/write on Secrets or ConfigMaps: it reads Secrets only in `loopzero-system`, through a namespaced Role, and caches Secrets in that namespace alone (principle_violations#149, principle_violations#150)

- The `github-webhook-fixture` seed no longer puts the webhook HMAC secret on the `gh` command line or in its error and status messages; the request body is sent on stdin (principle_violations#53)

- The API refuses to start in production when reserved-key protection for service environment variables is set to warn-only (principle_violations#300)

- Error messages from source uploads, build submission and the build timeline now hide the same internal infrastructure terms, including ones previously shown on some paths (principle_violations#10)

- The Git hosting token used for source pushes is no longer visible in process listings (principle_violations#294)

- A configured certificate authority for the deployment sync service that cannot be loaded now stops startup instead of silently disabling TLS verification (principle_violations#275)

- Image signing no longer falls back to a shared signing identity when the environment name is not recognised; the build fails instead (principle_violations#303)

- Python builds now stop when a dependency has a known vulnerability, or when the dependency scan cannot run, instead of passing silently (principle_violations#9)

- The auth-failure audit throttle no longer trusts X-Forwarded-For from clients that are not a trusted proxy, so a client cannot bypass the 100/min limit by rewriting the header

- Connecting a repository can no longer take over a GitHub App installation that belongs to another team

- GET /api/v1/admin/releases/{id}/inspect no longer accepts the proxy service secret; it requires the admin service secret like every other admin endpoint

- GET /api/v1/builds/{id}/attestation no longer returns another team's build signing data; builds you do not own answer 404, and a server-side failure answers 500 instead of 'build not found'

- cluster-role-no-secrets-star no longer treats a chart-wide `if .Values.rbac.create` wrapper as a cutover guard; it now reports the cluster-wide secrets grants in the operator charts and fails when a ClusterRole template cannot be read

- The bootstrap loopzero-api role no longer grants every verb (including deletecollection) on the platform's own resources; it grants the same explicit verbs as the published chart.

- The tenant eviction tool no longer places the database password in a pod spec, rejects tenant patterns that are not a tenant-id prefix, and fails when the database cleanup fails.

- The cosign cutover emergency override is refused when its audit record cannot be written, and the override reason can no longer alter the audit SQL.

- Credentials the legacy Pulumi stack reads from LOOPZERO_* environment variables are now stored encrypted in stack state, like values set with pulumi config set --secret.

- Workflow permissions are declared per job rather than repository-wide. `packages: write`
  and `id-token: write` were granted to every job in the release workflow, including one
  that only reads the repository.
- The release workflow names the four secrets it passes to the workflow it calls, instead
  of `secrets: inherit`. A secret added later is no longer forwarded by omission.
- `persist-credentials: false` on all nine checkouts: the credential no longer stays in
  `.git/config` on the runner where later third-party steps can read it.
- A branch name is no longer interpolated into a shell command in the quality-gate step.
  On a fork pull request the branch name is chosen by the contributor.

### Known regressions

- **The consolidation broke the 82 inbound `docs/*.md` references that still resolved.** Of the
  154 distinct `docs/*.md` paths cited from code, configuration and ADR bodies, 72 were already
  dangling before the cut; all 154 dangle now. No content was lost — every target is at
  `git show 4f728eb7a:<path>` — but a reader following a source comment no longer lands on a
  file. Repointing them means editing hundreds of comments across the tree, which is a separate
  change.
- Links *between* the six consolidated documents all resolve; the regression is inbound only.

