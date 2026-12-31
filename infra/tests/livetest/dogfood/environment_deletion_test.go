// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	deletionCell     = "cell-1"
	deletionApp      = "loop-runtime-t1-p1-e1"
	deletionSelector = "runtime.getloopscale.com/environment=e1,runtime.getloopscale.com/tenant=t1"
)

func namespaceJSON(t *testing.T, name, phase string, labels map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"kind":     "Namespace",
		"metadata": map[string]any{"name": name, "labels": labels},
		"status":   map[string]any{"phase": phase},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func objectList(t *testing.T, items ...map[string]any) string {
	t.Helper()
	if items == nil {
		items = []map[string]any{} // kubectl prints an empty list as [], never null
	}
	raw, err := json.Marshal(map[string]any{"kind": "List", "items": items})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func object(kind, namespace, name string) map[string]any {
	meta := map[string]any{"name": name}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return map[string]any{"kind": kind, "metadata": meta}
}

// The selector comes from the labels the cell put on the environment's namespace, so the journey
// never guesses what the cell writes, and it names the tenant too: on the GitOps path the
// environment label holds the environment's name, which other tenants of the cell share.
func TestEnvironmentSelectorNamesTheEnvironmentAndTheTenantOfTheNamespace(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 get namespace " + deletionApp + " -o json": namespaceJSON(t, deletionApp, "Active", map[string]string{
			EnvironmentLabelKey: "e1", TenantLabelKey: "t1", "kubernetes.io/metadata.name": deletionApp,
		}),
	})
	got, err := EnvironmentSelector(context.Background(), kubectl, deletionCell, deletionApp)
	if err != nil {
		t.Fatal(err)
	}
	if got != deletionSelector {
		t.Errorf("selector %q, want %q", got, deletionSelector)
	}
}

// A namespace without one of the labels gives no selector: a selector with one term would match
// the namespaces of other tenants, and one with none would match the whole cell.
func TestEnvironmentSelectorRefusesANamespaceMissingALabel(t *testing.T) {
	for missing, labels := range map[string]map[string]string{
		EnvironmentLabelKey: {TenantLabelKey: "t1"},
		TenantLabelKey:      {EnvironmentLabelKey: "e1"},
	} {
		t.Run(missing, func(t *testing.T) {
			kubectl := answeringKubectl(map[string]string{
				"--context cell-1 get namespace " + deletionApp + " -o json": namespaceJSON(t, deletionApp, "Active", labels),
			})
			got, err := EnvironmentSelector(context.Background(), kubectl, deletionCell, deletionApp)
			if err == nil {
				t.Fatalf("selector %q for a namespace without %s, want an error", got, missing)
			}
			if !strings.Contains(err.Error(), missing) {
				t.Errorf("the error does not name the missing label %s: %v", missing, err)
			}
		})
	}
}

func TestEnvironmentSelectorFailsForANamespaceTheCellDoesNotHave(t *testing.T) {
	got, err := EnvironmentSelector(context.Background(), answeringKubectl(nil), deletionCell, deletionApp)
	if err == nil {
		t.Fatalf("selector %q for a missing namespace, want an error", got)
	}
}

func TestEnvironmentNamespacesListsWhatTheSelectorMatches(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 get namespaces -l " + deletionSelector + " -o json": objectList(t,
			object("Namespace", "", "loop-runtime-t1-p1-e1-runs"), object("Namespace", "", deletionApp)),
	})
	got, err := EnvironmentNamespaces(context.Background(), kubectl, deletionCell, deletionSelector)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{deletionApp, "loop-runtime-t1-p1-e1-runs"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("namespaces %v, want %v", got, want)
	}
}

// A namespace in Terminating is still there: the namespace controller may still be removing
// what it holds. Only a namespace the cell no longer has is gone.
func TestNamespacesLeftKeepsATerminatingNamespaceAndDropsAGoneOne(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 get namespace " + deletionApp + " --ignore-not-found -o json":        namespaceJSON(t, deletionApp, "Terminating", nil),
		"--context cell-1 get namespace loop-runtime-t1-p1-e1-runs --ignore-not-found -o json": "",
	})
	got, err := NamespacesLeft(context.Background(), kubectl, deletionCell, []string{deletionApp, "loop-runtime-t1-p1-e1-runs"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{deletionApp + " (Terminating)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("namespaces left %v, want %v", got, want)
	}
}

// A cell that cannot be read says nothing about the namespaces: that is an error, never "gone".
func TestNamespacesLeftFailsWhenTheCellCannotBeRead(t *testing.T) {
	got, err := NamespacesLeft(context.Background(), answeringKubectl(nil), deletionCell, []string{deletionApp})
	if err == nil {
		t.Fatalf("namespaces left %v from a cell that answered nothing, want an error", got)
	}
}

const discoveryCommand = "--context cell-1 api-resources --verbs=list -o name"

func TestLabelledObjectsFindsAnObjectOfAnyListableType(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		discoveryCommand: "pods\nsecrets\nenvironmentreleases.runtime.getloopscale.com\nclusterroles.rbac.authorization.k8s.io",
		"--context cell-1 get pods,secrets,environmentreleases.runtime.getloopscale.com,clusterroles.rbac.authorization.k8s.io -A -l " +
			deletionSelector + " -o json": objectList(t,
			object("Secret", deletionApp, "app-env"), object("ClusterRole", "", "leftover"), object("EnvironmentRelease", deletionApp, "release")),
	})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, deletionSelector)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ClusterRole leftover", "EnvironmentRelease " + deletionApp + "/release", "Secret " + deletionApp + "/app-env"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("labelled objects %v, want %v", got, want)
	}
}

func TestLabelledObjectsIsEmptyWhenNothingCarriesTheLabels(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		discoveryCommand: "pods\nsecrets",
		"--context cell-1 get pods,secrets -A -l " + deletionSelector + " -o json": objectList(t),
	})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, deletionSelector)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("labelled objects %v, want none", got)
	}
}

// An incomplete discovery (an aggregated API down, a forbidden group) hides whole types, so it
// is an error and never zero objects.
func TestLabelledObjectsFailsWhenDiscoveryFails(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-1 get pods -A -l " + deletionSelector + " -o json": objectList(t),
	})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, deletionSelector)
	if err == nil {
		t.Fatalf("labelled objects %v after a failed discovery, want an error", got)
	}
}

// A discovery that lists no type would make every cell look clean, whatever a listing of no
// type then answers.
func TestLabelledObjectsFailsWhenDiscoveryListsNoType(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		discoveryCommand: "",
		"--context cell-1 get  -A -l " + deletionSelector + " -o json": objectList(t),
	})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, deletionSelector)
	if err == nil {
		t.Fatalf("labelled objects %v from a discovery with no type, want an error", got)
	}
}

func TestLabelledObjectsFailsWhenTheListingFails(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{discoveryCommand: "pods\nsecrets"})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, deletionSelector)
	if err == nil {
		t.Fatalf("labelled objects %v from a listing that failed, want an error", got)
	}
}

// An empty selector selects every object of the cell; the journey would read the whole cell as
// the environment's leftovers, or, worse, a caller could mistake it for a check that ran.
func TestLabelledObjectsRefusesAnEmptySelector(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		discoveryCommand: "pods",
		"--context cell-1 get pods -A -l  -o json": objectList(t),
	})
	got, err := LabelledObjects(context.Background(), kubectl, deletionCell, "")
	if err == nil {
		t.Fatalf("labelled objects %v for an empty selector, want an error", got)
	}
}

// deletionServer answers the DELETE of environment e1 of project p1 with answer, then each read
// of the deletion with the next of states, the last one again once they run out.
func deletionServer(t *testing.T, answer int, body string, states ...string) (*Engine, *[]string) {
	t.Helper()
	var seen []string
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" key="+strconv.FormatBool(r.Header.Get("Idempotency-Key") != ""))
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/engine/api/v1/projects/p1/environments/e1":
			w.WriteHeader(answer)
			_, _ = io.WriteString(w, body)
		case r.Method == http.MethodGet && r.URL.Path == "/engine/api/v1/project-deletions/d1" && len(states) > 0:
			state := states[min(reads, len(states)-1)]
			reads++
			_, _ = fmt.Fprintf(w, `{"id":"d1","state":%q,"step":"cells","last_error":"cell-1 has not confirmed"}`, state)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	engine := NewEngine(Env{CloudBaseURL: srv.URL, HTTPClient: srv.Client()}, "token-1")
	engine.deletionPoll = time.Millisecond
	return engine, &seen
}

const scheduledDeletion = `{"id":"d1","state":"deleting","step":"scheduled","status_url":"/api/v1/project-deletions/d1"}`

func TestDeleteEnvironmentFollowsTheDeletionUntilItIsDone(t *testing.T) {
	engine, seen := deletionServer(t, http.StatusAccepted, scheduledDeletion, "deleting", "deleting", "deleted")
	if err := engine.DeleteEnvironment(context.Background(), "p1", "e1"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DELETE /engine/api/v1/projects/p1/environments/e1 key=true",
		"GET /engine/api/v1/project-deletions/d1 key=false",
		"GET /engine/api/v1/project-deletions/d1 key=false",
		"GET /engine/api/v1/project-deletions/d1 key=false",
	}
	if !reflect.DeepEqual(*seen, want) {
		t.Errorf("requests %v, want %v", *seen, want)
	}
}

// Unlike a clean-up, the journey deletes an environment it just deployed: one the API does not
// know is a failure, never a deletion that is already done.
func TestDeleteEnvironmentFailsForAnEnvironmentTheAPIDoesNotKnow(t *testing.T) {
	engine, _ := deletionServer(t, http.StatusNotFound, `{"code":"PROJECT_NOT_FOUND"}`)
	err := engine.DeleteEnvironment(context.Background(), "p1", "e1")
	var refusal *EngineRefusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound {
		t.Fatalf("DeleteEnvironment = %v, want the 404 refusal", err)
	}
}

// A deletion that waits on a cell keeps waiting; the journey's deadline ends it, and the failure
// says which step it was on and why.
func TestDeleteEnvironmentReportsADeletionThatDoesNotEnd(t *testing.T) {
	engine, _ := deletionServer(t, http.StatusAccepted, scheduledDeletion, "deleting")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := engine.DeleteEnvironment(ctx, "p1", "e1")
	if err == nil {
		t.Fatal("DeleteEnvironment returned nil for a deletion that never ended")
	}
	for _, want := range []string{"cells", "cell-1 has not confirmed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
}

// An answer with no deletion to follow and no "deleted" state proves nothing was deleted.
func TestDeleteEnvironmentRefusesAnAnswerWithNothingToFollow(t *testing.T) {
	engine, _ := deletionServer(t, http.StatusAccepted, `{"state":"deleting"}`)
	if err := engine.DeleteEnvironment(context.Background(), "p1", "e1"); err == nil {
		t.Fatal("DeleteEnvironment returned nil for an answer with no status_url")
	}
}

func unsignedJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".c2ln"
}

// The team exists once the session is exchanged, and its id is the token's tenant_id: the journey
// pins it before it creates the project, so production is born on cell-1.
func TestJWTTenantReadsTheTenantClaim(t *testing.T) {
	got, err := JWTTenant(unsignedJWT(t, map[string]any{"sub": "u1", "tenant_id": "tn-1"}))
	if err != nil {
		t.Fatal(err)
	}
	if got != "tn-1" {
		t.Errorf("tenant %q, want tn-1", got)
	}
}

func TestJWTTenantRefusesATokenWithoutATenant(t *testing.T) {
	for name, token := range map[string]string{
		"no claim":   unsignedJWT(t, map[string]any{"sub": "u1"}),
		"not a JWT":  "opaque",
		"bad base64": "e30.%%%.c2ln",
	} {
		if got, err := JWTTenant(token); err == nil {
			t.Errorf("%s: tenant %q, want an error", name, got)
		}
	}
}

func TestRefusalCodeReadsTheCodeOfTheAnswer(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &EngineRefusal{Method: "GET", Path: "/x", Status: 404, Body: `{"code":"ENVIRONMENT_DELETED","deleted_at":"2027-01-11T10:00:00Z"}`})
	status, code, ok := RefusalCode(err)
	if !ok || status != 404 || code != "ENVIRONMENT_DELETED" {
		t.Errorf("RefusalCode = %d %q %v, want 404 ENVIRONMENT_DELETED true", status, code, ok)
	}
	if _, _, ok := RefusalCode(errors.New("dial tcp: refused")); ok {
		t.Error("an error that is no refusal has a code")
	}
}

const removeAppKey = "DELETE /engine/api/v1/projects/p1/environments/e1/apps/web"

func TestRemoveAppReturnsTheOperation(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers[removeAppKey] = stubAnswer{202, `{"operation_id":"op-1","kind":"remove_app"}`}
	got, err := NewEngine(env, "token-1").RemoveApp(context.Background(), "p1", "e1", "web")
	if err != nil {
		t.Fatal(err)
	}
	if got.OperationID != "op-1" || got.Kind != "remove_app" {
		t.Errorf("RemoveApp = %+v", got)
	}
	if stub.headers[removeAppKey].Get("Idempotency-Key") == "" {
		t.Error("the removal was sent without an Idempotency-Key")
	}
}

// An answer that names no operation, or another kind, is not the removal the journey asked for.
func TestRemoveAppRefusesAnAnswerThatIsNoRemoval(t *testing.T) {
	for _, body := range []string{`{"kind":"remove_app"}`, `{"operation_id":"op-1","kind":"deploy"}`} {
		stub, env := newEngineStub(t)
		stub.answers[removeAppKey] = stubAnswer{202, body}
		if got, err := NewEngine(env, "token-1").RemoveApp(context.Background(), "p1", "e1", "web"); err == nil {
			t.Errorf("RemoveApp accepted %s as %+v", body, got)
		}
	}
}

func TestEnvironmentReadsTheStateAndTheApps(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["GET /engine/api/v1/environments/e1?project=p1"] = stubAnswer{200, `{"name":"e1","state":"empty","apps":[]}`}
	got, err := NewEngine(env, "token-1").Environment(context.Background(), "p1", "e1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "empty" || got.Apps == nil || len(got.Apps) != 0 {
		t.Errorf("Environment = %+v, want state empty and an empty apps list", got)
	}
}

// An answer without the apps list must not read as an environment with no apps.
func TestEnvironmentRefusesAnAnswerWithoutTheAppsList(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["GET /engine/api/v1/environments/e1?project=p1"] = stubAnswer{200, `{"name":"e1","state":"empty"}`}
	if got, err := NewEngine(env, "token-1").Environment(context.Background(), "p1", "e1"); err == nil {
		t.Errorf("Environment = %+v for an answer with no apps, want an error", got)
	}
}

const statusKey = "GET /engine/api/v1/projects/p1/status?env=e1"

func TestDeletedEnvironmentAcceptsOnlyTheDeletedCode(t *testing.T) {
	for name, tc := range map[string]struct {
		answer stubAnswer
		ok     bool
	}{
		"deleted":            {stubAnswer{404, `{"code":"ENVIRONMENT_DELETED","deleted_at":"2027-01-11T10:00:00Z"}`}, true},
		"deleted, no time":   {stubAnswer{404, `{"code":"ENVIRONMENT_DELETED"}`}, false},
		"another 404":        {stubAnswer{404, `{"code":"PROJECT_NOT_FOUND","deleted_at":"2027-01-11T10:00:00Z"}`}, false},
		"deletion pending":   {stubAnswer{200, `{"deletion":{"state":"pending","cells_pending":["cell-1"]}}`}, false},
		"still served":       {stubAnswer{200, `{"url":"https://e1.example"}`}, false},
		"the API is failing": {stubAnswer{500, `{"code":"INTERNAL"}`}, false},
	} {
		t.Run(name, func(t *testing.T) {
			stub, env := newEngineStub(t)
			stub.answers[statusKey] = tc.answer
			err := NewEngine(env, "token-1").DeletedEnvironment(context.Background(), "p1", "e1")
			if (err == nil) != tc.ok {
				t.Errorf("DeletedEnvironment = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

func TestDeletedEnvironmentNamesTheCellsAPendingDeletionWaitsOn(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers[statusKey] = stubAnswer{200, `{"deletion":{"state":"pending","cells_pending":["cell-1"]}}`}
	err := NewEngine(env, "token-1").DeletedEnvironment(context.Background(), "p1", "e1")
	if err == nil || !strings.Contains(err.Error(), "cell-1") {
		t.Errorf("DeletedEnvironment = %v, want an error naming cell-1", err)
	}
}

const tenantKey = "DELETE /engine/api/v1/tenants/tn-1"

func TestRequestTenantDeletionReturnsTheGracePeriod(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers[tenantKey] = stubAnswer{202, `{"tenant_id":"tn-1","status":"pending_deletion","requested_at":"2027-01-11T10:00:00Z","grace_until":"2027-01-11T10:05:00Z","message":"m"}`}
	got, err := NewEngine(env, "token-1").RequestTenantDeletion(context.Background(), "tn-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "pending_deletion" || got.GraceUntil != "2027-01-11T10:05:00Z" {
		t.Errorf("RequestTenantDeletion = %+v", got)
	}
}

func TestRequestTenantDeletionRefusesAnotherStatus(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers[tenantKey] = stubAnswer{202, `{"tenant_id":"tn-1","status":"active"}`}
	if got, err := NewEngine(env, "token-1").RequestTenantDeletion(context.Background(), "tn-1"); err == nil {
		t.Errorf("RequestTenantDeletion accepted %+v", got)
	}
}

const tenantDeletionKey = "GET /engine/api/v1/tenants/tn-1/deletion"

func TestTenantDeletionStatusReadsEachState(t *testing.T) {
	for want, answer := range map[string]stubAnswer{
		"pending_deletion": {200, `{"status":"pending_deletion","grace_until":"2027-01-11T10:05:00Z","projects_remaining":1}`},
		"deleting":         {200, `{"status":"deleting","projects_remaining":1}`},
		"deleted":          {200, `{"status":"deleted","completed_at":"2027-01-11T10:06:00Z"}`},
	} {
		stub, env := newEngineStub(t)
		stub.answers[tenantDeletionKey] = answer
		got, err := NewEngine(env, "token-1").TenantDeletionStatus(context.Background(), "tn-1")
		if err != nil || got != want {
			t.Errorf("TenantDeletionStatus = %q, %v, want %q", got, err, want)
		}
	}
}

// Once the team is gone its deletion answers the user who asked for it 410 TENANT_DELETED, with
// the body api/internal/tenants/tenantshttp writes: that is deleted too (#2030).
func TestTenantDeletionStatusReadsGoneAsDeleted(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers[tenantDeletionKey] = stubAnswer{410, `{"code":"TENANT_DELETED","message":"This team was deleted; its deletion is complete.","id":"tn-1","status":"deleted","completed_at":"2026-12-31T18:04:17Z"}`}
	got, err := NewEngine(env, "token-1").TenantDeletionStatus(context.Background(), "tn-1")
	if err != nil || got != "deleted" {
		t.Errorf("TenantDeletionStatus = %q, %v, want deleted", got, err)
	}
}

func TestTenantDeletionStatusRefusesWhatItDoesNotKnow(t *testing.T) {
	for name, answer := range map[string]stubAnswer{
		"unknown state": {200, `{"status":"archived"}`},
		"another 410":   {410, `{"code":"GONE"}`},
		"a 404":         {404, `{"code":"TENANT_NOT_FOUND"}`},
		// What the API answers a caller who does not belong to the team, existing or gone: never
		// the end of a deletion (#2030).
		"a 403 to a non-member": {403, `{"code":"TENANT_NOT_FOUND","message":"You are not a member of the requested team"}`},
	} {
		stub, env := newEngineStub(t)
		stub.answers[tenantDeletionKey] = answer
		if got, err := NewEngine(env, "token-1").TenantDeletionStatus(context.Background(), "tn-1"); err == nil {
			t.Errorf("%s: TenantDeletionStatus = %q, want an error", name, got)
		}
	}
}

func receivedEvent(t *testing.T, marker, event, deliveryID string, payload map[string]any) ReceivedWebhook {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return ReceivedWebhook{Msg: "webhook", Marker: marker, Event: event, IdempotencyKey: "delivery-" + deliveryID,
		BodyB64: base64.StdEncoding.EncodeToString(raw)}
}

func deletedPayload(operation string) map[string]any {
	return map[string]any{"event": "environment.deleted", "operation_id": operation, "project": "p1",
		"environment": "e1", "environment_uid": "uid-1", "revision": 3, "occurred_at": "2027-01-11T10:00:00Z"}
}

// The receiver sees each event by the delivery of one webhook: a retry repeats the delivery, and
// the console fans one platform event out once per webhook. The identity of the event is in the
// body, so two deliveries of one event count once and two events count twice.
func TestDistinctEnvironmentEventsCountsEventsNotDeliveries(t *testing.T) {
	received := []ReceivedWebhook{
		receivedEvent(t, "m1", "environment.deleted", "d1", deletedPayload("op-1")),
		receivedEvent(t, "m1", "environment.deleted", "d1", deletedPayload("op-1")),
		receivedEvent(t, "m1", "environment.deleted", "d2", deletedPayload("op-2")),
		receivedEvent(t, "m2", "environment.deleted", "d3", deletedPayload("op-3")),
		receivedEvent(t, "m1", "remove_app.succeeded", "d4", map[string]any{"operation_id": "op-4"}),
	}
	got, err := DistinctEnvironmentEvents(received, "m1", "environment.deleted")
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvironmentEvent{
		{EnvironmentUID: "uid-1", OperationID: "op-1", Project: "p1", Environment: "e1"},
		{EnvironmentUID: "uid-1", OperationID: "op-2", Project: "p1", Environment: "e1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events %+v, want %+v", got, want)
	}
}

// A delivery the journey cannot identify must not be dropped: it may be the second event.
func TestDistinctEnvironmentEventsRefusesADeliveryItCannotIdentify(t *testing.T) {
	noOperation := deletedPayload("")
	delete(noOperation, "operation_id")
	noEnvironment := deletedPayload("op-1")
	delete(noEnvironment, "environment_uid")
	for name, r := range map[string]ReceivedWebhook{
		"no operation_id":    receivedEvent(t, "m1", "environment.deleted", "d1", noOperation),
		"no environment_uid": receivedEvent(t, "m1", "environment.deleted", "d1", noEnvironment),
		"body not JSON":      {Msg: "webhook", Marker: "m1", Event: "environment.deleted", BodyB64: base64.StdEncoding.EncodeToString([]byte("<html>"))},
		"body not base64":    {Msg: "webhook", Marker: "m1", Event: "environment.deleted", BodyB64: "%%%"},
	} {
		if got, err := DistinctEnvironmentEvents([]ReceivedWebhook{r}, "m1", "environment.deleted"); err == nil {
			t.Errorf("%s: events %+v, want an error", name, got)
		}
	}
}

// The environment's objects are looked for on every cell of the run, not only on the cell that
// delivered it: a deletion that leaves a copy on another cell is not a deletion.
func TestLabelledObjectsOnCellsNamesTheCellOfEachObject(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 api-resources --verbs=list -o name":                      "pods\nsecrets",
		"--context cell-0 get pods,secrets -A -l " + deletionSelector + " -o json": objectList(t, object("Secret", deletionApp, "app-env")),
		discoveryCommand: "pods",
		"--context cell-1 get pods -A -l " + deletionSelector + " -o json": objectList(t),
	})
	got, err := LabelledObjectsOnCells(context.Background(), kubectl, []string{"cell-0", deletionCell}, deletionSelector)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cell-0: Secret " + deletionApp + "/app-env"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("labelled objects %v, want %v", got, want)
	}
}

// One cell that cannot be read hides what it keeps, so the whole answer is an error.
func TestLabelledObjectsOnCellsFailsWhenOneCellCannotBeRead(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		discoveryCommand: "pods",
		"--context cell-1 get pods -A -l " + deletionSelector + " -o json": objectList(t),
	})
	got, err := LabelledObjectsOnCells(context.Background(), kubectl, []string{"cell-0", deletionCell}, deletionSelector)
	if err == nil {
		t.Fatalf("labelled objects %v with cell-0 unreadable, want an error", got)
	}
}

// No cell to read would report every deletion clean.
func TestLabelledObjectsOnCellsRefusesNoCell(t *testing.T) {
	got, err := LabelledObjectsOnCells(context.Background(), answeringKubectl(nil), nil, deletionSelector)
	if err == nil {
		t.Fatalf("labelled objects %v on no cell, want an error", got)
	}
}

func deletedState(events ...DeliveryEvent) DeliveryState {
	return DeliveryState{
		Environment: &DeliveryEnvironment{UID: "e1", Deleted: true},
		Events:      events,
	}
}

var deletedEvent = DeliveryEvent{Key: "delivery/e1/op1/deleted", Type: "environment.deleted"}

func TestOutboxDeletionHoldsOnADeletedEnvironmentWithOneEvent(t *testing.T) {
	state := deletedState(DeliveryEvent{Key: "delivery/e1/op0/succeeded", Type: "deploy.succeeded"}, deletedEvent)
	if problems := OutboxDeletionProblems(state); len(problems) != 0 {
		t.Errorf("problems %v, want none", problems)
	}
}

func TestOutboxDeletionNamesAnEnvironmentStillLive(t *testing.T) {
	state := deletedState(deletedEvent)
	state.Environment.Deleted = false
	if problems := OutboxDeletionProblems(state); len(problems) != 1 {
		t.Errorf("problems %v, want the environment not marked deleted", problems)
	}
}

// The active revision is the pointer the API serves the environment by: a deletion clears it.
func TestOutboxDeletionNamesAnActiveRevisionLeft(t *testing.T) {
	state := deletedState(deletedEvent)
	revision := int64(2)
	state.Environment.ActiveRevision = &revision
	if problems := OutboxDeletionProblems(state); len(problems) != 1 {
		t.Errorf("problems %v, want the active revision left", problems)
	}
}

func TestOutboxDeletionNamesNoEventAndTwoEvents(t *testing.T) {
	for name, state := range map[string]DeliveryState{
		"none": deletedState(),
		"two":  deletedState(deletedEvent, DeliveryEvent{Key: "delivery/e1/op2/deleted", Type: "environment.deleted"}),
	} {
		if problems := OutboxDeletionProblems(state); len(problems) != 1 {
			t.Errorf("%s: problems %v, want one about the environment.deleted count", name, problems)
		}
	}
}

// The outbox keeps a deleted environment's row; no row at all means the read found nothing to
// prove the deletion with.
func TestOutboxDeletionNamesAMissingEnvironment(t *testing.T) {
	if problems := OutboxDeletionProblems(DeliveryState{}); len(problems) != 1 {
		t.Errorf("problems %v, want the environment missing", problems)
	}
}
