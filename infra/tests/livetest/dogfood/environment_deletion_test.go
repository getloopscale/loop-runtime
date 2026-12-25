// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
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
