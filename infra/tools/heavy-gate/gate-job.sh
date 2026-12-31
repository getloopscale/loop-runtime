#!/usr/bin/env bash
# SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
# Copyright 2025-2026 The LoopRuntime Authors
#
# gate-job.sh: one side of a heavy-run gate (heavy-gate.sh), run inside the job on a tree of
# loop-runtime at GATE_ROOT (/work by default) that heavy-run made a git commit (HEAVY_RUN_GIT=1).
# GATE_SUITES picks the suites, each writing <suite>.log, <suite>.fails and <suite>.blind there:
#
#   infra         infra/tests ./unit/ and ./charts/, one go test per shard of their
#                 testdata/ci-shards.tsv as ci.yml runs them, without the tests that call
#                 dockertest.Require
#   infra-<package>-<shard>
#                 one of those shards alone (infra-unit-0, infra-charts-2)
#   infra-unit, infra-charts
#                 every shard of the package at once, each on a copy of the tree (infra_package)
#   infra-helm    ci.yml's "Render the charts": the render tests of infra/tests/helm, behind the
#                 helm_render tag
#   infra-other   ci.yml's line for the other packages of infra/tests (the load clients, the
#                 journeys' offline tests and the rest), which run without Docker
#   infra-docker  only the tests that call dockertest.Require, for a job with a Docker daemon
#                 (HEAVY_RUN_DOCKER=1 on an EC2 runner)
#   pkg, api      go test ./... of pkg and api
#   build         ci.yml's build shard: go build, go vet and vet_tags.sh of every module
#   operators     go vet -tags kind,eks and go test of the operators module, with envtest
#                 (KUBEBUILDER_ASSETS of the job image), without the mutants, as ci.yml's
#                 operators job tests its packages
#   mutants       the packages of operators whose mutants (TestMutationsAreCaught) read a file the
#                 head changes: GATE-BLIND for each the gate gave no job of its own (#1976)
#   mutants-<n>   one of those jobs: a package's mutants, or one MUTATIONTEST_SHARD of them, as
#                 node_modules/.gate-mutant-parts names it
#   affected-<module>
#                 the fast gate's tests of one module: go test of the packages its plan lists in
#                 node_modules/.gate-affected-parts ("<part> <module> <pattern>..."), without the
#                 mutants (TestMutationsAreCaught), which the merge queue and the nightly run run
#   ops, secrets  ci.yml's ops and secrets shards: cmd/loop-runtime-ops but its secret scan,
#                 and the secret scan of the commits after GATE_BASE (SECRET_SCAN_SINCE)
#   api-db-0..4   ci.yml's tenant-isolation job against PostgreSQL and Gitea, for a job with a
#                 Docker daemon, in five shards (see api_db)
#
# CI is set, as in CI: a test that skips outside CI fails here instead.
#
# A test that cannot read the repository, find a tool CI has or reach a Docker daemon fails the
# same way on the head and on the base, and a package that outruns go test's timeout runs only
# part of its tests: a comparison of the two sides would show nothing. Such lines go to
# <suite>.blind, and the job exits 4 with a GATE-BLIND line. Otherwise it exits 0, whatever the
# tests did: gate-verdict.sh compares the sides. gate.done marks a job that ran to the end.
set -uo pipefail
root=${GATE_ROOT:-/work}
cd "$root" || exit 2
export CI=true GOWORK=off
# A package that does not build ([build failed]) or whose modules do not load ([setup failed]) ran
# none of its tests, on either side; a test that finds no Docker daemon did not run either.
blind_lines='could not locate repo root|not a git repository|is no commit of|dubious ownership|executable file not found|needs [a-z0-9-]+ on PATH|Cannot connect to the Docker daemon|docker does not answer|panic: test timed out|\[build failed\]|\[setup failed\]|could not read Username|^GATE-BLIND: '

# The private modules gate-dispatch.sh brought from the ops host, as a module proxy: a runner
# without the GitHub credential reads them there, and the public ones from the public proxy.
# It is moved out of the tree first, so that no test that walks the tree reads it.
gate_tmp=$(mktemp -d)
if [ -d "$root/node_modules/.gate-goproxy" ]; then
  mv "$root/node_modules/.gate-goproxy" "$gate_tmp/goproxy"
  [ -n "$(ls -A "$root/node_modules")" ] || rmdir "$root/node_modules"
  export GOPROXY="file://$gate_tmp/goproxy,https://proxy.golang.org" GOPRIVATE='' GONOPROXY='' GONOSUMDB=github.com/getloopscale
fi

# CI's Go workspace (.github/actions/private-go-workspace): go.work with the private contracts
# module checked out beside the tree, at the version api/go.mod requires. GOWORK=off resolves
# modules otherwise (cmd/loop-runtime-ops does not declare pgx, api/go.sum lacks lines go.work
# supplies), so the jobs use the same workspace, built outside the tree.
if [ -f "$root/go.work" ]; then
  contracts=github.com/getloopscale/contracts
  version=$(awk -v m="$contracts" '$1 == m { print $2; exit } $1 == "require" && $2 == m { print $3; exit }' "$root/api/go.mod")
  dir=$(cd "$root/api" && GOWORK=off go mod download -json "$contracts@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",$/\1/p')
  [ -n "$dir" ] && [ -d "$dir" ] || { echo "GATE-BLIND: cannot download $contracts@$version for CI's Go workspace"; exit 4; }
  cp -r "$dir" "$gate_tmp/loop-runtime-contracts"
  chmod -R u+w "$gate_tmp/loop-runtime-contracts"
  sed -E "s#\.\./loop-runtime-contracts#$gate_tmp/loop-runtime-contracts#; s#^([[:space:]]*)\./#\1$root/#" "$root/go.work" > "$gate_tmp/go.work"
  [ ! -f "$root/go.work.sum" ] || cp "$root/go.work.sum" "$gate_tmp/go.work.sum"
  export GOWORK=$gate_tmp/go.work
fi

git rev-parse --show-toplevel > /dev/null 2>&1 || { echo "GATE-BLIND: $root has no .git; start the job with HEAVY_RUN_GIT=1"; exit 4; }

# The tests of a package directory that call dockertest.Require(t) in their own body, as a -run
# pattern, empty when there are none: dockertest.Declared reads them from the package's syntax,
# and dockertest.Check keeps every test that runs docker among them. A base older than the list
# command has no declared test, so its Docker tests run where there is no daemon and fail there
# alone: base-only failures, which the verdict does not count.
docker_tests() {
  [ -d internal/dockertest/list ] || return 0
  go run ./internal/dockertest/list "./$1" || { echo "GATE-BLIND: the Docker tests of $1 cannot be listed" >&2; return 2; }
}

# fetch_charts: ci.yml's "Fetch the locked third-party charts", into LOOP_RUNTIME_CHART_CACHE: the
# chart tests download no chart (#2006). Both sides run this script, and a base older than the
# fetch command downloads its charts in the tests themselves, as its own CI did.
fetch_charts() {
  grep -q '^  fetch) ' "$root/infra/staging/chart-mirror.sh" 2> /dev/null || return 0
  (cd "$root" && bash infra/staging/chart-mirror.sh fetch "$LOOP_RUNTIME_CHART_CACHE") < /dev/null ||
    { echo "--- FAIL: chart-mirror.sh fetch"; return 1; }
}

# infra [<package> <shard>]: every shard of unit and charts, or that one shard.
infra() {
  local pkg shard tests docker r=0 pkgs=${1:-unit charts} only=${2:-}
  cd infra/tests || return 2
  export LOOP_RUNTIME_CHART_CACHE=$root/.chart-cache
  if [[ " $pkgs " == *" charts "* ]]; then
    fetch_charts || return 1
  fi
  for pkg in $pkgs; do
    docker=$(docker_tests "$pkg") || return 2
    # ci.yml runs the chart shards without the network (#2006); a base older than the script
    # runs them as its own CI did.
    blocked=()
    if [ "$pkg" = charts ] && [ -f ../../.github/scripts/without_network.sh ]; then
      go test -count=1 -run '^$' "./$pkg/" < /dev/null || { echo "--- FAIL: building ./$pkg/"; return 1; }
      # As ci.yml: the operators install contract lists the operators module's packages.
      go -C ../../operators mod download < /dev/null || { echo "--- FAIL: fetching the operators modules"; return 1; }
      blocked=(bash ../../.github/scripts/without_network.sh)
    fi
    while read -r shard; do
      [ -z "$only" ] || [ "$shard" = "$only" ] || continue
      tests=$(bash ../../.github/scripts/package_shard.sh tests "$pkg/testdata/ci-shards.tsv" "$shard") || return 2
      echo "=== shard $pkg $shard"
      "${blocked[@]}" go test -count=1 -v -run "$tests" ${docker:+-skip "$docker"} "./$pkg/" < /dev/null || { r=1; echo "--- FAIL: shard $pkg $shard"; }
    done < <(awk -F '\t' '!/^#/ { print $1 }' "$pkg/testdata/ci-shards.tsv" | sort -u)
  done
  return $r
}

# The modules ci.yml's build shard builds and vets, each build tag apart (vet_tags.sh).
modules=(./pkg/... ./api/... ./operators/... ./cmd/loop-runtime-ops/... ./infra/scripts/... ./infra/tests/...)
build() {
  local r=0
  go build "${modules[@]}" || { echo "--- FAIL: go build"; r=1; }
  go vet "${modules[@]}" || { echo "--- FAIL: go vet"; r=1; }
  bash .github/scripts/vet_tags.sh live,helm_render,kind,envtest,awsemulator,matrixissues "${modules[@]}" ||
    { echo "--- FAIL: go vet with each build tag"; r=1; }
  return $r
}

operators() {
  local r=0
  cd operators || return 2
  go vet -tags kind,eks ./... || { echo "--- FAIL: go vet -tags kind,eks of operators"; r=1; }
  go test -count=1 -skip '^TestMutationsAreCaught$' ./... || r=1
  return $r
}

# mutants: the operators suite skips TestMutationsAreCaught, which ci.yml's operators shards run,
# so the gate cannot say GREEN over a head that changes what a package's mutants read (#1976).
# gate-mutants.sh names those packages from node_modules/.gate-changed-files, the files the head
# changes against the base (none on the base). heavy-gate.sh gave each one jobs of its own,
# listed in node_modules/.gate-mutant-parts (mutant_shard runs them): a package it gave none,
# because the two lists disagree, is GATE-BLIND. A package whose mutants are behind the kind
# build tag is DEFERRED-TO-CI, to operator-apply-kind, which the verdict lists.
mutants() {
  local parts=$root/node_modules/.gate-mutant-parts reach verb pkg f jobs affected=0
  [ -f "$root/node_modules/.gate-changed-files" ] || { echo "GATE-BLIND: no list of the files the head changes ($root/node_modules/.gate-changed-files)"; return 2; }
  reach=$(bash "$(dirname "${BASH_SOURCE[0]}")/gate-mutants.sh" reach "$root") || { echo "GATE-BLIND: gate-mutants.sh cannot tell which mutants the head reaches"; return 2; }
  while read -r verb pkg f; do
    case $verb in
      defer) echo "DEFERRED-TO-CI operator-apply-kind operators/$pkg" ;;
      run)
        affected=$((affected + 1))
        jobs=0
        [ ! -f "$parts" ] || jobs=$(awk -v p="$pkg" '$2 == p' "$parts" | wc -l)
        if [ "$jobs" -gt 0 ]; then
          echo "mutants: the head changes $f, which the mutants of operators/$pkg read; $jobs jobs of the gate run them"
        else
          echo "GATE-BLIND: the head changes $f, which the mutants of operators/$pkg read, and the gate does not run them (#1976)"
        fi ;;
    esac
  done <<< "$reach"
  echo "mutants: $affected packages whose mutants read a file the head changes"
}

# mutant_shard <part>: the mutants of one package, or one shard of them, as ci.yml's
# operator-admission matrix runs them (MUTATIONTEST_SHARD), with the same go test timeout.
mutant_shard() {
  local row pkg shard
  row=$(awk -v j="$1" '$1 == j' "$root/node_modules/.gate-mutant-parts" 2> /dev/null) && [ -n "$row" ] ||
    { echo "GATE-BLIND: $1 is not in node_modules/.gate-mutant-parts"; return 2; }
  read -r _ pkg shard <<< "$row"
  [ "$shard" != - ] || shard=""
  cd operators || return 2
  MUTATIONTEST_SHARD=$shard go test -count=1 -v -run '^TestMutationsAreCaught$' "./$pkg/"
}

# affected <part>: the packages the fast gate's plan (affected_packages.py fast) lists for the
# part, in its module. A part the plan does not list is a blind spot, never a pass over nothing.
affected() {
  local row module patterns
  row=$(awk -v j="$1" '$1 == j' "$root/node_modules/.gate-affected-parts" 2> /dev/null) && [ -n "$row" ] ||
    { echo "GATE-BLIND: $1 is not in node_modules/.gate-affected-parts"; return 2; }
  read -r _ module patterns <<< "$row"
  [ -n "$patterns" ] || { echo "GATE-BLIND: the plan lists no package for $1"; return 2; }
  cd "$module" || return 2
  # shellcheck disable=SC2086 # the plan's package patterns, one word each
  go test -count=1 -skip '^TestMutationsAreCaught$' $patterns
}

# ci.yml's ops shard: every package of cmd/loop-runtime-ops but the secret scan, which the
# secrets suite runs on the commits after the gate's base, as the secrets shard does.
ops() {
  local pkgs
  cd cmd/loop-runtime-ops || return 2
  mapfile -t pkgs < <(go list ./... | grep -v '/internal/quality/trufflehogscan$')
  [ "${#pkgs[@]}" -gt 0 ] || { echo "GATE-BLIND: go list returned no package for cmd/loop-runtime-ops"; return 2; }
  go test -count=1 "${pkgs[@]}"
}

# The rest of ci.yml's infra shard in infra/tests, the same go test lines (#1973): a test reads
# ci.yml and fails when one of its lines there is missing here.
infra_helm() {
  cd infra/tests || return 2
  export LOOP_RUNTIME_CHART_CACHE=$root/.chart-cache
  if [ -f ../../.github/scripts/without_network.sh ]; then
    go test -tags helm_render -count=1 -run '^$' ./helm/... || return 1
    bash ../../.github/scripts/without_network.sh go test -tags helm_render -count=1 -p 1 ./helm/...
  else
    go test -tags helm_render -count=1 -p 1 ./helm/...
  fi
}

infra_other() {
  cd infra/tests || return 2
  export LOOP_RUNTIME_CHART_CACHE=$root/.chart-cache
  go test -count=1 ./internal/... ./testimages/ ./config/ ./e2e/ ./scripts/ ./secrets/ ./livetest/alertsignals/ ./livetest/chaos/ ./livetest/cleanroom/ ./livetest/counterproof/ ./livetest/dogfood/ ./livetest/platformcapacity/ ./performance/load/ ./performance/capacity/
}

# infra_package <package>: every shard of the package at once, each on a copy of the tree of its
# own, as CI runs each shard on a runner of its own: no shard shares a chart cache or a file it
# writes with another. Each copy runs this script for its one shard, and its output joins this
# suite's log.
infra_package() {
  local pkg=$1 shard dst pids=() shards=()
  # Built once first, so that the shards start on a warm build cache: from a cold one each shard
  # compiled the dependencies at once, and three compiles of aws-sdk-go-v2/service/ec2 passed the
  # 9g of a runner slot (infra-live #408). A build that fails here fails in every shard as well.
  (cd "$root/infra/tests" && go test -count=1 -run '^$' "./$pkg/") < /dev/null ||
    echo "gate-job.sh: building ./$pkg/ once before its shards failed; each shard reports it"
  while read -r shard; do
    dst=$gate_tmp/tree-$pkg-$shard
    # Owned by the job's user, as CI's checkout is owned by the runner's: git trusts it without
    # the safe.directory the image sets for /work alone, also in a test that runs git with an
    # environment of its own.
    cp -r --preserve=mode,timestamps,links "$root/." "$dst"
    rm -rf "$dst/.chart-cache"
    GATE_ROOT=$dst GATE_SUITES=infra-$pkg-$shard bash "${BASH_SOURCE[0]}" > "$dst.out" 2>&1 < /dev/null &
    pids+=("$!") shards+=("$shard")
  done < <(awk -F '\t' '!/^#/ && NF { print $1 }' "infra/tests/$pkg/testdata/ci-shards.tsv" | sort -u)
  for i in "${!pids[@]}"; do
    wait "${pids[$i]}"
    dst=$gate_tmp/tree-$pkg-${shards[$i]}
    cat "$dst.out" "$dst/infra-$pkg-${shards[$i]}.log"
  done
}

infra_docker() {
  local pkg docker r=0 blocked
  docker info > /dev/null 2>&1 || { echo "GATE-BLIND: no Docker daemon answers in this job; it needs HEAVY_RUN_DOCKER=1"; return 2; }
  cd infra/tests || return 2
  export LOOP_RUNTIME_CHART_CACHE=$root/.chart-cache
  for pkg in unit charts; do
    docker=$(docker_tests "$pkg") || return 2
    [ -n "$docker" ] || continue
    blocked=()
    if [ "$pkg" = charts ]; then
      fetch_charts || return 1
      # Without the network, as in ci.yml's chart shards, built first.
      if [ -f ../../.github/scripts/without_network.sh ]; then
        go test -count=1 -run '^$' "./$pkg/" || { echo "--- FAIL: building ./$pkg/"; return 1; }
        go -C ../../operators mod download || { echo "--- FAIL: fetching the operators modules"; return 1; }
        blocked=(bash ../../.github/scripts/without_network.sh)
      fi
    fi
    echo "=== docker $pkg $docker"
    "${blocked[@]}" go test -count=1 -v -run "$docker" "./$pkg/" || { r=1; echo "--- FAIL: docker $pkg"; }
  done
  return $r
}

# api-db: ci.yml's tenant-isolation job. PostgreSQL and Gitea at the images ci.yml pins, the
# roles and the migration chain, schema.gen.sql against the database the chain built, the
# posture in the catalogue, then the integration tests, the database tests of the api packages
# and the GitOps pusher, with the settings that turn a missing service into a failure instead of
# a skip. It needs a Docker daemon (HEAVY_RUN_DOCKER=1). A service that does not start, or a tool
# that does not install, is a blind spot; a step that fails is a failure.
#
# api_db <shard> runs one of five shards, each in a job and with a PostgreSQL of its own. Each go
# test has ten minutes, and a runner whose slots are all busy runs at a third of its speed: the
# mutants of TestWorkflowRunGuardsAreEachHeldByATest took 7m52s in one run, and a third of them
# took 431 s on a busy runner, beside the package's other tests, which then passed the ten minutes
# (2026-12-30). Shard 0 runs every other integration test and the steps that run once:
# schema.gen.sql, the posture, the database tests and the GitOps pusher. Shards 1 to 4 run a
# quarter of the mutants each (MUTATIONTEST_SHARD 0/4 to 3/4) and nothing else, on the roles and
# the migration chain they build. Their sum is the tenant-isolation job.
# shellcheck disable=SC2329 # roles, migrations and posture are called through step
api_db() {
  local shard=$1 wf=.github/workflows/ci.yml pg_image gitea_image pg gitea token r=0
  [[ $shard =~ ^[0-4]$ ]] || { echo "GATE-BLIND: api-db-$shard is not one of the shards 0 to 4"; return 2; }
  docker info > /dev/null 2>&1 || { echo "GATE-BLIND: no Docker daemon answers in this job; it needs HEAVY_RUN_DOCKER=1"; return 2; }
  pg_image=$(grep -m 1 -oE 'mirror\.gcr\.io/library/postgres:[^ ]+@sha256:[0-9a-f]{64}' "$wf")
  gitea_image=$(grep -m 1 -oE 'docker\.gitea\.com/gitea:[^ ]+@sha256:[0-9a-f]{64}' "$wf")
  [ -n "$pg_image" ] && [ -n "$gitea_image" ] || { echo "GATE-BLIND: $wf pins no PostgreSQL or Gitea image the gate knows"; return 2; }
  pg=gate-postgres-$$ gitea=gate-gitea-$$
  # shellcheck disable=SC2064 # the names are fixed now
  trap "docker rm -f $pg $gitea > /dev/null 2>&1" RETURN
  docker run -d --name "$pg" -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=loop_runtime_test -p 5432:5432 "$pg_image" > /dev/null ||
    { echo "GATE-BLIND: PostgreSQL did not start"; return 2; }
  if [ "$shard" = 0 ]; then
    docker run -d --name "$gitea" -e GITEA__security__INSTALL_LOCK=true -e GITEA__database__DB_TYPE=sqlite3 \
      -e GITEA__server__ROOT_URL=http://localhost:3000/ -e GITEA__server__HTTP_PORT=3000 -p 3000:3000 "$gitea_image" > /dev/null ||
      { echo "GATE-BLIND: Gitea did not start"; return 2; }
  fi
  for _ in $(seq 60); do docker exec "$pg" pg_isready -q -U postgres -h 127.0.0.1 && break; sleep 2; done
  docker exec "$pg" pg_isready -q -U postgres -h 127.0.0.1 || { echo "GATE-BLIND: PostgreSQL is not ready after 120 s"; return 2; }
  if [ "$shard" = 0 ]; then
    for _ in $(seq 60); do docker exec "$gitea" curl -fsS http://localhost:3000/api/healthz > /dev/null 2>&1 && break; sleep 2; done
    docker exec "$gitea" curl -fsS http://localhost:3000/api/healthz > /dev/null || { echo "GATE-BLIND: Gitea is not ready after 120 s"; return 2; }
  fi
  GOBIN=$gate_tmp/migrate go install -tags postgres github.com/golang-migrate/migrate/v4/cmd/migrate@v4.19.1 ||
    { echo "GATE-BLIND: golang-migrate v4.19.1 did not install"; return 2; }
  if [ "$shard" = 0 ]; then
    (cd cmd/loop-runtime-ops && go build -o "$gate_tmp/loop-runtime-ops" .) || { echo "--- FAIL: step build cmd/loop-runtime-ops"; return 1; }
  fi

  psql() { docker exec -i -e PGPASSWORD=postgres "$pg" psql -U postgres -h 127.0.0.1 -d loop_runtime_test -v ON_ERROR_STOP=1 "$@"; }
  step() { local name=$1; shift; echo "=== step $name"; "$@" || { echo "--- FAIL: step $name"; r=1; }; }
  roles() { psql -q < api/internal/db/testdata/test-roles.sql && psql -q -c "ALTER DATABASE loop_runtime_test OWNER TO loop_runtime"; }
  migrations() { "$gate_tmp/migrate/migrate" -path api/internal/db/migrations -database "postgres://loop_runtime:loop_runtime@localhost:5432/loop_runtime_test?sslmode=disable" up; }
  posture() {
    local rls forced open
    read -r rls forced open <<< "$(psql -tAF' ' -c "SELECT
      (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relrowsecurity),
      (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relforcerowsecurity),
      (SELECT count(*) FROM pg_policy p WHERE pg_get_expr(p.polqual, p.polrelid) LIKE '%IS NULL%' OR pg_get_expr(p.polqual, p.polrelid) LIKE '%''''::text%');")"
    echo "rls_enabled=$rls forced=$forced fail_open_policies=$open"
    [ "$open" -eq 0 ] && [ "$rls" -ge 30 ] && [ "$forced" -ge 30 ]
  }
  local owner='postgres://loop_runtime:loop_runtime@localhost:5432/loop_runtime_test?sslmode=disable'
  local api='postgres://loop_runtime_api:loop-runtime-api@localhost:5432/loop_runtime_test?sslmode=disable'
  local worker='postgres://loop_runtime_worker:loop-runtime-worker@localhost:5432/loop_runtime_test?sslmode=disable'
  local super='postgres://postgres:postgres@localhost:5432/loop_runtime_test?sslmode=disable'
  step "roles" roles
  step "migrations" migrations
  local guards='^TestWorkflowRunGuardsAreEachHeldByATest$' select step_name
  if [ "$shard" = 0 ]; then
    select=(-skip "$guards") step_name="integration, all but the workflow run guard mutants"
  else
    select=(-run "$guards") step_name="integration, workflow run guard mutants $((shard - 1))/4"
  fi
  step "$step_name" env -C api DATABASE_URL="$owner" LOOP_RUNTIME_API_DATABASE_URL="$api" LOOP_RUNTIME_WORKER_DATABASE_URL="$worker" \
    LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL="$super" LOOP_RUNTIME_RLS_AUDIT_REQUIRE=1 LOOP_RUNTIME_MIGRATE_BIN="$gate_tmp/migrate/migrate" \
    MUTATIONTEST_SHARD="$((shard > 0 ? shard - 1 : 0))/4" go test ./tests/integration/ -count=1 -v "${select[@]}"
  [ "$shard" = 0 ] || return $r
  step "schema.gen.sql matches the migrations" "$gate_tmp/loop-runtime-ops" quality render-schema-gen-sql --verify-container "$pg" --verify-database loop_runtime_test
  step "posture in the catalogue" posture
  step "database tests of the api packages" env -C api LOOP_RUNTIME_TEST_SERVICES=postgres DATABASE_URL="$owner" LOOP_RUNTIME_API_DATABASE_URL="$api" \
    LOOP_RUNTIME_WORKER_DATABASE_URL="$worker" LOOP_RUNTIME_E2E_DATABASE_URL="$worker" LOOP_RUNTIME_E2E_WORKER_DATABASE_URL="$worker" \
    LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL="$super" go test -count=1 -p 1 -v ./internal/db/... ./internal/lock/...
  docker exec -u git "$gitea" gitea admin user create --admin --username loop-runtime-ci \
    --password "$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')" --email ci@loop-runtime.test --must-change-password=false > /dev/null ||
    { echo "GATE-BLIND: the Gitea admin was not created"; return 2; }
  token=$(docker exec -u git "$gitea" gitea admin user generate-access-token --username loop-runtime-ci --token-name ci --scopes all --raw) ||
    { echo "GATE-BLIND: the Gitea token was not created"; return 2; }
  docker exec "$gitea" curl -fsS -X POST -H "Authorization: token $token" -H 'Content-Type: application/json' \
    -d '{"username":"loop-runtime"}' http://localhost:3000/api/v1/orgs > /dev/null || { echo "GATE-BLIND: the Gitea organization was not created"; return 2; }
  step "GitOps pusher against Gitea" env -C api LOOP_RUNTIME_TEST_SERVICES=gitea GITEA_TEST_URL=http://localhost:3000 GITEA_TEST_TOKEN="$token" \
    go test -count=1 -v ./internal/gitops/
  return $r
}

rc=0
rm -f "$root/gate.done"
for s in ${GATE_SUITES:-infra pkg api}; do
  case $s in
    infra) (infra) > "$root/$s.log" 2>&1 ;;
    infra-docker) (infra_docker) > "$root/$s.log" 2>&1 ;;
    infra-helm) (infra_helm) > "$root/$s.log" 2>&1 ;;
    infra-other) (infra_other) > "$root/$s.log" 2>&1 ;;
    api-db-*) (api_db "${s#api-db-}") > "$root/$s.log" 2>&1 ;;
    infra-unit | infra-charts) (infra_package "${s#infra-}") > "$root/$s.log" 2>&1 ;;
    infra-unit-[0-9]* | infra-charts-[0-9]*)
      part=${s#infra-}
      (infra "${part%-*}" "${part##*-}") > "$root/$s.log" 2>&1 ;;
    build) (build) > "$root/$s.log" 2>&1 ;;
    operators) (operators) > "$root/$s.log" 2>&1 ;;
    ops) (ops) > "$root/$s.log" 2>&1 ;;
    mutants) (mutants) > "$root/$s.log" 2>&1 ;;
    mutants-[0-9]*) (mutant_shard "$s") > "$root/$s.log" 2>&1 ;;
    affected-*) (affected "$s") > "$root/$s.log" 2>&1 ;;
    # As the pull request the gate stands for: the scan reads a base on that event alone.
    secrets) (cd cmd/loop-runtime-ops && GITHUB_EVENT_NAME=pull_request SECRET_SCAN_SINCE=${GATE_BASE:?the secrets suite needs GATE_BASE} go test -count=1 ./internal/quality/trufflehogscan/) > "$root/$s.log" 2>&1 ;;
    pkg) (cd pkg && go test -count=1 ./...) > "$root/$s.log" 2>&1 ;;
    api) (cd api && go test -count=1 ./...) > "$root/$s.log" 2>&1 ;;
    *) echo "gate-job.sh: unknown suite $s" >&2; exit 2 ;;
  esac
  code=$?
  echo "$s rc=$code"
  # A suite returns 2 when it could not start (a directory, a tool or a list it needs is missing).
  [ "$code" != 2 ] || echo "GATE-BLIND: $s could not run (it returned 2; see $s.log)" >> "$root/$s.log"
  grep -E '^(--- FAIL|FAIL\s)' "$root/$s.log" | sed 's/ (.*//; s/\t[0-9.]*s$//' | sort -u > "$root/$s.fails"
  # A check the gate leaves to CI, which the verdict lists beside its verdict.
  { grep '^DEFERRED-TO-CI ' "$root/$s.log" || [ $? = 1 ]; } > "$root/$s.deferred"
  if grep -E "$blind_lines" "$root/$s.log" > "$root/$s.blind"; then
    echo "GATE-BLIND: $s has $(wc -l < "$root/$s.blind") lines of tests that cannot read the repository, find a tool, reach Docker or finish in time (see $s.blind), the first: $(head -n 1 "$root/$s.blind")"
    rc=4
  fi
done
echo "rc=$rc" > "$root/gate.done"
echo GATE-DONE
exit $rc
