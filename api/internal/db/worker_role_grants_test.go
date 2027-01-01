// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// loop_runtime_worker is the one role that may cross tenants under fail-closed Row
// Level Security (migration 000062): the background loops and the lookups
// that span tenants run on it. Migration 000023 granted it an explicit table
// list, and every table created after it was left with no privilege at all —
// nothing failed until a cross-tenant path reached one of them in production
// and was refused with `permission denied` (issue #385).
//
// This test confronts the two sources that must agree, without a database:
// the privileges the migrations grant loop_runtime_worker, and the tables and verbs
// the engine's SQL executes (the sqlc query files plus every SQL string
// literal in the api module). The privileges are least privilege derived from
// the code, so the rule is one-directional: every (table, verb) the engine
// runs must be granted, except on a table the engine touches ONLY on the
// request pool — declared below with the evidence, and required to hold no
// grant at all.
//
// What it cannot see: SQL assembled at runtime (a table name spliced in with
// fmt.Sprintf) and which pool a given statement runs on. The second is why
// the request-only tables are a declaration rather than a derivation: pool
// assignment is a runtime value threaded through transactions, and a
// store-level approximation flags tables no background path ever touches
// (setupStores builds every store on the background pool, including ones no
// loop receives). tests/integration/worker_role_grants_test.go exercises the
// real paths as loop_runtime_worker.

// requestPoolOnly lists the tables the engine queries but never on the
// cross-tenant pool. Each carries the evidence; the test also requires that
// loop_runtime_worker holds no privilege on it.
var requestPoolOnly = map[string]string{
	"delivery_cell_states": "read only through PostgresDeliveryOutbox.CellStates and " +
		"DeliveryDeadlines, which take the tenant from the request (dbtx.TenantScope) and run on the " +
		"request pool; the worker learns a status version only from delivery_status_versions, and " +
		"000107 revokes its SELECT so it never reads a version in the transaction that moved it",
	"preview_slot": "read and written only through StoreDeps.PreviewSlotStore of the request " +
		"stores (cmd/setup_server.go newEnvironmentHandler and wirePreviews, cmd/setup_github.go " +
		"preview service); backgroundloops.Deps carries no preview slot store and the controller " +
		"builds none",
	"team_invites": "written and read only through PostgresTeamStore and PostgresPlanUsageStore, " +
		"which cmd/setup_server.go and cmd/main.go build over the request pool for the team " +
		"endpoints and the seat quota; a tenant eviction removes the invites by the ON DELETE " +
		"CASCADE of migration 000097, and no background loop reads them",
}

// requestPoolOnlyWrites lists the tables the cross-tenant role reads but the engine writes only
// on the request pool. Each carries the evidence; the test also requires that
// loop_runtime_worker holds no INSERT, UPDATE or DELETE on it.
var requestPoolOnlyWrites = map[string]string{
	"rollbacks": "written only through the RollbackStoreSqlc that cmd/setup_orchestrator.go builds " +
		"over the request pool, for the rollback orchestrator; a rollback is closed by the " +
		"request's own context, which carries the tenant, and delivery_claim_ended_rollbacks " +
		"counts one as the schema's owner. The decision worker reads it across tenants " +
		"(DeliveredRollbackRelease) in the transaction that activates any operation that is no deploy",
}

// writeVerbs are the verbs a request-only write declaration excuses.
var writeVerbs = []string{"INSERT", "UPDATE", "DELETE"}

// requestPoolOnlyFunctions lists the functions the engine calls but never on the
// cross-tenant pool. Each carries the evidence; the test also requires that
// loop_runtime_worker cannot execute it.
var requestPoolOnlyFunctions = map[string]string{
	"workflow_start": "called only by PostgresWorkflowRuns.Start, which runs the owner's request " +
		"on the request pool under the tenant's scope; a workflow starts only from StartRun " +
		"(plan section 6.9), never from a background loop",
	"workflow_retry": "called only by PostgresWorkflowRuns.Retry on the request pool: a new " +
		"attempt is the owner's request, and nothing retries a run on its own",
	"workflow_run_resolve": "called only by PostgresWorkflowRuns.Resolve on the request pool: " +
		"only the owner ends a run held as Unknown",
	"delivery_configuration_version": "called only by PostgresDeliveryOutbox.ConfigurationVersion " +
		"in the request's transaction, under the tenant's scope, which the function requires " +
		"(delivery_configuration_operations): the caller that renders a deploy before it asks reads it, never a background loop",
}

// A statement the engine runs, and where it was found.
type engineStatement struct {
	origin string
	sql    string
}

// A privilege one statement needs on one table, or EXECUTE on one function.
type tableAccess struct {
	table string
	verb  string
}

func TestTheCrossTenantRoleHoldsEveryPrivilegeTheEngineSQLNeeds(t *testing.T) {
	apiRoot := apiModuleRoot(t)
	schema := replayWorkerGrants(t, filepath.Join(apiRoot, "internal", "db", "migrations"))
	statements := engineStatements(t, apiRoot)
	if len(statements) < 100 {
		t.Fatalf("found %d engine SQL statements; the scan is not reading the query files", len(statements))
	}

	missing := map[string][]string{}
	for _, st := range statements {
		for _, a := range accessesOf(st.sql, schema.tables, schema.functions) {
			if _, onlyRequest := requestPoolOnly[a.table]; onlyRequest {
				continue
			}
			if _, onlyRequest := requestPoolOnlyWrites[a.table]; onlyRequest && slices.Contains(writeVerbs, a.verb) {
				continue
			}
			if _, onlyRequest := requestPoolOnlyFunctions[a.table]; onlyRequest && a.verb == "EXECUTE" {
				continue
			}
			if a.verb == "EXECUTE" {
				if !schema.functionExecute[a.table] && !schema.functionPublic[a.table] {
					key := "EXECUTE ON FUNCTION " + a.table
					missing[key] = append(missing[key], st.origin)
				}
				continue
			}
			if schema.tableGrants[a.table][a.verb] {
				continue
			}
			if cols, ok := schema.columnGrants[a.table][a.verb]; ok && a.verb == "UPDATE" {
				// A column privilege covers a statement only if it covers every column the
				// statement sets.
				set := updatedColumns(st.sql, a.table)
				if len(set) == 0 {
					set = []string{"<columns not found>"}
				}
				// A SET item the extractor cannot read stands for a column it did not see.
				for _, c := range set {
					if !cols[c] {
						key := "UPDATE (" + c + ") ON " + a.table
						missing[key] = append(missing[key], st.origin)
					}
				}
				continue
			}
			{
				key := a.verb + " ON " + a.table
				missing[key] = append(missing[key], st.origin)
			}
			if a.verb == "INSERT" {
				if seq, ok := schema.serialSequence[a.table]; ok && !schema.sequenceUsage[seq] {
					key := "USAGE ON SEQUENCE " + seq
					missing[key] = append(missing[key], st.origin)
				}
			}
		}
	}
	for _, key := range sortedKeys(missing) {
		t.Errorf("loop_runtime_worker lacks %s, which the engine runs (%s); grant it in a new migration, "+
			"or, if no cross-tenant path runs it, declare the table in requestPoolOnly with the evidence",
			key, strings.Join(uniqueSorted(missing[key]), ", "))
	}
}

// A request-only declaration is a claim that the cross-tenant role needs
// nothing on the table. The claim is checked both ways: the role holds no
// privilege there, and the engine still queries the table (a stale entry
// would silently excuse whatever query appears on it next).
func TestTheRequestOnlyTablesGrantTheCrossTenantRoleNothing(t *testing.T) {
	apiRoot := apiModuleRoot(t)
	schema := replayWorkerGrants(t, filepath.Join(apiRoot, "internal", "db", "migrations"))
	queried, written := map[string]bool{}, map[string]bool{}
	for _, st := range engineStatements(t, apiRoot) {
		for _, a := range accessesOf(st.sql, schema.tables, schema.functions) {
			queried[a.table] = true
			if slices.Contains(writeVerbs, a.verb) {
				written[a.table] = true
			}
		}
	}
	for _, table := range sortedKeys(requestPoolOnlyWrites) {
		if _, whole := requestPoolOnly[table]; whole {
			t.Errorf("requestPoolOnlyWrites names %q, which requestPoolOnly declares whole; keep one entry", table)
		}
		if !written[table] {
			t.Errorf("requestPoolOnlyWrites names %q, which no engine statement writes; remove the entry", table)
		}
		for _, verb := range writeVerbs {
			if schema.tableGrants[table][verb] || len(schema.columnGrants[table][verb]) > 0 {
				t.Errorf("loop_runtime_worker holds %s on %q, whose writes are declared request-only; revoke it in a new migration", verb, table)
			}
		}
	}
	for _, table := range sortedKeys(requestPoolOnly) {
		if !schema.tables[table] {
			t.Errorf("requestPoolOnly names %q, which no migration creates", table)
		}
		if !queried[table] {
			t.Errorf("requestPoolOnly names %q, which no engine statement queries; remove the entry", table)
		}
		if granted := sortedKeys(schema.tableGrants[table]); len(granted) > 0 {
			t.Errorf("loop_runtime_worker holds %v on %q, declared request-only; revoke it in a new migration", granted, table)
		}
		for verb, cols := range schema.columnGrants[table] {
			if len(cols) > 0 {
				t.Errorf("loop_runtime_worker holds %s %v on %q, declared request-only; revoke it in a new migration", verb, sortedKeys(cols), table)
			}
		}
	}
	for _, fn := range sortedKeys(requestPoolOnlyFunctions) {
		if !schema.functions[fn] {
			t.Errorf("requestPoolOnlyFunctions names %q, which no migration creates", fn)
		}
		if !queried[fn] {
			t.Errorf("requestPoolOnlyFunctions names %q, which no engine statement calls; remove the entry", fn)
		}
		if schema.functionExecute[fn] || schema.functionPublic[fn] {
			t.Errorf("loop_runtime_worker can execute %q, declared request-only; revoke it in a new migration", fn)
		}
	}
}

// The parser must see the grants it is judged by. Pinned against migration
// 000023 and 000046, whose grants are known, so a regex that silently stopped
// matching cannot turn the test above green.
func TestTheGrantReplayReadsTheKnownWorkerGrants(t *testing.T) {
	schema := replayWorkerGrants(t, filepath.Join(apiModuleRoot(t), "internal", "db", "migrations"))
	for _, want := range []tableAccess{
		{"builds", "DELETE"}, {"tenants", "SELECT"}, {"work_queue", "INSERT"},
		{"metering_cursor", "UPDATE"}, {"metering_config", "SELECT"},
	} {
		if !schema.tableGrants[want.table][want.verb] {
			t.Errorf("replay lost %s on %s", want.verb, want.table)
		}
	}
	if schema.tableGrants["metering_config"]["UPDATE"] {
		t.Error("replay invented UPDATE on metering_config; 000046 grants SELECT only")
	}
	// 000092 grants the delivery tables SELECT only, and EXECUTE on the functions of the
	// worker's part.
	for _, table := range []string{"delivery_environments", "delivery_revisions", "delivery_commands",
		"delivery_retired_uids", "delivery_cell_observations", "delivery_cell_observation_sessions"} {
		if !schema.tableGrants[table]["SELECT"] || schema.tableGrants[table]["INSERT"] || schema.tableGrants[table]["UPDATE"] ||
			len(schema.columnGrants[table]["UPDATE"]) > 0 {
			t.Errorf("replay read the grants on %s as %v and columns %v; 000092, 000093, 000099, 000103, 000105 and 000107 grant SELECT only", table,
				schema.tableGrants[table], schema.columnGrants[table])
		}
	}
	if !schema.functions["delivery_claim_commands"] || !schema.functionExecute["delivery_claim_commands"] ||
		!schema.functionExecute["delivery_record_revision"] {
		t.Error("replay lost 000092's EXECUTE grants to the worker")
	}
	for _, fn := range []string{"delivery_acknowledge_command", "delivery_report_status", "delivery_status_versions",
		"delivery_observe_cell", "delivery_report_unobservable"} {
		if !schema.functions[fn] || !schema.functionExecute[fn] || schema.functionPublic[fn] {
			t.Errorf("replay read %s as created %v, worker EXECUTE %v, PUBLIC %v; 000093, 000099 and 000105 grant it to the worker only",
				fn, schema.functions[fn], schema.functionExecute[fn], schema.functionPublic[fn])
		}
	}
	if !schema.functions["delivery_current_claim"] || schema.functionExecute["delivery_current_claim"] ||
		schema.functionPublic["delivery_current_claim"] {
		t.Error("replay left EXECUTE on delivery_current_claim; 000092 revokes it from PUBLIC and grants it to no serving role")
	}
	if !schema.functionPublic["metering_period_of"] {
		t.Error("replay lost the EXECUTE every new function gives PUBLIC")
	}
	if !schema.sequenceUsage["audit_log_id_seq"] {
		t.Error("replay lost 000023's grant on the sequences that existed before it")
	}
	// 000083 renamed deploy_events to platform_events, with the INSERT 000068 granted on it.
	if schema.tables["deploy_events"] || !schema.tables["platform_events"] {
		t.Error("replay did not follow 000083's rename of deploy_events to platform_events")
	}
	if !schema.tableGrants["platform_events"]["INSERT"] || !schema.sequenceUsage["platform_events_id_seq"] {
		t.Error("replay lost 000068's grants on deploy_events across 000083's rename")
	}
}

// The access extractor is what the first test trusts; these pin the shapes
// the engine's SQL actually uses.
func TestTheAccessExtractorReadsTheVerbsOfEachStatementShape(t *testing.T) {
	tables := map[string]bool{"accounts": true, "tenants": true, "builds": true, "releases": true,
		"metering_cursor": true, "leader_generations": true, "cost_counters": true}
	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{"insert on conflict do nothing", "INSERT INTO accounts (id) VALUES ($1) ON CONFLICT (owner_id) DO NOTHING",
			[]string{"INSERT accounts"}},
		{"select with subselect", "SELECT id FROM tenants WHERE account_id = (SELECT id FROM accounts WHERE owner_id=$1)",
			[]string{"SELECT accounts", "SELECT tenants"}},
		{"delete with subselect", "DELETE FROM releases WHERE build_id IN (SELECT id FROM builds WHERE tenant_id = ANY($1))",
			[]string{"DELETE releases", "SELECT builds", "SELECT releases"}},
		{"row lock is not an update", "SELECT id FROM builds WHERE id=$1 FOR UPDATE",
			[]string{"SELECT builds"}},
		{"upsert", "INSERT INTO tenants (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET slug = EXCLUDED.slug",
			[]string{"INSERT tenants", "SELECT tenants", "UPDATE tenants"}},
		{"data-modifying CTE", "WITH adv AS (UPDATE metering_cursor SET x = now() WHERE a = @gen AND @gen = " +
			"(SELECT generation_id FROM leader_generations) RETURNING 1) INSERT INTO cost_counters (a) SELECT 1 FROM adv",
			[]string{"INSERT cost_counters", "SELECT leader_generations", "SELECT metering_cursor", "UPDATE metering_cursor"}},
		{"returning", "INSERT INTO builds (id) VALUES ($1) RETURNING id",
			[]string{"INSERT builds", "SELECT builds"}},
		{"function argument is not a table", "SELECT EXTRACT(EPOCH FROM now()) FROM builds",
			[]string{"SELECT builds"}},
		{"a migration's function call", "SELECT * FROM public.claim_jobs($1, 30) AS c(id)",
			[]string{"EXECUTE claim_jobs"}},
	}
	functions := map[string]bool{"claim_jobs": true}
	for _, c := range cases {
		var got []string
		for _, a := range accessesOf(c.sql, tables, functions) {
			got = append(got, a.verb+" "+a.table)
		}
		sort.Strings(got)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: accesses = %v; want %v", c.name, got, c.want)
		}
	}
}

// The column extractor reports a SET item it cannot read, so the column privilege check
// cannot pass a statement whose columns it did not all see.
func TestTheColumnExtractorReportsWhatItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name, sql string
		want      []string
	}{
		{"simple", "UPDATE tenants SET cell_id = $1, updated_at = now() WHERE id = $2", []string{"cell_id", "updated_at"}},
		{"grouped after simple", "UPDATE tenants SET slug = $1, (cell_id, region) = ($2, $3) WHERE id = $4",
			[]string{"slug", "<unread: (cell_id, region) = ($2, $3)>"}},
		{"upsert", "INSERT INTO tenants (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET slug = EXCLUDED.slug", []string{"slug"}},
	} {
		if got := updatedColumns(c.sql, "tenants"); strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: columns = %v; want %v", c.name, got, c.want)
		}
	}
}

// A grant of column privileges to the cross-tenant role on a request-only table is a grant
// all the same.
func TestTheGrantReplayKeepsColumnGrantsOnEveryTable(t *testing.T) {
	s := workerSchema{tables: map[string]bool{"preview_slot": true}, tableGrants: map[string]map[string]bool{},
		columnGrants: map[string]map[string]map[string]bool{}, functions: map[string]bool{}, functionExecute: map[string]bool{},
		functionPublic: map[string]bool{},
		serialSequence: map[string]string{}, sequenceUsage: map[string]bool{}, defaultTableVerbs: map[string]bool{}}
	s.applyGrant(true, "UPDATE (active_branch)", "preview_slot")
	if !s.columnGrants["preview_slot"]["UPDATE"]["active_branch"] || s.tableGrants["preview_slot"]["UPDATE"] {
		t.Fatalf("column grant replayed as table %v, columns %v", s.tableGrants["preview_slot"], s.columnGrants["preview_slot"])
	}
}

// --- migrations ------------------------------------------------------------

type workerSchema struct {
	tables map[string]bool
	// Functions the migrations create, those loop_runtime_worker may execute by its own
	// grant, and those PUBLIC may execute (every new function, until revoked).
	functions       map[string]bool
	functionExecute map[string]bool
	functionPublic  map[string]bool
	tableGrants     map[string]map[string]bool
	// Column privileges: table -> verb -> the columns it covers. A table-wide grant of the
	// same verb is in tableGrants.
	columnGrants   map[string]map[string]map[string]bool
	serialSequence map[string]string // table -> its SERIAL/BIGSERIAL sequence
	sequenceUsage  map[string]bool
	// Grants ALTER DEFAULT PRIVILEGES gives tables and sequences created later.
	defaultTableVerbs map[string]bool
	defaultSeqUsage   bool
}

var (
	createFunctionRe      = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?FUNCTION\s+(?:public\.)?([a-z_][a-z0-9_]*)\s*\(`)
	createTableRe         = regexp.MustCompile(`(?i)\bCREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:public\.)?([a-z_][a-z0-9_]*)\s*\(`)
	serialColRe           = regexp.MustCompile(`(?i)^\s*([a-z_][a-z0-9_]*)\s+(?:BIG|SMALL)?SERIAL\b`)
	workerGrantRe         = regexp.MustCompile(`(?is)\b(GRANT|REVOKE)\s+([a-z ,()_0-9\s]+?)\s+ON\s+([^;']+?)\s+(?:TO|FROM)\s+loop_runtime_worker\b`)
	publicFunctionGrantRe = regexp.MustCompile(`(?is)\b(GRANT|REVOKE)\s+(?:ALL|EXECUTE)(?:\s+PRIVILEGES)?\s+ON\s+FUNCTION\s+([^;']+?)\s+(?:TO|FROM)\s+PUBLIC\b`)
	columnPrivRe          = regexp.MustCompile(`(?is)^\s*([a-z ]+?)\s*\(([^)]*)\)\s*$`)
	// A renamed table or sequence keeps its grants under the new name, as PostgreSQL does
	// (000083 made platform_events out of deploy_events this way).
	renameRe = regexp.MustCompile(`(?i)\bALTER\s+(TABLE|SEQUENCE)\s+(?:IF\s+EXISTS\s+)?(?:public\.)?([a-z_][a-z0-9_]*)\s+RENAME\s+TO\s+([a-z_][a-z0-9_]*)`)
)

var tableVerbs = []string{"SELECT", "INSERT", "UPDATE", "DELETE"}

// replayWorkerGrants applies every up migration in order and returns what
// loop_runtime_worker holds at the end. "ALL ... IN SCHEMA" grants resolve against
// the objects that exist at that point of the replay, as PostgreSQL does.
func replayWorkerGrants(t *testing.T, dir string) workerSchema {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list migrations in %s: %v (found %d)", dir, err, len(files))
	}
	sort.Strings(files)
	s := workerSchema{
		tables: map[string]bool{}, tableGrants: map[string]map[string]bool{},
		functions: map[string]bool{}, functionExecute: map[string]bool{}, functionPublic: map[string]bool{},
		columnGrants:   map[string]map[string]map[string]bool{},
		serialSequence: map[string]string{}, sequenceUsage: map[string]bool{},
		defaultTableVerbs: map[string]bool{},
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		sql := withoutSQLComments(string(raw))
		type event struct {
			at    int
			apply func()
		}
		var events []event
		for _, m := range createTableRe.FindAllStringSubmatchIndex(sql, -1) {
			table := strings.ToLower(sql[m[2]:m[3]])
			body := parenthesized(sql[m[1]-1:])
			events = append(events, event{m[0], func() { s.createTable(table, body) }})
		}
		for _, m := range createFunctionRe.FindAllStringSubmatchIndex(sql, -1) {
			name := strings.ToLower(sql[m[2]:m[3]])
			replace := strings.Contains(strings.ToUpper(sql[m[0]:m[1]]), "REPLACE")
			events = append(events, event{m[0], func() {
				// CREATE OR REPLACE of an existing function keeps its privileges, as
				// PostgreSQL does; only a new function starts executable by PUBLIC.
				if replace && s.functions[name] {
					return
				}
				s.functions[name], s.functionPublic[name] = true, true
			}})
		}
		for _, m := range publicFunctionGrantRe.FindAllStringSubmatchIndex(sql, -1) {
			grant := strings.EqualFold(sql[m[2]:m[3]], "GRANT")
			objects := sql[m[4]:m[5]]
			events = append(events, event{m[0], func() {
				for _, name := range functionNames(objects) {
					s.functionPublic[name] = grant
				}
			}})
		}
		for _, m := range workerGrantRe.FindAllStringSubmatchIndex(sql, -1) {
			grant := strings.EqualFold(sql[m[2]:m[3]], "GRANT")
			privs, objects := sql[m[4]:m[5]], sql[m[6]:m[7]]
			events = append(events, event{m[0], func() { s.applyGrant(grant, privs, objects) }})
		}
		for _, m := range renameRe.FindAllStringSubmatchIndex(sql, -1) {
			kind := strings.ToUpper(sql[m[2]:m[3]])
			from, to := strings.ToLower(sql[m[4]:m[5]]), strings.ToLower(sql[m[6]:m[7]])
			events = append(events, event{m[0], func() { s.rename(kind, from, to) }})
		}
		sort.Slice(events, func(i, j int) bool { return events[i].at < events[j].at })
		for _, e := range events {
			e.apply()
		}
	}
	return s
}

func (s *workerSchema) createTable(table, body string) {
	s.tables[table] = true
	s.setTable(table, true, s.defaultTableVerbs)
	for _, line := range strings.Split(body, "\n") {
		if m := serialColRe.FindStringSubmatch(line); m != nil {
			seq := table + "_" + strings.ToLower(m[1]) + "_seq"
			s.serialSequence[table] = seq
			if s.defaultSeqUsage {
				s.sequenceUsage[seq] = true
			}
		}
	}
}

func (s *workerSchema) rename(kind, from, to string) {
	if kind == "SEQUENCE" {
		if used, ok := s.sequenceUsage[from]; ok {
			s.sequenceUsage[to] = used
			delete(s.sequenceUsage, from)
		}
		for table, seq := range s.serialSequence {
			if seq == from {
				s.serialSequence[table] = to
			}
		}
		return
	}
	if !s.tables[from] {
		return
	}
	s.tables[to] = true
	delete(s.tables, from)
	s.tableGrants[to] = s.tableGrants[from]
	delete(s.tableGrants, from)
	if seq, ok := s.serialSequence[from]; ok {
		s.serialSequence[to] = seq
		delete(s.serialSequence, from)
	}
}

func (s *workerSchema) applyGrant(grant bool, privs, objects string) {
	objects = strings.ToLower(strings.Join(strings.Fields(objects), " "))
	// A column privilege (UPDATE (a, b)) grants the verb on those columns only; it is kept
	// apart from table-wide verbs.
	verbs := map[string]bool{}
	columns := map[string][]string{}
	for _, p := range topLevelList(privs) {
		if m := columnPrivRe.FindStringSubmatch(p); m != nil {
			verb := strings.ToUpper(strings.TrimSpace(m[1]))
			for _, c := range strings.Split(m[2], ",") {
				columns[verb] = append(columns[verb], strings.ToLower(strings.TrimSpace(c)))
			}
			continue
		}
		p = strings.ToUpper(strings.TrimSpace(p))
		if p == "ALL" || p == "ALL PRIVILEGES" {
			for _, v := range append([]string{"USAGE", "EXECUTE"}, tableVerbs...) {
				verbs[v] = true
			}
			continue
		}
		verbs[p] = true
	}
	switch {
	case strings.HasPrefix(objects, "database"), strings.HasPrefix(objects, "schema"):
		return
	case strings.HasPrefix(objects, "function "):
		// GRANT EXECUTE ON FUNCTION f(args), g(args): the names, without their signatures.
		if !verbs["EXECUTE"] {
			return
		}
		for _, name := range functionNames(strings.TrimPrefix(objects, "function ")) {
			s.functionExecute[name] = grant
		}
	case objects == "tables": // ALTER DEFAULT PRIVILEGES ... ON TABLES
		for _, v := range tableVerbs {
			if verbs[v] {
				s.defaultTableVerbs[v] = grant
			}
		}
	case objects == "sequences": // ALTER DEFAULT PRIVILEGES ... ON SEQUENCES
		s.defaultSeqUsage = grant && (verbs["USAGE"] || verbs["UPDATE"])
	case objects == "all sequences in schema public":
		for _, seq := range s.serialSequence {
			s.setSequence(seq, grant, verbs)
		}
	case strings.HasPrefix(objects, "sequence "):
		for _, seq := range objectList(strings.TrimPrefix(objects, "sequence ")) {
			s.setSequence(seq, grant, verbs)
		}
	case objects == "all tables in schema public":
		for table := range s.tables {
			s.setTable(table, grant, verbs)
		}
	default:
		for _, table := range objectList(strings.TrimPrefix(objects, "table ")) {
			s.setTable(table, grant, verbs)
			s.setColumns(table, grant, columns)
		}
	}
}

func (s *workerSchema) setColumns(table string, grant bool, columns map[string][]string) {
	for verb, cols := range columns {
		if s.columnGrants[table] == nil {
			s.columnGrants[table] = map[string]map[string]bool{}
		}
		if s.columnGrants[table][verb] == nil {
			s.columnGrants[table][verb] = map[string]bool{}
		}
		for _, c := range cols {
			if grant {
				s.columnGrants[table][verb][c] = true
			} else {
				delete(s.columnGrants[table][verb], c)
			}
		}
	}
}

// functionNames returns the names of a list of function signatures, f(args), g(args).
func functionNames(list string) []string {
	var out []string
	for _, f := range topLevelList(strings.ToLower(list)) {
		name := strings.TrimPrefix(strings.TrimSpace(f), "public.")
		if i := strings.Index(name, "("); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		out = append(out, name)
	}
	return out
}

// topLevelList splits a comma list, keeping the commas inside parentheses.
func topLevelList(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

var (
	updateSetRe   = regexp.MustCompile(`(?is)\bUPDATE\s+(?:public\.)?([a-z_][a-z0-9_]*)(?:\s+(?:AS\s+)?([a-z_][a-z0-9_]*))?\s+SET\s`)
	insertIntoRe  = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+(?:public\.)?([a-z_][a-z0-9_]*)`)
	doUpdateSetRe = regexp.MustCompile(`(?is)\bDO\s+UPDATE\s+SET\s`)
	setClauseEnd  = regexp.MustCompile(`(?is)\b(FROM|WHERE|RETURNING)\b|;`)
	assignedColRe = regexp.MustCompile(`(?is)^\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*=[^>]`)
)

// updatedColumns returns the columns an UPDATE of table sets in sql, including the
// DO UPDATE SET of an INSERT into table.
func updatedColumns(sql, table string) []string {
	var starts []int
	for _, m := range updateSetRe.FindAllStringSubmatchIndex(sql, -1) {
		if strings.ToLower(sql[m[2]:m[3]]) == table {
			starts = append(starts, m[1])
		}
	}
	if m := insertIntoRe.FindStringSubmatch(sql); m != nil && strings.ToLower(m[1]) == table {
		for _, d := range doUpdateSetRe.FindAllStringIndex(sql, -1) {
			starts = append(starts, d[1])
		}
	}
	var out []string
	for _, start := range starts {
		rest := sql[start:]
		clause := rest
		if end := setClauseEnd.FindStringIndex(rest); end != nil {
			clause = rest[:end[0]]
		}
		for _, item := range topLevelList(clause) {
			c := assignedColRe.FindStringSubmatch(item + " ")
			if c == nil {
				// A shape the extractor cannot read (a grouped (a, b) = (...)) is reported, so
				// a column it hides cannot pass for granted.
				out = append(out, "<unread: "+strings.Join(strings.Fields(item), " ")+">")
				continue
			}
			out = append(out, strings.ToLower(c[1]))
		}
	}
	return out
}

func (s *workerSchema) setSequence(seq string, grant bool, verbs map[string]bool) {
	if verbs["USAGE"] || verbs["UPDATE"] {
		s.sequenceUsage[seq] = grant
	}
}

func (s *workerSchema) setTable(table string, grant bool, verbs map[string]bool) {
	if s.tableGrants[table] == nil {
		s.tableGrants[table] = map[string]bool{}
	}
	for _, v := range tableVerbs {
		if !verbs[v] {
			continue
		}
		if grant {
			s.tableGrants[table][v] = true
		} else {
			delete(s.tableGrants[table], v)
			// Revoking a verb from the table revokes its column privileges too.
			delete(s.columnGrants[table], v)
		}
	}
}

func objectList(list string) []string {
	var out []string
	for _, o := range strings.Split(list, ",") {
		o = strings.TrimPrefix(strings.TrimSpace(o), "public.")
		if o != "" {
			out = append(out, o)
		}
	}
	return out
}

// parenthesized returns the text of the balanced parenthesis group s opens.
func parenthesized(s string) string {
	depth := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[1:i]
			}
		}
	}
	return s
}

var (
	lineCommentRe  = regexp.MustCompile(`--[^\n]*`)
	blockCommentRe = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

func withoutSQLComments(sql string) string {
	return lineCommentRe.ReplaceAllString(blockCommentRe.ReplaceAllString(sql, " "), " ")
}

// --- engine SQL ------------------------------------------------------------

func apiModuleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve this test's path")
	}
	return filepath.Join(filepath.Dir(thisFile), "..", "..")
}

var sqlStartRe = regexp.MustCompile(`(?i)^\s*(SELECT|INSERT|UPDATE|DELETE|WITH)\s`)

// engineStatements returns every named query of the sqlc query files and
// every SQL string literal in the api module's production Go code.
func engineStatements(t *testing.T, apiRoot string) []engineStatement {
	t.Helper()
	var out []engineStatement
	queryFiles, err := filepath.Glob(filepath.Join(apiRoot, "internal", "db", "queries", "*.sql"))
	if err != nil || len(queryFiles) == 0 {
		t.Fatalf("list query files: %v (found %d)", err, len(queryFiles))
	}
	for _, f := range queryFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, block := range strings.Split(string(raw), "-- name: ")[1:] {
			name := strings.Fields(block)[0]
			out = append(out, engineStatement{
				origin: filepath.Base(f) + ":" + name,
				sql:    withoutSQLComments(block[strings.Index(block, "\n")+1:]),
			})
		}
	}
	generated := filepath.Join(apiRoot, "internal", "db", "generated")
	walkErr := filepath.WalkDir(apiRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == generated || d.Name() == "testdata" || d.Name() == "tests" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		out = append(out, sqlLiteralsIn(t, apiRoot, path)...)
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk %s: %v", apiRoot, walkErr)
	}
	return out
}

func sqlLiteralsIn(t *testing.T, apiRoot, path string) []engineStatement {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	rel, _ := filepath.Rel(apiRoot, path)
	var out []engineStatement
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		text, err := strconv.Unquote(lit.Value)
		if err != nil || !sqlStartRe.MatchString(text) {
			return true
		}
		out = append(out, engineStatement{
			origin: rel + ":" + strconv.Itoa(fset.Position(lit.Pos()).Line),
			sql:    withoutSQLComments(text),
		})
		return true
	})
	return out
}

// --- access extraction -----------------------------------------------------

var sqlTokenRe = regexp.MustCompile(`[a-z_][a-z0-9_.]*|\S`)

// accessesOf returns the privileges one statement needs, restricted to the
// tables the migrations create (CTE names fall out of it), plus EXECUTE on each
// function the migrations create that the statement calls.
// UPDATE and DELETE read the rows they filter, and RETURNING reads the rows
// it returns, so both also need SELECT — as PostgreSQL requires.
func accessesOf(sql string, tables, functions map[string]bool) []tableAccess {
	tokens := sqlTokenRe.FindAllString(strings.ToLower(sql), -1)
	next := func(i int) string {
		for j := i + 1; j < len(tokens); j++ {
			if tokens[j] != "only" {
				return strings.TrimPrefix(tokens[j], "public.")
			}
		}
		return ""
	}
	prev := func(i int) string {
		if i == 0 {
			return ""
		}
		return tokens[i-1]
	}
	seen := map[tableAccess]bool{}
	add := func(table, verb string) {
		if tables[table] {
			seen[tableAccess{table, verb}] = true
		}
	}
	var dmlTarget string
	for i, tok := range tokens {
		switch {
		case functions[strings.TrimPrefix(tok, "public.")] && i+1 < len(tokens) && tokens[i+1] == "(":
			seen[tableAccess{strings.TrimPrefix(tok, "public."), "EXECUTE"}] = true
		case tok == "insert" && next(i) == "into":
			dmlTarget = next(i + 1)
			add(dmlTarget, "INSERT")
		case tok == "update" && !isNonStatementUpdate(prev(i)):
			dmlTarget = next(i)
			add(dmlTarget, "UPDATE")
			add(dmlTarget, "SELECT")
		case tok == "update" && prev(i) == "do":
			add(dmlTarget, "UPDATE")
			add(dmlTarget, "SELECT")
		case tok == "delete" && next(i) == "from":
			dmlTarget = next(i + 1)
			add(dmlTarget, "DELETE")
			add(dmlTarget, "SELECT")
		case tok == "returning":
			add(dmlTarget, "SELECT")
		case (tok == "from" || tok == "join" || tok == "using") && prev(i) != "delete":
			add(next(i), "SELECT")
		}
	}
	out := make([]tableAccess, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	return out
}

// isNonStatementUpdate recognises UPDATE words that are not an UPDATE
// statement: row locks (FOR [NO KEY] UPDATE), the upsert branch (DO UPDATE,
// handled apart) and referential actions (ON UPDATE).
func isNonStatementUpdate(prev string) bool {
	return prev == "for" || prev == "key" || prev == "do" || prev == "on"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func uniqueSorted(in []string) []string {
	set := map[string]bool{}
	for _, s := range in {
		set[s] = true
	}
	return sortedKeys(set)
}
