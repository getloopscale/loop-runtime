// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/sse"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// The activation of a deploy delivered through the operator (#1664). The decision that
// activates the deploy points the environment target at its release and writes deploy.live
// and deploy.completed to the build's event stream in its own transaction, as the GitOps
// activation (ActivationKernel.Activate) does. Its deploy metrics and its release activated
// callback run outside that transaction, from the queue the same transaction fills.

// activationDomain is the public domain the tests' announcer composes app URLs with.
const activationDomain = "apps.activation.test"

// deliveryAnnouncer is the announcer the background loops give the worker pool's outbox.
func deliveryAnnouncer(worker *pgxpool.Pool) release.DeliveryActivation {
	return release.DeliveryActivation{
		EnvTargets:   &store.PostgresEnvironmentTargetStore{},
		Effects:      &store.PostgresDeliveryActivationEffects{DB: &db.PgxAdapter{Pool: worker}},
		BaseDomain:   "base.activation.test",
		PublicDomain: activationDomain,
	}
}

// effectsConsumer is the consumer the background loops run, on the worker pool.
func (f decisionFixture) effectsConsumer() *release.DeliveryActivationEffects {
	return &release.DeliveryActivationEffects{Queue: &store.PostgresDeliveryActivationEffects{DB: &db.PgxAdapter{Pool: f.worker}}}
}

// releaseOfOperation is the release the operation names and the build it was made from.
func (f decisionFixture) releaseOfOperation(t *testing.T, op string) (releaseID, buildID string) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT r.id, r.build_id FROM delivery_operations o
		JOIN releases r ON r.id = o.release_id AND r.tenant_id = o.tenant_id WHERE o.operation_id = $1`, op).
		Scan(&releaseID, &buildID); err != nil {
		t.Fatalf("release of operation %s: %v", op, err)
	}
	return releaseID, buildID
}

type streamedEvent struct {
	Type string
	Data map[string]any
}

// buildEvents is the build's event stream, as the table holds it.
func (f decisionFixture) buildEvents(t *testing.T, buildID string) []streamedEvent {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT event_type, data FROM sse_events WHERE build_id = $1 ORDER BY id`, buildID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []streamedEvent
	for rows.Next() {
		var e streamedEvent
		var data []byte
		if err := rows.Scan(&e.Type, &data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &e.Data); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func eventTypes(events []streamedEvent) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

// target is the environment target's desired and active release, "" for none, and whether
// the target exists.
func (f decisionFixture) target(t *testing.T, env ports.DeliveryEnvironment) (desired, active string, found bool) {
	t.Helper()
	var a *string
	err := f.admin.QueryRow(context.Background(), `SELECT t.desired_release_id, t.active_release_id
		FROM environment_targets t JOIN delivery_environments e
		  ON e.tenant_id = t.tenant_id AND e.project_id = t.project_id AND e.environment = t.environment
		WHERE e.environment_uid = $1`, env.UID).Scan(&desired, &a)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", false
		}
		t.Fatal(err)
	}
	if a != nil {
		active = *a
	}
	return desired, active, true
}

func (f decisionFixture) queuedEffects(t *testing.T, env ports.DeliveryEnvironment) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_activation_effects WHERE environment_uid = $1`,
		env.UID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// buildsByAdmin is the stream's build lookup, over the superuser's pool.
type buildsByAdmin struct{ pool *pgxpool.Pool }

func (b buildsByAdmin) GetByID(ctx context.Context, id string) (*sse.BuildInfo, error) {
	info := &sse.BuildInfo{}
	if err := b.pool.QueryRow(ctx, `SELECT id, tenant_id, status FROM builds WHERE id = $1`, id).
		Scan(&info.ID, &info.TenantID, &info.Status); err != nil {
		return nil, err
	}
	return info, nil
}

// streamClient opens GET /api/v1/builds/{id}/stream as a member of tenant, served by the
// stream handler over the event table, and returns the events it reads until the stream
// closes or ctx is done.
func (f decisionFixture) streamClient(ctx context.Context, t *testing.T, tenant, buildID string) <-chan []streamedEvent {
	t.Helper()
	handler := sse.NewStreamHandler(store.NewPostgresEventStore(&db.PgxAdapter{Pool: f.admin}, &db.PgxAdapter{Pool: f.admin}),
		buildsByAdmin{pool: f.admin}, sse.WithPollInterval(100*time.Millisecond), sse.WithHeartbeatInterval(time.Second))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			uc := &auth.UserContext{UserID: "activation-test", Email: "activation@example.test", TenantID: tenant, Role: "owner"}
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.UserContextKeyPublic(), uc)))
		})
	})
	r.Get("/api/v1/builds/{id}/stream", handler.ServeHTTP)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/builds/"+buildID+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own server
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open the stream: %s", resp.Status)
	}
	out := make(chan []streamedEvent, 1)
	go func() {
		defer func() { _ = resp.Body.Close() }()
		var got []streamedEvent
		var e streamedEvent
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event:"):
				e.Type = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				_ = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &e.Data)
			case line == "" && e.Type != "":
				got = append(got, e)
				e = streamedEvent{}
			}
		}
		out <- got
	}()
	return out
}

// A test client of the build's SSE stream receives deploy.completed for a deploy the
// operator delivered, after the decision worker activates it, with deploy.live before it;
// the stream then closes, as it does for a GitOps deploy. The environment target points at
// the release.
func TestADeployDeliveredThroughTheOperatorReachesTheSSEStream(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "act-sse", "web")
	releaseID, buildID := f.releaseOfOperation(t, op)
	if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET apps = $2 WHERE id = $1`, releaseID,
		`[{"name":"web","type":"server"},{"name":"jobs","type":"worker"}]`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stream := f.streamClient(ctx, t, doutTenant, buildID)

	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	if got := f.buildEvents(t, buildID); len(got) != 0 {
		t.Fatalf("events before the activation = %v, want none", eventTypes(got))
	}
	f.ready(t, env, rev, s, 1, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.succeededOnce(t, env, op, rev)

	var got []streamedEvent
	select {
	case got = <-stream:
	case <-ctx.Done():
		t.Fatalf("the stream did not close after the activation; events in the table: %v", eventTypes(f.buildEvents(t, buildID)))
	}
	if types := eventTypes(got); len(types) != 2 || types[0] != "deploy.live" || types[1] != "deploy.completed" {
		t.Fatalf("streamed events = %v, want deploy.live then deploy.completed", types)
	}
	deployID := "d-" + strings.TrimPrefix(releaseID, "rel-")[:8]
	if got[0].Data["deploy_id"] != deployID || got[0].Data["status"] != "live" {
		t.Fatalf("deploy.live = %v, want deploy %s live", got[0].Data, deployID)
	}
	completed := got[1].Data
	if completed["deploy_id"] != deployID || completed["status"] != "success" {
		t.Fatalf("deploy.completed = %v, want deploy %s success", completed, deployID)
	}
	apps, _ := completed["apps"].([]any)
	wantURL := naming.AppURL(doutTenant, "proj-act-sse", "web", "act-sse", activationDomain)
	if len(apps) != 2 {
		t.Fatalf("deploy.completed apps = %v, want web and jobs", completed["apps"])
	}
	web, _ := apps[0].(map[string]any)
	jobs, _ := apps[1].(map[string]any)
	if web["name"] != "web" || web["status"] != "deployed" || web["url"] != wantURL {
		t.Fatalf("deploy.completed app web = %v, want deployed at %s", web, wantURL)
	}
	if _, hasURL := jobs["url"]; jobs["name"] != "jobs" || hasURL {
		t.Fatalf("deploy.completed app jobs = %v, want a worker with no URL", jobs)
	}
	if desired, active, found := f.target(t, env); !found || desired != releaseID || active != releaseID {
		t.Fatalf("environment target = desired %q active %q (found %v), want both %s", desired, active, found, releaseID)
	}
}

// The target follows the newest activation, and an earlier target of the environment (a
// GitOps deploy before it was delivered by the operator) is replaced, desired release too.
func TestADeliveredActivationMovesAnExistingEnvironmentTarget(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, rev := f.newDeployed(t, "act-move", "web")
	releaseID, _ := f.releaseOfOperation(t, op)
	old := releaseOf(env, "gitops-old")
	f.ensureRelease(t, doutTenant, env.UID, old)
	if _, err := f.admin.Exec(context.Background(), `INSERT INTO environment_targets
		(tenant_id, project_id, environment, desired_release_id, active_release_id, updated_by, correlation_id)
		VALUES ($1, 'proj-act-move', 'act-move', $3, $3, $2, 'corr-bld-dout-gitops')`,
		doutTenant, doutOwner, old); err != nil {
		t.Fatal(err)
	}
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev, s, 1, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	if desired, active, _ := f.target(t, env); desired != releaseID || active != releaseID {
		t.Fatalf("environment target = desired %q active %q, want both %s", desired, active, releaseID)
	}
}

// A decision whose transaction rolls back writes neither the target nor the events, and
// moves nothing: the operation stays in flight and its release READY. The next pass, with
// the refusal gone, activates the deploy once, with one deploy.live and one deploy.completed.
// A refusal the worker repeats (40001) repeats the announcement with the decision, and still
// leaves one of each.
func TestADecisionThatRollsBackWritesNeitherTheTargetNorTheEvents(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      string
		table    string
		code     string
		repeated bool
	}{
		{"effects refused", "act-rb-fx", "delivery_activation_effects", "XX000", false},
		{"deploy.completed refused", "act-rb-sse", "sse_events", "XX000", false},
		{"serialization failure", "act-rb-ser", "delivery_activation_effects", "40001", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDecisionFixture(t)
			w := decisionWorker(f)
			env, op, rev := f.certified(t, w, tc.env)
			releaseID, buildID := f.releaseOfOperation(t, op)
			when := "NEW.environment_uid = '" + env.UID + "'::uuid"
			if tc.table == "sse_events" {
				when = "NEW.build_id = '" + buildID + "' AND NEW.event_type = 'deploy.completed'"
			}
			tried := f.failInserts(t, tc.table, when, tc.code, "", 1)
			r := passOn(t, context.Background(), w, env)
			if tc.repeated {
				if r.Err != nil || r.Decision.Outcome != ports.DeliveryDecisionActivated || tried() != 2 {
					t.Fatalf("pass = %+v after %d attempts, want activated on the second", r, tried())
				}
			} else {
				if r.Err == nil || tried() != 1 {
					t.Fatalf("pass = %+v after %d attempts, want the refusal once", r, tried())
				}
				// The pass reports the refusal itself, not the aborted transaction it leaves.
				if !isCode(r.Err, tc.code) {
					t.Fatalf("pass error = %v, want the refusal's %s", r.Err, tc.code)
				}
				f.ended(t, env, op, "in_flight", 0)
				if got := f.releaseStatus(t, releaseID); got != "READY" {
					t.Fatalf("release = %s after the refusal, want READY", got)
				}
				if got := f.buildEvents(t, buildID); len(got) != 0 {
					t.Fatalf("events after the refusal = %v, want none", eventTypes(got))
				}
				if _, _, found := f.target(t, env); found {
					t.Fatal("the environment target was written by a decision that rolled back")
				}
				if n := f.queuedEffects(t, env); n != 0 {
					t.Fatalf("effects queued by a decision that rolled back = %d, want 0", n)
				}
				// The refusal is spent: the next pass decides again on the request still
				// current, and activates.
				wantPass(t, w, env, ports.DeliveryDecisionActivated)
			}
			f.succeededOnce(t, env, op, rev)
			if got := eventTypes(f.buildEvents(t, buildID)); len(got) != 2 || got[0] != "deploy.live" || got[1] != "deploy.completed" {
				t.Fatalf("events = %v, want one deploy.live and one deploy.completed", got)
			}
			if n := f.queuedEffects(t, env); n != 1 {
				t.Fatalf("effects queued = %d, want the activation's one", n)
			}
		})
	}
}

// An activation queues its effects and runs none of them in the decision: the consumer
// counts the deploy and calls the release activated callback once, with the deploy's build,
// and a second pass runs nothing again.
func TestTheEffectsOfADeliveredActivationRunOnceFromTheQueue(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, _ := f.certified(t, w, "act-fx")
	_, buildID := f.releaseOfOperation(t, op)
	calls := captureReleaseActivated(t)
	deploys := func() float64 {
		return testutil.ToFloat64(metrics.DeploysTotal.WithLabelValues(doutTenant, "act-fx", metrics.DeploySucceeded))
	}
	before := deploys()
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	if got := deploys(); got != before {
		t.Fatalf("deploys counted by the decision = %v, want none before the consumer", got-before)
	}
	if n := f.queuedEffects(t, env); n != 1 {
		t.Fatalf("effects queued = %d, want 1", n)
	}
	c := f.effectsConsumer()
	if _, err := c.Pass(context.Background()); err != nil {
		t.Fatalf("effects pass: %v", err)
	}
	if got := deploys(); got != before+1 {
		t.Fatalf("deploys counted = %v, want 1", got-before)
	}
	want := activatedCall{tenant: doutTenant, project: "proj-act-fx", build: buildID, environment: "act-fx"}
	if got := calls.wait(t, 1); got[0] != want {
		t.Fatalf("callback = %+v, want %+v", got[0], want)
	}
	if n := f.queuedEffects(t, env); n != 0 {
		t.Fatalf("effects left after the pass = %d, want 0", n)
	}
	if _, err := c.Pass(context.Background()); err != nil {
		t.Fatalf("second effects pass: %v", err)
	}
	if got := deploys(); got != before+1 {
		t.Fatalf("deploys counted after a second pass = %v, want still 1", got-before)
	}
	calls.none(t, 1)
}

// Effects whose delete fails stay queued, held by their claim until its lease ends, and the
// first pass after it runs them again: the callback at least once, the same call each time,
// and the deploy counted once, after the delete that commits. A failed delete stands for a
// consumer that stops between the callback and the delete's commit.
func TestTheEffectsOfAnActivationStayQueuedWhenTheirDeleteFails(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, _ := f.certified(t, w, "act-fxf")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	_, buildID := f.releaseOfOperation(t, op)
	calls := captureReleaseActivated(t)
	deploys := func() float64 {
		return testutil.ToFloat64(metrics.DeploysTotal.WithLabelValues(doutTenant, "act-fxf", metrics.DeploySucceeded))
	}
	before := deploys()
	drop := f.failDeletes(t, "delivery_activation_effects", "OLD.environment_uid = '"+env.UID+"'::uuid")
	c := f.effectsConsumer()
	c.Batch, c.CallbackTimeout, c.DeleteTimeout, c.Lease = 1, 100*time.Millisecond, 200*time.Millisecond, time.Second
	if _, err := c.Pass(context.Background()); err == nil {
		t.Fatal("an effects pass whose delete failed reported no error")
	}
	if n := f.queuedEffects(t, env); n != 1 {
		t.Fatalf("effects queued after a failed pass = %d, want the one still there", n)
	}
	if got := deploys(); got != before {
		t.Fatalf("deploys counted by a pass whose delete failed = %v, want 0", got-before)
	}
	drop()
	if _, err := c.Pass(context.Background()); err != nil {
		t.Fatalf("effects pass under the claim: %v", err)
	}
	if got := deploys(); got != before || f.queuedEffects(t, env) != 1 {
		t.Fatalf("a pass while the claim holds counted %v deploys and left %d effects, want 0 and 1", got-before, f.queuedEffects(t, env))
	}
	f.leaseEnds(t, env)
	if _, err := c.Pass(context.Background()); err != nil {
		t.Fatalf("effects pass after the lease: %v", err)
	}
	if n := f.queuedEffects(t, env); n != 0 {
		t.Fatalf("effects left = %d, want 0", n)
	}
	if got := deploys(); got != before+1 {
		t.Fatalf("deploys counted = %v, want 1: none under the claim whose delete failed, one after the delete that committed", got-before)
	}
	got := calls.wait(t, 2)
	want := activatedCall{tenant: doutTenant, project: "proj-act-fxf", build: buildID, environment: "act-fxf"}
	if got[0] != want || got[1] != want {
		t.Fatalf("callbacks = %+v, want %+v twice: the repeated delivery makes the same call", got, want)
	}
}

// A delete that fails does not stop the others of its claim: the activation whose delete
// went through leaves the queue, and the pass reports the one that failed.
func TestAFailedDeleteLeavesTheRestOfItsClaimToRun(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	failing, _, _ := f.certified(t, w, "act-fail-one")
	wantPass(t, w, failing, ports.DeliveryDecisionActivated)
	other, _, _ := f.certified(t, w, "act-fail-two")
	wantPass(t, w, other, ports.DeliveryDecisionActivated)
	captureReleaseActivated(t)
	f.failDeletes(t, "delivery_activation_effects", "OLD.environment_uid = '"+failing.UID+"'::uuid")
	c := f.effectsConsumer()
	c.Batch, c.CallbackTimeout, c.DeleteTimeout, c.Lease = 2, 100*time.Millisecond, 200*time.Millisecond, time.Second
	if _, err := c.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "delete refused by the test") {
		t.Fatalf("effects pass = %v, want the refused delete", err)
	}
	if n := f.queuedEffects(t, other); n != 0 {
		t.Fatalf("effects of the activation whose delete went through left = %d, want 0", n)
	}
	if n := f.queuedEffects(t, failing); n != 1 {
		t.Fatalf("effects of the activation whose delete failed left = %d, want 1", n)
	}
}

// A claim takes at most its batch, oldest first, whatever plan the statistics of the queue
// lead to: with statistics taken on an almost empty queue, a subquery on the inner side of a
// nested loop ran again for each row and claimed more.
func TestAClaimTakesAtMostItsBatchOldestFirst(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	ctx := context.Background()
	activate := func(name string) ports.DeliveryEnvironment {
		env, _, _ := f.certified(t, w, name)
		wantPass(t, w, env, ports.DeliveryDecisionActivated)
		return env
	}
	// Statistics taken on a queue of one row and one page, as on a fresh install: earlier
	// tests leave dead pages that make the planner's estimate realistic, so the queue is
	// rewritten first. The planner scales the stale row count by the pages it finds, so the
	// later rows must fit in that page for the estimate to stay at one.
	if _, err := f.admin.Exec(ctx, `VACUUM FULL delivery_activation_effects`); err != nil {
		t.Fatal(err)
	}
	order := map[string]int{activate("act-batch-0").UID: 0}
	if _, err := f.admin.Exec(ctx, `ANALYZE delivery_activation_effects`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 20; i++ {
		order[activate(fmt.Sprintf("act-batch-%d", i)).UID] = i
	}
	var pages int64
	if err := f.admin.QueryRow(ctx, `SELECT pg_relation_size('delivery_activation_effects') / current_setting('block_size')::int`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if pages != 1 {
		t.Fatalf("queue pages = %d, want 1: the claim below runs on a one-row estimate only then", pages)
	}
	// Without a Materialize node the planner may run the claim's row source again for each
	// row it joins, and each run locks rows the last one did not. The claim must hold its
	// batch under that plan too.
	cfg := f.worker.Config().Copy()
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["enable_material"] = "off"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue := &store.PostgresDeliveryActivationEffects{DB: &db.PgxAdapter{Pool: pool}}
	var ran []int
	n, err := queue.Consume(ctx, 5, time.Minute, 10*time.Second, func(e store.DeliveryActivationEffect) {
		if i, ok := order[e.EnvironmentUID]; ok {
			ran = append(ran, i)
		}
	}, func(store.DeliveryActivationEffect) {})
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if n != 5 || len(ran) != 5 {
		t.Fatalf("a claim of 5 took %d activations and ran %v, want 5", n, ran)
	}
	for i, got := range ran {
		if got != i {
			t.Fatalf("activations run in the order %v, want the oldest first, 0 to 4", ran)
		}
	}
}

// A consumer stopped while a callback runs still deletes the activation whose effects ran,
// so they do not run again after the lease.
func TestAStoppedConsumerDeletesTheActivationWhoseEffectsRan(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.certified(t, w, "act-stop")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ran := 0
	release.RegisterReleaseActivatedCallback(func(context.Context, string, string, string, string) {
		ran++
		stop()
	})
	t.Cleanup(func() { release.RegisterReleaseActivatedCallback(nil) })
	_, _ = f.effectsConsumer().Pass(ctx)
	if ran != 1 {
		t.Fatalf("callbacks run = %d, want 1", ran)
	}
	if n := f.queuedEffects(t, env); n != 0 {
		t.Fatalf("effects left after a consumer stopped during their callback = %d, want 0", n)
	}
}

// A delete that outruns its timeout gives up: the activation stays claimed for the next
// claim, and the consumer does not hold the claim past what the lease allows for.
func TestADeleteThatOutrunsItsTimeoutLeavesTheActivation(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.certified(t, w, "act-slow-del")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	captureReleaseActivated(t)
	f.slowDeletes(t, "delivery_activation_effects", "OLD.environment_uid = '"+env.UID+"'::uuid", 3*time.Second)
	c := f.effectsConsumer()
	c.Batch, c.CallbackTimeout, c.DeleteTimeout, c.Lease = 1, 100*time.Millisecond, 200*time.Millisecond, time.Second
	start := time.Now()
	if _, err := c.Pass(context.Background()); err == nil {
		t.Fatal("an effects pass whose delete outran its timeout reported no error")
	}
	if took := time.Since(start); took >= 2*time.Second {
		t.Fatalf("the pass took %s, want it to give up on the delete after its 200ms", took)
	}
	if n := f.queuedEffects(t, env); n != 1 {
		t.Fatalf("effects queued after a delete that outran its timeout = %d, want the one still there", n)
	}
}

// A consumer stopped during a callback finishes that activation and runs no other: the rest
// of its claim waits for the lease to end and the next claim, so a shutdown does not wait
// for the whole batch.
func TestAStoppedConsumerLeavesTheRestOfItsClaim(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	envs := map[string]ports.DeliveryEnvironment{}
	for _, name := range []string{"act-stop-a", "act-stop-b", "act-stop-c"} {
		env, _, _ := f.certified(t, w, name)
		wantPass(t, w, env, ports.DeliveryDecisionActivated)
		envs[name] = env
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var ran []string
	release.RegisterReleaseActivatedCallback(func(_ context.Context, _, _, _, environment string) {
		ran = append(ran, environment)
		stop()
	})
	t.Cleanup(func() { release.RegisterReleaseActivatedCallback(nil) })
	c := f.effectsConsumer()
	c.Batch = 5
	_, _ = c.Pass(ctx)
	if len(ran) != 1 {
		t.Fatalf("callbacks run by a consumer stopped during the first = %v, want that one only", ran)
	}
	if _, ours := envs[ran[0]]; !ours {
		t.Fatalf("the first callback ran %s, want one of %v: the queue held an older activation", ran[0], envs)
	}
	left := 0
	for name, env := range envs {
		n := f.queuedEffects(t, env)
		if name == ran[0] && n != 0 {
			t.Fatalf("%s, whose callback ran, is still queued", name)
		}
		left += n
	}
	if left != len(envs)-1 {
		t.Fatalf("activations left after a stop between rows = %d, want %d", left, len(envs)-1)
	}
}

// leaseEnds waits until the claim on env's activation has ended, by the database's clock.
func (f decisionFixture) leaseEnds(t *testing.T, env ports.DeliveryEnvironment) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var held bool
		if err := f.admin.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM delivery_activation_effects
			WHERE environment_uid = $1 AND claimed_until > clock_timestamp())`, env.UID).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if !held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim never ended")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A consumer whose lease ended while its callback ran, and whose activation another consumer
// claimed since, leaves the row to that one: its delete names its own claim.
func TestAConsumerWhoseLeaseEndedLeavesTheNewClaimsActivation(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.certified(t, w, "act-lost")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	deploys := func() float64 {
		return testutil.ToFloat64(metrics.DeploysTotal.WithLabelValues(doutTenant, "act-lost", metrics.DeploySucceeded))
	}
	before := deploys()
	entered, unblock := make(chan struct{}), make(chan struct{})
	release.RegisterReleaseActivatedCallback(func(context.Context, string, string, string, string) {
		close(entered)
		<-unblock
	})
	t.Cleanup(func() { release.RegisterReleaseActivatedCallback(nil) })
	done := make(chan error, 1)
	go func() {
		_, err := f.effectsConsumer().Pass(context.Background())
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the callback never ran")
	}
	// Another consumer's claim, taken after this one's lease ended.
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_activation_effects
		SET claimed_until = clock_timestamp() + interval '1 hour' WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatalf("effects pass: %v", err)
	}
	if n := f.queuedEffects(t, env); n != 1 {
		t.Fatalf("effects left = %d, want the new claim's 1", n)
	}
	if got := deploys(); got != before {
		t.Fatalf("deploys counted by a consumer whose claim was lost = %v, want 0: the new claim counts it", got-before)
	}
}

// An activation another consumer holds, by a live lease or by a claim it has not committed,
// is skipped, not waited for. One whose lease ended is claimed again.
func TestAnEffectsConsumerSkipsTheActivationsAnotherHolds(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	var envs []ports.DeliveryEnvironment
	for _, name := range []string{"act-held", "act-locked", "act-expired", "act-free"} {
		env, _, _ := f.certified(t, w, name)
		wantPass(t, w, env, ports.DeliveryDecisionActivated)
		envs = append(envs, env)
	}
	held, locked, expired, free := envs[0], envs[1], envs[2], envs[3]
	captureReleaseActivated(t)
	ctx := context.Background()
	for env, lease := range map[string]string{held.UID: "1 hour", expired.UID: "-1 second"} {
		if _, err := f.admin.Exec(ctx, `UPDATE delivery_activation_effects
			SET claimed_until = clock_timestamp() + $2::interval WHERE environment_uid = $1`, env, lease); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM delivery_activation_effects WHERE environment_uid = $1 FOR UPDATE`, locked.UID); err != nil {
		t.Fatal(err)
	}
	passCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := f.effectsConsumer().Pass(passCtx); err != nil {
		t.Fatalf("effects pass with activations held: %v", err)
	}
	for _, c := range []struct {
		name string
		env  ports.DeliveryEnvironment
		want int
	}{{"held by a lease", held, 1}, {"locked by a claim in flight", locked, 1}, {"whose lease ended", expired, 0}, {"free", free, 0}} {
		if n := f.queuedEffects(t, c.env); n != c.want {
			t.Errorf("effects of the activation %s left = %d, want %d", c.name, n, c.want)
		}
	}
}

// Only a deploy that succeeded has effects: the queue refuses any other operation (LD038).
func TestTheEffectsQueueRefusesAnOperationThatDidNotSucceed(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, _ := f.newDeployed(t, "act-ld038", "web")
	releaseID, buildID := f.releaseOfOperation(t, op)
	err := f.recordEffects(t, store.DeliveryActivationEffect{
		EnvironmentUID: env.UID, OperationID: op, TenantID: doutTenant, ProjectID: "proj-act-ld038",
		Environment: "act-ld038", ReleaseID: releaseID, BuildID: buildID, ReleaseCreatedAt: time.Now(),
	})
	if !isCode(err, "LD038") {
		t.Fatalf("effects of an operation in flight = %v, want LD038", err)
	}
}

// The effects of a deploy that succeeded name its own tenant and release: any other row is
// refused, as is one for an operation that is no deploy (LD038).
func TestTheEffectsQueueRefusesARowThatDoesNotMatchItsDeploy(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, _ := f.certified(t, w, "act-ld038m")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	releaseID, buildID := f.releaseOfOperation(t, op)
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `DELETE FROM delivery_activation_effects WHERE environment_uid = $1`, env.UID); err != nil {
		t.Fatal(err)
	}
	right := store.DeliveryActivationEffect{
		EnvironmentUID: env.UID, OperationID: op, TenantID: doutTenant, ProjectID: "proj-act-ld038m",
		Environment: "act-ld038m", ReleaseID: releaseID, BuildID: buildID, ReleaseCreatedAt: time.Now(),
	}
	otherRelease, otherTenant := right, right
	otherRelease.ReleaseID = releaseID + "-other"
	otherTenant.TenantID = doutOther
	for name, e := range map[string]store.DeliveryActivationEffect{"another release": otherRelease, "another tenant": otherTenant} {
		if err := f.recordEffects(t, e); !isCode(err, "LD038") {
			t.Fatalf("effects naming %s = %v, want LD038", name, err)
		}
	}
	if err := f.recordEffects(t, right); err != nil {
		t.Fatalf("effects of the deploy itself: %v", err)
	}
}

// recordEffects records e in a transaction of the worker pool of its own.
func (f decisionFixture) recordEffects(t *testing.T, e store.DeliveryActivationEffect) error {
	t.Helper()
	ctx := context.Background()
	tx, err := f.worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	effects := &store.PostgresDeliveryActivationEffects{DB: &db.PgxAdapter{Pool: f.worker}}
	if err := effects.Record(ctx, &db.PgxTxAdapter{Tx: tx}, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func isCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// A rollback through the operator moves no release of its own (the end of an operation moves
// the release of a deploy only), so its activation announces no deploy: no event on the stream of the build
// of the release it names, no effects, and the target stays on the deploy. The queue refuses
// effects for it (LD038).
func TestADeliveredRollbackAnnouncesNoDeploy(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, deployOp, _ := f.certified(t, w, "act-rbk")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	deployRelease, _ := f.releaseOfOperation(t, deployOp)

	rollbackOp := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationRollback, rollbackOp, "act-rbk-v0")
	in.Snapshot = snapshotOf("act-rbk-v0", "web")
	f.ensureRelease(t, doutTenant, env.UID, in.ReleaseID)
	rev := f.beginOp(t, in)
	f.acknowledged(t, env, "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev.Revision, s, 1, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.ended(t, env, rollbackOp, "succeeded", 1)

	var rollbackBuild string
	if err := f.admin.QueryRow(context.Background(), `SELECT build_id FROM releases WHERE id = $1`, in.ReleaseID).Scan(&rollbackBuild); err != nil {
		t.Fatal(err)
	}
	if got := f.buildEvents(t, rollbackBuild); len(got) != 0 {
		t.Fatalf("events of the rollback's release = %v, want none", eventTypes(got))
	}
	var effects int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_activation_effects WHERE operation_id = $1`,
		rollbackOp).Scan(&effects); err != nil {
		t.Fatal(err)
	}
	if effects != 0 {
		t.Fatalf("effects of the rollback = %d, want 0", effects)
	}
	if desired, active, _ := f.target(t, env); desired != deployRelease || active != deployRelease {
		t.Fatalf("environment target = desired %q active %q, want the deploy's %s", desired, active, deployRelease)
	}
	err := f.recordEffects(t, store.DeliveryActivationEffect{
		EnvironmentUID: env.UID, OperationID: rollbackOp, TenantID: doutTenant, ProjectID: "proj-act-rbk",
		Environment: "act-rbk", ReleaseID: in.ReleaseID, BuildID: rollbackBuild, ReleaseCreatedAt: time.Now(),
	})
	if !isCode(err, "LD038") {
		t.Fatalf("effects of a rollback = %v, want LD038", err)
	}
}

// A rollback that names the ACTIVE release itself, the one the deploy before it activated,
// still announces nothing: only a deploy is announced, whatever the state of the release an
// operation names.
func TestADeliveredRollbackToTheActiveReleaseAnnouncesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, deployOp, _ := f.certified(t, w, "act-rbk-act")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	deployRelease, deployBuild := f.releaseOfOperation(t, deployOp)
	if got := f.releaseStatus(t, deployRelease); got != "ACTIVE" {
		t.Fatalf("deploy's release = %s, want ACTIVE", got)
	}

	rollbackOp := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationRollback, rollbackOp, "act-rbk-act-v0")
	in.Snapshot = snapshotOf("act-rbk-act-v0", "web")
	in.ReleaseID = deployRelease
	rev := f.beginOp(t, in)
	f.acknowledged(t, env, "uid-1")
	sess := uuid.NewString()
	f.observe(t, "cell-0", sess, 1)
	wantPass(t, w, env, ports.DeliveryDecisionNotReady)
	f.ready(t, env, rev.Revision, sess, 1, "web")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.ended(t, env, rollbackOp, "succeeded", 1)

	if got := eventTypes(f.buildEvents(t, deployBuild)); len(got) != 2 {
		t.Fatalf("events of the release after the rollback = %v, want the deploy's two only", got)
	}
	var effects int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_activation_effects WHERE operation_id = $1`,
		rollbackOp).Scan(&effects); err != nil {
		t.Fatal(err)
	}
	if effects != 0 {
		t.Fatalf("effects of the rollback = %d, want 0", effects)
	}
}

// A deploy whose release left the lifecycle before its decision (its project's deletion
// cancelled it) still ends, and announces nothing: no target, no event, no effects.
func TestADeployWhoseReleaseWasCancelledIsNotAnnounced(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, op, _ := f.certified(t, w, "act-cancel")
	releaseID, buildID := f.releaseOfOperation(t, op)
	if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = 'CANCELLED' WHERE id = $1`, releaseID); err != nil {
		t.Fatal(err)
	}
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
	if got := f.releaseStatus(t, releaseID); got != "CANCELLED" {
		t.Fatalf("release = %s, want CANCELLED as it was", got)
	}
	if got := f.buildEvents(t, buildID); len(got) != 0 {
		t.Fatalf("events of a cancelled release = %v, want none", eventTypes(got))
	}
	if _, _, found := f.target(t, env); found {
		t.Fatal("a cancelled release was made the environment target")
	}
	if n := f.queuedEffects(t, env); n != 0 {
		t.Fatalf("effects of a cancelled release = %d, want 0", n)
	}
}

// A preview environment's target is created of kind preview, as the GitOps path creates it,
// so the plan's count of environments leaves it out.
func TestADeliveredPreviewDeployMakesAPreviewTarget(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.certified(t, w, "preview-pr-7")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	var kind string
	if err := f.admin.QueryRow(context.Background(), `SELECT t.kind FROM environment_targets t
		JOIN delivery_environments e ON e.tenant_id = t.tenant_id AND e.project_id = t.project_id AND e.environment = t.environment
		WHERE e.environment_uid = $1`, env.UID).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "preview" {
		t.Fatalf("target kind = %s, want preview", kind)
	}
	other, _, _ := f.certified(t, w, "act-permanent")
	wantPass(t, w, other, ports.DeliveryDecisionActivated)
	if err := f.admin.QueryRow(context.Background(), `SELECT t.kind FROM environment_targets t
		JOIN delivery_environments e ON e.tenant_id = t.tenant_id AND e.project_id = t.project_id AND e.environment = t.environment
		WHERE e.environment_uid = $1`, other.UID).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "permanent" {
		t.Fatalf("target kind = %s, want permanent", kind)
	}
}

// The callback runs to its end before the activation leaves the queue: while it runs, the
// row is still there, so a consumer that stops then leaves it for the next.
func TestTheEffectsWaitForTheCallbackBeforeLeavingTheQueue(t *testing.T) {
	f := newDecisionFixture(t)
	w := decisionWorker(f)
	env, _, _ := f.certified(t, w, "act-cbwait")
	wantPass(t, w, env, ports.DeliveryDecisionActivated)
	entered, unblock := make(chan struct{}), make(chan struct{})
	release.RegisterReleaseActivatedCallback(func(context.Context, string, string, string, string) {
		close(entered)
		<-unblock
	})
	t.Cleanup(func() { release.RegisterReleaseActivatedCallback(nil) })
	done := make(chan error, 1)
	go func() {
		_, err := f.effectsConsumer().Pass(context.Background())
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the callback never ran")
	}
	select {
	case err := <-done:
		t.Fatalf("the pass returned while its callback still ran: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if n := f.queuedEffects(t, env); n != 1 {
		t.Fatalf("effects queued while the callback runs = %d, want 1", n)
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatalf("effects pass: %v", err)
	}
	if n := f.queuedEffects(t, env); n != 0 {
		t.Fatalf("effects left after the callback = %d, want 0", n)
	}
}

// Only the worker reads, writes and drains the queue. The request role and the console hold
// no right on it, whatever the schema's default privileges grant them.
func TestOnlyTheWorkerTouchesTheEffectsQueue(t *testing.T) {
	f := newDecisionFixture(t)
	for _, role := range []string{"loop_runtime_api", "loop_console", "public"} {
		for _, right := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
			var has bool
			if err := f.admin.QueryRow(context.Background(),
				`SELECT has_table_privilege($1, 'delivery_activation_effects', $2)`, role, right).Scan(&has); err != nil {
				t.Fatalf("%s %s: %v", role, right, err)
			}
			if has {
				t.Errorf("%s holds %s on delivery_activation_effects", role, right)
			}
		}
	}
	if _, err := f.deliveryOutboxFixture.request.Exec(asTenant(doutTenant), `DELETE FROM delivery_activation_effects`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("loop_runtime_api deleted effects: %v, want permission denied", err)
	}
	// The worker writes a claim's lease and no other column: an UPDATE would move a row to
	// another deploy past the check its INSERT ran.
	for _, q := range []string{
		`UPDATE delivery_activation_effects SET release_id = 'rel-other'`,
		`UPDATE delivery_activation_effects SET tenant_id = 'tn-other'`,
	} {
		if _, err := f.worker.Exec(context.Background(), q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("loop_runtime_worker ran %q: %v, want permission denied", q, err)
		}
	}
	if _, err := f.worker.Exec(context.Background(), `UPDATE delivery_activation_effects SET claimed_until = NULL WHERE false`); err != nil {
		t.Errorf("loop_runtime_worker writing a lease: %v", err)
	}
}

type activatedCall struct{ tenant, project, build, environment string }

type activatedCalls struct {
	mu  sync.Mutex
	got []activatedCall
	ch  chan struct{}
}

// captureReleaseActivated registers a release activated callback that records its calls,
// for the test's life.
func captureReleaseActivated(t *testing.T) *activatedCalls {
	t.Helper()
	c := &activatedCalls{ch: make(chan struct{}, 16)}
	release.RegisterReleaseActivatedCallback(func(_ context.Context, tenantID, projectName, buildID, environment string) {
		c.mu.Lock()
		c.got = append(c.got, activatedCall{tenantID, projectName, buildID, environment})
		c.mu.Unlock()
		c.ch <- struct{}{}
	})
	t.Cleanup(func() { release.RegisterReleaseActivatedCallback(nil) })
	return c
}

// wait returns the calls once n arrived; the callback runs in a goroutine of its own.
func (c *activatedCalls) wait(t *testing.T, n int) []activatedCall {
	t.Helper()
	for {
		c.mu.Lock()
		if len(c.got) >= n {
			out := append([]activatedCall(nil), c.got...)
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		select {
		case <-c.ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("release activated callback: %d calls, want %d", len(c.got), n)
		}
	}
}

// none wants no call past the first n: the consumer returns after the callbacks it ran.
func (c *activatedCalls) none(t *testing.T, n int) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.got) != n {
		t.Fatalf("release activated callback: %d calls, want %d", len(c.got), n)
	}
}

// failDeletes makes every delete from table that matches when fail, until the function it
// returns drops the trigger.
func (f decisionFixture) failDeletes(t *testing.T, table, when string) func() {
	t.Helper()
	return f.onDelete(t, table, when, `RAISE EXCEPTION 'delete refused by the test' USING ERRCODE = 'XX000';`)
}

// slowDeletes holds every delete on table where when holds for wait, then lets it through.
func (f decisionFixture) slowDeletes(t *testing.T, table, when string, wait time.Duration) func() {
	t.Helper()
	return f.onDelete(t, table, when, fmt.Sprintf(`PERFORM pg_sleep(%g); RETURN OLD;`, wait.Seconds()))
}

// onDelete runs body before every delete on table where when holds, until the returned func
// or the test's end drops it.
func (f decisionFixture) onDelete(t *testing.T, table, when, body string) func() {
	t.Helper()
	ctx := context.Background()
	name := "act_fail_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	for _, q := range []string{
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN %s END $$`, name, body),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE DELETE ON %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION %s()`, name, table, when, name),
	} {
		if _, err := f.admin.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var once sync.Once
	drop := func() {
		once.Do(func() {
			for _, q := range []string{`DROP TRIGGER IF EXISTS ` + name + ` ON ` + table, `DROP FUNCTION IF EXISTS ` + name + `()`} {
				if _, err := f.admin.Exec(context.Background(), q); err != nil {
					t.Errorf("%s: %v", q, err)
				}
			}
		})
	}
	t.Cleanup(drop)
	return drop
}
