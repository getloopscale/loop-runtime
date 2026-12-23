# Tiltfile — LoopRuntime local development loop
# Builds and deploys API server + TenantController into the k3d mgmt cluster.
# Prerequisites: k3d clusters + Helm dependencies must be running (task setup).
#
# Ownership Model:
# - `task setup` owns infrastructure lifecycle (clusters, Helm charts, CRDs, tokens)
# - `tilt up` owns application lifecycle (API server, TenantController, migrations, dev seed)
# - `tilt down` does NOT affect infrastructure — PostgreSQL, Gitea and the AWS emulator survive
# - To destroy everything: `task clean:all`

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
load("ext://namespace", "namespace_create")

# Ensure loop-runtime-system namespace exists
namespace_create("loop-runtime-system")

# The dev loop runs against the core cluster. `allow_k8s_contexts` alone never stopped
# a wrong one — every k3d-* context already counts as local — and Tilt deploys into the
# CURRENT context: left on k3d-loop-runtime-secrets, it put the platform into the secrets
# cluster (#402). Pin it with `tilt up --context k3d-loop-runtime-core`.
allow_k8s_contexts("k3d-loop-runtime-core")
if k8s_context() != "k3d-loop-runtime-core":
    fail("Tilt must run against k3d-loop-runtime-core, not %s — start it with: tilt up --context k3d-loop-runtime-core" % k8s_context())

# ---------------------------------------------------------------------------
# gomod_token — required by api/Dockerfile to fetch private loop-runtime-contracts
# module (M5 decomposition, 2026-06-19). Without this, loop-runtime-api build fails
# with `could not read Username for 'https://github.com'`. Canonical SoT:
# `~/.loop-runtime/gomod-token.txt` mode 0600 (sibling of admin-cli-client-secret.txt
# + cleanroom-unseal.json). Fail-fast pre-flight so operator gets a clear
# error BEFORE Tilt spends ~2min on a build that will fail at step 8/11.
# ---------------------------------------------------------------------------
GOMOD_TOKEN_PATH = os.getenv("HOME") + "/.loop-runtime/gomod-token.txt"
if not os.path.exists(GOMOD_TOKEN_PATH):
    fail(
        "missing " + GOMOD_TOKEN_PATH + " — required for loop-runtime-api build " +
        "(private loop-runtime-contracts module). Generate a GitHub PAT with " +
        "`Contents: read` on getloopscale/contracts and save it: " +
        "`echo \"ghp_xxx\" > " + GOMOD_TOKEN_PATH + " && chmod 600 " +
        GOMOD_TOKEN_PATH + "`"
    )

# ---------------------------------------------------------------------------
# Helm dependencies (PostgreSQL, Gitea)
# ---------------------------------------------------------------------------
# These are installed via `task infra:install:core` during `task setup`.
# Tilt observes them as existing resources for dependency ordering.
# They are NOT managed by Tilt — `tilt down` will NOT uninstall them.
# This prevents accidental data loss when stopping the dev loop.

# Probe existing Helm releases so Tilt can track readiness without managing lifecycle.
local_resource(
    "postgresql",
    cmd="kubectl --context k3d-loop-runtime-core -n loop-runtime-system rollout status statefulset/postgresql --timeout=60s",
    resource_deps=[],
    labels=["infra"],
)

local_resource(
    "gitea",
    cmd="kubectl --context k3d-loop-runtime-core -n loop-runtime-system rollout status deployment/gitea --timeout=60s",
    resource_deps=["postgresql"],
    labels=["infra"],
)

# Object storage is the S3 of the AWS emulator on the host (`task emulator:up`), not a
# release in the cluster: the platform runs no object store of its own. Its endpoint and
# keys come from .env.s3, which that task writes.
def _object_store_env():
    path = ".env.s3"
    if not os.path.exists(path):
        fail("No .env.s3: run `task emulator:up` first. Local development keeps its objects in the S3 of the AWS emulator.")
    env = {}
    for line in str(read_file(path)).splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, value = line.split("=", 1)
        env[key] = value
    for key in ["LOOP_RUNTIME_S3_ENDPOINT", "LOOP_RUNTIME_S3_ACCESS_KEY", "LOOP_RUNTIME_S3_SECRET_KEY"]:
        if not env.get(key):
            fail(".env.s3 has no " + key + ": run `task emulator:up` again.")
    return env

OBJECT_STORE_ENV = _object_store_env()

# ---------------------------------------------------------------------------
# PodDisruptionBudgets — protect stateful services during node drain
# ---------------------------------------------------------------------------
k8s_yaml([
    "infra/helm/postgresql/templates/pdb.yaml",
    "infra/helm/gitea/templates/pdb.yaml",
    "infra/helm/argocd/templates/pdb.yaml",
])
k8s_resource(
    objects=[
        "postgresql:poddisruptionbudget",
        "gitea:poddisruptionbudget",
        "argocd-server:poddisruptionbudget",
    ],
    new_name="pdbs",
    resource_deps=["postgresql", "gitea"],
)

# ---------------------------------------------------------------------------
# CRDs — must be applied before the operator starts
# ---------------------------------------------------------------------------
k8s_yaml(listdir("operators/config/crd/bases/"))
# 2026-05-13: appsecrets + reconciliationreports CRDs deleted (orphan CRD cleanup,
# §6.B.2 + §6.B.3 per decisions/2026-05-13-orphan-crd-deletion.md). Tiltfile drift
# fixed here — `tilt ci` was failing with "No object identified by the fragment
# appsecrets.runtime.getloopscale.com:customresourcedefinition could be found" during cleanroom
# Phase 4. Now lists only the 8 wired CRDs.
k8s_resource(
    objects=[
        "clustercredentials.runtime.getloopscale.com:customresourcedefinition",
        "environments.runtime.getloopscale.com:customresourcedefinition",
        "exposedroutes.runtime.getloopscale.com:customresourcedefinition",
        "gitrepositorybindings.runtime.getloopscale.com:customresourcedefinition",
        "platformbootstraps.runtime.getloopscale.com:customresourcedefinition",
        "previewenvironments.runtime.getloopscale.com:customresourcedefinition",
        "tenants.runtime.getloopscale.com:customresourcedefinition",
        "loopruntimeapplications.runtime.getloopscale.com:customresourcedefinition",
    ],
    new_name="crds",
    resource_deps=[],
)

# ---------------------------------------------------------------------------
# Database migrations — run before API starts
# ---------------------------------------------------------------------------
# Schema bootstrap: still uses psql loop because loop-runtime-api pod (canonical
# golang-migrate path) is not up yet at this stage. golang-migrate is
# applied AFTER the API is up via `task k3d:heal` H17 (which calls
# infra/scripts/run-migrations.sh) — that backfills schema_migrations
# with the highest version, registering the schema as fully applied.
# See dogfood-2026-05-08-fixes T1.2/T1.3 (ADR D1).
# Plan T3.1 (2026-05-14, F-01 fix): dedicated long-lived port-forward
# for PostgreSQL. Previously db-migrate wrapped kubectl port-forward in
# `trap "kill"` which terminated the PF after migrations completed; edge
# tests (~50min later) found port 15432 dead. By extracting the PF as a
# Tilt local_resource with `serve_cmd`, it stays up for the entire
# `tilt up` session and auto-restarts when postgresql-0 restarts.
local_resource(
    "pg-port-forward",
    serve_cmd="kubectl --context k3d-loop-runtime-core port-forward -n loop-runtime-system svc/postgresql 15432:5432",
    resource_deps=["postgresql"],
    auto_init=True,
    allow_parallel=True,
    labels=["loop-runtime"],
)

# db-migrate runs the canonical migration path, the one `task setup` uses: the
# request/worker roles first (000062 and 000068 grant to them only if they exist),
# then golang-migrate with version tracking, executed inside the Postgres pod. This
# resource used to carry its own copy — a host `psql -f` loop over every *.up.sql
# and a stamp of schema_migrations to version 10 — which failed on a machine
# without psql and would have moved a database at 68 back to 10 (#403).
local_resource(
    "db-migrate",
    cmd="task db:roles && task db:migrate",
    resource_deps=["postgresql"],
    deps=["api/internal/db/migrations"],
)

# ---------------------------------------------------------------------------
# API server — build and deploy
# ---------------------------------------------------------------------------
docker_build(
    "loop-runtime-api",
    context=".",
    dockerfile="api/Dockerfile",
    # M6 Phase 2 (commit 4984365b 2026-06-17) extracted operators/api as a
    # standalone Go module. api/Dockerfile COPYs operators/api/go.mod,
    # operators/api/go.sum, and operators/api/v1 explicitly. Without
    # adding operators/api/ to this `only=` list, those files are pruned
    # from the build context and BuildKit fails with
    # "/operators/api/go.sum: not found". Cleanroom catch 2026-06-18 —
    # same stale-helper-post-architecture-refactor class as PR #88.
    only=["api/", "pkg/", "go.work", "go.work.sum", "operators/api/", "operators/go.mod", "operators/go.sum", "infra/tests/go.mod", "infra/tests/go.sum", "infra/scripts/"],
    # gomod_token: BuildKit secret mount required by api/Dockerfile step 8/11
    # to fetch the PRIVATE github.com/getloopscale/contracts module at the version api/go.mod requires
    # (M5 decomposition). Without secret=..., Docker build fails with
    # `could not read Username for 'https://github.com'`. Cleanroom catch
    # 2026-06-19 — same stale-helper-post-architecture-refactor class as #91.
    secret=["id=gomod_token,src=" + GOMOD_TOKEN_PATH],
)

# T1.1.c (plan 2026-06-11-code-review-remediation-147-findings v1.2) per ADR D1:
# Render loop-runtime-api ConfigMap+Secret from helm chart BEFORE applying Deployment.
# Without this, the Deployment's envFrom: configMapRef/secretRef references resolve to
# missing resources and Pod fails CrashLoopBackOff. Output written to .tilt-rendered/
# (gitignored) — re-rendered on every values or template edit.
#
# The chart is charts/loop-runtime-api — the one loop-runtime-api chart Helmfile and ArgoCD install —
# rendered with infra/tilt/loop-runtime-api-values.yaml, and only its ConfigMap and Secret
# (both named loop-runtime-api). `helm dependency build` resolves the local loop-runtime-common
# library, which the chart's templates include; it needs no network.
# Replaces the rendered file only when its content changed. k8s_yaml below makes that
# file a Tiltfile dependency, and rewriting it on every load reloaded the Tiltfile,
# which rewrote it again — "(Tiltfile)" never left in_progress (#403). The render is
# deterministic, so an unchanged file now stays untouched.
_API_RUNTIME_RENDER = "mkdir -p .tilt-rendered && helm dependency build charts/loop-runtime-api >/dev/null && helm template loop-runtime-api charts/loop-runtime-api -f infra/tilt/loop-runtime-api-values.yaml --set-string config.minioEndpoint=\"$LOOP_RUNTIME_S3_ENDPOINT\" --set-string secrets.minioAccessKey=\"$LOOP_RUNTIME_S3_ACCESS_KEY\" --set-string secrets.minioSecretKey=\"$LOOP_RUNTIME_S3_SECRET_KEY\" -s templates/configmap.yaml -s templates/secret.yaml -s templates/clusterrole.yaml -s templates/clusterrolebinding.yaml -n loop-runtime-system > .tilt-rendered/loop-runtime-api-runtime.yaml.next && { cmp -s .tilt-rendered/loop-runtime-api-runtime.yaml.next .tilt-rendered/loop-runtime-api-runtime.yaml && rm -f .tilt-rendered/loop-runtime-api-runtime.yaml.next || mv .tilt-rendered/loop-runtime-api-runtime.yaml.next .tilt-rendered/loop-runtime-api-runtime.yaml; }"

local_resource(
    "loop-runtime-api-runtime",
    cmd=_API_RUNTIME_RENDER,
    env=OBJECT_STORE_ENV,
    deps=[
        ".env.s3",
        "infra/tilt/loop-runtime-api-values.yaml",
        "charts/loop-runtime-api/values.yaml",
        "charts/loop-runtime-api/templates/configmap.yaml",
        "charts/loop-runtime-api/templates/secret.yaml",
    ],
    labels=["loop-runtime"],
)

# Renders once while the Tiltfile is LOADING, before the k8s_yaml below.
#
# Without this the Tiltfile does not load on a fresh clone, and the error does not point
# at the cause: `.tilt-rendered/` is gitignored, `k8s_yaml` reads the file at the moment
# the Tiltfile is evaluated, and what produces it is the `local_resource` above — which
# only runs AFTER the Tiltfile has loaded. The resource depended on the artifact it
# generates itself. Measured on the app-dev droplet on 2026-08-10, during the full
# rebuild: `tilt up` aborted with
# "open .tilt-rendered/loop-runtime-api-runtime.yaml: no such file or directory".
#
# The `local_resource` still exists and is not redundant: it re-renders when the
# `deps` change, which is the development loop. This `local()` only guarantees the first render.
local(_API_RUNTIME_RENDER, quiet=True, env=OBJECT_STORE_ENV)
# The chart declares no namespace — a Helm release supplies it — so the raw render
# would land in `default`, and the loop-runtime-api Deployment in loop-runtime-system then failed with
# `configmap "loop-runtime-api" not found` (#404). Place every rendered object in loop-runtime-system.
_api_runtime_objects = decode_yaml_stream(read_file(".tilt-rendered/loop-runtime-api-runtime.yaml"))
# loop-runtime-api's RBAC comes from the chart too, as in production (#414): the dev loop
# kept a drifted copy that could not patch a Tenant. ClusterRole and binding are
# cluster-scoped, so only the namespaced objects are placed in loop-runtime-system.
for _obj in _api_runtime_objects:
    if _obj["kind"] in ("ConfigMap", "Secret"):
        _obj["metadata"]["namespace"] = "loop-runtime-system"
k8s_yaml(encode_yaml_stream(_api_runtime_objects))

k8s_yaml("infra/tilt/api-deployment.yaml")
k8s_resource(
    "loop-runtime-api",
    # No port_forwards — k3d core-cluster.yaml already maps localhost:3001 → NodePort 30001.
    # Adding port_forwards here would conflict with k3d's loadbalancer binding.
    # loop-runtime-api-runtime added as dep: Pod needs the ConfigMap+Secret rendered before envFrom can resolve.
    resource_deps=["db-migrate", "postgresql", "loop-runtime-api-runtime"],
    labels=["loop-runtime"],
)

# ---------------------------------------------------------------------------
# loop-console — EXTRACTED to github.com/getloopscale/loop-console (M4, 2026-06-16).
# ---------------------------------------------------------------------------
# The cloud-API + dashboard now live in the standalone loop-console repo with their
# own dev loop (which assumes the engine + loop-runtime-data are running). The engine
# Tiltfile no longer builds/deploys cloud from source. The deployed loop-console
# SERVICE chart (charts/loop-console) remains platform infra, sourced from the
# loop-console repo's published image.

# ---------------------------------------------------------------------------
# Operator binaries — 4 independent deployments (multi-binary split)
# ---------------------------------------------------------------------------

# Group A: Tenant + Environment (heaviest — all provisioners + multi-cluster)
docker_build(
    "loop-runtime-tenant-operator",
    context=".",
    dockerfile="operators/Dockerfile.tenant-operator",
    only=["operators/", "pkg/", "go.work", "go.work.sum"],
)
k8s_yaml("infra/tilt/tenant-operator-deployment.yaml")
k8s_resource(
    "tenant-operator",
    resource_deps=["crds", "loop-runtime-api", "gitea"],
    labels=["loop-runtime"],
)

# Group B: Application + Exposure (lightest — mgmt cluster only)
docker_build(
    "loop-runtime-app-operator",
    context=".",
    dockerfile="operators/Dockerfile.app-operator",
    only=["operators/", "pkg/", "go.work", "go.work.sum"],
)
k8s_yaml("infra/tilt/app-operator-deployment.yaml")
k8s_resource(
    "app-operator",
    resource_deps=["crds"],
    labels=["loop-runtime"],
)

# Group C: Preview (self-contained — runtime cluster + TTL checks)
docker_build(
    "loop-runtime-preview-operator",
    context=".",
    dockerfile="operators/Dockerfile.preview-operator",
    only=["operators/", "pkg/", "go.work", "go.work.sum"],
)
k8s_yaml("infra/tilt/preview-operator-deployment.yaml")
k8s_resource(
    "preview-operator",
    resource_deps=["crds"],
    labels=["loop-runtime"],
)

# Group D: Platform infra (ClusterCredential + GitRepoBinding + PlatformBootstrap)
docker_build(
    "loop-runtime-platform-operator",
    context=".",
    dockerfile="operators/Dockerfile.platform-operator",
    only=["operators/", "pkg/", "go.work", "go.work.sum"],
)
k8s_yaml("infra/tilt/platform-operator-deployment.yaml")
k8s_resource(
    "platform-operator",
    resource_deps=["crds", "gitea"],
    labels=["loop-runtime"],
)

# ---------------------------------------------------------------------------
# Dev seed data (optional — runs after API is ready)
# ---------------------------------------------------------------------------
local_resource(
    "dev-seed",
    cmd="""
        kubectl --context k3d-loop-runtime-core port-forward -n loop-runtime-system svc/postgresql 15432:5432 &
        PF_PID=$!
        trap "kill $PF_PID 2>/dev/null; wait $PF_PID 2>/dev/null" EXIT
        sleep 3
        PGPASSWORD=loop-runtime-dev-password psql -h localhost -p 15432 -U loop_runtime -d loop_runtime <<'SQL'
        INSERT INTO users (id, email, github_id, display_name)
        VALUES ('github-paulohenriquevn', 'paulohenriquevn@gmail.com', 6766298, 'paulohenriquevn')
        ON CONFLICT (id) DO NOTHING;

        INSERT INTO tenants (id, display_name, slug, owner_id, cell_id)
        VALUES ('acme', 'acme', 'acme', 'github-paulohenriquevn', 'cell-0')
        ON CONFLICT (id) DO NOTHING;

        INSERT INTO tenant_members (tenant_id, user_id, role)
        VALUES ('acme', 'github-paulohenriquevn', 'owner')
        ON CONFLICT (tenant_id, user_id) DO NOTHING;
SQL
    """,
    resource_deps=["loop-runtime-api"],
    auto_init=False,
    labels=["loop-runtime"],
)
