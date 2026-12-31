#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# Validates the commit an environment runs, and reports it. The environment is named, never
# assumed: infra/staging/validate.sh and infra/preprod/validate.sh each name theirs.
#
#   infra/validate/validate.sh <staging|preprod> <sha>
#
# What differs between them is in environments/<environment>.sh: addresses, identities, files,
# how the clusters and the database are reached, the journeys that cannot run there and why,
# and how a run is reported. Staging posts the commit statuses staging/validate and
# staging/screens; preprod reports with its exit code, which is 0 only when the journeys and
# the screens all passed.
#
# One run:
#   1. Posts the validate status, pending, on the commit.
#   2. Seeds the validation identity and mints its token (seed_token below), and seeds the
#      member identity the team roles journey acts as. Both live in Kratos, which a
#      rebuild empties, so they are seeded on every run; their passwords are
#      random and never written down, and the sessions and the token stay under the state
#      directory, mode 0600. Where the environment names a console account
#      (LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_*), it is seeded too, with the password of its file,
#      so the account people sign in with survives the rebuild (#706).
#   3. Puts the validation tenant on the plan of VALIDATE_PLAN (set_plan below).
#   4. Binds the environment's GitHub App's installation on the fixture repository to the
#      validation tenant (bind_fixture_installation below).
#   5. Runs the dogfood suite (infra/tests/livetest/dogfood) against the environment's public
#      hostnames, with the journeys of JOURNEYS below, in the groups of JOURNEY_GROUPS side
#      by side.
#   6. Runs the screen pass (infra/staging/screens): every console screen opened in a
#      browser with the session of SCREENS_IDENTITY (signed out for the sign-in screens),
#      and the main action pillars.json declares for it run there. SCREENS_IDENTITY is an
#      identity with a team of its own that no journey group acts as, so the pass starts with
#      the journeys and runs beside them. It reports its own status,
#      <environment>/screens, and never changes <environment>/validate (#414).
#   7. Posts the validate status, success or failure. Any exit before that, an error in a step
#      included, posts failure: a run never leaves the status pending.
#
# A run that is stopped, by its time limit or by hand, keeps in its log what every journey group
# and the screens had printed, with which groups ended, which were cut short and which never
# started (keep_partial_output).
#
# The log of a run is $STATE_DIR/logs/<sha>.validate.log. When a journey failed, the logs of the
# services the journeys go through sit next to it, in $STATE_DIR/logs/<sha>.services
# (keep_service_logs).
#
# Everything outside the host is reached through variables, so a test can stand in for
# GitHub, the token and the suite.
set -euo pipefail

REPO="${DEPLOY_REPO:-getloopscale/loop-runtime}"
GITHUB_API="${DEPLOY_GITHUB_API:-https://api.github.com}"
ENVIRONMENT="${1:-}"
VALIDATE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENVIRONMENT_FILE="$VALIDATE_DIR/environments/$ENVIRONMENT.sh"
[[ "$ENVIRONMENT" =~ ^[a-z]+$ && -f "$ENVIRONMENT_FILE" ]] || { echo "usage: $0 <staging|preprod> <sha of the deployed commit>" >&2; exit 2; }
# shellcheck source=environments/staging.sh
source "$ENVIRONMENT_FILE"
CHECKOUT="${VALIDATE_CHECKOUT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
# The commands of steps 2 to 5, replaced by a test. Each runs from the checkout's root.
TOKEN_CMD="${VALIDATE_TOKEN_CMD:-seed_token}"
PLAN_CMD="${VALIDATE_PLAN_CMD:-set_plan}"
PLAN="${VALIDATE_PLAN:-pro}"
BIND_CMD="${VALIDATE_BIND_CMD:-bind_fixture_installation}"
CLEAR_CMD="${VALIDATE_CLEAR_CMD:-clear_earlier_rounds}"
SUITE_CMD="${VALIDATE_SUITE_CMD:-run_suite}"
# The screen pass (run_screens below, #414), replaced by a test.
SCREENS_CMD="${VALIDATE_SCREENS_CMD:-run_screens}"
# Where run_screens reads the host's pressure stall information.
PRESSURE_DIR="${VALIDATE_PRESSURE_DIR:-/proc/pressure}"
# What a round whose journeys failed keeps of the services' logs (keep_service_logs below).
SERVICE_LOGS_CMD="${VALIDATE_SERVICE_LOGS_CMD:-keep_service_logs}"

# The addresses the suite is pointed at (infra/tests/livetest/dogfood/helpers.go). The deep
# health is loop-runtime-api's: database, Argo CD, Gitea and the cells. loop-console has none
# (it answers 404 on /health/deep).
export LOOP_RUNTIME_DOGFOOD_CLOUD_URL LOOP_RUNTIME_DOGFOOD_APP_URL LOOP_RUNTIME_DOGFOOD_AUTH_URL \
  LOOP_RUNTIME_DOGFOOD_MCP_URL LOOP_RUNTIME_DOGFOOD_DEEP_HEALTH_URL LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL \
  LOOP_RUNTIME_DOGFOOD_VOLUME_STATS LOOP_RUNTIME_DOGFOOD_DB_ACCESS LOOP_RUNTIME_DOGFOOD_SANDBOX_INTERNAL_ADDRS LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER \
  LOOP_RUNTIME_DOGFOOD_S3_HOST LOOP_RUNTIME_DOGFOOD_S3_ORIGIN LOOP_RUNTIME_DOGFOOD_S3_BUCKET LOOP_RUNTIME_DOGFOOD_S3_CORS_ORIGIN \
  LOOP_RUNTIME_DOGFOOD_TENANT_REPOSITORY_PREFIX LOOP_RUNTIME_DOGFOOD_OPENBAO_INIT_FILE \
  LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_TRUST_DOMAIN
# The validation identity, $IDENTITY@getloopscale.com, and its Kratos session, for the
# journeys that act as its browser.
export LOOP_RUNTIME_DOGFOOD_IDENTITY_EMAIL="$IDENTITY@getloopscale.com"
export LOOP_RUNTIME_DOGFOOD_JWT_PATH="$STATE_DIR/validate/jwt"
export LOOP_RUNTIME_DOGFOOD_SESSION_PATH="$STATE_DIR/validate/session"
# The Kratos session of a second identity, which the team roles journey adds to the
# validation team as a member. It is seeded with the validation identity (seed_token).
MEMBER_SESSION="$STATE_DIR/validate/member/session"
export LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH="$MEMBER_SESSION"
export LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL="$IDENTITY-member@getloopscale.com"
# The Kratos session of a third identity with a team of its own, another tenant: the database
# entry journey tries each tenant's credential on the other's database. Seeded with the rest.
PEER_SESSION="$STATE_DIR/validate/peer/session"
export LOOP_RUNTIME_DOGFOOD_PEER_SESSION_PATH="$PEER_SESSION"
export LOOP_RUNTIME_DOGFOOD_PEER_EMAIL="$IDENTITY-peer@getloopscale.com"
# The console account people sign in with, and the file that holds its password; both empty
# where the environment has none (environments/<environment>.sh).
export LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE

# The journeys that exercise what an environment runs: loop-runtime-api, loop-console and its
# /engine proxy, and Kratos. Every journey checks the deep health before its scenarios.
#   j01 login: a seeded session authenticates against an engine route, and choosing
#     GitHub or Google redirects to the provider with a client id
#   j02 sign-up: a new account registers with an address at Resend's delivery sink, Kratos
#     hands its verification mail to the provider, and its first token names a team on
#     the starter plan
#   j04 recovery: a known address gets a recovery mail; an unknown one gets the same
#     answer and no mail
#   j05 device flow: a device asks for a code, the validation identity approves it in a
#     second client and the device gets a token the API accepts
#   j07 projects list, j22 secrets: engine lists
#   j11 domains: the list, and a domain with no TXT record stays pending with an answer
#     that names the record to create
#   j10 environments: the list has each environment of a project once
#   j14 audit log: the engine's audit entries, filtered by action and by time
#   j15 profile: Kratos whoami answers, and the settings flow changes the profile name
#   console-admin: the console account of the environment signs in through the Kratos
#     password flow with the password of its file, has a verified address, exchanges its
#     session for a token of its team, and signs out (#706)
#   j18 status: the deep health, and the engine health through the proxy
#   app-lifecycle: deploys a real app (fixtures/env-probe) to the project staging-validate
#     of the validation tenant, then checks two secrets after a redeploy of the same
#     image, a promote to an environment with a secret value of its own, a scale against the Rollout on its cell, the runtime log stream, the
#     ready-replicas metric, and an autoscaling range whose HPA reads CPU and memory.
#     Its last step attaches a custom domain ($LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN) to the
#     app: the domain is verified through DNS, serves the app over HTTPS with a
#     certificate the edge obtains, is served by the loop-edge fleet on the core cluster
#     as well, has that certificate recorded by the API, still serves after a promote to
#     its environment and after a rollback to an older release, and stops serving once removed.
#     It needs kubectl and the cell contexts (run_suite).
#   sandbox: with the token of the validation identity alone, checks that the sandbox
#     service runs the driver the environment deploys, creates a code sandbox
#     through loop-console's /v1/sandboxes, runs a plain `pip install pandas` in it and
#     uses the library, checks that it reaches no address inside the platform, then
#     creates one restricted to pypi.org, sees example.com refused and listed among
#     the refused connections, and changes the rules while it runs. It also writes a
#     secret, reads it inside a sandbox created with its name, replaces the value and
#     reads the new one on the next command, sees commands refused once the secret is
#     deleted, and pauses and resumes a sandbox that keeps its files.
#   artifacts: publishes an HTML page and its data file as a shared artifact, opens it from
#     the artifacts host with a signed content URL served under a sandboxing CSP, sees a
#     changed token and an anonymous viewer of a private artifact refused, makes it
#     public and opens it anonymously, replaces its files with a second version whose
#     publish retires the first, and deletes it.
#   team-roles: the owner adds the member identity to the validation team as a member;
#     the member switches to it, its next token acts there, and it is refused
#     POST /api/v1/teams/members, a route only an admin may call. The member is removed
#     at the end.
#   early-access-waves: registers an account granted in the console's first wave
#     (EARLY_ACCESS_FIRST_WAVE) and one granted in `validate`; the first has more teams and
#     seats than the plan gives the second, both read from GET /v1/billing. The first creates
#     teams up to its limit and gets 402 with that max on the next, the second gets 402 at
#     the plan's. The first's owner invites an address on no wave, which registers, is
#     refused while unverified, and joins the inviting team alone once verified; the team
#     then takes invites up to the account's seat limit. Its teams and identities are
#     deleted at the end.
#   s3-edge: the S3 host the browser reaches workspace files at refuses, with 404 and no
#     credential, the other AWS APIs of the emulator, object requests with no presigned
#     signature or an Authorization header, other buckets and other methods; a forged
#     presigned GET reaches the emulator and is refused 403; only the console's origin
#     gets a CORS preflight answer.
#   s3-upload: uploads a file straight to the S3 host with a presigned URL, as the Workspace
#     screen does, commits it and reads it back. The host must answer the CORS preflight a
#     browser sends from the console's origin, and refuse one from another origin. A
#     presigned GET that names Secrets Manager in X-Amz-Target reaches no other API.
#   lens-judge: with an API key minted on the console, sends a one-span trace to
#     /v1/lens, asks the trace copilot one question and runs one experiment over a
#     dataset of that trace, both answered by looptrace's model provider; the dataset
#     is deleted and the key revoked at the end. Two gpt-6-luna calls per deploy.
#   memory-edge: with an API key minted on the console, writes two facts through
#     /v1/memory, which loop-console serves from loopmem, recalls one by its meaning,
#     consolidates the scope with one reflect that reads both, lists them and forgets them.
#     Embedding and the reflect use loopmem's model provider: one reflect per deploy. What
#     the journey wrote or the reflect derived is forgotten and the key revoked at the end.
#   promptly-edge: with an API key minted on the console, lists the team's prompts on
#     /v1/promptly, which reaches loopprompt; without a key the console refuses the call
#     with 401. The key is revoked at the end (getloopscale/loop-console#314).
#   promptly-discussion: from the console's dashboard, the validation identity protects a
#     label of its team and comments a revision of a fixed prompt, and the comment carries its
#     Kratos identity as the author; the protection is removed at the end
#     (getloopscale/loop-prompt#73, getloopscale/loop-prompt#74).
#   trust-edge: with an API key minted on the console, sends a prompt injection to
#     /v1/trust/guard, sees loopguardrails block it with 422, and finds the block in the
#     tenant's enforcement events. It also sends inputs that used to stall the service, a
#     PII scan of 99k dots and a tenant pattern (a|a)+$, and needs them answered within 3
#     and 5 seconds (getloopscale/loop-guardrails#106, #107). Content over the 100k cap must be
#     refused with a message that names the cap (getloopscale/loop-guardrails#109). The key is
#     revoked at the end (#299).
#   db-entry: takes the validation team's database from the console (created, or an
#     existing one with a new password), connects to the public host it hands out with
#     sslmode=verify-full and sees the session encrypted; a client without TLS, the
#     customer's role on tenant_template and a rotated-away password are refused. The
#     session reads temp_file_limit 1GB, cannot lift it, and has a transaction it leaves idle
#     ended by PgBouncer after 60 seconds, within 70 (#680). Then,
#     through the console, it lists only TEST-NET-1 as allowed sources and blocks public
#     connections, and the database proxy refuses each with 28000 before the pooler sees
#     the client; a host that names another database is refused too
#     (getloopscale/loop-databases#5). A database the journey created is deleted at the end.
#   db-restore: writes a row into the validation team's database, takes a target time
#     after it, writes a second row, and asks the console for a restore to that
#     time; while it runs the database cannot be deleted (409), and once it succeeds the
#     first row is there and the second is not, under the same name and password. Needs
#     a completed backup of tenant-postgres-1: its ScheduledBackup asks for one when the
#     cluster is created and every night at 03:00. About 75 seconds, most of it the
#     recovery (#271).
#   mcp-platform: signs in to the platform MCP server as an MCP client does (discovery
#     from the 401, dynamic client registration, authorization code with PKCE, the
#     console's consent screen), deploys the env-probe app as mcp-validate with the
#     tools, declaring a healthcheck other than /health, which the app alone answers,
#     so the deploy is ready only if the probes use the declared path (#404), reads its logs, scales it, sets a secret, finds the changes in the audit
#     trail under the client, and checks that another team, a read-only token and a
#     token of another resource are refused; then deletes the project, and checks that a
#     registered client cannot update its registration (getloopscale/loop-console#839).
#     About as long as a first build of the probe app (#390).
#   image-size-cap: signs up a new account, on the starter plan, deploys the env-probe app to
#     its own project, then sends a build that writes 1.1 GiB of random bytes into the
#     image. That build fails before its release with the image's size, the 1 GiB cap and
#     the plan, and the app keeps serving its first release (#681). It lists the app's image
#     repository before and after, read only: the refused image, its manifests and its
#     signature are gone, and the first release's image is whole. Deletes the project,
#     asks for the team's deletion and deletes the account's identity. About 12 minutes,
#     most of it the large build.
#   build-cache-reuse: deploys the env-probe app to its own project twice, from two sources
#     that differ only in a file the bundle's .dockerignore leaves out of the build context.
#     The first build exports its cache to the buildcache tag of the app's repository; the
#     second is not reused (its source is new), imports that cache, and answers every step of
#     the build stage after FROM from it (WORKDIR, COPY . . and the install, each named at its
#     position) in BuildKit's last attempt, read from BuildKit's progress through the API's admin
#     log route (#1251). The first build's SBOM is pending as soon as its release is written,
#     so the build did not wait for it, and after the second build it is ready and downloads
#     as a CycloneDX document with as many components as the API reports (#1904). Deletes the
#     project. About two builds.
#   tenant-registry-isolation: asks core for a token of the API's service account, assumes the
#     API's AWS role with it and from there the tenant-registry role for two tenants of its
#     own, A and B. Each creates its repository with the API's request and A pushes an image
#     to its own through the registry; then A creating or tagging a repository of B, deleting
#     B's repository and pushing to it are each refused (AccessDenied, and the registry's 403
#     DENIED for the push), and B's repository is whole and empty. B pushes and pulls its own
#     image, and A reading it is refused (403 DENIED on the pull, AccessDenied on BatchGetImage
#     and DescribeImages). Each tenant deletes its own
#     repository at the end (#1251). A few seconds; it builds nothing.
#   every-cell: lists the cells of the ClusterCredentials on core, every cell of
#     CELL_CONTEXTS among them, and on each cell at the same time signs up a new account,
#     pins its team to the cell through POST /api/v1/admin/tenants/pin on the API's service,
#     with the operator secret of the Secret loop-runtime-api-admin on core, deploys the
#     env-probe app, waits for its release to be ACTIVE and the app to answer, and checks
#     that the Tenant names the cell and the app's Rollout is on that cell alone (#1002).
#     Then it deletes the project, asks for the team's deletion and deletes the identity.
#     A cell that cannot deploy fails the run. About as long as one first build and release.
#   cell-identity: on each cell of CELL_IDENTITY_CELLS, the delivery agent's certificate
#     names the cell's SPIFFE ID alone and chains to the CA core's cell gateway trusts, the
#     cell trusts the certificate the gateway serves, and the gateway logs a connection of
#     the cell with that certificate. It then renews the gateway's and the cells'
#     certificates as `cmctl renew` does, and waits for the gateway to serve its new one and
#     log each cell with its new serial while no pod of the agents or the API restarts
#     (#1094). It reads certificates, never keys. At most 12 minutes, most of it waiting for
#     the agent's next connection (the gateway closes one after 5 minutes).
#   cell-barrier: on each cell of CELL_IDENTITY_CELLS, the barrier server runs three Ready
#     pods on three nodes under a disruption budget of two, and the namespace exclusion
#     refuses a ConfigMap in a namespace the journey marks as an environment's; a refusal
#     because the API server cannot call the webhook fails it (#1296, #1538). It deletes the
#     namespace. At most 3 minutes.
#   cell-operator-deploy: on the cell of CELL_IDENTITY_CELLS, signs up a new account, pins its
#     team there, creates a project and its production environment (the API answers its UUID
#     and cell, and the outbox registers it) and deploys the env-probe app with the npm CLI,
#     through a proxy that records the CLI's build request. It checks the release ACTIVE,
#     revision 1 alone in the outbox with one succeeded deploy operation, one deploy.succeeded
#     event under its delivery key and one acknowledged apply at the environment's placement
#     epoch; on the cell, the EnvironmentRelease Ready at revision 1, the Deployment under an
#     OwnershipRoot of that release and the barrier record at the current leader generation;
#     no Argo CD Application, Gitea repository or git in the build; the round's marker on the
#     public URL; the app dropped dialing OpenBao and core's cell gateway; and the CLI's
#     request sent again answers the same build with nothing new in the outbox (#1062). It
#     reads the outbox as the worker role, read-only, and fails when the cell holds 30 live
#     delivery environments or more. Nothing deletes one before slice 2, so the environment
#     stays until the 06:00 UTC rebuild; the journey deletes its identity. At most 15 minutes.
#   cell-operator-rollback: signs up a new account, pins its team to cell-1, which the cell
#     operator delivers, before the team has a project, and deploys v1 of env-probe, then v2
#     while a watch asks the public URL for its version four times a second, then a build
#     whose healthcheck the app does not serve, and rolls back. No request may fail or answer
#     another status than 200, and once a release is seen ACTIVE only its version may answer.
#     The bad deploy fails with PROGRESS_DEADLINE_EXCEEDED without taking v2's place, and the rollback
#     brings v1's own release back on the same URL with the descriptor's replica count. It
#     reads the cell's EnvironmentRelease and the app's Ready pods, and deletes its identity;
#     the team stays until the rebuild.
#   scale-pause-resume: signs up a new account, pins its team to cell-1, which the cell
#     operator delivers, before the team has a project, moves the team to Pro through a Stripe
#     test-mode checkout, and deploys v1 of env-probe, its one build. It scales to 2 and 3 on
#     the same release and Deployment, deploys v2, a redeploy that reuses v1's image, rolls
#     back keeping 3 and scales back to 2. Then it pauses: no pod left,
#     autoscaling.keda.sh/paused-replicas "0" on the canonical ScaledObject, every component
#     Paused, and for a minute every request answered 503 with X-Loopscale-State: paused and no
#     pod woken. The same pause under the same key answers the same operation, under a new key
#     409 ENVIRONMENT_ALREADY_PAUSED. It resumes at 2, and a second resume answers 409
#     ENVIRONMENT_NOT_PAUSED. A watch of the public URL fails any request not answered 200
#     while it scales and rolls back. It deletes its project, team, Stripe customer and
#     identity. At most 12 minutes.
#   probe-failure: deploys the env-probe app to its own project with a healthcheck path
#     the app answers 404 on, waits for the deploy to fail at the sync timeout and checks
#     that GET /builds/{id} names the probe, its GET path and port, and the 404 in
#     deploy_error (#428); then deletes the project. About 7 minutes, most of it the
#     sync timeout.
#   rag-edge: mints a rag key on the console, then creates a collection, ingests a text,
#     waits for ready, asks a question whose answer must quote the document's code name
#     with a citation, writes and reads a wiki page, and deletes the collection; checks
#     the console's screen routes see each step. About 15 seconds.
#   workspace: uploads, lists, downloads and deletes a file through the console's
#     /v1/dashboard/storage routes, as the Workspace screen does, and checks that a body
#     of another length or type than the signed upload URL names gets 403
#     (getloopscale/loop-store#30). About a second.
#   j13 billing: signs up a new account, buys Pro through a Stripe test mode checkout
#     paid with a test card, checks the signed webhook moves the team to Pro and a
#     tampered one gets 400, opens the portal, lists the paid invoice, and cancels back
#     to Hobby. Refuses any Stripe key that is not sk_test_. About 20 seconds.
#   admission-limits: in a namespace of its own with the tenant label and no LimitRange, on
#     every cell, a server-side dry run of a pod without an ephemeral storage limit is
#     refused by loop-runtime-require-resource-limits, whose failurePolicy is Fail (#674).
#   policy-probes: on every cluster of CLUSTER_CONTEXTS, every running pod that a NetworkPolicy
#     restricts on ingress and that the kubelet probes over the network is Ready, and none
#     restarts in 90 seconds. A policy that drops the kubelet's probes once a cluster enforces
#     NetworkPolicy fails here (getloopscale/infra-modules#66). About two minutes.
#   plan-limits: asks the core cluster for short-lived tokens of service accounts of the data
#     plane namespace and calls the API's plan limits route through a port-forward:
#     loopdatabases' token for loop-runtime-api reads the validation team's plan and a finite
#     database_size_mb; its token for the cluster's own audience gets 401, the namespace's
#     default account 403, no token 401 (getloopscale/loop-databases#18).
#   alert-signals: renders the repository's alert rules and asks the metrics store for every
#     series a critical alert reads, in the last 6 hours. An alert whose series nothing
#     exports can never fire, and fails the run here (#552). A second, or up to 5 minutes
#     when a deploy has just added an exporter.
#   j06 j08 j09 j17 j19 j20 j21 j23 j25: the `sample` project, connected through the
#     environment's GitHub App to the fixture repository $LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO
#     (infra/tests/livetest/dogfood/sample_project.go). The first of them on a fresh
#     environment connects it and waits for the deploy of the branch's head. j09 pushes a
#     commit to main and sees it built from GitHub, live and serving; j23 pushes to the
#     branch of the fixture's open pull request and sees its preview built and served
#     over TLS; j17 reads the event stream and the phase markers of a build; j19 finds a
#     request to the app on the runtime log stream; j20 is refused a scale above the
#     plan with 402; j21 reads every source of the readiness score; j06, j08 and j25 read
#     the overview, the detail and the live URL. The OAuth claim that binds the
#     installation in the product is not among them (bind_fixture_installation).
#   webhook-inbox: on `sample` too, pushes a commit to main and sees GitHub's delivery
#     of it built and live over the commit live before; then sends a push delivery of
#     that older commit, signed with the App's webhook secret ($GITHUB_APP_FILE), and
#     sees the API's webhook worker skip it because the branch moved on, with no build
#     and the newer release still live; the same delivery sent again is answered as a
#     duplicate and starts no deploy (#879). One deploy and about two minutes of watching.
# In no environment's run, because none has what they need:
#   j26 storage: reaches /v1/storage with an API key the console screens never use, and
#     nothing mints a storage key for it; the workspace journey covers the Workspace
#     screen through the console's own /v1/dashboard/storage routes
#   dp-memory dp-rag dp-lens: read the data-plane endpoints and keys of the dev seed, which
#     no deployed environment has (memory-edge and lens-judge reach memory and lens with a key
#     minted on the console)
# A scenario that is still a sketch calls Skip; Ginkgo reports it as skipped, not passed.
JOURNEYS="${VALIDATE_JOURNEYS:-j01 || j02 || j04 || j05 || j07 || j10 || j11 || j14 || j15 || j18 || j22 || console-admin || app-lifecycle || sandbox || artifacts || team-roles || s3-edge || s3-upload || lens-judge || memory-edge || promptly-edge || promptly-discussion || trust-edge || db-entry || db-restore || mcp-platform || skills-edge || cli || connected-apps || webhooks || rag-edge || workspace || j13 || j06 || j08 || j09 || j17 || j19 || j20 || j21 || j23 || j25 || webhook-inbox || gitops-pair || probe-failure || image-size-cap || build-cache-reuse || tenant-registry-isolation || every-cell || alert-signals || admission-limits || policy-probes || networkpolicy-guard || api-rbac || openbao-provisioning || plan-limits || early-access-waves || cell-identity || cell-barrier || cell-operator-deploy || scale-pause-resume}"
# JOURNEYS split into groups that run side by side (infra/staging/journey-groups.sh), one
# per line as "<identity>: <label filter>"; the journeys of a group run one after another,
# as the whole suite used to. One after another the journeys took 23 minutes, most of it
# waiting on builds and rollouts; side by side, a run lasts about as long as its longest
# group. A unit test keeps every journey of JOURNEYS in exactly one group.
#
# A group acts as its identity: `validate` is the validation identity, and any other name
# is an identity of its own, $IDENTITY-<name>@getloopscale.com, with a team of its
# own (seed_token). The groups that deploy apps (app-lifecycle, the `sample` journeys, cli,
# mcp-platform, webhooks, probe-failure) are on different identities, so no two groups deploy to one
# project. Two projects of one team deploying at the same time is a journey of its own,
# gitops-pair (#447). Journeys that share other state share a group:
#   - the `sample` journeys push to one fixture repository, whose GitHub installation is
#     bound to the team of FIXTURE_IDENTITY (bind_fixture_installation);
#   - app-lifecycle deletes its project at the end, and j10, j11 and j14 use that project;
#   - db-entry and db-restore change the validation team's one database;
#   - team-roles adds the member identity to the validation team.
# probe-failure and image-size-cap each deploy for about 8 minutes, so each has a group of its
# own; image-size-cap signs up an account of its own and never acts as the probe identity.
# Spec times of a serial run on 31c8f3d (2026-12-11): 345 s for app-lifecycle, 290 s for the
# sample journeys, 270 s for webhooks, 255 s for the CLI, 50 s for mcp-platform and 180 s for
# the rest. Side by side, the first deploy of each team took 3 to 4 minutes instead of 40
# seconds, so each deploying journey has a group of its own.
#
# At most JOURNEY_GROUPS_MAX_PARALLEL groups run at a time, all of them when it is empty, and
# where the environment names a JOURNEY_GROUPS_PRESSURE_DIR the next group waits for the host's
# pressure to fall under the ceilings it sets (journey-groups.sh). Where the environment records
# how long each group takes (JOURNEY_DURATIONS), they start longest first by it and the round has
# a deadline of its own, counted on JOURNEY_PLAN_PLACES groups at a time (plan_round below);
# elsewhere they start in this order.
export JOURNEY_GROUPS_MAX_PARALLEL JOURNEY_GROUPS_PRESSURE_DIR JOURNEY_GROUPS_MAX_CPU_PRESSURE \
  JOURNEY_GROUPS_MAX_MEMORY_PRESSURE JOURNEY_GROUPS_START_GAP JOURNEY_GROUPS_BASE_PARALLEL \
  JOURNEY_GROUPS_EXTRA_ADMIT_CMD
JOURNEY_GROUPS=(
"sample: j06 || j08 || j09 || j17 || j19 || j20 || j21 || j23 || j25 || webhook-inbox"
"pair: gitops-pair"
"validate: app-lifecycle || j10 || j11 || j14"
"validate: db-restore || db-entry || team-roles || connected-apps || artifacts || workspace || promptly-discussion || promptly-edge || s3-edge || s3-upload || trust-edge || sandbox || rag-edge || skills-edge || memory-edge || lens-judge || j13 || j02 || j04 || j15 || j01 || j05 || j07 || j18 || j22 || console-admin || alert-signals || admission-limits || policy-probes || networkpolicy-guard || api-rbac || openbao-provisioning || plan-limits || early-access-waves || tenant-registry-isolation"
"webhooks: webhooks"
"cli: cli"
"mcp: mcp-platform"
"probe: probe-failure"
"probe: image-size-cap"
"probe: build-cache-reuse"
"cells: every-cell"
"cells: cell-identity || cell-barrier"
"cells: cell-operator-deploy"
"cells: scale-pause-resume"
)
# The journeys this environment cannot run leave their groups. They are declared in LEFT_OUT,
# each with its reason, so a journey is never left out by a Skip or by its absence here.
for entry in "${LEFT_OUT[@]}"; do
  label="${entry%%: *}" found=""
  [[ "$entry" == *": "?* ]] || { echo "LEFT_OUT: \"$entry\" gives no reason" >&2; exit 2; }
  for i in "${!JOURNEY_GROUPS[@]}"; do
    kept="" filter="${JOURNEY_GROUPS[i]#*: }"
    while read -r journey; do
      if [[ "$journey" == "$label" ]]; then found=yes; else kept+="${kept:+ || }$journey"; fi
    done <<<"${filter// || /$'\n'}"
    if [[ -n "$kept" ]]; then JOURNEY_GROUPS[i]="${JOURNEY_GROUPS[i]%%:*}: $kept"; else unset "JOURNEY_GROUPS[i]"; fi
  done
  [[ -n "$found" ]] || { echo "LEFT_OUT names $label, which is no journey" >&2; exit 2; }
done
# Numbered from 0 again, as journey-groups.sh numbers them.
JOURNEY_GROUPS=("${JOURNEY_GROUPS[@]}")
# The identity whose team the fixture's GitHub installation is bound to: the group of the
# `sample` journeys.
FIXTURE_IDENTITY=sample
if [[ -n "${VALIDATE_JOURNEYS:-}" ]]; then
  # A run by hand that names its journeys runs them as one group, as the validation identity.
  JOURNEY_GROUPS=("validate: $JOURNEYS")
  FIXTURE_IDENTITY=validate
fi
# A run of one journey that prepares all it needs by itself (ONLY_JOURNEY of the environment): no
# identity, plan or fixture is set up for it, and no screen is opened.
if [[ -n "$ONLY_JOURNEY" ]]; then
  JOURNEY_GROUPS=("validate: $ONLY_JOURNEY")
  TOKEN_CMD=true PLAN_CMD=true BIND_CMD=true CLEAR_CMD=true SCREENS_CMD=""
fi
# A round of the screen pass alone (VALIDATE_SCREENS_ONLY=yes), to try a change to the pass by
# hand: no journey group runs, no deadline is planned for them, and the round neither picks
# groups by impact nor counts as a green or a full round.
SCREENS_ONLY="${VALIDATE_SCREENS_ONLY:-}"
[[ -z "$SCREENS_ONLY" || "$SCREENS_ONLY" == yes ]] || { echo "VALIDATE_SCREENS_ONLY is yes or empty, not $SCREENS_ONLY" >&2; exit 2; }
if [[ -n "$SCREENS_ONLY" ]]; then
  [[ -z "$ONLY_JOURNEY" && -z "${VALIDATE_JOURNEYS:-}" ]] || { echo "VALIDATE_SCREENS_ONLY runs no journey, so it takes no VALIDATE_JOURNEYS" >&2; exit 2; }
  JOURNEY_GROUPS=()
fi
# declared_round: the round runs the groups this file declares, picked by the environment's
# rules, so it plans their deadline and records what it validated.
declared_round() { [[ -z "${VALIDATE_JOURNEYS:-}" && -z "$ONLY_JOURNEY" && -z "$SCREENS_ONLY" ]]; }
# The identity the screen pass opens the console as, $IDENTITY-screens@getloopscale.com, with a
# team of its own on $PLAN like every identity of the round (seed_token, set_plan). It used to
# be the validation identity, and then the pass had to wait for every group of that identity:
# db-entry and db-restore change the team's one database, which the Databases screens create
# and delete, and team-roles adds the member identity the Members screen adds and removes. The
# pass makes everything else it reads (its project, global-setup.mjs; each screen's objects,
# pillars.json). On a team of its own it waits for no group, and its calls count against an
# identity no journey shares. No journey group may act as it (a unit test).
SCREENS_IDENTITY=screens
for group in "${JOURNEY_GROUPS[@]}"; do
  [[ "${group%%:*}" != "$SCREENS_IDENTITY" ]] || { echo "the journey group \"$group\" acts as the screen pass's identity, whose team the pass changes" >&2; exit 2; }
done
export SCREENS_IDENTITY

# When the round started, and the seconds it is given. A round of the declared groups, in an
# environment that records their durations, is planned from that file (#1123): the groups start
# longest first, and journey-groups.sh does not start a group that would end past the deadline.
# The budget is the time limit of loop-runtime-staging-validate.service, which a unit test keeps
# equal to it. A round that names its own journeys runs as before, with no deadline.
# A file that no longer describes the round fails the run once its status can be posted
# (plan_problem below), as any other failed step does.
round_start=$(date +%s)
round_budget="" plan_problem=""
if [[ -n "${JOURNEY_DURATIONS:-}" ]] && declared_round; then
  JOURNEY_GROUPS_DURATIONS="${VALIDATE_JOURNEY_DURATIONS:-$VALIDATE_DIR/environments/$JOURNEY_DURATIONS}"
  JOURNEY_PLAN="$VALIDATE_DIR/../staging/journey-plan.sh"
  if ! ordered=$(bash "$JOURNEY_PLAN" order "$JOURNEY_GROUPS_DURATIONS" "${JOURNEY_GROUPS[@]}" 2>&1); then
    plan_problem=$ordered
  elif ! round_budget=$(bash "$JOURNEY_PLAN" budget "$JOURNEY_GROUPS_DURATIONS" "${JOURNEY_PLAN_PLACES:-${JOURNEY_GROUPS_MAX_PARALLEL:-${#JOURNEY_GROUPS[@]}}}" \
    "${JOURNEY_GROUPS[@]}" 2>&1); then
    plan_problem=$round_budget round_budget=""
  else
    mapfile -t JOURNEY_GROUPS <<<"$ordered"
    JOURNEY_GROUPS_DEADLINE=$(( round_start + round_budget ))
    export JOURNEY_GROUPS_DURATIONS JOURNEY_GROUPS_DEADLINE
  fi
fi

# Which groups the round runs. Where the environment names its impact rules (JOURNEY_IMPACT), a
# round runs the groups that the paths changed since the last green round can reach
# (journey-impact.sh), and a full round runs every group: when no green round is recorded, when
# IMPACT_DIR/full-requested exists, when the last full round started FULL_EVERY_SECONDS ago or
# more, and when the change reaches every group. The groups are planned whole first, so the
# durations file keeps describing every group, and the round keeps the full round's deadline.
# A round that names its own journeys, or runs one journey, is neither.
ROUND_SCOPE=full scope_note="" impact_problem=""
IMPACT_DIR="$STATE_DIR/validate/impact"
if [[ -n "${JOURNEY_IMPACT:-}" ]] && declared_round; then
  mkdir -p "$IMPACT_DIR"
  last_green=$(cat "$IMPACT_DIR/last-green" 2>/dev/null || true)
  last_full_sha="" last_full_at=""
  [[ ! -s "$IMPACT_DIR/last-full" ]] || read -r last_full_sha last_full_at <"$IMPACT_DIR/last-full" || true
  if [[ "${VALIDATE_SCOPE:-}" == full ]]; then
    scope_note="every journey group: VALIDATE_SCOPE asks for a full round"
  elif [[ -e "$IMPACT_DIR/full-requested" ]]; then
    rm -f "$IMPACT_DIR/full-requested"
    scope_note="every journey group: $IMPACT_DIR/full-requested asked for a full round"
  elif [[ ! "$last_full_at" =~ ^[0-9]+$ ]]; then
    scope_note="every journey group: no full round is recorded"
  elif (( round_start - last_full_at >= FULL_EVERY_SECONDS )); then
    scope_note="every journey group: the last full round, of ${last_full_sha:0:7}, started $(( round_start - last_full_at ))s ago, and one runs every ${FULL_EVERY_SECONDS}s"
  elif [[ -z "$last_green" ]]; then
    scope_note="every journey group: no green round is recorded"
  elif ! picked=$(bash "$VALIDATE_DIR/journey-impact.sh" "$VALIDATE_DIR/$JOURNEY_IMPACT" "$CHECKOUT" "$last_green" "${2:-}" \
    "${JOURNEY_GROUPS[@]}" 2>"$IMPACT_DIR/reasons"); then
    impact_problem="the journey groups could not be picked from the paths changed since ${last_green:0:7}: $(tail -n 1 "$IMPACT_DIR/reasons")"
  else
    mapfile -t picked_groups < <(grep -v -e '^screens$' -e '^$' <<<"$picked" || true)
    screens_picked=""
    if grep -qx screens <<<"$picked"; then screens_picked=" and the screens"; fi
    if (( ${#picked_groups[@]} == ${#JOURNEY_GROUPS[@]} )) && [[ -n "$screens_picked" ]]; then
      scope_note="every journey group: the paths changed since ${last_green:0:7} reach all of them"
    else
      ROUND_SCOPE=selective
      scope_note="${#picked_groups[@]} of ${#JOURNEY_GROUPS[@]} journey groups$screens_picked, by the paths changed since ${last_green:0:7}"
      JOURNEY_GROUPS=("${picked_groups[@]}")
      [[ -n "$screens_picked" ]] || SCREENS_CMD=""
    fi
  fi
fi

# The custom domain of the app lifecycle journey: a name in a zone outside the platform, as
# a customer's is. The journey writes the TXT value of each run at VERIFY_RECORD in
# VERIFY_ZONE through the Cloudflare API; environments/<environment>.sh says which records
# are fixed.
# j13 reads the Stripe test mode keys the console runs on from STRIPE_FILE.
# The fixture repository the environment's GitHub App is installed on, and the App's keys
# (GITHUB_APP_FILE). The journeys that
# read the `sample` project connect it to the fixture and push commits there with a
# deploy key that can write to the fixture alone: to main, to deploy by push, and to the
# branch of its pull request PREVIEW_PR, which stays open, to update the preview.
# EDGE_FLEET_CONTEXT is the cluster that runs loop-edge, the fleet that serves custom
# domains in production, and CELL_CONTEXTS the cells: the app lifecycle journey reads the
# app's Rollout from the one that runs it. CLUSTER_CONTEXTS names every cluster, which the
# policy probes journey reads. DATABASE_ENTRY is the database address customers'
# apps connect to, empty where there is none, and POOLER_TARGET where the journey finds the
# tenant pooler inside the network, which no app may reach. CANARY_PAUSE_PERCENT is the share
# of the plans' canary pauses the API renders, which the journey checks the canary takes.
export LOOP_RUNTIME_DOGFOOD_GITHUB_APP_FILE="$GITHUB_APP_FILE"
export LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO LOOP_RUNTIME_DOGFOOD_FIXTURE_REMOTE LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE \
  LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR LOOP_RUNTIME_DOGFOOD_STRIPE_FILE LOOP_RUNTIME_DOGFOOD_CUSTOM_DOMAIN \
  LOOP_RUNTIME_DOGFOOD_VERIFY_ZONE LOOP_RUNTIME_DOGFOOD_VERIFY_RECORD LOOP_RUNTIME_DOGFOOD_DNS_TOKEN_FILE \
  LOOP_RUNTIME_DOGFOOD_EDGE_FLEET_CONTEXT LOOP_RUNTIME_DOGFOOD_DATABASE_ENTRY LOOP_RUNTIME_DOGFOOD_POOLER_TARGET \
  LOOP_RUNTIME_DOGFOOD_CANARY_PAUSE_PERCENT

sha="${2:-}"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo "usage: $0 <staging|preprod> <sha of the deployed commit>" >&2; exit 2; }
short=${sha:0:7}
LOGS="$STATE_DIR/logs"
mkdir -p "$LOGS"
log_file="$LOGS/$sha.validate.log"
service_logs="$LOGS/$sha.services"
# When the round started: the service logs a failed round keeps begin here.
round_started=$(date -u +%FT%TZ)

log() { printf '%s %s-validate: %s\n' "$(date -u +%FT%TZ)" "$ENVIRONMENT" "$*" >&2; }
fail() { log "error: $*"; exit 1; }

# The token GitHub calls carry: an installation token of the environment's GitHub App, minted or
# reused by infra/staging/github-token.sh; without the App, the token in TOKEN_FILE.
# It is read right before each call and reaches curl through a file descriptor, never
# the process list.
GITHUB_TOKEN_CMD="$(dirname "${BASH_SOURCE[0]}")/../staging/github-token.sh"
github_token() {
  GITHUB_APP_API="${GITHUB_APP_API:-$GITHUB_API}" GITHUB_APP_FALLBACK_TOKEN_FILE="$TOKEN_FILE" bash "$GITHUB_TOKEN_CMD"
}

# status <state> <description>: the validate status of the commit.
status() { status_of validate "$@"; }
# full_status <state> <description>: the validate-full status of the commit, which only a round
# of every group posts, where the environment picks the groups by impact (JOURNEY_IMPACT).
full_status() {
  [[ -n "${JOURNEY_IMPACT:-}" && "$ROUND_SCOPE" == full ]] && declared_round || return 0
  status_of validate-full "$@"
}

# status_of <validate|screens> <state> <description>: a commit status of the commit, or a line
# of the log in an environment that reports with its exit code.
status_of() {
  local body token context="$ENVIRONMENT/$1"
  shift
  [[ "$REPORT" == commit-status ]] || { log "$context $1: $2"; return 0; }
  token=$(github_token) || { log "error: no GitHub token to post $context $1 on $short"; return 1; }
  body=$(jq -n --arg state "$1" --arg description "${2:0:140}" --arg context "$context" \
    --arg target "$STATUS_URL_BASE" '{state: $state, description: $description, context: $context, target_url: $target}')
  curl -fsS --max-time 30 -H @<(printf 'Authorization: Bearer %s\n' "$token") -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" -H "Content-Type: application/json" -X POST "$GITHUB_API/repos/$REPO/statuses/$sha" -d "$body" >/dev/null \
    || { log "error: could not post $context $1 on $short"; return 1; }
}

# Where each group writes while it runs (infra/staging/journey-groups.sh), and the outputs of the
# suite and of the screen pass until they are joined into the log.
export JOURNEY_GROUPS_WORK_DIR="$STATE_DIR/validate/groups"
suite_out="" screens_out=""

# keep_partial_output: what the journeys and the screens had printed when the run was stopped, in
# the log, with a summary of it. A stopped suite ends its current journey and cleans up after
# itself, so it has up to 90 seconds to finish.
keep_partial_output() {
  [[ -n "$suite_out" ]] || return 0
  local i filter ended="" cut="" never="" passed failed
  for _ in $(seq 90); do
    pgrep -f "^$STATE_DIR/validate/dogfood.test " >/dev/null || break
    sleep 1
  done
  {
    for i in "${!JOURNEY_GROUPS[@]}"; do
      filter="${JOURNEY_GROUPS[i]}"
      if [[ ! -e "$JOURNEY_GROUPS_WORK_DIR/$i.out" ]]; then never+="${never:+; }$filter"; continue; fi
      # Refused for the round's deadline: its output says why, and it never ran.
      if [[ -e "$JOURNEY_GROUPS_WORK_DIR/$i.refused" ]]; then never+="${never:+; }$filter"; cat "$JOURNEY_GROUPS_WORK_DIR/$i.out"; continue; fi
      if [[ -s "$JOURNEY_GROUPS_WORK_DIR/$i.result" ]]; then ended+="${ended:+; }$filter"; else cut+="${cut:+; }$filter"; fi
      echo "=== journey group $((i + 1)): $filter"
      cat "$JOURNEY_GROUPS_WORK_DIR/$i.out"
    done
    echo "=== screens"
    cat "$screens_out"
  } >>"$log_file"
  passed=$(grep -chE '^• \[[0-9.]+ seconds\]' "$log_file" || true)
  failed=$(grep -chE '^• \[(FAILED|PANICKED|TIMEDOUT|INTERRUPTED)\]' "$log_file" || true)
  printf '%s\n' "the run of $short was stopped before its end: $passed specs had passed and $failed had failed" \
    "journey groups that ended: ${ended:-none}" "journey groups cut short: ${cut:-none}" \
    "journey groups never started: ${never:-none}" | tee -a "$log_file"
  rm -f "$suite_out" "$screens_out"
}

reported=""
watch_pid=""
on_exit() {
  local code=$?
  # The watch for failed specs ends with the run (watch_failures).
  [[ -z "$watch_pid" ]] || kill "$watch_pid" 2>/dev/null || true
  keep_partial_output || log "error: the output of the stopped run could not be kept"
  if [[ -z "$reported" ]]; then
    status failure "validation of $short stopped (exit $code); see $LOG_PLACE" || true
    full_status failure "validation of $short stopped (exit $code); see $LOG_PLACE" || true
  fi
  finish || { log "error: the run could not clean up after itself"; exit 1; }
}
trap on_exit EXIT
# A run stopped from outside still reports and cleans up. timeout signals the script and then its
# whole process group, and a second signal must not end the clean-up of the first.
trap 'trap "" TERM; exit 143' TERM

# identity_dir <name>: where the session and the token of a group's identity are kept. The
# validation identity keeps the paths it always had.
identity_dir() {
  if [[ "$1" == validate ]]; then
    echo "$STATE_DIR/validate"
  else
    echo "$STATE_DIR/validate/identities/$1"
  fi
}

# identity_email <name>: the address of a group's identity in Kratos.
identity_email() {
  if [[ "$1" == validate ]]; then
    echo "$LOOP_RUNTIME_DOGFOOD_IDENTITY_EMAIL"
  else
    echo "$IDENTITY-$1@getloopscale.com"
  fi
}

# identities: the identities of JOURNEY_GROUPS and of the screen pass, one per line, the
# validation identity first.
identities() {
  {
    echo validate
    printf '%s\n' "${JOURNEY_GROUPS[@]}" | sed 's/:.*//'
    echo "$SCREENS_IDENTITY"
    echo "$FIXTURE_IDENTITY"
  } | awk '!seen[$0]++'
}

# seed_token: the identities of the groups in Kratos (loop-runtime-ops seed
# admin-loop-runtime-dev, the dev seed pointed at the environment), then each session exchanged at
# loop-console for the bearer token the suite sends, written next to it (identity_dir). The
# validation identity's token is $LOOP_RUNTIME_DOGFOOD_JWT_PATH. The same seed writes the
# member identity's session to $MEMBER_SESSION and the peer's to $PEER_SESSION; the journeys
# that use them exchange them for tokens themselves, because a token names the team active
# when it is minted. The member's session is still exchanged once here: the API adds an
# address to a team directly only when its user has a row, which the first exchange makes, and
# invites it otherwise. After the 06:00 rebuild the member had none, and the Members screen,
# which runs beside the journeys, got an invite instead of the member's row (#1965).
#
# Where the environment names a console account, it is seeded last, with the password of
# $LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE: the seed reads the file itself, so the
# password is on no command line, in no environment and in no log. Its session is exchanged
# once, which gives the account its team. A second run finds the account as it left it and
# changes nothing (#706).
#
# It runs in a subshell inside an `if`, where bash ignores errexit: every step that can
# fail returns on its own.
seed_token() {
  kube_env
  local dir="$STATE_DIR/validate" port password code name home email
  (cd cmd/loop-runtime-ops && GOWORK=off go build -o "$dir/loop-runtime-ops" .) || return 1
  # The Kratos admin API is never exposed; it is reached through a port-forward.
  port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])') || return 1
  kubectl --context core -n loop-runtime-auth port-forward svc/ory-kratos-admin "$port:80" >/dev/null 2>&1 &
  # shellcheck disable=SC2064 # the pid of this port-forward, in the subshell that runs the step
  trap "kill $! 2>/dev/null || true" EXIT
  for _ in $(seq 30); do
    curl -fsS -o /dev/null "http://127.0.0.1:$port/health/ready" 2>/dev/null && break
    sleep 1
  done
  # seed_identity <email> <session file> [<password file>]: without a password file, the
  # identity gets a random password nobody keeps.
  seed_identity() {
    local password_file="${3:-}"
    password=""
    [[ -n "$password_file" ]] || password=$(head -c 48 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 40)
    CORE_CONTEXT=core KRATOS_ADMIN_URL="http://127.0.0.1:$port" EMAIL="$1" \
      SEED_PASSWORD="$password" SEED_PASSWORD_FILE="$password_file" PUBLIC_KRATOS_URL="$LOOP_RUNTIME_DOGFOOD_AUTH_URL" PUBLIC_CLOUD_URL="$LOOP_RUNTIME_DOGFOOD_APP_URL" \
      SESSION_FILE="$2" LOOP_RUNTIME_DEV_CREDENTIALS="$dir/no-dev-credentials.json" \
      "$dir/loop-runtime-ops" seed admin-loop-runtime-dev || return 1
    chmod 600 "$2"
  }
  # rate_limit_wait <headers file>: the seconds a 429 asks to wait, from Retry-After in
  # seconds or X-RateLimit-Reset as a Unix time (the console's limiter sets it), else 10;
  # always between 1 and 60.
  rate_limit_wait() {
    local retry reset seconds=10
    retry=$(tr -d '\r' <"$1" 2>/dev/null | awk -F': *' 'tolower($1) == "retry-after" { print $2; exit }')
    reset=$(tr -d '\r' <"$1" 2>/dev/null | awk -F': *' 'tolower($1) == "x-ratelimit-reset" { print $2; exit }')
    if [[ "$retry" =~ ^[0-9]+$ ]]; then
      seconds=$retry
    elif [[ "$reset" =~ ^[0-9]+$ ]]; then
      seconds=$(( reset - $(date +%s) + 1 ))
    fi
    (( seconds >= 1 )) || seconds=1
    (( seconds <= 60 )) || seconds=60
    echo "$seconds"
  }
  # exchange_token <home>: the session in <home>/session for a token in <home>/jwt.
  # loop-console exchanges at most 10 sessions a minute per client address, and this seed
  # exchanges one per identity and the member's, ten with the console account (#706). A 429 is waited
  # out (rate_limit_wait) and asked again, up to 5 attempts in all; past them the seed fails
  # with the status.
  exchange_token() {
    local attempt attempts=5 wait
    # The session cookie goes to curl through a file, never on a command line.
    printf 'Cookie: ory_kratos_session=%s\n' "$(<"$1/session")" >"$1/session-header" || return 1
    for (( attempt = 1; ; attempt++ )); do
      code=$(curl -sS --max-time 30 -D "$1/exchange.headers" -o "$1/exchange.json" -w '%{http_code}' -X POST \
        -H @"$1/session-header" "$LOOP_RUNTIME_DOGFOOD_CLOUD_URL/v1/auth/session/token") || code=000
      [[ "$code" == 429 && attempt -lt attempts ]] || break
      wait=$(rate_limit_wait "$1/exchange.headers")
      echo "POST /v1/auth/session/token answered HTTP 429; trying again in ${wait}s (attempt $attempt of $attempts)" >&2
      sleep "$wait"
    done
    rm -f "$1/session-header" "$1/exchange.headers"
    if [[ "$code" != 200 ]]; then
      echo "POST /v1/auth/session/token answered HTTP $code after $attempt attempts" >&2
      rm -f "$1/exchange.json"
      return 1
    fi
    jq -r '.access_token // empty' "$1/exchange.json" >"$1/jwt" || return 1
    rm -f "$1/exchange.json"
    chmod 600 "$1/jwt"
    [[ -s "$1/jwt" ]] || { echo "the session exchange returned no access_token" >&2; return 1; }
  }
  # The console admits a new account only for a granted address (getloopscale/loop-console#844),
  # and after the 06:00 rebuild no identity has a team: grant them all before the first seed.
  local granted=("$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL" "$LOOP_RUNTIME_DOGFOOD_PEER_EMAIL")
  while read -r name; do
    granted+=("$(identity_email "$name")")
  done < <(identities)
  # The console account too: the rebuild empties the list, and without a grant the account
  # gets no team and the console-admin journey is refused (#706).
  [[ -z "$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE" ]] || granted+=("$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL")
  bash infra/staging/grant-early-access.sh core validate "${granted[@]}" >/dev/null || { echo "the identities were not granted early access" >&2; return 1; }
  mkdir -p "$(dirname "$MEMBER_SESSION")" && chmod 700 "$(dirname "$MEMBER_SESSION")" || return 1
  seed_identity "$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL" "$MEMBER_SESSION" || return 1
  exchange_token "$(dirname "$MEMBER_SESSION")" || { echo "the member identity's session was not exchanged, so it has no user to add to a team" >&2; return 1; }
  mkdir -p "$(dirname "$PEER_SESSION")" && chmod 700 "$(dirname "$PEER_SESSION")" || return 1
  seed_identity "$LOOP_RUNTIME_DOGFOOD_PEER_EMAIL" "$PEER_SESSION" || return 1
  while read -r name; do
    home=$(identity_dir "$name")
    email=$(identity_email "$name")
    mkdir -p "$home" && chmod 700 "$home" || return 1
    seed_identity "$email" "$home/session" || return 1
    exchange_token "$home" || return 1
    echo "identity $name ($email) seeded; token written to $home/jwt"
  done < <(identities)
  [[ -n "$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE" ]] || return 0
  home="$STATE_DIR/validate/console-admin"
  email="$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_EMAIL"
  mkdir -p "$home" && chmod 700 "$home" || return 1
  seed_identity "$email" "$home/session" "$LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE" || return 1
  exchange_token "$home" || return 1
  echo "console account $email seeded from $LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE; its team exists"
}

# set_plan: puts the validation tenant on $PLAN. A tenant starts on Starter, whose 50
# builds a month the journeys use up in a day of deploys; after that every build is
# refused with HTTP 402 and the app lifecycle journey fails on a healthy staging.
#
# No API changes a plan without a payment, so the subscription is written to the database
# the way the dev seed writes it (loop-runtime-ops seed tenant-fixture), as the worker role (run_sql of the environment).
set_plan() {
  kube_env
  local tenant row name
  while read -r name; do
    tenant=$(jq -Rr 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | .tenant_id // empty' \
      "$(identity_dir "$name")/jwt") || return 1
    [[ -n "$tenant" ]] || { echo "the token of identity $name names no tenant" >&2; return 1; }
    row=$(run_sql -v tenant="$tenant" -v plan="$PLAN" <<'SQL'
INSERT INTO subscriptions (id, tenant_id, account_id, plan, status)
SELECT 'sub-validate-' || id, id, account_id, :'plan', 'active' FROM tenants WHERE id = :'tenant'
ON CONFLICT (account_id) DO UPDATE SET plan = EXCLUDED.plan, status = 'active', updated_at = now()
RETURNING plan;
SQL
    ) || return 1
    [[ "${row%%$'\n'*}" == "$PLAN" ]] || { echo "tenant $tenant is not in the database; its plan was not set" >&2; return 1; }
    echo "tenant $tenant of identity $name is on the $PLAN plan"
  done < <(identities)
}

# github_app_auth <dir>: writes <dir>/auth-header, the header of a call made as the environment's
# GitHub App: a JWT signed with the key in $GITHUB_APP_FILE. <dir> holds the key too, so it is the
# caller's 0700 temporary directory, which the caller removes.
github_app_auth() {
  local dir="$1" app_id now header payload jwt
  [[ -r "$GITHUB_APP_FILE" ]] || { echo "no GitHub App keys at $GITHUB_APP_FILE" >&2; return 1; }
  app_id=$(jq -er '."app-id"' "$GITHUB_APP_FILE") || return 1
  jq -er '."private-key"' "$GITHUB_APP_FILE" >"$dir/key.pem" || return 1
  b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
  now=$(date +%s)
  header=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
  payload=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 540)) "$app_id" | b64url)
  jwt="$header.$payload.$(printf '%s.%s' "$header" "$payload" | openssl dgst -sha256 -sign "$dir/key.pem" | b64url)" || return 1
  printf 'Authorization: Bearer %s\n' "$jwt" >"$dir/auth-header"
}

# bind_fixture_installation: binds the environment's App's installation on the fixture
# repository to the tenant of FIXTURE_IDENTITY, so the journeys can connect the fixture to
# `sample`. In the product a member binds it by authorizing the App on GitHub
# (POST /api/v1/integrations/github/installations/claim with the code GitHub returns),
# which needs a person at a browser; this step writes the row that claim writes, with
# that identity's user as the one who confirmed it. The claim itself is checked by hand.
#
# The installation is read from GitHub as the App (github_app_auth).
bind_fixture_installation() {
  kube_env
  local tenant user installation account kind row tmp
  tenant=$(jq -Rr 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | .tenant_id // empty' \
    "$(identity_dir "$FIXTURE_IDENTITY")/jwt") || return 1
  user=$(jq -Rr 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | .user_id // .sub // empty' \
    "$(identity_dir "$FIXTURE_IDENTITY")/jwt") || return 1
  [[ -n "$tenant" && -n "$user" ]] || { echo "the token of $FIXTURE_IDENTITY names no tenant or no user" >&2; return 1; }
  tmp=$(mktemp -d) && chmod 700 "$tmp" || return 1
  # shellcheck disable=SC2064 # the directory of this run, in the subshell that runs the step
  trap "rm -rf '$tmp'" EXIT
  github_app_auth "$tmp" || return 1
  curl -fsS --max-time 30 -H @"$tmp/auth-header" -H "Accept: application/vnd.github+json" \
    "$GITHUB_API/repos/$LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO/installation" >"$tmp/installation.json" \
    || { echo "the App is not installed on $LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO" >&2; return 1; }
  installation=$(jq -er '.id' "$tmp/installation.json") || return 1
  account=$(jq -er '.account.login' "$tmp/installation.json") || return 1
  kind=$(jq -er '.account.type' "$tmp/installation.json") || return 1
  row=$(run_sql -v tenant="$tenant" \
    -v user="$user" -v installation="$installation" -v account="$account" -v kind="$kind" <<'SQL'
INSERT INTO github_installations (id, account_login, account_type, tenant_id, verified_at, verified_by, created_at, updated_at)
SELECT :'installation'::bigint, :'account', :'kind', id, now(), :'user', now(), now() FROM tenants WHERE id = :'tenant'
ON CONFLICT (id) DO UPDATE SET account_login = EXCLUDED.account_login, account_type = EXCLUDED.account_type,
  tenant_id = EXCLUDED.tenant_id, verified_at = now(), verified_by = EXCLUDED.verified_by, updated_at = now()
RETURNING tenant_id;
SQL
  ) || return 1
  [[ "${row%%$'\n'*}" == "$tenant" ]] || { echo "tenant $tenant is not in the database; the installation was not bound" >&2; return 1; }
  echo "installation $installation of $LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO bound to the tenant $tenant of $FIXTURE_IDENTITY"
}

# clear_earlier_rounds: a round starts from no project. Staging is rebuilt every morning, but
# preprod is not, and a round that started from what the one before left failed on it: the
# `sample` journeys found the earlier round's `sample` with a failed first deploy and never
# deployed their own (#894). So every project the identities hold is deleted before any
# journey, FIXTURE_IDENTITY's `sample` included. Deleting a project leaves its repository
# connected (#456), and the platform connects a repository to one project at a time (409
# REPO_ALREADY_LINKED), so each project is disconnected first; either answers 404 when there
# is nothing to undo. The end of a run deletes nothing: the last round's projects stay to be
# looked at until the next round starts.
# Since #1011 the API deletes a project in the background and answers 202 with the deletion;
# follow_project_deletion reads it until it says deleted.
clear_earlier_rounds() {
  local name tmp code project url left
  tmp=$(mktemp -d) && chmod 700 "$tmp" || return 1
  # shellcheck disable=SC2064 # the directory of this run, in the subshell that runs the step
  trap "rm -rf '$tmp'" EXIT
  url="$LOOP_RUNTIME_DOGFOOD_CLOUD_URL/engine/api/v1/projects"
  while read -r name; do
    printf 'Authorization: Bearer %s\n' "$(<"$(identity_dir "$name")/jwt")" >"$tmp/auth-header" || return 1
    code=$(curl -sS --max-time 60 -o "$tmp/projects.json" -w '%{http_code}' -H @"$tmp/auth-header" "$url?limit=100") || code=000
    [[ "$code" == 200 ]] || { echo "GET the projects of identity $name answered HTTP $code: $(head -c 300 "$tmp/projects.json")" >&2; return 1; }
    while read -r project; do
      code=$(curl -sS --max-time 60 -o "$tmp/answer.json" -w '%{http_code}' -X DELETE -H @"$tmp/auth-header" "$url/$project/connect") || code=000
      case "$code" in
        200 | 204 | 404) ;;
        *) echo "DELETE the connection of the project $project of identity $name answered HTTP $code: $(head -c 300 "$tmp/answer.json")" >&2; return 1 ;;
      esac
      code=$(curl -sS --max-time 300 -o "$tmp/answer.json" -w '%{http_code}' -X DELETE -H @"$tmp/auth-header" "$url/$project") || code=000
      case "$code" in
        202)
          follow_project_deletion "$tmp" "$project" "$name" || return 1
          echo "deleted the project $project of identity $name, left by an earlier round"
          ;;
        200 | 204 | 404) echo "deleted the project $project of identity $name, left by an earlier round" ;;
        *) echo "DELETE the project $project of identity $name answered HTTP $code: $(head -c 300 "$tmp/answer.json")" >&2; return 1 ;;
      esac
    done < <(jq -r '.projects[].name' "$tmp/projects.json")
    code=$(curl -sS --max-time 60 -o "$tmp/projects.json" -w '%{http_code}' -H @"$tmp/auth-header" "$url?limit=100") || code=000
    left=$(jq -r '[.projects[].name] | join(", ")' "$tmp/projects.json" 2>/dev/null) || left="?"
    [[ "$code" == 200 && -z "$left" ]] || { echo "identity $name still holds projects after the deletes (HTTP $code): $left" >&2; return 1; }
  done < <(identities)
}

# follow_project_deletion TMP PROJECT IDENTITY: reads the deletion a DELETE answered with 202
# (in TMP/answer.json) every VALIDATE_PROJECT_DELETION_POLL_SECONDS until its state is
# deleted. It fails after VALIDATE_PROJECT_DELETION_WAIT_SECONDS, naming the step and the
# error the server keeps retrying.
follow_project_deletion() {
  local tmp=$1 project=$2 name=$3 status_url deletion_url state step last_error code deadline
  local poll=${VALIDATE_PROJECT_DELETION_POLL_SECONDS:-5} wait=${VALIDATE_PROJECT_DELETION_WAIT_SECONDS:-900}
  status_url=$(jq -r '.status_url // empty' "$tmp/answer.json" 2>/dev/null)
  if [[ -z "$status_url" ]]; then
    echo "DELETE the project $project of identity $name answered 202 without a status_url: $(head -c 300 "$tmp/answer.json")" >&2
    return 1
  fi
  # The API answers a path, which the console serves under /engine; an absolute URL is used as given.
  case "$status_url" in
    http://* | https://*) deletion_url=$status_url ;;
    *) deletion_url="$LOOP_RUNTIME_DOGFOOD_CLOUD_URL/engine$status_url" ;;
  esac
  deadline=$((SECONDS + wait))
  state=$(jq -r '.state // empty' "$tmp/answer.json")
  while [[ "$state" != deleted ]]; do
    if ((SECONDS >= deadline)); then
      step=$(jq -r '.step // empty' "$tmp/deletion.json" 2>/dev/null)
      last_error=$(jq -r '.last_error // empty' "$tmp/deletion.json" 2>/dev/null)
      echo "the deletion of the project $project of identity $name did not finish in ${wait}s (state ${state:-unknown}, step ${step:-none}, last error: ${last_error:-none}); see $status_url" >&2
      return 1
    fi
    sleep "$poll"
    code=$(curl -sS --max-time 60 -o "$tmp/deletion.json" -w '%{http_code}' -H @"$tmp/auth-header" "$deletion_url") || code=000
    if [[ "$code" != 200 ]]; then
      echo "GET $status_url for the project $project of identity $name answered HTTP $code: $(head -c 300 "$tmp/deletion.json" 2>/dev/null)" >&2
      return 1
    fi
    state=$(jq -r '.state // empty' "$tmp/deletion.json")
  done
}

# run_suite: the journeys of JOURNEY_GROUPS, the groups side by side. The suite is built
# once, and each group runs the built binary with its label filter (run_group).
# The app lifecycle journey bounds itself to 25 minutes (journeyBudget in its spec),
# inside the 30 minutes each group is given.
#
# The sign-up and recovery journeys read which mails Kratos handed to the provider. That
# is on the Kratos admin API, which is never exposed: it is reached through a
# port-forward that lasts as long as the suite.
run_suite() {
  kube_env
  local port kratos_pid store_pid=""
  port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])') || return 1
  kubectl --context core -n loop-runtime-auth port-forward svc/ory-kratos-admin "$port:80" >/dev/null 2>&1 &
  kratos_pid=$!
  # shellcheck disable=SC2064 # the pid of this port-forward, in the subshell that runs the step
  trap "kill $kratos_pid 2>/dev/null || true" EXIT
  for _ in $(seq 30); do
    curl -fsS -o /dev/null "http://127.0.0.1:$port/health/ready" 2>/dev/null && break
    sleep 1
  done
  if [[ -n "$METRICS_STORE_FORWARD" ]]; then
    local context namespace service remote store
    read -r context namespace service remote <<<"$METRICS_STORE_FORWARD"
    store=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])') || return 1
    kubectl --context "$context" -n "$namespace" port-forward "$service" "$store:$remote" >/dev/null 2>&1 &
    store_pid=$!
    # shellcheck disable=SC2064 # the port-forwards, in the subshell that runs the step
    trap "kill $kratos_pid $store_pid 2>/dev/null || true" EXIT
    export LOOP_RUNTIME_DOGFOOD_METRICS_STORE_URL="http://127.0.0.1:$store"
  fi
  export LOOP_RUNTIME_DOGFOOD_KRATOS_ADMIN_URL="http://127.0.0.1:$port"
  # The API's service on core, where the platform services that call its internal routes run
  # (plan-limits).
  local api_port api_pid
  api_port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])') || return 1
  kubectl --context core -n loop-runtime-system port-forward svc/loop-runtime-api "$api_port:3001" >/dev/null 2>&1 &
  api_pid=$!
  # shellcheck disable=SC2064 # the port-forwards, in the subshell that runs the step
  trap "kill $kratos_pid $api_pid ${store_pid:-} 2>/dev/null || true" EXIT
  for _ in $(seq 30); do
    curl -fsS -o /dev/null "http://127.0.0.1:$api_port/api/v1/health" 2>/dev/null && break
    sleep 1
  done
  export LOOP_RUNTIME_DOGFOOD_API_INTERNAL_URL="http://127.0.0.1:$api_port"
  export LOOP_RUNTIME_DOGFOOD_CELL_CONTEXTS="$CELL_CONTEXTS"
  export LOOP_RUNTIME_DOGFOOD_CLUSTER_CONTEXTS="$CLUSTER_CONTEXTS"
  # The journeys that sign up grant their addresses on this cluster first (GrantEarlyAccess).
  export LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT=core
  # The app lifecycle journey reads which source archive a build downloaded from its Workflow.
  export LOOP_RUNTIME_DOGFOOD_BUILD_CONTEXT=build
  export DOGFOOD_SUITE="$STATE_DIR/validate/dogfood.test"
  (cd infra/tests && GOWORK=off go test -c -tags=live -o "$DOGFOOD_SUITE" ./livetest/dogfood/) || return 1
  export -f run_group identity_dir
  export STATE_DIR
  bash infra/staging/journey-groups.sh run_group "${JOURNEY_GROUPS[@]}"
}

# run_group "<identity>: <label filter>": one group of journeys, acting as its identity, from
# the package's directory as go test runs a suite, with -test.v so a passing run logs its
# summary too. -ginkgo.fail-on-empty fails a filter that selects no spec, so a renamed label
# cannot turn the group into a green one with nothing run.
run_group() {
  local home code=0
  home=$(identity_dir "${1%%:*}")
  cd infra/tests/livetest/dogfood || return 1
  LOOP_RUNTIME_DOGFOOD_JWT_PATH="$home/jwt" LOOP_RUNTIME_DOGFOOD_SESSION_PATH="$home/session" \
    "$DOGFOOD_SUITE" -test.v -test.count=1 -test.timeout 30m -test.run TestDogfoodLive \
    -ginkgo.label-filter="${1#*: }" -ginkgo.fail-on-empty -ginkgo.v -ginkgo.no-color || code=$?
  return "$code"
}


# redact <from> <to> <relative path>...: each file under <from> written to <to> (the same
# directory redacts in place) with the secrets of the environment (secret_files of
# environments/<environment>.sh), every session and token the run made, and whatever has the
# shape of a credential taken out (redact.py).
redact() {
  local from="$1" to="$2" file
  shift 2
  local -a secrets=()
  while read -r file; do
    [[ -z "$file" ]] || secrets+=(--secret "$file")
  done < <(secret_files; find "$STATE_DIR/validate" -type f \( -name jwt -o -name session \) 2>/dev/null)
  python3 -I "$VALIDATE_DIR/redact.py" --from "$from" --to "$to" "${secrets[@]}" -- "$@"
}

# The services every journey goes through, as "<context> <namespace> <pod name prefix>"; no
# prefix takes every pod of the namespace. loop-runtime-tenant-databases holds the tenant
# clusters, their poolers, the database proxy and the restores loopdatabases asks for.
SERVICE_LOG_SOURCES=(
  "core loop-runtime-system loop-runtime-api"
  "core loop-runtime-system loop-console"
  "core loop-runtime-data-plane loopdatabases"
  "core loop-runtime-tenant-databases"
)

# keep_service_logs: once a journey failed, the logs since the round started of the services of
# SERVICE_LOG_SOURCES and of every pod in the namespaces of the failed groups' tenants, on every
# cluster, one file per pod in $service_logs, and what a container that restarted printed
# before. Staging's Loki keeps its logs in the emulator's memory, which the 06:00 rebuild empties:
# a delete that failed at 05:49 had nothing left to read by the time anyone looked (#926). The
# files are 0600, and a service's log can print a token, so they are redacted (redact) before the
# function returns, on staging as on preprod. A log that cannot be read is named in the validate
# log and does not change the result; logs that cannot be redacted are removed.
#
# keep_service_logs <directory> <group index>... does the same for the named groups, failed or
# not yet ended, into <directory>: the evidence bundle of a group whose spec just failed
# (announce_failure).
keep_service_logs() {
  kube_env
  local context namespace prefix pod i code result file dest="${1:-$service_logs}"
  local -a sources=("${SERVICE_LOG_SOURCES[@]}") groups=()
  if (( $# > 0 )); then
    groups=("${@:2}")
  else
    # The groups that failed.
    for i in "${!JOURNEY_GROUPS[@]}"; do
      read -r code _ <"$JOURNEY_GROUPS_WORK_DIR/$i.result" 2>/dev/null || code=1
      [[ "$code" == 0 ]] || groups+=("$i")
    done
  fi
  (umask 077; mkdir -p "$dest") || return 1
  chmod 700 "$dest"
  while read -r context namespace; do
    [[ -z "$namespace" ]] || sources+=("$context $namespace")
  done < <(tenant_namespaces "${groups[@]}")
  while read -r context namespace prefix; do
    while read -r pod; do
      [[ -n "$pod" && "$pod" == "$prefix"* ]] || continue
      result="$dest/$context.$namespace.$pod"
      (umask 077; kubectl --context "$context" --request-timeout=60s -n "$namespace" logs "pod/$pod" --all-containers --prefix \
        --timestamps --since-time="$round_started" </dev/null >"$result.log" 2>&1) ||
        echo "the logs of $pod in $namespace on $context could not be read: $(tail -n 1 "$result.log")"
      # Most pods never restarted, and have no logs of a container before.
      (umask 077; kubectl --context "$context" --request-timeout=60s -n "$namespace" logs "pod/$pod" --all-containers --prefix \
        --timestamps --since-time="$round_started" --previous </dev/null >"$result.previous.log" 2>/dev/null) || rm -f "$result.previous.log"
    done < <(kubectl --context "$context" --request-timeout=60s -n "$namespace" get pods \
      -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' </dev/null 2>/dev/null)
  done < <(printf '%s\n' "${sources[@]}" | awk '!seen[$0]++')
  local -a kept=()
  while read -r file; do kept+=("$file"); done < <(cd "$dest" && find . -type f -name '*.log' | sed 's|^\./||')
  if (( ${#kept[@]} > 0 )) && ! redact "$dest" "$dest" "${kept[@]}"; then
    rm -rf "$dest"
    echo "the logs of the services could not be redacted, and were removed"
    return 1
  fi
  echo "the logs of the services since $round_started are in $dest, redacted"
}

# tenant_namespaces <group index>...: the namespaces of the groups' tenants on every cluster, as
# "<context> <namespace>" lines, each tenant read from the token of the group's identity.
tenant_namespaces() {
  local i tenant context namespace
  for i in "$@"; do
    tenant=$(jq -Rr 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | .tenant_id // empty' \
      "$(identity_dir "${JOURNEY_GROUPS[i]%%:*}")/jwt" 2>/dev/null) || tenant=""
    [[ -n "$tenant" ]] || { echo "the group ${JOURNEY_GROUPS[i]%%:*} names no tenant; its namespaces were not read" >&2; continue; }
    for context in $CLUSTER_CONTEXTS; do
      while read -r namespace; do
        [[ -z "$namespace" ]] || echo "$context $namespace"
      done < <(kubectl --context "$context" --request-timeout=60s get namespaces -l "runtime.getloopscale.com/tenant=$tenant" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' </dev/null 2>/dev/null)
    done
  done
}

# A failed spec used to be known only when the round ended, 11 to 45 minutes after it failed in
# the red rounds of 2026-12-25 to 2026-12-31. watch_failures reads each group's output while the
# round runs, every FIRST_FAILURE_POLL seconds, and announces each group's first failed spec at
# once (announce_failure); the round goes on, and staging/validate keeps its meaning.
FIRST_FAILURE_POLL="${VALIDATE_FIRST_FAILURE_POLL_SECONDS:-2}"
FIRST_FAILURE_CMD="${VALIDATE_FIRST_FAILURE_CMD:-announce_failure}"
evidence_dir="$LOGS/$sha.evidence"

# failed_spec <group output>: the first spec the output reports failed, as Ginkgo prints it on
# the line after "• [FAILED] [<seconds>]", once that line is whole (it ends with the labels).
failed_spec() {
  awk 'found { if ($0 ~ /\]$/) print; exit } /^• \[(FAILED|PANICKED|TIMEDOUT|INTERRUPTED)\]/ { found = 1 }' "$1"
}

# watch_failures <stop file>: announces the first failed spec of each group as it appears, and a
# group that ended with a failure and no failed spec (a deadline refusal, a crash) once its
# result is written. Ends after one last pass once the stop file exists, and at once when the
# run that started it is gone.
watch_failures() {
  local stop="$1" i spec code last=""
  local -A told=()
  while :; do
    kill -0 "$$" 2>/dev/null || return 0
    [[ ! -e "$stop" ]] || last=yes
    for i in "${!JOURNEY_GROUPS[@]}"; do
      [[ -z "${told[$i]:-}" ]] || continue
      spec=""
      [[ ! -s "$JOURNEY_GROUPS_WORK_DIR/$i.out" ]] || spec=$(failed_spec "$JOURNEY_GROUPS_WORK_DIR/$i.out")
      if [[ -z "$spec" ]]; then
        read -r code _ <"$JOURNEY_GROUPS_WORK_DIR/$i.result" 2>/dev/null || continue
        [[ "$code" != 0 ]] || continue
        spec="journey group $((i + 1)) exited $code"
      fi
      told[$i]=yes
      "$FIRST_FAILURE_CMD" "$i" "$spec" || log "error: the failure of journey group $((i + 1)) on $short could not be announced"
    done
    [[ -z "$last" ]] || return 0
    sleep "$FIRST_FAILURE_POLL"
  done
}

# announce_failure <group index> <spec>: the evidence bundle of the group, in
# $evidence_dir/group-<n> (n as the log numbers the groups), and the staging/first-failure status
# that names the spec. The bundle holds the group's output so far (journey.log), a summary of the
# failure (failure.txt), the logs of the services and of the group's tenant namespaces since the
# round started (services/, keep_service_logs) and the events of those namespaces (events/).
# Everything in it is redacted as the service logs are, and it is private to root.
announce_failure() {
  local i="$1" spec="$2" n=$(( $1 + 1 )) bundle at context namespace file
  bundle="$evidence_dir/group-$n"
  at=$(date -u +%H:%MZ)
  (umask 077; mkdir -p "$evidence_dir" "$bundle/events") || return 1
  chmod 700 "$evidence_dir" "$bundle"
  (umask 077; cp "$JOURNEY_GROUPS_WORK_DIR/$i.out" "$bundle/journey.log" 2>/dev/null || : >"$bundle/journey.log")
  (umask 077; {
    echo "commit: $sha"
    echo "journey group $n: ${JOURNEY_GROUPS[i]}"
    echo "failed spec: $spec"
    echo "announced at: $(date -u +%FT%TZ)"
    echo "failure:"
    awk -v spec="$spec" 'found && /^  \[(FAILED|PANICKED|TIMEDOUT|INTERRUPTED)\] / && !/\] in \[/ { print; exit } $0 == spec { found = 1 }' "$bundle/journey.log"
  } >"$bundle/failure.txt")
  kube_env
  while read -r context namespace; do
    (umask 077; kubectl --context "$context" --request-timeout=60s -n "$namespace" get events --sort-by=.lastTimestamp \
      </dev/null >"$bundle/events/$context.$namespace.txt" 2>&1) ||
      echo "the events of $namespace on $context could not be read" >>"$bundle/failure.txt"
  done < <({ echo "core loop-runtime-system"; tenant_namespaces "$i" 2>>"$bundle/failure.txt"; } | awk '!seen[$0]++')
  keep_service_logs "$bundle/services" "$i" >>"$bundle/failure.txt" 2>&1 ||
    echo "the logs of the services could not be kept" >>"$bundle/failure.txt"
  local -a kept=()
  while read -r file; do kept+=("$file"); done < <(cd "$bundle" && find . -maxdepth 2 -type f \( -name '*.log' -o -name '*.txt' \) ! -path './services/*' | sed 's|^\./||')
  if ! redact "$bundle" "$bundle" "${kept[@]}"; then
    rm -rf "$bundle"
    log "error: the evidence of journey group $n on $short could not be redacted, and was removed"
    return 1
  fi
  log "journey group $n failed on $short: $spec; evidence in $bundle"
  echo "journey group $n failed: $spec; evidence in $bundle" >>"$log_file"
  status_of first-failure failure "failed at $at: ${spec% \[live*}"
}

# run_screens: the screen pass, in the Playwright image of the version
# infra/staging/screens/package.json pins. It shares the host's network, as the journeys
# do, and reads the Kratos session of SCREENS_IDENTITY. Where the machine also runs the
# platform, the pass waits up to five minutes for the host's memory and IO pressure to drop
# below SCREENS_MAX_MEMORY_PRESSURE and SCREENS_MAX_IO_PRESSURE (host-pressure.sh) and fails
# plainly if they do not.
# The container runs as the caller's user, with /work as its HOME for the npm cache, so the
# run can remove everything the pass wrote under $STATE_DIR/screens (#1039). The pass deploys
# the probe app of the journeys (fixtures/env-probe) to a project of its own (#1038).
run_screens() {
  local dir="$CHECKOUT/infra/staging/screens" work="$STATE_DIR/screens" pressure
  if [[ -n "${SCREENS_MAX_MEMORY_PRESSURE:-}${SCREENS_MAX_IO_PRESSURE:-}" ]]; then
    local gate=("$VALIDATE_DIR/host-pressure.sh" "$PRESSURE_DIR" "${SCREENS_MAX_MEMORY_PRESSURE:-}" "${SCREENS_MAX_IO_PRESSURE:-}") code check checks=11
    # Eleven checks, 30 s apart: the first that admits the host starts the pass.
    for check in $(seq "$checks"); do
      code=0; pressure=$("${gate[@]}") || code=$?
      (( code == 0 )) && break
      (( code == 1 )) || { echo "the host's pressure could not be checked; the screen pass did not run" >&2; return 1; }
      (( check < checks )) || { echo "$pressure; the host stayed under pressure and the screen pass did not run" >&2; return 1; }
      echo "$pressure; waiting before the screen pass"
      sleep 30
    done
    echo "$pressure"
  fi
  mkdir -p "$work" && chmod 700 "$work"
  # The Registration screen signs up delivered+screens-<run>@resend.dev; the console admits
  # that account only once its address is granted (getloopscale/loop-console#844).
  local run
  run=$(head -c 4 /dev/urandom | od -An -tx1 | tr -d ' \n')
  kube_env
  bash "$CHECKOUT/infra/staging/grant-early-access.sh" core validate "delivered+screens-$run@resend.dev" >/dev/null ||
    { echo "the screen pass's registration address was not granted early access" >&2; return 1; }
  local image=mcr.microsoft.com/playwright:v1.66.1-noble
  local pass='cp /screens/package.json /screens/package-lock.json /screens/pillars.json /screens/*.mjs . && npm ci --no-audit --no-fund && npx playwright test'
  local env=(-e HOME=/work -e SCREENS_RUN="$run"
    -e SCREENS_PROBE_DIR=/probe -e SCREENS_SESSION_FILE=/session -e SCREENS_BASE_URL="$LOOP_RUNTIME_DOGFOOD_APP_URL"
    -e SCREENS_AUTH_URL="$LOOP_RUNTIME_DOGFOOD_AUTH_URL" -e SCREENS_MCP_URL="$LOOP_RUNTIME_DOGFOOD_MCP_URL"
    -e SCREENS_IDENTITY_EMAIL="$(identity_email "$SCREENS_IDENTITY")" -e SCREENS_MEMBER_EMAIL="$LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL"
    -e SCREENS_REPORT_FILE=/work/report.json -e SCREENS_WORKERS="${SCREENS_WORKERS:-1}")
  if [[ -z "${SCREENS_DOCKER_ZONE:-}" ]]; then
    docker run --rm --init --ipc=host --network host --user "$(id -u):$(id -g)" \
      -v "$dir:/screens:ro" -v "$work:/work" -v "$LOOP_RUNTIME_DOGFOOD_SESSION_PATH:/session:ro" \
      -v "$CHECKOUT/infra/tests/livetest/dogfood/fixtures/env-probe:/probe:ro" \
      "${env[@]}" -w /work "$image" bash -c "$pass"
    return
  fi
  run_screens_on_zone_host "$run" "$image" "$pass" "${env[@]}"
}

# run_screens_on_zone_host <run> <image> <pass> <docker -e flags>...: the screen pass in a
# container on the Docker of the zone host of SCREENS_DOCKER_ZONE, read from
# SCREENS_DOCKER_HOSTS_FILE, so the browser takes no CPU from the host that runs the
# platform. A daemon on another host cannot bind this host's files, so the pass's files, the
# session and the probe app are copied into the container before it starts, and its report
# is copied back; the container is removed on every exit, so the session, a credential, never
# stays on the zone host. A zone host that cannot be reached fails the pass: it never runs on
# this host instead. The pressure gate above still reads this host, where the API and Kratos
# answer the pass, and where every 5xx it met came with memory and IO stalls (#1113).
# A SIGKILL (systemd past its stop timeout) runs no trap, so every container of the pass carries
# SCREENS_LABEL, and the containers an earlier killed pass left are removed before this one is
# created.
# It exports DOCKER_HOST and sets traps, so it runs only in the subshell of the screen pass: in
# the main shell, it would send the journeys' containers to the zone host too.
SCREENS_LABEL=loop-runtime.screens=1
run_screens_on_zone_host() {
  local run=$1 image=$2 pass=$3 docker_host code=0
  shift 3
  docker_host=$(jq -er --arg zone "$SCREENS_DOCKER_ZONE" '.zones[$zone].docker_host // empty' "$SCREENS_DOCKER_HOSTS_FILE") ||
    { echo "no Docker host is recorded for zone $SCREENS_DOCKER_ZONE in $SCREENS_DOCKER_HOSTS_FILE; the screen pass did not run" >&2; return 1; }
  export DOCKER_HOST=$docker_host
  SCREENS_CONTAINER="screens-$run"
  # shellcheck disable=SC2317 # run by the traps
  remove_screens_container() {
    [[ -n "${SCREENS_CONTAINER:-}" ]] || return 0
    docker rm -f "$SCREENS_CONTAINER" >/dev/null ||
      echo "error: the screen pass's container $SCREENS_CONTAINER could not be removed from $DOCKER_HOST" >&2
    SCREENS_CONTAINER=""
  }
  trap remove_screens_container EXIT
  trap 'exit 143' TERM INT
  local stale
  stale=$(docker ps -aq --filter "label=$SCREENS_LABEL") ||
    { echo "the containers earlier screen passes left on $DOCKER_HOST could not be listed" >&2; return 1; }
  if [[ -n "$stale" ]]; then
    # shellcheck disable=SC2086 # one container id per word
    docker rm -f $stale >/dev/null ||
      { echo "the containers earlier screen passes left on $DOCKER_HOST could not be removed" >&2; return 1; }
    echo "removed $(wc -w <<<"$stale") container(s) an earlier screen pass left on $DOCKER_HOST"
  fi
  docker create --name "$SCREENS_CONTAINER" --label "$SCREENS_LABEL" --init --ipc=host --network host "$@" -w /work "$image" bash -c "$pass" >/dev/null ||
    { echo "the screen pass's container could not be created on $DOCKER_HOST (zone $SCREENS_DOCKER_ZONE)" >&2; return 1; }
  docker cp -q "$CHECKOUT/infra/staging/screens/." "$SCREENS_CONTAINER:/screens" &&
    docker cp -q "$CHECKOUT/infra/tests/livetest/dogfood/fixtures/env-probe/." "$SCREENS_CONTAINER:/probe" &&
    docker cp -q "$LOOP_RUNTIME_DOGFOOD_SESSION_PATH" "$SCREENS_CONTAINER:/session" ||
    { echo "the screen pass's files could not be copied into its container on $DOCKER_HOST" >&2; return 1; }
  docker start -a "$SCREENS_CONTAINER" || code=$?
  if ! docker cp -q "$SCREENS_CONTAINER:/work/report.json" "$STATE_DIR/screens/report.json"; then
    echo "the screen pass left no report.json in its container on $DOCKER_HOST" >&2
    (( code != 0 )) || code=1
  fi
  remove_screens_container
  return "$code"
}

status pending "validating $short${scope_note:+: $scope_note}"
full_status pending "validating every journey group on $short"
mkdir -p "$STATE_DIR/validate" && chmod 700 "$STATE_DIR/validate"
log "validating $short (log: $log_file)"
bash "$VALIDATE_DIR/../staging/keep-previous-log.sh" "$log_file"
: >"$log_file"
chmod 600 "$log_file"
for entry in "${LEFT_OUT[@]}"; do echo "left out on $ENVIRONMENT: $entry"; done | tee -a "$log_file"
if [[ -n "$plan_problem" ]]; then
  echo "$plan_problem" | tee -a "$log_file"
  reported=yes
  status failure "the journey groups of $short could not be planned from $JOURNEY_DURATIONS; see $LOG_PLACE"
  fail "$short: the journey groups could not be planned from $JOURNEY_GROUPS_DURATIONS"
fi
if [[ -n "$impact_problem" ]]; then
  echo "$impact_problem" | tee -a "$log_file"
  cat "$IMPACT_DIR/reasons" >>"$log_file" 2>/dev/null || true
  reported=yes
  status failure "the journey groups of $short could not be picked by impact; see $LOG_PLACE"
  full_status failure "the journey groups of $short could not be picked by impact; see $LOG_PLACE"
  fail "$short: $impact_problem"
fi
if [[ -n "$scope_note" ]]; then
  echo "this round runs $scope_note" | tee -a "$log_file"
  if [[ "$ROUND_SCOPE" == selective ]]; then
    sed 's/^/  /' "$IMPACT_DIR/reasons" >>"$log_file"
    for group in "${JOURNEY_GROUPS[@]}"; do echo "  runs $group"; done | tee -a "$log_file"
  fi
fi
# A selective round whose paths reach no group builds no suite: the screens, if picked, still run.
if (( ${#JOURNEY_GROUPS[@]} == 0 )); then
  SUITE_CMD=true
fi
if [[ -n "$round_budget" ]]; then
  echo "the journey groups start longest first by $JOURNEY_DURATIONS; the round is given ${round_budget}s, until $(date -u -d "@$JOURNEY_GROUPS_DEADLINE" +%FT%TZ)" | tee -a "$log_file"
fi
prepare || fail "$short: $ENVIRONMENT is not ready to be validated"

if ! (cd "$CHECKOUT" && $TOKEN_CMD) >>"$log_file" 2>&1; then
  reported=yes
  status failure "could not seed the validation identity for $short; see $LOG_PLACE"
  fail "$short: the validation identity could not be seeded; see $log_file"
fi

if ! (cd "$CHECKOUT" && $PLAN_CMD) >>"$log_file" 2>&1; then
  reported=yes
  status failure "could not set the plan of the validation tenant for $short; see $LOG_PLACE"
  fail "$short: the plan of the validation tenant could not be set; see $log_file"
fi

if ! (cd "$CHECKOUT" && $BIND_CMD) >>"$log_file" 2>&1; then
  reported=yes
  status failure "could not bind the fixture's GitHub installation for $short; see $LOG_PLACE"
  fail "$short: the fixture's GitHub installation could not be bound to the tenant of its journeys; see $log_file"
fi

if ! (cd "$CHECKOUT" && $CLEAR_CMD) >>"$log_file" 2>&1; then
  reported=yes
  status failure "could not delete the projects an earlier round left for $short; see $LOG_PLACE"
  fail "$short: the projects an earlier round left could not be deleted; see $log_file"
fi

# The journeys and the screen pass run side by side, from the start: the pass acts as an
# identity no group shares. Each writes its own file, joined into the log in that order, so
# neither's lines land in the middle of the other's. The pass runs whatever the journeys did:
# a failed journey says nothing about the screens of the other pillars.
rm -rf "$JOURNEY_GROUPS_WORK_DIR" && mkdir -p "$JOURNEY_GROUPS_WORK_DIR"
suite_out=$(mktemp "$STATE_DIR/validate/suite.XXXXXX")
screens_out=$(mktemp "$STATE_DIR/validate/screens.XXXXXX")
(cd "$CHECKOUT" && $SUITE_CMD) >"$suite_out" 2>&1 &
suite_pid=$!
watch_stop="$STATE_DIR/validate/watch.stop"
rm -f "$watch_stop"
watch_failures "$watch_stop" &
watch_pid=$!
(
  [[ -n "$SCREENS_CMD" ]] || exit 0
  status_of screens pending "opening the console screens and running their actions on $short" || true
  cd "$CHECKOUT" && LOOP_RUNTIME_DOGFOOD_SESSION_PATH="$(identity_dir "$SCREENS_IDENTITY")/session" $SCREENS_CMD
) >"$screens_out" 2>&1 &
screens_pid=$!
suite_code=0
wait "$suite_pid" || suite_code=$?
touch "$watch_stop"
wait "$watch_pid" || log "error: the watch for failed specs on $short exited non-zero"
watch_pid=""
rm -f "$watch_stop"
screens_code=0
wait "$screens_pid" || screens_code=$?
cat "$suite_out" "$screens_out" >>"$log_file"
if (( suite_code != 0 )); then
  (cd "$CHECKOUT" && $SERVICE_LOGS_CMD) >>"$log_file" 2>&1 || log "error: the logs of the services of $short could not be kept"
fi
if [[ -z "$SCREENS_CMD" ]]; then
  log "no screen was opened on $short: only $ONLY_JOURNEY ran"
elif (( screens_code == 0 )); then
  status_of screens success "every console screen opened and ran its main action on $short" || true
else
  failed=$(grep -cE '^\s+✘' "$screens_out" || true)
  status_of screens failure "the screen pass failed on $short ($failed screens); see $LOG_PLACE" || true
fi
rm -rf "$suite_out" "$screens_out" "$JOURNEY_GROUPS_WORK_DIR"
suite_out="" screens_out=""

if (( suite_code == 0 )); then
  reported=yes
  if [[ -n "$SCREENS_ONLY" ]]; then
    status success "no $ENVIRONMENT journey ran on $short: a round of the screen pass alone"
  elif [[ "$ROUND_SCOPE" == selective ]]; then
    status success "$ENVIRONMENT journeys passed on $short: $scope_note"
  else
    status success "$ENVIRONMENT ${ONLY_JOURNEY:-journeys} passed on $short"
  fi
  full_status success "every $ENVIRONMENT journey group passed on $short"
  if [[ -n "${JOURNEY_IMPACT:-}" ]] && declared_round; then
    echo "$sha" >"$IMPACT_DIR/last-green"
    [[ "$ROUND_SCOPE" == full ]] && echo "$sha $round_start" >"$IMPACT_DIR/last-full"
  fi
  log "$short validated"
else
  code=$suite_code
  reported=yes
  failed=$(grep -cE '^\s*\[FAIL\]' "$log_file" || true)
  what="the $ENVIRONMENT journeys exited $code"
  (( failed > 0 )) && what="$failed $ENVIRONMENT journey specs failed"
  status failure "$what on $short; see $LOG_PLACE"
  full_status failure "$what on $short; see $LOG_PLACE"
  fail "$short: the $ENVIRONMENT journeys failed (exit $code); see $log_file"
fi
# With no status of its own, a failed screen pass fails the run.
if [[ "$REPORT" == exit-code ]] && (( screens_code != 0 )); then
  fail "$short: the screen pass failed (exit $screens_code); see $log_file"
fi
